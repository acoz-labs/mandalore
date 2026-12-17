package server

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/holotable/board"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/strictjson"
)

// PuckSaveInput is puck_save's input.
type PuckSaveInput struct {
	RequestID string           `json:"request_id" jsonschema:"Unique 16–128 character key, new for each save; reuse it unchanged only to retry identical input."`
	Puck      memory.PuckWrite `json:"puck"`
}

// PuckSaveReceipt is puck_save's result: the save, and the page's link
// for the human.
type PuckSaveReceipt struct {
	SignetID string `json:"signet_id"`
	memory.PuckReceipt
	Link     string `json:"link"`
	LinkNote string `json:"link_note,omitempty"`
	Durable  bool   `json:"durable"`
	Backup   string `json:"backup"`
}

// puckLink is a puck's page: public_url/p/<puck-id>, the one form for
// every server (docs/changes/312-pucks-holotable/plan.md).
func (s *signet) puckLink(id string) string { return s.origin + "/p/" + id }

// puckSave serves puck_save: a canvas's title, archive state, board
// elements and cites (#419).
func (s *signet) puckSave(c Client, m *memory.Service, raw []byte) api.Envelope {
	var in PuckSaveInput
	if strictjson.Decode(raw, &in, maxPuckInputBytes) != nil {
		return api.Failure("input.invalid", "Invalid puck_save input.", false)
	}
	key, err := requestKey(c, in.RequestID)
	if err != nil {
		return api.Failure("input.invalid", err.Error(), false)
	}
	for i := range in.Puck.Blocks {
		b := &in.Puck.Blocks[i]
		if failure, ok := s.checkBoard(i, b); !ok {
			return failure
		}
	}
	r, err := m.SavePuckIdempotent(key, in.Puck)
	if err != nil {
		return saveFailure(err)
	}
	return api.Success(PuckSaveReceipt{SignetID: m.ID(), PuckReceipt: r, Link: s.puckLink(r.PuckID), LinkNote: s.server.linkNote(), Durable: true, Backup: s.wrote()})
}

// checkBoard checks a block write's board elements and images, filling
// the checked forms the store merges.
func (s *signet) checkBoard(i int, b *memory.BlockWrite) (api.Envelope, bool) {
	for j, el := range b.Elements {
		raw, err := json.Marshal(el)
		if err != nil {
			return api.Failure("input.invalid", fmt.Sprintf("blocks[%d].elements[%d]: not a JSON object; nothing was saved.", i, j), false), false
		}
		e, err := board.Check(raw, s.links)
		if err != nil {
			return boardFailure(fmt.Sprintf("blocks[%d].elements[%d]", i, j), err), false
		}
		b.Board = append(b.Board, memory.BoardElement{ID: e.ID, Version: e.Version, Nonce: e.Nonce, IsDeleted: e.IsDeleted, FileID: e.FileID, JSON: string(e.JSON), Normalized: e.Normalized, FontFilled: e.FontFilled})
	}
	ids := make([]string, 0, len(b.Files))
	for id := range b.Files {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		data, err := base64.StdEncoding.DecodeString(b.Files[id])
		if err != nil || !fileIDPattern.MatchString(id) {
			return api.Failure("input.invalid", fmt.Sprintf("blocks[%d].files: each file is a fileId and base64 image data; nothing was saved.", i), false), false
		}
		if _, err := board.CheckFile(data); err != nil {
			return boardFailure(fmt.Sprintf("blocks[%d].files", i), err), false
		}
		b.BoardFiles = append(b.BoardFiles, memory.BoardFile{FileID: id, Data: data})
	}
	return api.Envelope{}, true
}

var fileIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

func boardFailure(where string, err error) api.Envelope {
	if errors.Is(err, board.ErrTooLarge) {
		return api.Failure("limit.exceeded", where+": "+err.Error()+"; nothing was saved.", false)
	}
	return api.Failure("input.invalid", where+": "+err.Error()+"; nothing was saved.", false)
}

// maxPuckInputBytes bounds puck_save's input: blocks of HTML up to 256 KiB
// each, within the MCP body limit.
const maxPuckInputBytes = maxMCPBodyBytes

func itoa(i int) string {
	b, _ := json.Marshal(i)
	return string(b)
}

// PuckView is a puck as get returns it, with its page link.
type PuckView struct {
	memory.Puck
	Link     string `json:"link"`
	LinkNote string `json:"link_note,omitempty"`
	// NextOffset is where the next page of blocks starts; absent on the
	// last page.
	NextOffset *int `json:"next_offset,omitempty"`
}

