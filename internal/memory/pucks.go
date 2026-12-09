package memory

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/acoz-labs/mandalore/internal/searchindex"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// Pucks (docs/design/3.0/07-pucks-and-holotable.md): a page belonging to a
// bounty, stored as an ordered list of blocks, each with its own linear
// version chain. Every change to a puck takes its next sequence number;
// one save's changes share one.

// MaxPuckTitleBytes bounds a puck's title.
const MaxPuckTitleBytes = 256

// A puck is one Excalidraw canvas per topic (#419): its one live block is
// a board. html and record blocks stay readable in history (get on a
// block version) but can't be added since 3.5.
const oneCanvas = "a puck is one Excalidraw canvas: html and record blocks were removed in 3.5"

// PuckWrite creates a puck (no puck_id; scope and title required) or
// changes one: its title, its archive state, and its blocks.
type PuckWrite struct {
	PuckID   string       `json:"puck_id,omitempty" jsonschema:"The puck to change (puck-…); omit to create one."`
	Scope    *Scope       `json:"scope,omitempty" jsonschema:"Create only: the bounty (a project, account or task scope bounty_save named; an unnamed one is refused) the puck belongs to."`
	Title    *string      `json:"title,omitempty" jsonschema:"1–256 UTF-8 bytes; required to create."`
	Archived *bool        `json:"archived,omitempty" jsonschema:"Archive (true) or unarchive (false). Pucks are never deleted."`
	Blocks   []BlockWrite `json:"blocks,omitempty" jsonschema:"The canvas's board: at most one block. Create: optionally a board block with elements. Change: the board by block_id, its elements with base_seq or its cites with base_version."`
}

// BlockWrite adds a block (no block_id; type required) or changes one
// (block_id and the base_version read from get).
type BlockWrite struct {
	BlockID     string       `json:"block_id,omitempty" jsonschema:"The board to change (blk-…); omit on create."`
	Type        string       `json:"type,omitempty" jsonschema:"board, on create."`
	BaseVersion string       `json:"base_version,omitempty" jsonschema:"Cites changes: the block's version from get; a stale one is item.stale with the current block."`
	After       *string      `json:"after,omitempty" jsonschema:"Refused: a puck holds one board."`
	HTML        *string      `json:"html,omitempty" jsonschema:"Removed in 3.5 (a puck is one canvas); refused."`
	RecordID    *string      `json:"record_id,omitempty" jsonschema:"Removed in 3.5 (link a record from a board element instead); refused."`
	Remove      bool         `json:"remove,omitempty" jsonschema:"Refused: a puck keeps its board; archive the puck instead."`
	Cites       *[]CiteWrite `json:"cites,omitempty" jsonschema:"Chain codes this block's new version cites (at most 20). Omitted: a changed block keeps its citations; [] clears them."`
	// Board blocks: the scene you want and the puck seq you read it at.
	Elements []map[string]any  `json:"elements,omitempty" jsonschema:"board blocks: the Excalidraw elements you want (the whole scene as you want it): the server sets versions; an element you read and left out is deleted; one changed by someone else since base_seq is kept and listed as a conflict."`
	Partial  bool              `json:"partial,omitempty" jsonschema:"board blocks: elements lists only the elements to change; none left out is deleted (delete one by sending it with isDeleted: true). For a board too large to send whole in one call."`
	BaseSeq  *int64            `json:"base_seq,omitempty" jsonschema:"board blocks: the puck's seq when you read the scene (get on the block); needed to change an existing board's elements."`
	Files    map[string]string `json:"files,omitempty" jsonschema:"board blocks: images by Excalidraw fileId, base64 PNG, JPEG, WebP or GIF (at most 5 MiB each, but an MCP request carries about 47 KiB of image)."`
	// Board and BoardFiles are Elements and Files as the server checked
	// them (internal/holotable/board); never read from input.
	Board      []BoardElement `json:"-"`
	BoardFiles []BoardFile    `json:"-"`
}

// PuckReceipt is puck_save's result.
type PuckReceipt struct {
	PuckID string         `json:"puck_id"`
	Seq    int64          `json:"seq"`
	Blocks []BlockReceipt `json:"blocks"`
	// Existing is set when a create named a bounty that already has a
	// canvas: the save went to that canvas, as Note says (#419).
	Existing bool   `json:"existing,omitempty"`
	Note     string `json:"note,omitempty"`
}

// PuckExistsError refuses unarchiving a puck in a bounty that has a
// canvas: one unarchived puck per topic (#419).
type PuckExistsError struct{ Canvas string }

func (e *PuckExistsError) Error() string {
	return "this bounty already has a canvas, puck " + e.Canvas + "; archive it first to unarchive another"
}

