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
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// Context labels (docs/design/3.0/11-droid.md, findability): a one-line
// label the droid writes for a piece, saying what it is about, kept in
// context_labels and copied into the piece's search row, where keyword
// search weighs it. It describes the text it was written for: a board
// piece's label is keyed by a hash of the piece's text
// (searchindex.BoardPieceKey, #419), so it stops counting once that text
// changes and the piece waits for a new one.

// MaxLabelBytes bounds a label: one line.
const MaxLabelBytes = 256

// Piece is a piece waiting for a label: its search item, what its text
// comes from, a title and the text. A board piece names its block
// (OwnerID) and its text's key (searchindex.BoardPieceKey) as its
// version; an attachment piece its attachment and attachment version,
// which keys its label, so a new version retires it; a chain-code piece
// its chain code, which keys its label (its text never changes) and stands
// as its version, so "item@version" names every piece's text. A piece
// with no class is an html block's, from a job queued before 3.5: html
// blocks are gone, so it is always stale.
type Piece struct {
	ItemID    string `json:"item_id"`
	Class     string `json:"class,omitempty"`
	BlockID   string `json:"block_id,omitempty"`
	OwnerID   string `json:"owner_id,omitempty"`
	Chunk     int    `json:"chunk"`
	VersionID string `json:"version_id,omitempty"`
	Title     string `json:"title"`
	Text      string `json:"text"`
}

// pieceClasses are the classes findability labels, in the order it offers
// them: puck pieces first, then attachments, then chain codes.
var pieceClasses = []string{searchindex.ClassPuck, searchindex.ClassAttachment, searchindex.ClassChaincode}

// The queries listing each class's unlabelled pieces, oldest first, with
// the version their text comes from.
var sqlUnlabelled = map[string]string{
	searchindex.ClassPuck: `SELECT s.item_id, s.owner_id, s.chunk, s.summary, s.body, ''
		FROM search_items s WHERE s.class = 'puck' AND s.label IS NULL ORDER BY s.rowid`,
	searchindex.ClassAttachment: `SELECT s.item_id, s.owner_id, s.chunk, s.summary, s.body,
		(SELECT v.version_id FROM attachment_versions v WHERE v.attachment_id = s.owner_id AND NOT EXISTS (SELECT 1 FROM attachment_versions c WHERE c.parent_id = v.version_id))
		FROM search_items s WHERE s.class = 'attachment' AND s.label IS NULL ORDER BY s.rowid`,
	searchindex.ClassChaincode: `SELECT s.item_id, s.owner_id, s.chunk, s.summary, s.body, s.owner_id
		FROM search_items s WHERE s.class = 'chaincode' AND s.label IS NULL ORDER BY s.rowid`,
}

// UnlabelledPieces lists unlabelled pieces of every class findability
// labels, puck pieces first, then attachment and chain-code pieces, each
// oldest first, leaving out those in skip ("item@version"), as many as fit
// maxBytes of input (measured as JSON) and at most limit.
func (s *Service) UnlabelledPieces(limit, maxBytes int, skip map[string]bool) ([]Piece, error) {
	if s.store.db == nil {
		return nil, errors.New("labels need a signet.db signet")
	}
	return readTx(s.store.db, func(q querier) ([]Piece, error) {
		var out []Piece
		size := 0
		for _, class := range pieceClasses {
			full, err := unlabelled(q, class, limit, maxBytes, skip, &out, &size)
			if err != nil || full {
				return out, err
			}
		}
		return out, nil
	})
}

// unlabelled appends class's pieces to out within the limits; full is
// true once they're reached.
func unlabelled(q querier, class string, limit, maxBytes int, skip map[string]bool, out *[]Piece, size *int) (bool, error) {
	rows, err := q.QueryContext(bg, sqlUnlabelled[class])
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		p := Piece{Class: class}
		var owner string
		if err := rows.Scan(&p.ItemID, &owner, &p.Chunk, &p.Title, &p.Text, &p.VersionID); err != nil {
			return false, err
		}
		p.OwnerID = owner
		if class == searchindex.ClassPuck {
			p.VersionID = searchindex.BoardPieceKey(owner, p.Title, p.Text)
		}
		if skip[p.ItemID+"@"+p.VersionID] {
			continue
		}
		if len(*out) == limit {
			return true, nil
		}
		// Measured as it travels, JSON-escaped, so a claim fits.
		raw, _ := json.Marshal(p)
		if *size += len(raw); *size > maxBytes && len(*out) > 0 {
			return true, nil
		}
		*out = append(*out, p)
	}
	return false, rows.Err()
}

// UnlabelledPieceCounts counts the unlabelled pieces of each class
// findability labels.
func (s *Service) UnlabelledPieceCounts() (map[string]int, error) {
	out := map[string]int{}
	if s.store.db == nil {
		return out, nil
	}
	rows, err := s.store.db.db.Reader().QueryContext(bg, "SELECT class, count(*) FROM search_items WHERE class IN ('puck', 'attachment', 'chaincode') AND label IS NULL GROUP BY class")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var class string
		var n int
		if err := rows.Scan(&class, &n); err != nil {
			return nil, err
		}
		out[class] = n
	}
	return out, rows.Err()
}

