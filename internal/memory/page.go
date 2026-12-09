package memory

import (
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
)

// The reads a puck page needs (07-pucks-and-holotable.md): a record's
// view, and the block changes since a sequence number for a page's event
// stream.

// RecordView is what the record preview shows of a record (#419): its
// current head (or every head, in conflict) with its first citations, or
// only that it was withdrawn or isn't in this signet. Notes say when its
// placement is in conflict or it is in no bounty.
type RecordView struct {
	RecordID string       `json:"record_id"`
	State    string       `json:"state"` // visible, conflict, withdrawn or missing
	Kind     string       `json:"kind,omitempty"`
	Scope    *Scope       `json:"scope,omitempty"`
	Notes    []string     `json:"notes,omitempty"`
	Heads    []RecordHead `json:"heads,omitempty"`
}

// RecordHead is one current revision of a record, with its provenance
// and its first PreviewCitations citations, of Citations.Count.
type RecordHead struct {
	RevisionID string       `json:"revision_id"`
	Summary    string       `json:"summary"`
	Body       string       `json:"body"`
	Actor      string       `json:"actor,omitempty"`
	Harness    string       `json:"harness,omitempty"`
	At         string       `json:"at"`
	Citations  CitationPage `json:"citations"`
}

// PreviewCitations is how many citations a preview lists for each head.
const PreviewCitations = 20

// The record preview's notes.
const (
	NoteConflict   = "this record is in conflict: every current version is shown"
	NoteMove       = "this record's placement is in conflict: it was moved to more than one bounty"
	NoteUnplaced   = "this record isn't placed in a bounty yet: it was saved signet-wide"
	NoteWithdrawn  = "this record was withdrawn"
	NoteNotPresent = "this record isn't in this signet"
)

// RecordView reads a record's live view. A withdrawn record shows nothing
// of its content; a record in move conflict shows its heads with no scope.
func (s *Service) RecordView(recordID string) (RecordView, error) {
	out := RecordView{RecordID: recordID, State: "missing"}
	if s.store.db == nil {
		return out, errors.New("a record view needs a signet.db signet")
	}
	return readTx(s.store.db, func(q querier) (RecordView, error) {
		var heads, visibility string
		var scope sql.NullString
		var content, move int
		err := q.QueryRowContext(bg, `SELECT s.heads, s.visibility, s.current_scope, s.content_conflict, s.move_conflict, r.kind
			FROM record_state s JOIN records r ON r.record_id = s.record_id WHERE s.record_id = ?`, recordID).Scan(&heads, &visibility, &scope, &content, &move, &out.Kind)
		if errors.Is(err, sql.ErrNoRows) {
			return out, nil
		}
		if err != nil {
			return out, err
		}
		if visibility == "withdrawn" {
			out.State, out.Kind = "withdrawn", ""
			return out, nil
		}
		out.State = "visible"
		if content != 0 || visibility == "conflict" {
			out.State = "conflict"
			out.Notes = append(out.Notes, NoteConflict)
		}
		if move != 0 {
			out.Notes = append(out.Notes, NoteMove)
		}
		if scope.Valid {
			sc, err := parseScope(scope.String)
			if err != nil {
				return out, err
			}
			out.Scope = &sc
			if sc.Kind == "signet" {
				out.Notes = append(out.Notes, NoteUnplaced)
			}
		}
		var ids []string
		if err := json.Unmarshal([]byte(heads), &ids); err != nil {
			return out, err
		}
		sort.Strings(ids)
		for _, id := range ids {
			h := RecordHead{RevisionID: id}
			var actor, harness sql.NullString
			var at int64
			if err := q.QueryRowContext(bg, `SELECT v.summary, v.body, w.actor, w.harness, w.at FROM revisions v
				JOIN writes w ON w.write_id = v.write_id WHERE v.revision_id = ?`, id).Scan(&h.Summary, &h.Body, &actor, &harness, &at); err != nil {
				return out, err
			}
			h.Actor, h.Harness, h.At = actor.String, harness.String, formatNanos(at)
			if h.Citations, err = citationPage(q, id, false, 0, PreviewCitations); err != nil {
				return out, err
			}
			out.Heads = append(out.Heads, h)
		}
		return out, nil
	})
}

// PuckChanges is what changed on a puck after a sequence number: its title
// and archive state, and every block whose current version is newer,
// removed ones included.
type PuckChanges struct {
	PuckID   string  `json:"puck_id"`
	Scope    Scope   `json:"scope"`
	Title    string  `json:"title"`
	Archived bool    `json:"archived"`
	Seq      int64   `json:"seq"`
	Blocks   []Block `json:"blocks"`
}

// PuckChangesSince reads a puck's changes after since: 0 for every live
// block, -1 for every block removed ones included (one read, so a page's
// stream can take its changes and its live blocks from one snapshot).
func (s *Service) PuckChangesSince(id string, since int64) (PuckChanges, error) {
	if s.store.db == nil {
		return PuckChanges{}, errors.New("pucks need a signet.db signet")
	}
	return readTx(s.store.db, func(q querier) (PuckChanges, error) {
		p, _, err := loadPuck(q, id)
		if err != nil {
			return PuckChanges{}, err
		}
		out := PuckChanges{PuckID: p.PuckID, Scope: p.Scope, Title: p.Title, Archived: p.Archived, Seq: p.Seq, Blocks: []Block{}}
		for _, b := range p.Blocks {
			if since < 0 || b.Seq > since && (since > 0 || !b.Removed) {
				out.Blocks = append(out.Blocks, b)
			}
		}
		return out, nil
	})
}