// getPuckBytes is a puck page's budget: as much as a tool result may
// carry.
const getPuckBytes = api.MaxOutputBytes - 1024

// getPuck reads a page of a puck's blocks: from offset, at most limit,
// as many as fit, and at least one while any remain. Takeaways come on
// the first page.
func (s *signet) getPuck(id string, offset, limit int) api.Envelope {
	p, err := s.memory.Puck(id)
	if err != nil {
		if errors.Is(err, memory.ErrInvalidInput) {
			return api.Failure("input.invalid", err.Error(), false)
		}
		return api.Failure("store.unavailable", "Cannot read the puck.", true)
	}
	all := p.Blocks
	offset = min(offset, len(all))
	if offset > 0 {
		p.Takeaways = nil
	}
	p.Blocks = []memory.Block{}
	view := &PuckView{Puck: p, Link: s.puckLink(p.PuckID), LinkNote: s.server.linkNote()}
	next := len(all)
	view.NextOffset = &next // room for the field while sizing
	base, err := json.Marshal(api.Success(GetResult{Type: "puck", Puck: view}))
	if err != nil {
		return api.Failure("output.invalid", "Cannot encode the puck.", false)
	}
	size := len(base)
	end := offset
	for end < len(all) && end-offset < limit {
		b, err := json.Marshal(all[end])
		if err != nil {
			return api.Failure("output.invalid", "Cannot encode the puck.", false)
		}
		if size+len(b)+1 > getPuckBytes {
			break
		}
		size += len(b) + 1
		end++
	}
	if end == offset && offset < len(all) {
		return api.Failure("output.invalid", "Block "+all[offset].BlockID+" is too large to read over MCP.", false)
	}
	view.Blocks = all[offset:end]
	view.NextOffset = nil
	if end < len(all) {
		view.NextOffset = &end
	}
	return api.Success(GetResult{Type: "puck", Puck: view})
}

// PuckHitView is a search hit in puck text, with the page link.
type PuckHitView struct {
	memory.PuckHit
	Link string `json:"link"`
}

// bountyPucks lists a bounty's unarchived pucks for bounty_prime.
func (s *signet) bountyPucks(scope memory.Scope) []PuckSummaryView {
	out := []PuckSummaryView{}
	list, err := s.memory.BountyPucks(scope, primePucks)
	if err != nil {
		return out
	}
	for _, p := range list {
		out = append(out, PuckSummaryView{PuckSummary: p, Link: s.puckLink(p.PuckID)})
	}
	return out
}

// primePucks is how many pucks bounty_prime lists, newest change first.
const primePucks = 10

// PuckSummaryView is a bounty's puck in bounty_prime.
type PuckSummaryView struct {
	memory.PuckSummary
	Link string `json:"link"`
}

// BlockView is a puck block as get returns it; a board's live elements
// come paged by size, with the puck's seq to send back as base_seq.
type BlockView struct {
	memory.Block
	PuckID       string            `json:"puck_id"`
	Seq          int64             `json:"seq"`
	Elements     []json.RawMessage `json:"elements,omitempty"`
	ElementCount int               `json:"element_count,omitempty"`
	Files        map[string]string `json:"files,omitempty"`
	NextOffset   *int              `json:"next_offset,omitempty"`
	// Frame is the frame read, when get named one; NextCursor is where
	// the next page of elements starts (get's cursor), absent on the last.
	Frame      string `json:"frame,omitempty"`
	NextCursor string `json:"next_cursor,omitempty"`
	// Connections are the bound arrows among this page's elements, what
	// each joins and its labels, derived from the whole board on read
	// (#425; board.Connector): on every page of a live board, possibly
	// empty.
	Connections *[]board.Connection `json:"connections,omitempty"`
	Link        string              `json:"link"`
	LinkNote    string              `json:"link_note,omitempty"`
	// Citations are the current version's, paged from citation_offset.
	Citations *memory.CitationPage `json:"citations,omitempty"`
}

// boardPage is which of a board's elements a get reads: a frame's only,
// when frame is set, from after the cursor's element ID, or from offset.
type boardPage struct {
	frame, cursor string
	offset        int
}

