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

// Puck limits.
const (
	MaxPuckTitleBytes = 256
	MaxPuckBlocks     = 200 // live blocks on one puck
	MaxBlocksPerSave  = 50
	// MaxBlockHTMLBytes is an html block's limit, before and after the
	// server's sanitizer.
	MaxBlockHTMLBytes = 256 << 10
)

// Removal is one kind of thing the sanitizer removed from a block's HTML,
// and how many times: names and counts, never content.
type Removal struct {
	What  string `json:"what"`
	Count int    `json:"count"`
}

// Block types this build stores; board blocks arrive with board merge.
var blockTypes = map[string]bool{"html": true, "record": true, "board": true}

// PuckWrite creates a puck (no puck_id; scope and title required) or
// changes one: its title, its archive state, and its blocks.
type PuckWrite struct {
	PuckID   string       `json:"puck_id,omitempty" jsonschema:"The puck to change (puck-…); omit to create one."`
	Scope    *Scope       `json:"scope,omitempty" jsonschema:"Create only: the bounty (a project, account or task scope bounty_save named; an unnamed one is refused) the puck belongs to."`
	Title    *string      `json:"title,omitempty" jsonschema:"1–256 UTF-8 bytes; required to create."`
	Archived *bool        `json:"archived,omitempty" jsonschema:"Archive (true) or unarchive (false). Pucks are never deleted."`
	Blocks   []BlockWrite `json:"blocks,omitempty" jsonschema:"Blocks to add, change, move or remove, applied in order; at most 50 per save."`
}

// BlockWrite adds a block (no block_id; type required) or changes one
// (block_id and the base_version read from get).
type BlockWrite struct {
	BlockID     string       `json:"block_id,omitempty" jsonschema:"The block to change (blk-…); omit to add one."`
	Type        string       `json:"type,omitempty" jsonschema:"New blocks: html, record or board. A block keeps its type."`
	BaseVersion string       `json:"base_version,omitempty" jsonschema:"Changes: the block's version from get; a stale one is item.stale with the current block."`
	After       *string      `json:"after,omitempty" jsonschema:"Place the block after this block ID, or first when empty. Omitted: new blocks go last, changed ones stay."`
	HTML        *string      `json:"html,omitempty" jsonschema:"html blocks: the HTML, at most 256 KiB, sanitized on save; the receipt lists what was removed."`
	RecordID    *string      `json:"record_id,omitempty" jsonschema:"record blocks: the record to show live."`
	Remove      bool         `json:"remove,omitempty" jsonschema:"Remove the block from the page (its history stays)."`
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
	// Sanitized is what the server's sanitizer removed from HTML, for the
	// receipt; it is set by the server, never read from input.
	Sanitized []Removal `json:"-"`
	// RawHTML is the HTML as the caller sent it, before the server
	// sanitized it into HTML; the request digest covers it, not HTML.
	RawHTML *string `json:"-"`
}

// PuckReceipt is puck_save's result.
type PuckReceipt struct {
	PuckID string         `json:"puck_id"`
	Seq    int64          `json:"seq"`
	Blocks []BlockReceipt `json:"blocks"`
}