// LabelPiece labels a piece of any class, as the batch's author, if its
// text is still the text offered; otherwise it is ErrStaleHeads.
func (b *Batch) LabelPiece(p Piece, label string) error {
	if err := CheckLabel(label); err != nil {
		return err
	}
	return b.writePieceLabel(p, label)
}

// ClearPieceLabel withdraws a piece's label, if its text is still the
// text it was written for.
func (b *Batch) ClearPieceLabel(p Piece) error { return b.writePieceLabel(p, "") }

func (b *Batch) writePieceLabel(p Piece, label string) error {
	switch p.Class {
	case "":
		return fmt.Errorf("%w: html blocks were removed in 3.5", ErrStaleHeads)
	case searchindex.ClassPuck, searchindex.ClassAttachment, searchindex.ClassChaincode:
	default:
		return invalidInput("a piece's class is puck, attachment or chain code")
	}
	tx, err := b.s.store.db.writing()
	if err != nil {
		return err
	}
	if p.Class == searchindex.ClassPuck {
		return b.writeBoardLabel(tx, p, label)
	}
	key := p.OwnerID
	if p.Class == searchindex.ClassAttachment {
		var current string
		err := tx.QueryRowContext(bg, `SELECT v.version_id FROM attachment_versions v WHERE v.attachment_id = ?
			AND NOT EXISTS (SELECT 1 FROM attachment_versions c WHERE c.parent_id = v.version_id)`, p.OwnerID).Scan(&current)
		if errors.Is(err, sql.ErrNoRows) || err == nil && current != p.VersionID {
			return fmt.Errorf("%w: the attachment changed since", ErrStaleHeads)
		}
		if err != nil {
			return err
		}
		key = p.VersionID
	} else {
		var removed bool
		err := tx.QueryRowContext(bg, "SELECT EXISTS (SELECT 1 FROM chaincode_removals WHERE chaincode_id = ?)", p.OwnerID).Scan(&removed)
		if err != nil {
			return err
		}
		if removed {
			return fmt.Errorf("%w: the chain code was removed", ErrStaleHeads)
		}
		if _, action, err := hideHead(tx, p.OwnerID); err != nil {
			return err
		} else if action == "hide" {
			return fmt.Errorf("%w: the chain code is hidden", ErrStaleHeads)
		}
	}
	if label != "" {
		var exists int
		if err := tx.QueryRowContext(bg, "SELECT count(*) FROM search_items WHERE class = ? AND owner_id = ? AND chunk = ?", p.Class, p.OwnerID, p.Chunk).Scan(&exists); err != nil {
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
	if _, err := tx.ExecContext(bg, "INSERT INTO context_labels (owner_id, chunk, label, write_id) VALUES (?, ?, ?, ?)", key, p.Chunk, label, write); err != nil {
		return err
	}
	if p.Class == searchindex.ClassAttachment {
		return searchindex.IndexAttachment(bg, tx, p.OwnerID)
	}
	return searchindex.IndexChaincode(bg, tx, p.OwnerID)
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

// writeBoardLabel labels a board piece if its text is still the text
// offered: the key names a piece of the board's elements as they stand,
// rebuilt or not. A withdrawal needs no piece (its text may have moved on
// or the puck been archived); a new label also needs the board's puck
// unarchived, so the piece is searchable. The label reaches search in the
// same transaction, which rebuilds the board's pieces.
func (b *Batch) writeBoardLabel(tx *signetdb.Tx, p Piece, label string) error {
	if label != "" {
		keys, err := searchindex.BoardPieceKeys(bg, tx, p.OwnerID)
		if err != nil {
			return err
		}
		if !keys[p.VersionID] {
			return fmt.Errorf("%w: the board changed since", ErrStaleHeads)
		}
		var searchable int
		if err := tx.QueryRowContext(bg, "SELECT count(*) FROM search_items WHERE class = 'puck' AND owner_id = ?", p.OwnerID).Scan(&searchable); err != nil {
			return err
		}
		if searchable == 0 {
			return fmt.Errorf("%w: the piece isn't searchable now", ErrStaleHeads)
		}
	}
	write, err := b.WriteID()
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(bg, "INSERT INTO context_labels (owner_id, chunk, label, write_id) VALUES (?, 0, ?, ?)", p.VersionID, label, write); err != nil {
		return err
	}
	return searchindex.IndexBoard(bg, tx, p.OwnerID)
}

// BoardPieceCurrent says whether a board piece's text, by its key, is
// still one of the board's pieces.
func (b *Batch) BoardPieceCurrent(blockID, key string) (bool, error) {
	tx, err := b.s.store.db.writing()
	if err != nil {
		return false, err
	}
	keys, err := searchindex.BoardPieceKeys(bg, tx, blockID)
	return keys[key], err
}
