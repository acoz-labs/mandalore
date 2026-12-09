package memory

import (
	"sort"
	"strconv"
	"sync/atomic"
)

// BoardHint is a free text an agent's save placed wholly inside a shape
// (#425, the requester's ruling R6): stored as sent, with a nudge to bind
// it as the shape's label.
type BoardHint struct {
	Element string `json:"element"`
	Shape   string `json:"shape"`
	Hint    string `json:"hint"`
}

// FreeTextHint is the text of each hint.
const FreeTextHint = "This free text lies inside the shape: to make it the shape's label, set its containerId to the shape and list it in the shape's boundElements as {id, type: \"text\"}."

// hintScans counts the elements the hint reads, for its cost guard
// (TestHintCost).
var hintScans atomic.Int64

// hintBox is what the hint reads of an element, from its top-level keys.
type hintBox struct {
	typ, container string
	deleted        bool
	angle          float64
	x, y, w, h     float64
}

func readHintBox(raw string) hintBox {
	hintScans.Add(1)
	var b hintBox
	topLevel(raw, func(key, val string) {
		switch key {
		case "type":
			b.typ, _ = strconv.Unquote(val)
		case "containerId":
			if val != "null" {
				b.container, _ = strconv.Unquote(val)
			}
		case "isDeleted":
			b.deleted = val == "true"
		case "angle":
			b.angle, _ = strconv.ParseFloat(val, 64)
		case "x":
			b.x, _ = strconv.ParseFloat(val, 64)
		case "y":
			b.y, _ = strconv.ParseFloat(val, 64)
		case "width":
			b.w, _ = strconv.ParseFloat(val, 64)
		case "height":
			b.h, _ = strconv.ParseFloat(val, 64)
		}
	})
	return b
}

// bounds is a box's extent, whichever way its size points.
func (b hintBox) bounds() (x0, y0, x1, y1 float64) {
	x0, x1 = min(b.x, b.x+b.w), max(b.x, b.x+b.w)
	y0, y1 = min(b.y, b.y+b.h), max(b.y, b.y+b.h)
	return
}

// freeTextHints lists the live free texts (no containerId) an agent's
// write saves that lie wholly inside a live, unrotated rectangle, ellipse
// or diamond, read on the board as the write leaves it: the write's own
// elements over the stored ones. A text without a size is its point. The
// innermost such shape is named. Nothing is read unless the write saves a
// free text; then each element of the board is read once, by its
// top-level keys only.
func freeTextHints(stored map[string]storedElement, writes []boardWrite) []BoardHint {
	type text struct {
		id  string
		box hintBox
	}
	var texts []text
	written := make(map[string]bool, len(writes))
	for _, w := range writes {
		written[w.id] = true
		if w.deleted {
			continue
		}
		b := readHintBox(w.raw)
		if b.typ == "text" && b.container == "" && b.angle == 0 {
			texts = append(texts, text{w.id, b})
		}
	}
	if len(texts) == 0 {
		return nil
	}
	type shape struct {
		id  string
		box hintBox
	}
	var shapes []shape
	consider := func(id, raw string) {
		b := readHintBox(raw)
		if !b.deleted && b.angle == 0 && (b.typ == "rectangle" || b.typ == "ellipse" || b.typ == "diamond") {
			shapes = append(shapes, shape{id, b})
		}
	}
	for _, w := range writes {
		consider(w.id, w.raw)
	}
	for id, st := range stored {
		if !written[id] && !st.deleted {
			consider(id, st.json)
		}
	}
	sort.Slice(texts, func(i, j int) bool { return texts[i].id < texts[j].id })
	var out []BoardHint
	for _, t := range texts {
		tx0, ty0, tx1, ty1 := t.box.bounds()
		best, area := "", 0.0
		for _, s := range shapes {
			sx0, sy0, sx1, sy1 := s.box.bounds()
			if tx0 < sx0 || ty0 < sy0 || tx1 > sx1 || ty1 > sy1 {
				continue
			}
			if a := (sx1 - sx0) * (sy1 - sy0); best == "" || a < area || a == area && s.id < best {
				best, area = s.id, a
			}
		}
		if best != "" {
			out = append(out, BoardHint{Element: t.id, Shape: best, Hint: FreeTextHint})
		}
	}
	return out
}

// topLevel calls f with each top-level key of a JSON object and its value's
// raw text, stepping over nested objects and arrays without reading inside
// them: the checker writes keys sorted, so boundElements' "type" entries
// and an image's crop come before the keys of the same names (#425 plan
// review M3). It stops at anything that isn't well-formed.
func topLevel(raw string, f func(key, val string)) {
	i := skipSpace(raw, 0)
	if i >= len(raw) || raw[i] != '{' {
		return
	}
	i++
	for {
		i = skipSpace(raw, i)
		if i >= len(raw) || raw[i] != '"' {
			return
		}
		end := skipString(raw, i)
		if end < 0 {
			return
		}
		key, err := strconv.Unquote(raw[i:end])
		if err != nil {
			return
		}
		i = skipSpace(raw, end)
		if i >= len(raw) || raw[i] != ':' {
			return
		}
		i = skipSpace(raw, i+1)
		start := i
		if i = skipValue(raw, i); i < 0 {
			return
		}
		f(key, raw[start:i])
		i = skipSpace(raw, i)
		if i >= len(raw) || raw[i] != ',' {
			return
		}
		i++
	}
}

func skipSpace(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\n' || s[i] == '\t' || s[i] == '\r') {
		i++
	}
	return i
}

// skipString returns the index after the string starting at s[i] ('"'),
// or -1.
func skipString(s string, i int) int {
	for j := i + 1; j < len(s); j++ {
		switch s[j] {
		case '\\':
			j++
		case '"':
			return j + 1
		}
	}
	return -1
}

// skipValue returns the index after the value starting at s[i], or -1.
func skipValue(s string, i int) int {
	if i >= len(s) {
		return -1
	}
	switch s[i] {
	case '"':
		return skipString(s, i)
	case '{', '[':
		depth := 0
		for j := i; j < len(s); j++ {
			switch s[j] {
			case '"':
				k := skipString(s, j)
				if k < 0 {
					return -1
				}
				j = k - 1
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return j + 1
				}
			}
		}
		return -1
	}
	j := i
	for j < len(s) && s[j] != ',' && s[j] != '}' && s[j] != ']' && s[j] != ' ' {
		j++
	}
	return j
}
