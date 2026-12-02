package memory

import (
	"bytes"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// Boards (docs/design/3.0/07-pucks-and-holotable.md, "Boards"): one stored
// scene per board block, keyed by element ID, with deleted elements kept as
// tombstones (board_elements), and every applied version logged
// (board_changes). Elements arrive checked and normalized by the server
// (internal/holotable/board); this file merges them.

// Board bounds, checked after every merge.
const (
	MaxBoardElements = 10_000
	MaxBoardBytes    = 8 << 20
)

// BoardElement is one element: its identity, version, tombstone state, the
// file it shows, its normalized JSON, and the puck change that set it.
type BoardElement struct {
	ID        string `json:"id"`
	Version   int64  `json:"version"`
	Nonce     int64  `json:"version_nonce"`
	IsDeleted bool   `json:"is_deleted,omitempty"`
	FileID    string `json:"-"`
	JSON      string `json:"-"`
	Seq       int64  `json:"seq"`
}

// Element is the element's own JSON, as Excalidraw reads it.
func (e BoardElement) Element() json.RawMessage { return json.RawMessage(e.JSON) }

// BoardFile is an image placed on a board, by its Excalidraw fileId.
type BoardFile struct {
	FileID string
	Data   []byte
}

// BoardConflict is an element an agent changed that someone else changed
// after the agent's base_seq: the other change was kept.
type BoardConflict struct {
	ElementID string `json:"element_id"`
	Seq       int64  `json:"seq"`
}

// storedElement is a board_elements row.
type storedElement struct {
	version, nonce int64
	deleted        bool
	json           string
	seq            int64
}

func loadElements(q querier, blockID string) (map[string]storedElement, error) {
	rows, err := q.QueryContext(bg, `SELECT element_id, version, version_nonce, is_deleted, element, seq FROM board_elements WHERE block_id = ?`, blockID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]storedElement{}
	for rows.Next() {
		var id string
		var e storedElement
		if err := rows.Scan(&id, &e.version, &e.nonce, &e.deleted, &e.json, &e.seq); err != nil {
			return nil, err
		}
		out[id] = e
	}
	return out, rows.Err()
}

// nonce is a new random versionNonce, as Excalidraw makes them.
func nonce() int64 {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return int64(binary.BigEndian.Uint32(b[:]) >> 1)
}

// withVersion writes an element's JSON with the version, nonce, deleted
// state and time the server set.
func withVersion(raw string, version, nonce int64, deleted bool) (string, error) {
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return "", err
	}
	m["version"], m["versionNonce"], m["isDeleted"], m["updated"] = version, nonce, deleted, time.Now().UnixMilli()
	out, err := json.Marshal(m)
	return string(out), err
}

// sameContent reports whether two elements' JSON differ only in the fields
// the server sets on every change.
func sameContent(a, b string) bool {
	strip := func(s string) string {
		var m map[string]any
		dec := json.NewDecoder(bytes.NewReader([]byte(s)))
		dec.UseNumber()
		if dec.Decode(&m) != nil {
			return s
		}
		delete(m, "version")
		delete(m, "versionNonce")
		delete(m, "updated")
		out, _ := json.Marshal(m)
		return string(out)
	}
	return strip(a) == strip(b)
}

// putElement writes one element's new version: the mirror row and its
// history row, at the puck change seq.
func putElement(tx *signetdb.Tx, blockID string, seq int64, id string, version, nonce int64, deleted bool, raw string) error {
	if _, err := tx.ExecContext(bg, `INSERT INTO board_elements (block_id, element_id, version, version_nonce, is_deleted, element, seq)
		VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT (block_id, element_id) DO UPDATE SET version = excluded.version,
		version_nonce = excluded.version_nonce, is_deleted = excluded.is_deleted, element = excluded.element, seq = excluded.seq`,
		blockID, id, version, nonce, deleted, raw, seq); err != nil {
		return err
	}
	_, err := tx.ExecContext(bg, `INSERT INTO board_changes (block_id, seq, element_id, version, element, write_id) VALUES (?, ?, ?, ?, ?, ?)`,
		blockID, seq, id, version, raw, tx.WriteID)
	return err
}

