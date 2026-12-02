package server

import (
	"encoding/json"
	"errors"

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
		b.HTML = &res.HTML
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
// carry. A block too large for it can't be read over MCP; puck_save's
// request has the same 64 KiB bound, so one written over MCP fits.
const getPuckBytes = api.MaxOutputBytes - 1024

func (s *signet) getPuck(id string, offset, limit int) api.Envelope {
	p, err := s.memory.Puck(id)
	if err != nil {
		if errors.Is(err, memory.ErrInvalidInput) {
			return api.Failure("input.invalid", err.Error(), false)
		}
		return api.Failure("store.unavailable", "Cannot read the puck.", true)
	}
	all := p.Blocks
	if offset > len(all) {
		offset = len(all)
	}
	for n := min(limit, len(all)-offset); n >= 0; n-- {
		p.Blocks = all[offset : offset+n]
		out := GetResult{Type: "puck", Puck: &PuckView{Puck: p, Link: s.puckLink(p.PuckID)}}
		if offset+n < len(all) {
			next := offset + n
			out.Puck.NextOffset = &next
		}
		if fitsJSON(api.Success(out), getPuckBytes) {
			return api.Success(out)
		}
	}
	return api.Failure("output.invalid", "The puck's page doesn't fit; read it with a smaller limit.", false)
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