// BlockReceipt is one block a save changed.
type BlockReceipt struct {
	BlockID   string `json:"block_id"`
	VersionID string `json:"version_id"`
	Removed   bool   `json:"removed,omitempty"`
	// Board blocks: how many elements the save changed, and the ones it
	// kept as someone else changed them after base_seq.
	ElementsApplied *int            `json:"elements_applied,omitempty"`
	Conflicts       []BoardConflict `json:"conflicts,omitempty"`
	// Deleted lists the first 100 elements the save deleted (left out of a
	// whole scene, or sent with isDeleted); DeletedCount counts them all.
	Deleted      []string `json:"deleted,omitempty"`
	DeletedCount int      `json:"deleted_count,omitempty"`
	// Repaired lists the first 100 elements the save stored differently
	// to keep pairs consistent: a label freed, deleted or listed by its
	// shape (#419), an arrow's binding listed, moved or dropped, a list
	// entry removed (#425). RepairedCount counts them all. Read them again
	// before the next save.
	Repaired      []string `json:"repaired,omitempty"`
	RepairedCount int      `json:"repaired_count,omitempty"`
	// Hints lists the first 100 free texts the save placed wholly inside a
	// shape, each with the shape and a nudge to bind it as its label; the
	// save stored them as sent (#425). HintCount counts them all.
	Hints     []BoardHint `json:"hints,omitempty"`
	HintCount int         `json:"hint_count,omitempty"`
	// DroppedCitations names chain codes the version's carried citations
	// left out because they were removed since.
	DroppedCitations []string `json:"dropped_citations,omitempty"`
}

// Puck is a puck as get shows it: its live blocks in page order.
type Puck struct {
	PuckID   string  `json:"puck_id"`
	Scope    Scope   `json:"scope"`
	Title    string  `json:"title"`
	Archived bool    `json:"archived"`
	Seq      int64   `json:"seq"`
	Blocks   []Block `json:"blocks"`
	// Takeaways are the newest MaxTakeaways records saved from the puck;
	// TakeawayCount counts them all.
	Takeaways     []Takeaway `json:"takeaways,omitempty"`
	TakeawayCount int        `json:"takeaway_count"`
}

// MaxTakeaways is how many takeaways a puck read lists.
const MaxTakeaways = 50

// Block is one live block at its current version.
type Block struct {
	BlockID   string  `json:"block_id"`
	Type      string  `json:"type"`
	VersionID string  `json:"version_id"`
	Position  string  `json:"position"`
	Seq       int64   `json:"seq"`
	HTML      *string `json:"html,omitempty"`
	RecordID  *string `json:"record_id,omitempty"`
	// Removed marks a block taken off the page, in a page's change events;
	// get lists live blocks only.
	Removed bool `json:"removed,omitempty"`
}

// Takeaway is a record revision saved with this puck as its source, with
// the board element (a frame or any element) it came from, if given;
// Deleted marks an element since deleted from the board (#419).
type Takeaway struct {
	RecordID   string `json:"record_id"`
	RevisionID string `json:"revision_id"`
	BlockID    string `json:"block_id,omitempty"`
	Element    string `json:"element,omitempty"`
	Deleted    bool   `json:"deleted,omitempty"`
}

// PuckSummary is a puck in a bounty's list.
type PuckSummary struct {
	PuckID string `json:"puck_id"`
	Title  string `json:"title"`
	Seq    int64  `json:"seq"`
}

// PuckLink is memory_save's puck: the puck, and optionally the block and
// the board element (a frame or any element, #419), a record's takeaway
// came from.
type PuckLink struct {
	PuckID  string `json:"puck_id"`
	BlockID string `json:"block_id,omitempty"`
	Element string `json:"element,omitempty" jsonschema:"A frame's or element's ID on the puck's board (as get shows them) the takeaway came from."`
	// carried marks a link copied from an earlier revision (a restore, a
	// droid's change): its element may since have been deleted.
	carried bool
}

// StaleBlockError is a change named against a block version that is no
// longer current; it carries the current block (item.stale).
type StaleBlockError struct{ Current Block }

func (e *StaleBlockError) Error() string {
	return fmt.Sprintf("block %s changed since base_version; read it again (current version %s)", e.Current.BlockID, e.Current.VersionID)
}

// ErrItemStale marks a StaleBlockError.
var ErrItemStale = errors.New("item.stale")

func (e *StaleBlockError) Is(target error) bool { return target == ErrItemStale }

// ErrPuckNotFound is an ID that names no puck in this signet.
var ErrPuckNotFound = errors.New("no puck has that ID")