// mergeAgent merges the scene an agent wants into a board, by the note's
// rule. Each element the agent changed takes the stored version plus one
// and a new nonce, so agents never manage versions. An element the agent
// read (set at or before baseSeq) and left out becomes a tombstone. One
// someone else added or changed after baseSeq that the agent didn't
// mention is kept; one both changed keeps the other change and is listed
// as a conflict.
//
// A partial write lists only the elements to change: none left out is
// deleted, so an agent can edit a board too large to send in one call.
func mergeAgent(tx *signetdb.Tx, blockID string, seq, baseSeq int64, want []BoardElement, partial bool) (int, []BoardConflict, error) {
	stored, err := loadElements(tx, blockID)
	if err != nil {
		return 0, nil, err
	}
	applied := 0
	conflicts := []BoardConflict{}
	mentioned := map[string]bool{}
	for _, e := range want {
		if mentioned[e.ID] {
			return 0, nil, invalidInput("element %s is listed twice", e.ID)
		}
		mentioned[e.ID] = true
		st, ok := stored[e.ID]
		switch {
		case !ok && e.IsDeleted:
			continue
		case !ok:
			n := nonce()
			raw, err := withVersion(e.JSON, 1, n, false)
			if err != nil {
				return 0, nil, err
			}
			if err := putElement(tx, blockID, seq, e.ID, 1, n, false, raw); err != nil {
				return 0, nil, err
			}
			applied++
		case st.deleted == e.IsDeleted && sameContent(st.json, e.JSON):
			continue
		case st.seq > baseSeq:
			conflicts = append(conflicts, BoardConflict{ElementID: e.ID, Seq: st.seq})
		default:
			n := nonce()
			raw, err := withVersion(e.JSON, st.version+1, n, e.IsDeleted)
			if err != nil {
				return 0, nil, err
			}
			if err := putElement(tx, blockID, seq, e.ID, st.version+1, n, e.IsDeleted, raw); err != nil {
				return 0, nil, err
			}
			applied++
		}
	}
	if partial {
		return applied, conflicts, nil
	}
	ids := make([]string, 0, len(stored))
	for id := range stored {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		st := stored[id]
		if mentioned[id] || st.deleted || st.seq > baseSeq {
			continue
		}
		n := nonce()
		raw, err := withVersion(st.json, st.version+1, n, true)
		if err != nil {
			return 0, nil, err
		}
		if err := putElement(tx, blockID, seq, id, st.version+1, n, true, raw); err != nil {
			return 0, nil, err
		}
		applied++
	}
	return applied, conflicts, nil
}

// mergePage merges the page's element changes by Excalidraw's rule: a
// higher version wins; on a tie, the lower nonce. It returns the elements
// it applied and those it didn't (the stored one won).
func mergePage(tx *signetdb.Tx, blockID string, seq int64, in []BoardElement) (applied, stale []string, err error) {
	stored, err := loadElements(tx, blockID)
	if err != nil {
		return nil, nil, err
	}
	seen := map[string]bool{}
	for _, e := range in {
		if seen[e.ID] {
			return nil, nil, invalidInput("element %s is listed twice", e.ID)
		}
		seen[e.ID] = true
		if e.Version < 1 {
			return nil, nil, invalidInput("element %s has no version", e.ID)
		}
		st, ok := stored[e.ID]
		if ok && !(e.Version > st.version || e.Version == st.version && e.Nonce < st.nonce) {
			stale = append(stale, e.ID)
			continue
		}
		if err := putElement(tx, blockID, seq, e.ID, e.Version, e.Nonce, e.IsDeleted, e.JSON); err != nil {
			return nil, nil, err
		}
		applied = append(applied, e.ID)
	}
	return applied, stale, nil
}

// checkBoard enforces a board's bounds after a merge.
func checkBoard(tx *signetdb.Tx, blockID string) error {
	var n, size int64
	if err := tx.QueryRowContext(bg, "SELECT count(*), coalesce(sum(length(element)), 0) FROM board_elements WHERE block_id = ?", blockID).Scan(&n, &size); err != nil {
		return err
	}
	if n > MaxBoardElements {
		return limitExceeded("the board would hold %d elements, tombstones included; the limit is %d", n, MaxBoardElements)
	}
	if size > MaxBoardBytes {
		return limitExceeded("the board's elements would be %d bytes; the limit is %d", size, MaxBoardBytes)
	}
	return nil
}

