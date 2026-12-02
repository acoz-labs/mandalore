package server

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/acoz-labs/mandalore/internal/holotable/board"
	"regexp"
	"sort"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/holotable/sanitize"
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
	Link    string `json:"link"`
	Durable bool   `json:"durable"`
	Backup  string `json:"backup"`
}

// puckLink is a puck's page: public_url/p/<puck-id>, the one form for
// every server (docs/changes/312-pucks-holotable/plan.md).
func (s *signet) puckLink(id string) string { return s.origin + "/p/" + id }

// puckSave serves puck_save: each html block is sanitized before it is
// stored, and the receipt lists what the sanitizer removed.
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
		if b.HTML == nil {
			continue
		}
		res, err := s.sanitizer.Sanitize(*b.HTML)
		switch {
		case errors.Is(err, sanitize.ErrTooLarge), errors.Is(err, sanitize.ErrTooDeep), errors.Is(err, sanitize.ErrTooComplex):
			return api.Failure("limit.exceeded", "blocks["+itoa(i)+"]: "+err.Error()+"; nothing was saved.", false)
		case err != nil:
			return api.Failure("input.invalid", "blocks["+itoa(i)+"]: "+err.Error()+"; nothing was saved.", false)
		}
		if err := readable(res.HTML); err != nil {
			return api.Failure("limit.exceeded", "blocks["+itoa(i)+"]: "+err.Error()+"; nothing was saved.", false)
		}
		raw := *b.HTML
		b.HTML, b.RawHTML = &res.HTML, &raw
		for _, r := range res.Removed {
			b.Sanitized = append(b.Sanitized, memory.Removal{What: r.What, Count: r.Count})
		}
	}
	r, err := m.SavePuckIdempotent(key, in.Puck)
	if err != nil {
		return saveFailure(err)
	}
	return api.Success(PuckSaveReceipt{SignetID: m.ID(), PuckReceipt: r, Link: s.puckLink(r.PuckID), Durable: true, Backup: s.wrote()})
}

// checkBoard checks a block write's board elements and images, filling
// the checked forms the store merges.
func (s *signet) checkBoard(i int, b *memory.BlockWrite) (api.Envelope, bool) {
	for j, el := range b.Elements {
		raw, err := json.Marshal(el)
		if err != nil {
			return api.Failure("input.invalid", fmt.Sprintf("blocks[%d].elements[%d]: not a JSON object; nothing was saved.", i, j), false), false
		}
		e, err := board.Check(raw, s.sanitizer)
		if err != nil {
			return boardFailure(fmt.Sprintf("blocks[%d].elements[%d]", i, j), err), false
		}
		b.Board = append(b.Board, memory.BoardElement{ID: e.ID, Version: e.Version, Nonce: e.Nonce, IsDeleted: e.IsDeleted, FileID: e.FileID, JSON: string(e.JSON), Normalized: e.Normalized})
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
	Link string `json:"link"`
	// NextOffset is where the next page of blocks starts; absent on the
	// last page.
	NextOffset *int `json:"next_offset,omitempty"`
}

// getPuckBytes is a puck page's budget: as much as a tool result may
// carry.
const getPuckBytes = api.MaxOutputBytes - 1024

// maxReadableHTML bounds a block's HTML as JSON encodes it (escaping can
// make it several times longer), so a block saved over MCP always fits a
// page of its own with the puck's other fields.
const maxReadableHTML = getPuckBytes - 16<<10

// readable refuses sanitized HTML that get couldn't return over MCP. Both
// write paths, puck_save and the page's edits, check it.
func readable(sanitized string) error {
	if n := encodedLen(sanitized); n > maxReadableHTML {
		return fmt.Errorf("the sanitized html is %d bytes as JSON; the limit is %d so get can return it", n, maxReadableHTML)
	}
	return nil
}

// encodedLen is how long s is as a JSON string.
func encodedLen(s string) int {
	b, _ := json.Marshal(s)
	return len(b)
}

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
	view := &PuckView{Puck: p, Link: s.puckLink(p.PuckID)}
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
	Link         string            `json:"link"`
	// Citations are the current version's, paged from citation_offset.
	Citations *memory.CitationPage `json:"citations,omitempty"`
}

// getBlock reads one block. A board's live elements are paged from offset,
// as many as fit a tool result and at least one while any remain; the
// whole scene is read with one seq only if no save lands between pages,
// so an agent rereads when a later page's seq differs.
func (s *signet) getBlock(id string, offset, citationOffset int) api.Envelope {
	read, err := s.memory.ReadBoard(id)
	if err != nil {
		if errors.Is(err, memory.ErrInvalidInput) {
			return api.Failure("input.invalid", err.Error(), false)
		}
		return api.Failure("store.unavailable", "Cannot read the block.", true)
	}
	b, els, files := read.Block, read.Elements, read.Files
	view := &BlockView{Block: b, PuckID: read.PuckID, Seq: read.Seq, Link: s.puckLink(read.PuckID)}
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
		return api.Success(GetResult{Type: "block", Block: view})
	}
	view.ElementCount = len(els)
	view.Files = map[string]string{}
	for f, hash := range files {
		view.Files[f] = "/b/" + hash
	}
	offset = min(max(offset, 0), len(els))
	next := len(els)
	view.NextOffset = &next // room for the field while sizing
	view.Elements = []json.RawMessage{}
	base, err := json.Marshal(api.Success(GetResult{Type: "block", Block: view}))
	if err != nil {
		return api.Failure("output.invalid", "Cannot encode the board.", false)
	}
	size, end := len(base), offset
	for end < len(els) && size+len(els[end].JSON)+1 <= getPuckBytes {
		size += len(els[end].JSON) + 1
		end++
	}
	if end == offset && offset < len(els) {
		return api.Failure("output.invalid", "Element "+els[offset].ID+" is too large to read over MCP.", false)
	}
	for _, e := range els[offset:end] {
		view.Elements = append(view.Elements, e.Element())
	}
	view.NextOffset = nil
	if end < len(els) {
		view.NextOffset = &end
	}
	return api.Success(GetResult{Type: "block", Block: view})
}
