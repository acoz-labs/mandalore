package board

import (
	"encoding/json"
	"unicode/utf8"
)

// Connection is one bound arrow as get lists it (#425): what it joins, by
// its own bindings, and the labels of each end and of the arrow itself. An
// end whose element isn't a live bindable element of the board is null, as
// is its label.
type Connection struct {
	Arrow     string  `json:"arrow"`
	From      *string `json:"from"`
	To        *string `json:"to"`
	FromLabel *string `json:"from_label"`
	ToLabel   *string `json:"to_label"`
	Caption   *string `json:"caption"`
}

// MaxLabelBytes bounds each label a Connection carries; a longer one is cut
// at a rune boundary and ends in "…".
const MaxLabelBytes = 256

// connView is what connections read of an element.
type connView struct {
	Type         string  `json:"type"`
	IsDeleted    bool    `json:"isDeleted"`
	ContainerID  *string `json:"containerId"`
	Text         string  `json:"text"`
	OriginalText *string `json:"originalText"`
	Name         *string `json:"name"`
	StartBinding *struct {
		ElementID string `json:"elementId"`
	} `json:"startBinding"`
	EndBinding *struct {
		ElementID string `json:"elementId"`
	} `json:"endBinding"`
	BoundElements []struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	} `json:"boundElements"`
}

// Connector derives connections from a board's elements, read by ID.
// It decodes only the elements a connection reaches, each once.
type Connector struct {
	get   func(id string) (json.RawMessage, bool)
	views map[string]*connView
}

// NewConnector reads elements through get: the board's live elements by
// ID (a frame read still resolves labels from the whole board).
func NewConnector(get func(id string) (json.RawMessage, bool)) *Connector {
	return &Connector{get: get, views: map[string]*connView{}}
}

func (c *Connector) view(id string) *connView {
	if v, ok := c.views[id]; ok {
		return v
	}
	var v *connView
	if raw, ok := c.get(id); ok {
		v = &connView{}
		if json.Unmarshal(raw, v) != nil || v.IsDeleted {
			v = nil
		}
	}
	c.views[id] = v
	return v
}

// Of is the connection of the element with that ID, if it is a live arrow
// bound at either end to a live bindable element.
func (c *Connector) Of(id string) (Connection, bool) {
	a := c.view(id)
	if a == nil || a.Type != "arrow" {
		return Connection{}, false
	}
	out := Connection{Arrow: id, Caption: c.label(id, a)}
	end := func(b *struct {
		ElementID string `json:"elementId"`
	}) (to, label *string) {
		if b == nil || b.ElementID == id {
			return nil, nil
		}
		t := c.view(b.ElementID)
		if t == nil || !bindableView(t) {
			return nil, nil
		}
		target := b.ElementID
		switch t.Type {
		case "text":
			return &target, cut(textOf(t))
		case "image":
			return &target, nil
		case "frame":
			if t.Name == nil {
				return &target, nil
			}
			return &target, cut(*t.Name)
		}
		return &target, c.label(target, t)
	}
	out.From, out.FromLabel = end(a.StartBinding)
	out.To, out.ToLabel = end(a.EndBinding)
	return out, out.From != nil || out.To != nil
}

// label is the text of an element's label: the first live text its
// boundElements lists that names it back, as Excalidraw draws it.
func (c *Connector) label(id string, v *connView) *string {
	for _, b := range v.BoundElements {
		if b.Type != "text" {
			continue
		}
		if t := c.view(b.ID); t != nil && t.Type == "text" && t.ContainerID != nil && *t.ContainerID == id {
			return cut(textOf(t))
		}
	}
	return nil
}

func bindableView(v *connView) bool {
	switch v.Type {
	case "rectangle", "diamond", "ellipse", "image", "frame":
		return true
	case "text":
		return v.ContainerID == nil
	}
	return false
}

// textOf is a text as typed: Excalidraw keeps the wrapped lines in text.
func textOf(v *connView) string {
	if v.OriginalText != nil {
		return *v.OriginalText
	}
	return v.Text
}

// cut bounds a label to MaxLabelBytes, ending a cut one in "…".
func cut(s string) *string {
	if len(s) > MaxLabelBytes {
		const ellipsis = "…"
		n := MaxLabelBytes - len(ellipsis)
		for n > 0 && !utf8.RuneStart(s[n]) {
			n--
		}
		s = s[:n] + ellipsis
	}
	return &s
}