// putBoardFiles stores a board's images as blobs. A file ID names one
// image for good: the same bytes again are kept once, other bytes are
// refused.
func putBoardFiles(tx *signetdb.Tx, blockID string, files []BoardFile) error {
	for _, f := range files {
		hash, err := tx.PutBlob(f.Data)
		if err != nil {
			if errors.Is(err, signetdb.ErrBlobTooLarge) {
				return limitExceeded("file %s is over the signet's blob limit", f.FileID)
			}
			return err
		}
		var have string
		err = tx.QueryRowContext(bg, "SELECT blob_sha256 FROM board_files WHERE block_id = ? AND file_id = ?", blockID, f.FileID).Scan(&have)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if _, err := tx.ExecContext(bg, "INSERT INTO board_files (block_id, file_id, blob_sha256) VALUES (?, ?, ?)", blockID, f.FileID, hash); err != nil {
				return err
			}
		case err != nil:
			return err
		case have != hash:
			return invalidInput("file %s already names another image on this board", f.FileID)
		}
	}
	return nil
}

// ErrLimitExceeded marks a write over a size or count limit
// (limit.exceeded).
var ErrLimitExceeded = errors.New("limit.exceeded")

type limitError string

func (e limitError) Error() string        { return string(e) }
func (e limitError) Is(target error) bool { return target == ErrLimitExceeded }

func limitExceeded(format string, args ...any) error {
	return limitError(fmt.Sprintf(format, args...))
}

// BoardEditReceipt is the page's board edit result.
type BoardEditReceipt struct {
	Seq     int64    `json:"seq"`
	Applied []string `json:"applied"`
	Stale   []string `json:"stale"`
}

// ApplyBoardEdits merges the page's element changes and images into a
// board block of a puck, as one puck change, written as the service's
// author (the owner via the page).
func (s *Service) ApplyBoardEdits(puckID, blockID string, elements []BoardElement, files []BoardFile) (BoardEditReceipt, error) {
	var out BoardEditReceipt
	if s.store.db == nil {
		return out, errors.New("boards need a signet.db signet")
	}
	err := s.store.withLock(func() error {
		tx, err := s.store.db.writing()
		if err != nil {
			return err
		}
		p, _, err := loadPuck(tx, puckID)
		if err != nil {
			return err
		}
		var found bool
		for _, b := range p.Blocks {
			if b.BlockID == blockID && b.Type == "board" && !b.Removed {
				found = true
			}
		}
		if !found {
			return invalidInput("block_id isn't a board on this puck")
		}
		if err := s.store.db.record(tx, s.author, s.writeTime()); err != nil {
			return err
		}
		out.Seq = p.Seq + 1
		if _, err := tx.ExecContext(bg, "UPDATE puck_sequences SET seq = ? WHERE puck_id = ?", out.Seq, puckID); err != nil {
			return err
		}
		if err := putBoardFiles(tx, blockID, files); err != nil {
			return err
		}
		if out.Applied, out.Stale, err = mergePage(tx, blockID, out.Seq, elements); err != nil {
			return err
		}
		if out.Applied == nil {
			out.Applied = []string{}
		}
		if out.Stale == nil {
			out.Stale = []string{}
		}
		return checkBoard(tx, blockID)
	})
	return out, err
}

// BoardElements reads a board's elements set after since (0 for all),
// tombstones included when withDeleted, in element ID order.
func (s *Service) BoardElements(blockID string, since int64, withDeleted bool) ([]BoardElement, error) {
	if s.store.db == nil {
		return nil, errors.New("boards need a signet.db signet")
	}
	return readTx(s.store.db, func(q querier) ([]BoardElement, error) { return boardElements(q, blockID, since, withDeleted) })
}

func boardElements(q querier, blockID string, since int64, withDeleted bool) ([]BoardElement, error) {
	out := []BoardElement{}
	rows, err := q.QueryContext(bg, `SELECT element_id, version, version_nonce, is_deleted, element, seq FROM board_elements
		WHERE block_id = ? AND seq > ? AND (? OR is_deleted = 0) ORDER BY element_id`, blockID, since, withDeleted)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var e BoardElement
		if err := rows.Scan(&e.ID, &e.Version, &e.Nonce, &e.IsDeleted, &e.JSON, &e.Seq); err != nil {
			return out, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