// BlockReceipt is one block a save changed.
type BlockReceipt struct {
	BlockID   string    `json:"block_id"`
	VersionID string    `json:"version_id"`
	Removed   bool      `json:"removed,omitempty"`
	Sanitized []Removal `json:"sanitized,omitempty"`
	// Board blocks: how many elements the save changed, and the ones it
	// kept as someone else changed them after base_seq.
	ElementsApplied *int            `json:"elements_applied,omitempty"`
	Conflicts       []BoardConflict `json:"conflicts,omitempty"`
	// Deleted lists the first 100 elements the save deleted (left out of a
	// whole scene, or sent with isDeleted); DeletedCount counts them all.
	Deleted      []string `json:"deleted,omitempty"`
	DeletedCount int      `json:"deleted_count,omitempty"`
	// Repaired lists elements the save stored differently to keep labels
	// and their shapes consistent: a label freed, deleted or listed by its
	// shape (#419). Read them again before the next save.
	Repaired []string `json:"repaired,omitempty"`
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

// Takeaway is a record revision saved with this puck as its source.
type Takeaway struct {
	RecordID   string `json:"record_id"`
	RevisionID string `json:"revision_id"`
	BlockID    string `json:"block_id,omitempty"`
}

// PuckSummary is a puck in a bounty's list.
type PuckSummary struct {
	PuckID string `json:"puck_id"`
	Title  string `json:"title"`
	Seq    int64  `json:"seq"`
}

// PuckLink is memory_save's puck: the puck, and optionally the block, a
// record's takeaway came from.
type PuckLink struct {
	PuckID  string `json:"puck_id"`
	BlockID string `json:"block_id,omitempty"`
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
// ErrRequestMismatch. HTML must already be sanitized.
func (s *Service) SavePuckIdempotent(key string, in PuckWrite) (PuckReceipt, error) {
	var out PuckReceipt
	if s.store.db == nil {
		return out, errors.New("pucks need a signet.db signet")
	}
	if err := checkPuckWrite(in); err != nil {
		return out, err
	}
	// The digest covers each block's HTML as the caller sent it (RawHTML),
	// not as sanitized: two different inputs that sanitize alike under one
	// key are a conflict, and a replay's receipt, sanitizer notes included,
	// is exactly the first save's for exactly its input.
	payload := in
	payload.Blocks = make([]BlockWrite, len(in.Blocks))
	for i, b := range in.Blocks {
		if b.RawHTML != nil {
			b.HTML = b.RawHTML
		}
		payload.Blocks[i] = b
	}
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
	if len(in.Blocks) > MaxBlocksPerSave {
		return invalidInput("blocks lists %d changes; the limit is %d per save", len(in.Blocks), MaxBlocksPerSave)
	}
	for i, b := range in.Blocks {
		if b.BlockID == "" {
			if b.BaseVersion != "" || b.Remove {
				return invalidInput("blocks[%d]: a new block has no base_version and can't be removed", i)
			}
			if !blockTypes[b.Type] {
				return invalidInput("blocks[%d]: type is html, record or board", i)
			}
		} else if b.BaseVersion == "" && !boardOnly(b) {
			return invalidInput("blocks[%d]: changing a block needs its base_version from get (a board's elements need base_seq instead)", i)
		}
		if b.BlockID != "" && (len(b.Elements) > 0 || len(b.Files) > 0) && b.BaseSeq == nil {
			return invalidInput("blocks[%d]: changing a board's elements needs base_seq from get", i)
		}
		if b.HTML != nil && len(*b.HTML) > MaxBlockHTMLBytes {
			return invalidInput("blocks[%d]: html is %d bytes; the limit is %d", i, len(*b.HTML), MaxBlockHTMLBytes)
		}
	}
	return nil
}

// savePuck applies in under the writer lock and records one write.
func (s *Service) savePuck(in PuckWrite) (PuckReceipt, error) {
	b := s.store.db
	tx, err := b.writing()
	if err != nil {
		return PuckReceipt{}, err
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
			// Unarchived: its blocks cite again, so a hidden chain code they
			// cite is served again (#415).
			if err := unhideQuery(tx, sqlCitedByPuck, p.PuckID); err != nil {
				return PuckReceipt{}, err
			}
		}
		changed, reindexAll = true, !created
		p.Title, p.Archived = title, archived
	}
	out := PuckReceipt{PuckID: p.PuckID, Seq: p.Seq, Blocks: []BlockReceipt{}}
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
	live := 0
	for _, blk := range p.Blocks {
		if !blk.Removed {
			live++
		}
	}
	if live > MaxPuckBlocks {
		return PuckReceipt{}, invalidInput("the puck would hold %d blocks; the limit is %d", live, MaxPuckBlocks)
	}
	if !changed {
		return PuckReceipt{}, invalidInput("the save changes nothing: give a title, archived or blocks that differ")
	}
	for _, blk := range p.Blocks {
		if blk.Type == "html" && (reindexAll || touched[blk.BlockID]) {
			if err := searchindex.IndexPuckBlock(bg, tx, blk.BlockID); err != nil {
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
	if w.BlockID != "" {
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
	switch typ {
	case "html":
		if w.RecordID != nil {
			return BlockReceipt{}, invalidInput("blocks[%d]: an html block takes html, not record_id", i)
		}
		if w.HTML != nil {
			next.HTML = w.HTML
		}
		if next.HTML == nil || strings.TrimSpace(*next.HTML) == "" {
			return BlockReceipt{}, invalidInput("blocks[%d]: an html block needs html that keeps some content after sanitizing", i)
		}
	case "record":
		if w.HTML != nil {
			return BlockReceipt{}, invalidInput("blocks[%d]: a record block takes record_id, not html", i)
		}
		if w.RecordID != nil {
			var n int
			if err := tx.QueryRowContext(bg, "SELECT count(*) FROM records WHERE record_id = ?", *w.RecordID).Scan(&n); err != nil {
				return BlockReceipt{}, err
			}
			if n == 0 {
				return BlockReceipt{}, invalidInput("blocks[%d]: record_id names no record in this signet", i)
			}
			next.RecordID = w.RecordID
		}
		if next.RecordID == nil {
			return BlockReceipt{}, invalidInput("blocks[%d]: a record block needs record_id", i)
		}
	case "board":
		if w.HTML != nil || w.RecordID != nil {
			return BlockReceipt{}, invalidInput("blocks[%d]: a board block takes elements and files, not html or record_id", i)
		}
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
	r := BlockReceipt{BlockID: next.BlockID, VersionID: next.VersionID, Removed: next.Removed, Sanitized: w.Sanitized}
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
	r.ElementsApplied, r.Conflicts, r.Deleted, r.DeletedCount, r.Repaired = &m.Applied, m.Conflicts, m.Deleted, m.DeletedCount, m.Repaired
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
		rows, err := q.QueryContext(bg, `SELECT r.record_id, f.revision_id, COALESCE(f.block_id, '') FROM puck_refs f
			JOIN revisions r ON r.revision_id = f.revision_id WHERE f.puck_id = ? ORDER BY r.rowid DESC LIMIT ?`, id, MaxTakeaways)
		if err != nil {
			return p, err
		}
		defer rows.Close()
		for rows.Next() {
			var t Takeaway
			if err := rows.Scan(&t.RecordID, &t.RevisionID, &t.BlockID); err != nil {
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

// putPuckRef links a revision to the puck (and block) its takeaway came
// from, in the revision's transaction.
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
	_, err := tx.ExecContext(bg, "INSERT INTO puck_refs (revision_id, puck_id, block_id) VALUES (?, ?, ?)", revisionID, l.PuckID, block)
	return err
}