// getBlock reads one block. A board's live elements, in element ID order,
// are paged from after the cursor (or from offset), as many as fit a tool
// result and at least one while any remain; the whole scene is read with
// one seq only if no save lands between pages, so an agent rereads when a
// later page's seq differs. A frame narrows the elements to its members
// (board.FrameMembers).
func (s *signet) getBlock(id string, page boardPage, citationOffset int) api.Envelope {
	read, err := s.memory.ReadBoard(id)
	if err != nil {
		if errors.Is(err, memory.ErrInvalidInput) {
			return api.Failure("input.invalid", err.Error(), false)
		}
		return api.Failure("store.unavailable", "Cannot read the block.", true)
	}
	b, els, files := read.Block, read.Elements, read.Files
	whole := make(map[string]json.RawMessage, len(els))
	for _, e := range els {
		whole[e.ID] = e.Element()
	}
	connector := board.NewConnector(func(id string) (json.RawMessage, bool) { r, ok := whole[id]; return r, ok })
	view := &BlockView{Block: b, PuckID: read.PuckID, Seq: read.Seq, Link: s.puckLink(read.PuckID), LinkNote: s.server.linkNote()}
	if !b.Removed {
		// As many of the version's citations as fit beside the block
		// (#330 PR 6 attacker M2); a block's HTML leaves room for one.
		for _, k := range citationPageSizes {
			page, err := s.memory.CitationsPage(b.VersionID, true, citationOffset, k)
			if err != nil {
				return api.Failure("store.unavailable", "Cannot read the block's citations.", true)
			}
			if page.Count == 0 {
				break
			}
			view.Citations = &page
			if fitsJSON(api.Success(GetResult{Type: "block", Block: view}), getPuckBytes) {
				break
			}
			if k == 1 {
				// Not even one fits: the count alone, so the block stays
				// readable and editable.
				view.Citations = &memory.CitationPage{Citations: []memory.Citation{}, Count: page.Count}
			}
		}
	}
	if b.Type != "board" || b.Removed {
		if page.frame != "" || page.cursor != "" {
			return api.Failure("input.invalid", "frame and cursor read a live board's elements; that block isn't one.", false)
		}
		return api.Success(GetResult{Type: "block", Block: view})
	}
	if page.frame != "" {
		raws := make([]json.RawMessage, len(els))
		for i, e := range els {
			raws[i] = e.Element()
		}
		keep, found := board.FrameMembers(raws, page.frame)
		if !found {
			return api.Failure("input.invalid", "No live frame on this board has that ID.", false)
		}
		members := els[:0:0]
		for i, e := range els {
			if keep[i] {
				members = append(members, e)
			}
		}
		els, view.Frame = members, page.frame
	}
	offset := page.offset
	if page.cursor != "" {
		offset = sort.Search(len(els), func(i int) bool { return els[i].ID > page.cursor })
	}
	view.ElementCount = len(els)
	view.Files = map[string]string{}
	for f, hash := range files {
		view.Files[f] = "/b/" + hash
	}
	offset = min(max(offset, 0), len(els))
	next := len(els)
	// Room for the paging fields while sizing: a cursor is an element ID,
	// at most 64 bytes.
	view.NextOffset, view.NextCursor = &next, strings.Repeat("x", 64)
	view.Elements = []json.RawMessage{}
	conns := []board.Connection{}
	view.Connections = &conns
	base, err := json.Marshal(api.Success(GetResult{Type: "block", Block: view}))
	if err != nil {
		return api.Failure("output.invalid", "Cannot encode the board.", false)
	}
	// Each element costs its JSON, and an arrow's its connection's too.
	cost := func(e memory.BoardElement) (int, *board.Connection) {
		n := len(e.JSON) + 1
		c, ok := connector.Of(e.ID)
		if !ok {
			return n, nil
		}
		raw, _ := json.Marshal(c)
		return n + len(raw) + 1, &c
	}
	size, end := len(base), offset
	for end < len(els) {
		n, c := cost(els[end])
		if size+n > getPuckBytes {
			break
		}
		size += n
		if c != nil {
			conns = append(conns, *c)
		}
		end++
	}
	if end == offset && offset < len(els) {
		return api.Failure("output.invalid", "Element "+els[offset].ID+" is too large to read over MCP.", false)
	}
	for _, e := range els[offset:end] {
		view.Elements = append(view.Elements, e.Element())
	}
	view.NextOffset, view.NextCursor = nil, ""
	if end < len(els) {
		view.NextOffset, view.NextCursor = &end, els[end-1].ID
	}
	return api.Success(GetResult{Type: "block", Block: view})
}
