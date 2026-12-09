package board

import "encoding/json"

// frameFields are the fields frame membership reads.
type frameFields struct {
	ID          string  `json:"id"`
	Type        string  `json:"type"`
	IsDeleted   bool    `json:"isDeleted"`
	FrameID     *string `json:"frameId"`
	ContainerID *string `json:"containerId"`
}

// FrameMembers says which of a board's elements belong to a frame (#419):
// the frame itself, every element whose frameId names it, and every label
// bound to one of those (a container's or an arrow's text). A bound label
// goes with its container, whatever its own frameId says, as the board's
// search pieces group it (internal/searchindex). found is false when no
// live frame has that ID. The result keeps the elements' order.
func FrameMembers(elements []json.RawMessage, frameID string) (keep []bool, found bool) {
	parsed := make([]frameFields, len(elements))
	for i, raw := range elements {
		_ = json.Unmarshal(raw, &parsed[i])
	}
	keep = make([]bool, len(elements))
	in, ids := map[string]bool{}, map[string]bool{}
	for _, e := range parsed {
		ids[e.ID] = true
	}
	bound := func(e frameFields) bool { return e.ContainerID != nil && ids[*e.ContainerID] }
	for i, e := range parsed {
		switch {
		case bound(e):
			continue
		case e.ID == frameID && e.Type == "frame" && !e.IsDeleted:
			found = true
		case e.FrameID != nil && *e.FrameID == frameID:
		default:
			continue
		}
		keep[i], in[e.ID] = true, true
	}
	if !found {
		return make([]bool, len(elements)), false
	}
	for i, e := range parsed {
		if bound(e) && in[*e.ContainerID] {
			keep[i] = true
		}
	}
	return keep, true
}