// Blob reads a stored file by its hash to serve it; a swept or unknown one
// is an error, and one only removed chain codes name is
// signetdb.ErrSnapshotRemoved.
func (s *Service) Blob(hash string) ([]byte, error) {
	if s.store.db == nil {
		return nil, errors.New("blobs need a signet.db signet")
	}
	return s.store.db.db.ServedBlob(bg, hash)
}

// PuckSnapshot is a puck's current blocks (removed ones included) with,
// for each live board, its elements set after elementsSince (all live ones
// when 0; tombstones too when it is past 0) and its images, read in one
// transaction so a page's stream never sends a board's elements before
// the board.
type PuckSnapshot struct {
	PuckChanges
	Elements map[string][]BoardElement    `json:"-"`
	Files    map[string]map[string]string `json:"-"` // block → fileId → blob hash
}

// Snapshot reads a puck's snapshot for its page's event stream.
func (s *Service) Snapshot(id string, elementsSince int64) (PuckSnapshot, error) {
	if s.store.db == nil {
		return PuckSnapshot{}, errors.New("pucks need a signet.db signet")
	}
	return readTx(s.store.db, func(q querier) (PuckSnapshot, error) {
		p, _, err := loadPuck(q, id)
		if err != nil {
			return PuckSnapshot{}, err
		}
		out := PuckSnapshot{PuckChanges: PuckChanges{PuckID: p.PuckID, Scope: p.Scope, Title: p.Title, Archived: p.Archived, Seq: p.Seq, Blocks: p.Blocks},
			Elements: map[string][]BoardElement{}, Files: map[string]map[string]string{}}
		for _, b := range p.Blocks {
			if b.Type != "board" || b.Removed {
				continue
			}
			if out.Elements[b.BlockID], err = boardElements(q, b.BlockID, elementsSince, elementsSince > 0); err != nil {
				return out, err
			}
			if out.Files[b.BlockID], err = boardFiles(q, b.BlockID); err != nil {
				return out, err
			}
		}
		return out, nil
	})
}

// BoardFiles lists a board's images: fileId → blob hash.
func (s *Service) BoardFiles(blockID string) (map[string]string, error) {
	if s.store.db == nil {
		return nil, errors.New("boards need a signet.db signet")
	}
	return readTx(s.store.db, func(q querier) (map[string]string, error) { return boardFiles(q, blockID) })
}

func boardFiles(q querier, blockID string) (map[string]string, error) {
	out := map[string]string{}
	rows, err := q.QueryContext(bg, "SELECT file_id, blob_sha256 FROM board_files WHERE block_id = ?", blockID)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var f, h string
		if err := rows.Scan(&f, &h); err != nil {
			return out, err
		}
		out[f] = h
	}
	return out, rows.Err()
}

// BoardRead is a board block read in one transaction: the block, its puck
// and the puck's seq, its live elements and its images.
type BoardRead struct {
	Block    Block
	PuckID   string
	Seq      int64
	Elements []BoardElement
	Files    map[string]string
}

// ReadBoard reads a block, and a board's live elements and images, in one
// transaction, so the seq matches the elements.
func (s *Service) ReadBoard(blockID string) (BoardRead, error) {
	if s.store.db == nil {
		return BoardRead{}, errors.New("pucks need a signet.db signet")
	}
	return readTx(s.store.db, func(q querier) (BoardRead, error) {
		var out BoardRead
		if err := q.QueryRowContext(bg, "SELECT puck_id FROM puck_blocks WHERE block_id = ?", blockID).Scan(&out.PuckID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return out, invalidInput("no block has that ID")
			}
			return out, err
		}
		p, _, err := loadPuck(q, out.PuckID)
		if err != nil {
			return out, err
		}
		out.Seq = p.Seq
		for _, b := range p.Blocks {
			if b.BlockID == blockID {
				out.Block = b
			}
		}
		if out.Block.Type != "board" || out.Block.Removed {
			return out, nil
		}
		if out.Elements, err = boardElements(q, blockID, 0, false); err != nil {
			return out, err
		}
		out.Files, err = boardFiles(q, blockID)
		return out, err
	})
}

// BoardOfPuck names the board block a render of a puck draws: blockID if
// it is a live board of the puck, or the puck's first live board when
// blockID is empty.
func (s *Service) BoardOfPuck(puckID, blockID string) (string, error) {
	if s.store.db == nil {
		return "", errors.New("pucks need a signet.db signet")
	}
	return readTx(s.store.db, func(q querier) (string, error) {
		p, _, err := loadPuck(q, puckID)
		if err != nil {
			return "", err
		}
		for _, b := range p.Blocks {
			if b.Type != "board" || b.Removed || (blockID != "" && b.BlockID != blockID) {
				continue
			}
			return b.BlockID, nil
		}
		if blockID != "" {
			return "", invalidInput("block_id isn't a board on this puck")
		}
		return "", invalidInput("this puck has no board")
	})
}