// SavePuckIdempotent applies a puck write once per key: a retry with the
// same input returns the first receipt, different input is
// ErrRequestMismatch.
func (s *Service) SavePuckIdempotent(key string, in PuckWrite) (PuckReceipt, error) {
	var out PuckReceipt
	if s.store.db == nil {
		return out, errors.New("pucks need a signet.db signet")
	}
	if err := checkPuckWrite(in); err != nil {
		return out, err
	}
	payload := in
	// A puck write touches no record, so the store's lock refreshes no
	// record_state (#301 derives only the records a write touched) and
	// advances the read cache past it.
	err := s.store.withLock(func() error {
		path, digest, err := s.intent(key, "puck", payload)
		if err != nil {
			return err
		}
		var intent writeIntent
		err = s.store.readIntent(path, &intent)
		if err == nil {
			if intent.Digest != digest || intent.Puck == nil {
				return ErrRequestMismatch
			}
			out = *intent.Puck
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if in.PuckID == "" && in.Scope != nil {
			if err := s.store.requireBounty(*in.Scope); err != nil {
				return err
			}
		}
		if out, err = s.savePuck(in); err != nil {
			return err
		}
		return s.store.writeIntent(path, "puck", writeIntent{Digest: digest, Puck: &out})
	})
	return out, err
}

func checkPuckWrite(in PuckWrite) error {
	if in.PuckID == "" {
		if in.Scope == nil {
			return invalidInput("a new puck needs scope: the bounty it belongs to")
		}
		if in.Title == nil {
			return invalidInput("a new puck needs a title")
		}
	} else if in.Scope != nil {
		return invalidInput("a puck keeps its scope; omit scope when changing one")
	}
	if in.Title != nil {
		if err := checkText("title", *in.Title, MaxPuckTitleBytes); err != nil {
			return err
		}
	}
	if len(in.Blocks) > 1 {
		return invalidInput("blocks lists %d changes; a puck holds one board, so a save changes at most one block", len(in.Blocks))
	}
	for i, b := range in.Blocks {
		switch {
		case b.HTML != nil || b.RecordID != nil || (b.Type != "" && b.Type != "board"):
			return invalidInput("blocks[%d]: %s; type is board", i, oneCanvas)
		case b.Remove:
			return invalidInput("blocks[%d]: a puck keeps its board; archive the puck instead", i)
		case b.After != nil:
			return invalidInput("blocks[%d]: a puck holds one board, so after doesn't apply", i)
		}
		if b.BlockID == "" {
			if b.BaseVersion != "" {
				return invalidInput("blocks[%d]: a new block has no base_version", i)
			}
			if b.Type != "board" {
				return invalidInput("blocks[%d]: type is board", i)
			}
		} else if b.BaseVersion == "" && !boardOnly(b) {
			return invalidInput("blocks[%d]: changing a block needs its base_version from get (a board's elements need base_seq instead)", i)
		}
		if b.BlockID != "" && (len(b.Elements) > 0 || len(b.Files) > 0) && b.BaseSeq == nil {
			return invalidInput("blocks[%d]: changing a board's elements needs base_seq from get", i)
		}
	}
	return nil
}

// sqlCanvasOf is a bounty's unarchived puck other than one, read inside
// every create's write; it reads by pucks_by_scope (query_plan_test.go).
const sqlCanvasOf = `SELECT p.puck_id FROM pucks p
	JOIN puck_versions v ON v.puck_id = p.puck_id AND NOT EXISTS (SELECT 1 FROM puck_versions c WHERE c.parent_id = v.version_id)
	WHERE p.scope = ? AND p.puck_id <> ? AND v.archived = 0 ORDER BY p.puck_id LIMIT 1`

// canvasOf is the bounty's canvas: its unarchived puck other than except,
// if it has one.
func canvasOf(q querier, scope Scope, except string) (string, error) {
	var id string
	err := q.QueryRowContext(bg, sqlCanvasOf, scopeKey(scope), except).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// liveBoard is a puck's live board block, if it has one.
func liveBoard(p Puck) *Block {
	for i := range p.Blocks {
		if p.Blocks[i].Type == "board" && !p.Blocks[i].Removed {
			return &p.Blocks[i]
		}
	}
	return nil
}

// toCanvas turns a create naming a bounty that already has a canvas into
// a save to that canvas (ruling 7, review M4): its title and archive
// state stay, its citations too (cites replace a block's list), and a
// board block's elements go in as a partial write by an agent that read
// nothing (base_seq 0), so nothing is deleted for being left out and a
// change to an element it never read is a conflict.
func toCanvas(in PuckWrite, canvas Puck) (PuckWrite, string) {
	notes := []string{"this bounty already has a canvas, puck " + canvas.PuckID + ", so the save went to it"}
	if in.Title != nil && *in.Title != canvas.Title {
		notes = append(notes, fmt.Sprintf("its title %q was kept (rename it with a save that names the puck)", canvas.Title))
	}
	if in.Archived != nil {
		notes = append(notes, "archived was not applied (change it with a save that names the puck)")
	}
	out := PuckWrite{PuckID: canvas.PuckID}
	board := liveBoard(canvas)
	for _, w := range in.Blocks {
		if w.Cites != nil {
			// A block's cites replace its list: a blind one would drop
			// citations the agent never read.
			notes = append(notes, "cites were not applied (they replace the canvas's citations; read it with get, then cite with a save that names the puck)")
			w.Cites = nil
		}
		if board == nil || !boardChange(w) {
			continue
		}
		zero := int64(0)
		w.BlockID, w.Type, w.BaseSeq, w.Partial = board.BlockID, "", &zero, true
		out.Blocks = append(out.Blocks, w)
		notes = append(notes, "your elements went in as a partial write: nothing was deleted for being left out, and a change to an element you didn't read is a conflict; read the canvas with get before changing it")
	}
	return out, strings.Join(notes, "; ")
}

// savePuck applies in under the writer lock and records one write.
func (s *Service) savePuck(in PuckWrite) (PuckReceipt, error) {
	b := s.store.db
	tx, err := b.writing()
	if err != nil {
		return PuckReceipt{}, err
	}
	// A create in a bounty that has a canvas saves to that canvas (#419).
	// The check runs in this write transaction, so two creates are
	// serialised by SQLite's write lock and the second sees the first.
	existing, note := false, ""
	if in.PuckID == "" {
		canvas, err := canvasOf(tx, *in.Scope, "")
		if err != nil {
			return PuckReceipt{}, err
		}
		if canvas != "" {
			p, _, err := loadPuck(tx, canvas)
			if err != nil {
				return PuckReceipt{}, err
			}
			existing = true
			if in, note = toCanvas(in, p); len(in.Blocks) == 0 {
				return PuckReceipt{PuckID: p.PuckID, Seq: p.Seq, Blocks: []BlockReceipt{}, Existing: true, Note: note}, nil
			}
		}
	}
	if err := b.record(tx, s.author, s.writeTime()); err != nil {
		return PuckReceipt{}, err
	}
	var p Puck
	var head string // the puck's current version
	created := in.PuckID == ""
	if created {
		scope := *in.Scope
		if scope.Kind != "project" && scope.Kind != "account" && scope.Kind != "task" {
			return PuckReceipt{}, invalidInput("a puck belongs to a bounty: scope kind is project, account or task")
		}
		if err := s.validateScope(scope); err != nil {
			return PuckReceipt{}, inputError(err.Error())
		}
		if err := ensureScope(tx, scope); err != nil {
			return PuckReceipt{}, err
		}
		p = Puck{PuckID: signetdb.NewID("puck"), Scope: scope}
		if _, err := tx.ExecContext(bg, "INSERT INTO pucks (puck_id, scope, created_write) VALUES (?, ?, ?)", p.PuckID, scopeKey(scope), tx.WriteID); err != nil {
			return PuckReceipt{}, err
		}
		if _, err := tx.ExecContext(bg, "INSERT INTO puck_sequences (puck_id, seq) VALUES (?, 0)", p.PuckID); err != nil {
			return PuckReceipt{}, err
		}
		if err := itemID(tx, p.PuckID, "puck"); err != nil {
			return PuckReceipt{}, err
		}
	} else {
		if p, head, err = loadPuck(tx, in.PuckID); err != nil {
			return PuckReceipt{}, err
		}
	}
	p.Seq++
	if _, err := tx.ExecContext(bg, "UPDATE puck_sequences SET seq = ? WHERE puck_id = ?", p.Seq, p.PuckID); err != nil {
		return PuckReceipt{}, err
	}
	changed := false
	reindexAll := false
	title, archived := p.Title, p.Archived
	if in.Title != nil {
		title = *in.Title
	}
	if in.Archived != nil {
		archived = *in.Archived
	}
	if created || title != p.Title || archived != p.Archived {
		var parent any
		if head != "" {
			parent = head
		}
		if _, err := tx.ExecContext(bg, `INSERT INTO puck_versions (version_id, puck_id, parent_id, title, archived, write_id)
			VALUES (?, ?, ?, ?, ?, ?)`, signetdb.NewID("pv"), p.PuckID, parent, title, archived, tx.WriteID); err != nil {
			return PuckReceipt{}, err
		}
		if p.Archived && !archived {
			// One canvas per topic (#419): unarchiving is refused while the
			// bounty has another, and a puck with no live board (the
			// migration retired its HTML) gets an empty one.
			canvas, err := canvasOf(tx, p.Scope, p.PuckID)
			if err != nil {
				return PuckReceipt{}, err
			}
			if canvas != "" {
				return PuckReceipt{}, &PuckExistsError{Canvas: canvas}
			}
			if liveBoard(p) == nil && len(in.Blocks) == 0 {
				in.Blocks = []BlockWrite{{Type: "board"}}
			}
			// Unarchived: its blocks cite again, so a hidden chain code they
			// cite is served again (#415).
			if err := unhideQuery(tx, sqlCitedByPuck, p.PuckID); err != nil {
				return PuckReceipt{}, err
			}
		}
		changed, reindexAll = true, !created
		p.Title, p.Archived = title, archived
	}
	if created && len(in.Blocks) == 0 {
		in.Blocks = []BlockWrite{{Type: "board"}} // a canvas from the start
	}
	out := PuckReceipt{PuckID: p.PuckID, Seq: p.Seq, Blocks: []BlockReceipt{}, Existing: existing, Note: note}
	touched := map[string]bool{}
	for i, w := range in.Blocks {
		if w.BlockID != "" && touched[w.BlockID] {
			return PuckReceipt{}, invalidInput("blocks[%d]: a save changes each block once", i)
		}
		r, err := s.saveBlock(tx, &p, i, w)
		if err != nil {
			return PuckReceipt{}, err
		}
		touched[r.BlockID] = true
		out.Blocks = append(out.Blocks, r)
		changed = true
	}
	if !changed {
		return PuckReceipt{}, invalidInput("the save changes nothing: give a title, archived or blocks that differ")
	}
	// A board's search pieces carry the puck's title and go while it is
	// archived: a retitle or an archive change rebuilds them now. An
	// element change marks the board for upkeep instead (putElement).
	for _, blk := range p.Blocks {
		if reindexAll && blk.Type == "board" {
			if err := searchindex.IndexBoard(bg, tx, blk.BlockID); err != nil {
				return PuckReceipt{}, err
			}
		}
	}
	return out, nil
}

// saveBlock applies one block change to p (whose Blocks it updates) and
// writes its new version at p.Seq.
func (s *Service) saveBlock(tx *signetdb.Tx, p *Puck, i int, w BlockWrite) (BlockReceipt, error) {
	if err := checkCites(w.Cites); err != nil {
		return BlockReceipt{}, invalidInput("blocks[%d]: %s", i, err.Error())
	}
	if w.Cites != nil && w.Remove {
		return BlockReceipt{}, invalidInput("blocks[%d]: a removed block cites nothing", i)
	}
	sortBlocks(p.Blocks)
	var cur *Block
	if w.BlockID == "" {
		if board := liveBoard(*p); board != nil {
			return BlockReceipt{}, invalidInput("blocks[%d]: a puck holds one board; change %s with its block_id", i, board.BlockID)
		}
	} else {
		for j := range p.Blocks {
			if p.Blocks[j].BlockID == w.BlockID {
				cur = &p.Blocks[j]
			}
		}
		if cur == nil {
			return BlockReceipt{}, invalidInput("blocks[%d]: block_id isn't a block of this puck", i)
		}
		if w.BaseVersion == "" && cur.Type != "board" {
			return BlockReceipt{}, invalidInput("blocks[%d]: changing a block needs its base_version from get", i)
		}
		if w.BaseVersion != "" && w.BaseVersion != cur.VersionID {
			return BlockReceipt{}, &StaleBlockError{Current: *cur}
		}
		if cur.Removed {
			return BlockReceipt{}, invalidInput("blocks[%d]: the block was removed; add a new one", i)
		}
		if w.Type != "" && w.Type != cur.Type {
			return BlockReceipt{}, invalidInput("blocks[%d]: a block keeps its type (%s)", i, cur.Type)
		}
	}
	typ := w.Type
	if cur != nil {
		typ = cur.Type
	}
	if typ != "board" && (len(w.Elements) > 0 || len(w.Files) > 0 || w.BaseSeq != nil) {
		return BlockReceipt{}, invalidInput("blocks[%d]: elements, files and base_seq are for board blocks", i)
	}
	if typ == "board" && cur != nil && w.BaseVersion == "" {
		if w.Cites != nil {
			return BlockReceipt{}, invalidInput("blocks[%d]: cites makes a new version of the block; give its base_version from get", i)
		}
		// Elements only: the board's scene changes, the block doesn't.
		r := BlockReceipt{BlockID: cur.BlockID, VersionID: cur.VersionID}
		return r, s.mergeBoard(tx, p, cur.BlockID, *w.BaseSeq, w, &r)
	}
	next := Block{BlockID: w.BlockID, Type: typ, Seq: p.Seq}
	if cur != nil {
		next.HTML, next.RecordID, next.Position = cur.HTML, cur.RecordID, cur.Position
	}
	// Position: after the named block, first, last for a new block, or
	// where it was.
	switch {
	case w.After != nil:
		pos, err := positionAfter(p.Blocks, *w.After, w.BlockID)
		if err != nil {
			return BlockReceipt{}, invalidInput("blocks[%d]: %s", i, err.Error())
		}
		next.Position = pos
	case cur == nil:
		last := ""
		for _, b := range p.Blocks {
			if !b.Removed && b.Position > last {
				last = b.Position
			}
		}
		next.Position = between(last, "")
	}
	if len(next.Position) > maxPositionBytes {
		return BlockReceipt{}, invalidInput("blocks[%d]: too many blocks were placed at this spot; place it after another block", i)
	}
	if cur == nil {
		next.BlockID = signetdb.NewID("blk")
		if _, err := tx.ExecContext(bg, "INSERT INTO puck_blocks (block_id, puck_id, type, created_write) VALUES (?, ?, ?, ?)",
			next.BlockID, p.PuckID, typ, tx.WriteID); err != nil {
			return BlockReceipt{}, err
		}
		if err := itemID(tx, next.BlockID, "block"); err != nil {
			return BlockReceipt{}, err
		}
	} else if !w.Remove && next.Position == cur.Position && equalPtr(next.HTML, cur.HTML) && equalPtr(next.RecordID, cur.RecordID) && w.Cites == nil {
		if typ == "board" && boardChange(w) {
			// The block stays; its scene changes.
			r := BlockReceipt{BlockID: cur.BlockID, VersionID: cur.VersionID}
			return r, s.mergeBoard(tx, p, cur.BlockID, *w.BaseSeq, w, &r)
		}
		return BlockReceipt{}, invalidInput("blocks[%d]: the change leaves the block as it is", i)
	}
	next.VersionID = signetdb.NewID("bv")
	next.Removed = w.Remove
	var parent any
	if cur != nil {
		parent = cur.VersionID
	}
	if _, err := tx.ExecContext(bg, `INSERT INTO block_versions (version_id, block_id, parent_id, position, html, record_id, removed, seq, write_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, next.VersionID, next.BlockID, parent, next.Position, textPtr(next.HTML), textPtr(next.RecordID),
		next.Removed, next.Seq, tx.WriteID); err != nil {
		return BlockReceipt{}, err
	}
	if cur != nil {
		*cur = next
	} else {
		p.Blocks = append(p.Blocks, next)
	}
	r := BlockReceipt{BlockID: next.BlockID, VersionID: next.VersionID, Removed: next.Removed}
	// A removed block's version cites nothing; any other carries its
	// parent's citations unless cites is given.
	if !next.Removed {
		var parents []citeOwner
		if cur != nil {
			parents = []citeOwner{{blockVersion: parent.(string)}}
		}
		dropped, err := putCitations(tx, citeOwner{blockVersion: next.VersionID}, w.Cites, parents)
		if errors.Is(err, ErrInvalidInput) {
			return BlockReceipt{}, invalidInput("blocks[%d]: %s", i, err.Error())
		}
		if err != nil {
			return BlockReceipt{}, err
		}
		r.DroppedCitations = dropped
	}
	if typ == "board" && boardChange(w) && !next.Removed {
		base := int64(0) // a new board has nothing to have read
		if w.BaseSeq != nil {
			base = *w.BaseSeq
		}
		if err := s.mergeBoard(tx, p, next.BlockID, base, w, &r); err != nil {
			return BlockReceipt{}, err
		}
	}
	return r, nil
}

// boardChange reports whether a block write changes a board's scene.
func boardChange(w BlockWrite) bool { return len(w.Elements) > 0 || len(w.Files) > 0 }

// boardOnly reports whether a block write changes only a board's scene,
// which needs base_seq rather than the block's base_version.
func boardOnly(w BlockWrite) bool {
	return boardChange(w) && !w.Remove && w.After == nil && w.HTML == nil && w.RecordID == nil
}

// mergeBoard applies an agent's scene and images to a board at the puck's
// change p.Seq and fills the receipt.
func (s *Service) mergeBoard(tx *signetdb.Tx, p *Puck, blockID string, baseSeq int64, w BlockWrite, r *BlockReceipt) error {
	if len(w.Board) != len(w.Elements) || len(w.BoardFiles) != len(w.Files) {
		return errors.New("board elements reached the store unchecked")
	}
	if baseSeq > p.Seq {
		return invalidInput("base_seq %d is past the puck's seq", baseSeq)
	}
	if err := putBoardFiles(tx, blockID, w.BoardFiles); err != nil {
		return err
	}
	m, err := mergeAgent(tx, blockID, p.Seq, baseSeq, w.Board, w.Partial)
	if err != nil {
		return err
	}
	r.ElementsApplied, r.Conflicts, r.Deleted, r.DeletedCount, r.Repaired, r.RepairedCount = &m.Applied, m.Conflicts, m.Deleted, m.DeletedCount, m.Repaired, m.RepairedCount
	r.Hints, r.HintCount = m.Hints, m.HintCount
	return checkBoard(tx, blockID)
}

func equalPtr(a, b *string) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}

func sortBlocks(blocks []Block) {
	sort.SliceStable(blocks, func(i, j int) bool {
		if blocks[i].Position != blocks[j].Position {
			return blocks[i].Position < blocks[j].Position
		}
		return blocks[i].BlockID < blocks[j].BlockID
	})
}

// positionAfter is a position just after the live block after (first when
// empty), skipping self, the block being moved.
func positionAfter(blocks []Block, after, self string) (string, error) {
	var live []Block
	for _, b := range blocks {
		if !b.Removed && b.BlockID != self {
			live = append(live, b)
		}
	}
	if after == "" {
		if len(live) == 0 {
			return between("", ""), nil
		}
		return between("", live[0].Position), nil
	}
	for i, b := range live {
		if b.BlockID == after {
			if i+1 < len(live) {
				return between(b.Position, live[i+1].Position), nil
			}
			return between(b.Position, ""), nil
		}
	}
	return "", errors.New("after names no live block of this puck")
}

// maxPositionBytes bounds a position. Inserting again and again at one
// spot lengthens positions by about one digit per five inserts.
const maxPositionBytes = 64

// positionDigits are a fractional index's digits, in sort order.
const positionDigits = "0123456789abcdefghijklmnopqrstuvwxyz"

// between returns a position that sorts after a and before b; "" for a is
// the start and for b the end. Positions never end in '0', so there is
// always room between two of them.
func between(a, b string) string {
	var out []byte
	for i := 0; ; i++ {
		da := 0
		if i < len(a) {
			da = strings.IndexByte(positionDigits, a[i])
		}
		db := len(positionDigits)
		if b != "" {
			if i >= len(b) {
				// b is a prefix of a: a ≥ b, which callers never ask for.
				return a + "i"
			}
			db = strings.IndexByte(positionDigits, b[i])
		}
		if db-da > 1 {
			return string(append(out, positionDigits[(da+db)/2]))
		}
		out = append(out, positionDigits[da])
		if db-da == 1 {
			b = "" // anything after a's rest is below b now
		}
	}
}

// loadPuck reads a puck's current state in the write transaction: its
// scope, title and archive state, sequence number, and every block at its
// current version (removed ones included, marked).
func loadPuck(q querier, id string) (Puck, string, error) {
	p := Puck{PuckID: id, Blocks: []Block{}, Takeaways: []Takeaway{}}
	var scope, head string
	err := q.QueryRowContext(bg, `SELECT p.scope, v.version_id, v.title, v.archived, s.seq FROM pucks p
		JOIN puck_versions v ON v.puck_id = p.puck_id AND NOT EXISTS (SELECT 1 FROM puck_versions c WHERE c.parent_id = v.version_id)
		JOIN puck_sequences s ON s.puck_id = p.puck_id WHERE p.puck_id = ?`, id).Scan(&scope, &head, &p.Title, &p.Archived, &p.Seq)
	if errors.Is(err, sql.ErrNoRows) {
		return p, "", inputError(ErrPuckNotFound.Error())
	}
	if err != nil {
		return p, "", err
	}
	if p.Scope, err = parseScope(scope); err != nil {
		return p, "", err
	}
	rows, err := q.QueryContext(bg, `SELECT b.block_id, b.type, v.version_id, v.position, v.seq, v.html, v.record_id, v.Removed
		FROM puck_blocks b JOIN block_versions v ON v.block_id = b.block_id
		AND NOT EXISTS (SELECT 1 FROM block_versions c WHERE c.parent_id = v.version_id)
		WHERE b.puck_id = ?`, id)
	if err != nil {
		return p, "", err
	}
	defer rows.Close()
	for rows.Next() {
		var b Block
		var html, record sql.NullString
		if err := rows.Scan(&b.BlockID, &b.Type, &b.VersionID, &b.Position, &b.Seq, &html, &record, &b.Removed); err != nil {
			return p, "", err
		}
		b.HTML, b.RecordID = ptr(html), ptr(record)
		p.Blocks = append(p.Blocks, b)
	}
	if err := rows.Err(); err != nil {
		return p, "", err
	}
	sortBlocks(p.Blocks)
	return p, head, nil
}

// Puck reads a puck: its live blocks in page order and the records saved
// from it.
func (s *Service) Puck(id string) (Puck, error) {
	if s.store.db == nil {
		return Puck{}, errors.New("pucks need a signet.db signet")
	}
	return readTx(s.store.db, func(q querier) (Puck, error) {
		p, _, err := loadPuck(q, id)
		if err != nil {
			return p, err
		}
		live := p.Blocks[:0]
		for _, b := range p.Blocks {
			if !b.Removed {
				live = append(live, b)
			}
		}
		p.Blocks = live
		if err := q.QueryRowContext(bg, "SELECT count(*) FROM puck_refs WHERE puck_id = ?", id).Scan(&p.TakeawayCount); err != nil {
			return p, err
		}
		rows, err := q.QueryContext(bg, sqlTakeaways, id, MaxTakeaways)
		if err != nil {
			return p, err
		}
		defer rows.Close()
		for rows.Next() {
			var t Takeaway
			if err := rows.Scan(&t.RecordID, &t.RevisionID, &t.BlockID, &t.Element, &t.Deleted); err != nil {
				return p, err
			}
			p.Takeaways = append(p.Takeaways, t)
		}
		return p, rows.Err()
	})
}

// BountyPucks lists a bounty's unarchived pucks, most recently changed
// first, at most limit.
func (s *Service) BountyPucks(scope Scope, limit int) ([]PuckSummary, error) {
	out := []PuckSummary{}
	if s.store.db == nil {
		return out, nil
	}
	return readTx(s.store.db, func(q querier) ([]PuckSummary, error) {
		rows, err := q.QueryContext(bg, `SELECT p.puck_id, v.title, s.seq FROM pucks p
			JOIN puck_versions v ON v.puck_id = p.puck_id AND NOT EXISTS (SELECT 1 FROM puck_versions c WHERE c.parent_id = v.version_id)
			JOIN puck_sequences s ON s.puck_id = p.puck_id
			WHERE p.scope = ? AND v.archived = 0
			ORDER BY max((SELECT rowid FROM writes WHERE write_id = v.write_id),
				COALESCE((SELECT max(w.rowid) FROM block_versions bv JOIN puck_blocks b ON b.block_id = bv.block_id
					JOIN writes w ON w.write_id = bv.write_id WHERE b.puck_id = p.puck_id), 0)) DESC, p.puck_id LIMIT ?`, scopeKey(scope), limit)
		if err != nil {
			return out, err
		}
		defer rows.Close()
		for rows.Next() {
			var p PuckSummary
			if err := rows.Scan(&p.PuckID, &p.Title, &p.Seq); err != nil {
				return out, err
			}
			out = append(out, p)
		}
		return out, rows.Err()
	})
}

// PuckHit is a piece of puck text search found.
type PuckHit struct {
	PuckID  string `json:"puck_id"`
	BlockID string `json:"block_id"`
	Title   string `json:"title"`
	Scope   Scope  `json:"scope"`
	Text    string `json:"text"`
}

// SearchPucks finds puck text by keyword, in one scope or signet-wide.
func (s *Service) SearchPucks(query string, scope *Scope, limit int) ([]PuckHit, error) {
	out := []PuckHit{}
	if s.store.db == nil {
		return out, nil
	}
	return readTx(s.store.db, func(q querier) ([]PuckHit, error) {
		f := searchindex.Filter{Classes: []string{searchindex.ClassPuck}, Limit: limit}
		if scope == nil || scope.Kind == "signet" {
			f.AllScopes = true
		} else {
			f.Scopes = []string{scopeKey(*scope)}
		}
		hits, err := searchindex.Keyword(bg, q, query, f)
		if err != nil {
			return out, err
		}
		for _, h := range hits {
			var hit PuckHit
			var key string
			if err := q.QueryRowContext(bg, `SELECT b.puck_id, i.summary, i.body, i.scope FROM search_items i
				JOIN puck_blocks b ON b.block_id = i.owner_id WHERE i.item_id = ?`, h.ItemID).Scan(&hit.PuckID, &hit.Title, &hit.Text, &key); err != nil {
				return out, err
			}
			if hit.Scope, err = parseScope(key); err != nil {
				return out, err
			}
			hit.BlockID = h.OwnerID
			if len(hit.Text) > 512 {
				cut := 512
				for cut > 0 && (hit.Text[cut]&0xC0) == 0x80 {
					cut--
				}
				hit.Text = hit.Text[:cut] + "…"
			}
			out = append(out, hit)
		}
		return out, nil
	})
}

// sqlTakeaways lists a puck's takeaways, newest first, with the element
// each came from and whether the board has since deleted it (or never
// held it: an imported archive is not checked for that).
const sqlTakeaways = `SELECT r.record_id, f.revision_id, COALESCE(f.block_id, ''), COALESCE(e.element_id, ''),
	COALESCE((SELECT be.is_deleted FROM board_elements be WHERE be.block_id = f.block_id AND be.element_id = e.element_id), e.element_id IS NOT NULL)
	FROM puck_refs f JOIN revisions r ON r.revision_id = f.revision_id
	LEFT JOIN puck_ref_elements e ON e.revision_id = f.revision_id AND e.puck_id = f.puck_id
	WHERE f.puck_id = ? ORDER BY r.rowid DESC LIMIT ?`

// puckRefOf is the puck link a revision was saved with, element included,
// or nil: a restore or a droid's direct change carries it on (#419).
func puckRefOf(q querier, revisionID string) (*PuckLink, error) {
	var l PuckLink
	var block, element sql.NullString
	err := q.QueryRowContext(bg, `SELECT f.puck_id, f.block_id, e.element_id FROM puck_refs f
		LEFT JOIN puck_ref_elements e ON e.revision_id = f.revision_id AND e.puck_id = f.puck_id
		WHERE f.revision_id = ?`, revisionID).Scan(&l.PuckID, &block, &element)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	l.BlockID, l.Element, l.carried = block.String, element.String, true
	return &l, err
}

// maxElementIDBytes is the longest board element ID (the board's rule).
const maxElementIDBytes = 64

// putPuckRef links a revision to the puck (and block, and board element)
// its takeaway came from, in the revision's transaction. An element names
// one live element of the given block, or of the puck's live board when
// no block is given, which the ref then names too.
func putPuckRef(tx *signetdb.Tx, revisionID string, l PuckLink) error {
	var n int
	if err := tx.QueryRowContext(bg, "SELECT count(*) FROM pucks WHERE puck_id = ?", l.PuckID).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return invalidInput("puck names no puck in this signet")
	}
	var block any
	if l.BlockID != "" {
		var n int
		if err := tx.QueryRowContext(bg, "SELECT count(*) FROM puck_blocks WHERE block_id = ? AND puck_id = ?", l.BlockID, l.PuckID).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return invalidInput("puck.block_id isn't a block of that puck")
		}
		block = l.BlockID
	}
	if l.Element != "" {
		if len(l.Element) > maxElementIDBytes {
			return invalidInput("puck.element is at most %d bytes", maxElementIDBytes)
		}
		// A new reference names an element of the puck's live board: a
		// block_id naming any other block (a board step 11 retired) is
		// refused (PR 3 review L1). A carried one (a restore, a droid
		// change) keeps the block its revision named.
		if block == nil || !l.carried {
			var board string
			err := tx.QueryRowContext(bg, `SELECT b.block_id FROM puck_blocks b
				JOIN block_versions v ON v.block_id = b.block_id AND NOT EXISTS (SELECT 1 FROM block_versions c WHERE c.parent_id = v.version_id)
				WHERE b.puck_id = ? AND b.type = 'board' AND v.removed = 0 ORDER BY v.position LIMIT 1`, l.PuckID).Scan(&board)
			if errors.Is(err, sql.ErrNoRows) {
				return invalidInput("puck.element needs a board, and that puck has none")
			}
			if err != nil {
				return err
			}
			if block != nil && block != board {
				return invalidInput("puck.block_id with element must name the puck's live board")
			}
			block = board
		}
		var found, deleted int
		if err := tx.QueryRowContext(bg, "SELECT count(*), COALESCE(max(is_deleted), 0) FROM board_elements WHERE block_id = ? AND element_id = ?", block, l.Element).Scan(&found, &deleted); err != nil {
			return err
		}
		if found == 0 || deleted == 1 && !l.carried {
			return invalidInput("puck.element isn't a live element of that board")
		}
	}
	if _, err := tx.ExecContext(bg, "INSERT INTO puck_refs (revision_id, puck_id, block_id) VALUES (?, ?, ?)", revisionID, l.PuckID, block); err != nil {
		return err
	}
	if l.Element == "" {
		return nil
	}
	_, err := tx.ExecContext(bg, "INSERT INTO puck_ref_elements (revision_id, puck_id, element_id) VALUES (?, ?, ?)", revisionID, l.PuckID, l.Element)
	return err
}
