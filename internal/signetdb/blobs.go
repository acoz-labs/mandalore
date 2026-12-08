package signetdb

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/acoz-labs/mandalore/internal/searchindex"
)

// ErrContentRemoved is what reading a swept blob returns: the row that
// named it stays as history, its content does not.
var ErrContentRemoved = errors.New("content removed")

// ErrBlobTooLarge refuses a blob over the store's size limit.
var ErrBlobTooLarge = errors.New("blob exceeds the size limit")

// PutBlob stores data, deduplicated by its SHA-256, in this write's
// transaction, and returns the hash. Storing a hash that already exists
// clears its unreferenced mark, so the sweep starts counting again.
func (w *Tx) PutBlob(data []byte) (string, error) {
	if int64(len(data)) > w.store.maxBlobBytes {
		return "", ErrBlobTooLarge
	}
	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])
	if _, err := w.ExecContext(w.ctx, "INSERT INTO blobs (sha256, size, data, created_at) SELECT ?, ?, ?, ? WHERE NOT EXISTS (SELECT 1 FROM blobs WHERE sha256 = ?1)",
		hash, len(data), data, w.At); err != nil {
		return "", err
	}
	if _, err := w.ExecContext(w.ctx, "DELETE FROM blob_unreferenced WHERE sha256 = ?", hash); err != nil {
		return "", err
	}
	return hash, nil
}

// Blob reads a blob's content, or ErrContentRemoved when it is gone.
func (s *Store) Blob(ctx context.Context, hash string) ([]byte, error) {
	var data []byte
	err := s.db.Reader.QueryRowContext(ctx, "SELECT data FROM blobs WHERE sha256 = ?", hash).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrContentRemoved
	}
	return data, err
}

// ErrSnapshotRemoved is a blob only removed chain codes name: its bytes
// stay until the sweep deletes them, but it is no longer served.
var ErrSnapshotRemoved = errors.New("the snapshot was removed")

// ServedBlob reads a blob to serve it: ErrContentRemoved when it is gone,
// ErrSnapshotRemoved when only removed or hidden chain codes name it (#330
// PR 8: a removed snapshot stops being served at once; #415: so does a
// hidden one, whose bytes the sweep keeps). A blob nothing names, or one an
// attachment, a live board or a chain code neither removed nor hidden
// names, is served as before.
func (s *Store) ServedBlob(ctx context.Context, hash string) ([]byte, error) {
	var data []byte
	var removed bool
	err := s.db.Reader.QueryRowContext(ctx, `SELECT data, EXISTS (SELECT 1 FROM chaincodes c WHERE c.blob_sha256 = ?1
		AND (EXISTS (SELECT 1 FROM chaincode_removals r WHERE r.chaincode_id = c.chaincode_id) OR `+searchindex.HiddenChaincode("c.chaincode_id")+`))
		AND NOT EXISTS (SELECT 1 FROM chaincodes c WHERE c.blob_sha256 = ?1
			AND NOT EXISTS (SELECT 1 FROM chaincode_removals r WHERE r.chaincode_id = c.chaincode_id) AND NOT `+searchindex.HiddenChaincode("c.chaincode_id")+`)
		AND NOT EXISTS (SELECT 1 FROM attachment_versions a WHERE a.blob_sha256 = ?1)
		AND NOT EXISTS (SELECT 1 FROM board_files f JOIN board_elements e ON e.block_id = f.block_id AND e.is_deleted = 0 AND `+elementFileID("e")+` = f.file_id
			WHERE f.blob_sha256 = ?1)
		FROM blobs WHERE sha256 = ?1`, hash).Scan(&data, &removed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrContentRemoved
	}
	if err == nil && removed {
		return nil, ErrSnapshotRemoved
	}
	return data, err
}

// SweepResult counts one sweep's effects.
type SweepResult struct {
	Marked, Cleared, Deleted int
}

// SweepBlobs is the weekly blob sweep and the only code that deletes
// blobs. In one write transaction it marks blobs that are no longer live,
// clears the mark on blobs that are live again, and deletes blobs marked
// for more than 30 days. The delete trigger checks liveness and age again
// against SQLite's own clock, so a wrong caller can't delete live content.
// A sweep that deletes records a system write. A swept blob keeps its mark,
// which records when it went unreferenced; storing the hash again clears it.
func (s *Store) SweepBlobs(ctx context.Context) (SweepResult, error) {
	var r SweepResult
	now := s.now().UnixNano()
	err := s.db.Transact(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, fmt.Sprintf(`INSERT INTO blob_unreferenced (sha256, since)
			SELECT b.sha256, ? FROM blobs b
			WHERE NOT %s AND NOT EXISTS (SELECT 1 FROM blob_unreferenced u WHERE u.sha256 = b.sha256)`, liveBlob("b.sha256")), now)
		if err != nil {
			return err
		}
		r.Marked = affected(res)
		if res, err = tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM blob_unreferenced WHERE %s`, liveBlob("blob_unreferenced.sha256"))); err != nil {
			return err
		}
		r.Cleared = affected(res)
		var due []string
		rows, err := tx.QueryContext(ctx, "SELECT u.sha256 FROM blob_unreferenced u JOIN blobs b ON b.sha256 = u.sha256 WHERE u.since <= ? ORDER BY u.sha256", now-blobSweepAge)
		if err != nil {
			return err
		}
		for rows.Next() {
			var h string
			if err := rows.Scan(&h); err != nil {
				rows.Close()
				return err
			}
			due = append(due, h)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		if len(due) == 0 {
			return nil
		}
		var device string
		if err := tx.QueryRowContext(ctx, "SELECT value FROM signet_meta WHERE key = 'server_device_id'").Scan(&device); err != nil {
			return err
		}
		actor := SystemActor
		w := &Tx{Tx: tx, ctx: ctx, store: s}
		if err := w.insertWrite(Provenance{DeviceID: device, Actor: &actor, Via: ViaSystem}, now); err != nil {
			return err
		}
		for _, h := range due {
			if _, err := tx.ExecContext(ctx, "DELETE FROM blobs WHERE sha256 = ?", h); err != nil {
				return fmt.Errorf("sweep %s: %w", h, err)
			}
			r.Deleted++
		}
		return nil
	})
	if err != nil {
		return SweepResult{}, err
	}
	return r, nil
}

func affected(res sql.Result) int {
	n, _ := res.RowsAffected()
	return int(n)
}
