package memory

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/acoz-labs/mandalore/internal/searchindex"
)

// Context labels (docs/design/3.0/11-droid.md, findability): a one-line
// label the droid writes for a puck piece, saying what it is about. A
// label is kept in context_labels by the block's ID and the piece's
// number, and copied into the piece's search row, where keyword search
// weighs it. It describes the text it was written for: once the block
// changes, its labels no longer count and the piece waits for a new one.

// MaxLabelBytes bounds a label: one line.
const MaxLabelBytes = 256

// PuckPiece is a puck piece waiting for a label: its search item and the
// block version its text comes from, the puck's title and the text.
type PuckPiece struct {
	ItemID    string `json:"item_id"`
	BlockID   string `json:"block_id"`
	Chunk     int    `json:"chunk"`
	VersionID string `json:"version_id"`
	Title     string `json:"title"`
	Text      string `json:"text"`
}

// CheckLabel checks a label is one line of 1–MaxLabelBytes bytes of
// printable UTF-8.
func CheckLabel(label string) error {
	if strings.TrimSpace(label) == "" || len(label) > MaxLabelBytes || !utf8.ValidString(label) {
		return invalidInput("a label is one line of 1–%d bytes of UTF-8", MaxLabelBytes)
	}
	for _, r := range label {
		if !unicode.IsPrint(r) && r != ' ' {
			return invalidInput("a label is one line of printable text")
		}
	}
	return nil
}

// UnlabelledPuckPieces lists the oldest puck pieces with no current label,
// leaving out those in skip (by item ID and block version, "item@version":
// an edited block's pieces are new text), as many as fit maxBytes of input (measured
// as JSON) and at most limit.
func (s *Service) UnlabelledPuckPieces(limit, maxBytes int, skip map[string]bool) ([]PuckPiece, error) {
	if s.store.db == nil {
		return nil, errors.New("pucks need a signet.db signet")
	}
	return readTx(s.store.db, func(q querier) ([]PuckPiece, error) {
		rows, err := q.QueryContext(bg, `SELECT s.item_id, s.owner_id, s.chunk, s.summary, s.body,
			(SELECT v.version_id FROM block_versions v WHERE v.block_id = s.owner_id AND NOT EXISTS (SELECT 1 FROM block_versions c WHERE c.parent_id = v.version_id))
			FROM search_items s WHERE s.class = 'puck' AND s.label IS NULL ORDER BY s.rowid`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []PuckPiece
		size := 0
		for rows.Next() {
			var p PuckPiece
			if err := rows.Scan(&p.ItemID, &p.BlockID, &p.Chunk, &p.Title, &p.Text, &p.VersionID); err != nil {
				return nil, err
			}
			if skip[p.ItemID+"@"+p.VersionID] {
				continue
			}
			if len(out) == limit {
				break
			}
			// Measured as it travels, JSON-escaped, so a claim fits.
			raw, _ := json.Marshal(p)
			if size += len(raw); size > maxBytes && len(out) > 0 {
				break
			}
			out = append(out, p)
		}
		return out, rows.Err()
	})
}

// UnlabelledPuckPieceCount counts the puck pieces with no current label.
func (s *Service) UnlabelledPuckPieceCount() (int, error) {
	if s.store.db == nil {
		return 0, nil
	}
	var n int
	err := s.store.db.db.Reader().QueryRowContext(bg, "SELECT count(*) FROM search_items WHERE class = 'puck' AND label IS NULL").Scan(&n)
	return n, err
}

// LabelPuckPiece labels a puck piece, as the batch's author, if its block
// is still at versionID and the piece still exists; otherwise it is
// ErrStaleHeads. The label reaches search in the same transaction.
func (b *Batch) LabelPuckPiece(blockID string, chunk int, versionID, label string) error {
	if err := CheckLabel(label); err != nil {
		return err
	}
	return b.writeLabel(blockID, chunk, versionID, label)
}

// ClearPuckPieceLabel withdraws a piece's label (an empty one), if its
// block is still at versionID: the piece waits for a new label.
func (b *Batch) ClearPuckPieceLabel(blockID string, chunk int, versionID string) error {
	return b.writeLabel(blockID, chunk, versionID, "")
}

func (b *Batch) writeLabel(blockID string, chunk int, versionID, label string) error {
	tx, err := b.s.store.db.writing()
	if err != nil {
		return err
	}
	var current string
	err = tx.QueryRowContext(bg, `SELECT v.version_id FROM block_versions v WHERE v.block_id = ?
		AND NOT EXISTS (SELECT 1 FROM block_versions c WHERE c.parent_id = v.version_id)`, blockID).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) || err == nil && current != versionID {
		return fmt.Errorf("%w: the block changed since", ErrStaleHeads)
	}
	if err != nil {
		return err
	}
	// A new label needs the piece in the index now; withdrawing one doesn't
	// (an archived puck's pieces are out of the index, and its labels
	// return with it when it is unarchived).
	if label != "" {
		var exists int
		if err := tx.QueryRowContext(bg, "SELECT count(*) FROM search_items WHERE class = 'puck' AND owner_id = ? AND chunk = ?", blockID, chunk).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			return fmt.Errorf("%w: the piece isn't searchable now", ErrStaleHeads)
		}
	}
	write, err := b.WriteID()
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(bg, "INSERT INTO context_labels (owner_id, chunk, label, write_id) VALUES (?, ?, ?, ?)", blockID, chunk, label, write); err != nil {
		return err
	}
	return searchindex.IndexPuckBlock(bg, tx, blockID)
}
