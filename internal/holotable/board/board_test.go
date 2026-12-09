package board

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"os"
	"strings"
	"testing"
	"time"
)

// links passes https links only, as the link rule (Links) does for another
// host.
type links struct{}

func (links) Link(s string) (string, bool) {
	if strings.HasPrefix(s, "https://") && !strings.ContainsAny(s, " \\") {
		return s, true
	}
	return "", false
}

func el(fields string) []byte {
	return []byte(`{"id":"a1","type":"rectangle","x":10,"y":20,"width":100,"height":50` + fields + `}`)
}

func mustCheck(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	e, err := Check(raw, links{})
	if err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	var out map[string]any
	if err := json.Unmarshal(e.JSON, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// The element table (the plan's "Board elements and the renderer").
func TestElementTable(t *testing.T) {
	// Every allowed type is kept; every other is refused.
	for _, typ := range []string{"rectangle", "diamond", "ellipse", "line", "arrow", "freedraw", "text", "image", "frame"} {
		if _, err := Check([]byte(`{"id":"a1","type":"`+typ+`","x":0,"y":0}`), links{}); err != nil {
			t.Errorf("%s refused: %v", typ, err)
		}
	}
	for _, typ := range []string{"embeddable", "iframe", "magicframe", "selection", "script", "", "IMAGE"} {
		if _, err := Check([]byte(`{"id":"a1","type":"`+typ+`","x":0,"y":0}`), links{}); !errors.Is(err, ErrInvalid) {
			t.Errorf("type %q: %v", typ, err)
		}
	}
	// Unknown keys and customData are dropped; a key of another type too.
	out := mustCheck(t, el(`,"customData":{"x":"<script>"},"onclick":"x","html":"<b>","points":[[0,0]],"text":"t"`))
	for _, k := range []string{"customData", "onclick", "html", "points", "text"} {
		if _, ok := out[k]; ok {
			t.Errorf("%s kept", k)
		}
	}
	// Links: only what the rule keeps.
	for link, keep := range map[string]bool{"https://x.example/a": true, "javascript:alert(1)": false, "data:text/html,x": false,
		"vbscript:x": false, "//x.example": false, "/owner/enroll": false, "http://x.example": false} {
		out := mustCheck(t, el(`,"link":`+fmt.Sprintf("%q", link)))
		if got := out["link"]; (got != nil) != keep {
			t.Errorf("link %q: %v", link, got)
		}
	}
	// Colours outside a fixed form become the default.
	out = mustCheck(t, el(`,"strokeColor":"red;}<script>","backgroundColor":"url(javascript:x)"`))
	if out["strokeColor"] != "#1e1e1e" || out["backgroundColor"] != "transparent" {
		t.Errorf("colours: %v %v", out["strokeColor"], out["backgroundColor"])
	}
	if out := mustCheck(t, el(`,"strokeColor":"#AbC123","backgroundColor":"Transparent"`)); out["strokeColor"] != "#abc123" || out["backgroundColor"] != "transparent" {
		t.Errorf("good colours: %v", out)
	}
	// Text with markup is text; the renderer escapes it.
	if out := mustCheck(t, []byte(`{"id":"t1","type":"text","x":0,"y":0,"text":"<script>alert(1)</script>"}`)); out["text"] != "<script>alert(1)</script>" {
		t.Errorf("text: %v", out["text"])
	}
	invalid := map[string][]byte{
		"not an object":       []byte(`[1,2]`),
		"two values":          []byte(`{"id":"a","type":"rectangle","x":0,"y":0} {}`),
		"no id":               []byte(`{"type":"rectangle","x":0,"y":0}`),
		"id too long":         []byte(`{"id":"` + strings.Repeat("a", 65) + `","type":"rectangle","x":0,"y":0}`),
		"id with markup":      []byte(`{"id":"<b>","type":"rectangle","x":0,"y":0}`),
		"no x":                []byte(`{"id":"a","type":"rectangle","y":0}`),
		"number as a string":  el(`,"angle":"1"`),
		"version not integer": el(`,"version":1.5`),
		"bad fill":            el(`,"fillStyle":"url(x)"`),
		"bad group id":        el(`,"groupIds":["<b>"]`),
		"bad bound element":   el(`,"boundElements":[{"id":"x","type":"image"}]`),
		"bad binding":         []byte(`{"id":"a","type":"arrow","x":0,"y":0,"startBinding":{"elementId":1,"focus":0,"gap":0}}`),
		"point not a pair":    []byte(`{"id":"a","type":"line","x":0,"y":0,"points":[[1,2,3]]}`),
		"bad file id":         []byte(`{"id":"a","type":"image","x":0,"y":0,"fileId":"../x"}`),
		"overflow number":     el(`,"angle":1e400`),
	}
	for name, raw := range invalid {
		if _, err := Check(raw, links{}); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: want invalid, got %v", name, err)
		}
	}
	many := func(n int, item string) string {
		return "[" + strings.TrimSuffix(strings.Repeat(item+",", n), ",") + "]"
	}
	tooLarge := map[string][]byte{
		"x 1e308":           []byte(`{"id":"a","type":"rectangle","x":1e308,"y":0}`),
		"x -1e308":          []byte(`{"id":"a","type":"rectangle","x":-1e308,"y":0}`),
		"x past the bound":  []byte(`{"id":"a","type":"rectangle","x":1000001,"y":0}`),
		"width past":        el(`,"width":100001`),
		"points past":       []byte(`{"id":"a","type":"freedraw","x":0,"y":0,"points":` + many(MaxPoints+1, "[0,0]") + `}`),
		"point coordinate":  []byte(`{"id":"a","type":"line","x":0,"y":0,"points":[[0,1000001]]}`),
		"text past":         []byte(`{"id":"a","type":"text","x":0,"y":0,"text":"` + strings.Repeat("a", MaxTextBytes+1) + `"}`),
		"element past":      el(`,"pad":"` + strings.Repeat("a", MaxElementBytes) + `"`),
		"group ids past":    el(`,"groupIds":` + many(MaxListItems+1, `"g"`)),
		"font size past":    []byte(`{"id":"a","type":"text","x":0,"y":0,"fontSize":1001}`),
		"stroke width past": el(`,"strokeWidth":1001`),
		"pressure past":     []byte(`{"id":"a","type":"freedraw","x":0,"y":0,"pressures":[2]}`),
	}
	for name, raw := range tooLarge {
		if _, err := Check(raw, links{}); !errors.Is(err, ErrTooLarge) {
			t.Errorf("%s: want too large, got %v", name, err)
		}
	}
	// A freedraw stroke at its bound is kept.
	if _, err := Check([]byte(`{"id":"a","type":"freedraw","x":0,"y":0,"points":`+many(MaxPoints, "[1.5,-2]")+`,"pressures":`+many(MaxPoints, "0.5")+`}`), links{}); err != nil {
		t.Errorf("a stroke at the point bound: %v", err)
	}
}

func pngOf(w, h int) []byte {
	var b bytes.Buffer
	_ = png.Encode(&b, image.NewGray(image.Rect(0, 0, w, h)))
	return b.Bytes()
}

// claim rewrites a PNG's header to claim other dimensions, with a good CRC.
func claim(data []byte, w, h uint32) []byte {
	out := append([]byte(nil), data...)
	binary.BigEndian.PutUint32(out[16:], w)
	binary.BigEndian.PutUint32(out[20:], h)
	binary.BigEndian.PutUint32(out[29:], crc32.ChecksumIEEE(out[12:29]))
	return out
}

// Board files: raster images by their own bytes, bounded before decoding.
func TestFileChecks(t *testing.T) {
	if typ, err := CheckFile(pngOf(10, 10)); err != nil || typ != "image/png" {
		t.Fatalf("a small PNG: %q %v", typ, err)
	}
	for name, data := range map[string][]byte{
		"svg":     []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`),
		"html":    []byte(`<html><script>alert(1)</script>`),
		"garbage": []byte("\x89PNG\r\n\x1a\nnot really"),
	} {
		if _, err := CheckFile(data); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	start := time.Now()
	if _, err := CheckFile(claim(pngOf(10, 10), 100000, 100000)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("a PNG claiming 100,000 × 100,000: %v", err)
	}
	if time.Since(start) > 100*time.Millisecond {
		t.Errorf("the claimed size was decoded, not read from the header")
	}
	if _, err := CheckFile(append(pngOf(10, 10), make([]byte, MaxFileBytes)...)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("over 5 MiB: %v", err)
	}
	// A 1,000-frame GIF: only its header is read here (the renderer draws
	// the first frame only).
	var g bytes.Buffer
	anim := &gif.GIF{}
	frame := image.NewPaletted(image.Rect(0, 0, 4, 4), color.Palette{color.Black, color.White})
	for range 1000 {
		anim.Image = append(anim.Image, frame)
		anim.Delay = append(anim.Delay, 0)
	}
	_ = gif.EncodeAll(&g, anim)
	if typ, err := CheckFile(g.Bytes()); err != nil || typ != "image/gif" {
		t.Errorf("a 1,000-frame GIF: %q %v", typ, err)
	}
}

// #312 PR 5 attack review: JavaScript prototype names aren't IDs; versions
// and nonces stay exact in JavaScript; the checker says when it changed
// what was sent.
func TestReviewChecks(t *testing.T) {
	for _, id := range []string{"__proto__", "constructor", "toString"} {
		if _, err := Check([]byte(`{"id":"`+id+`","type":"rectangle","x":0,"y":0}`), links{}); !errors.Is(err, ErrInvalid) {
			t.Errorf("id %s: %v", id, err)
		}
		if _, err := Check(el(`,"groupIds":["`+id+`"]`), links{}); !errors.Is(err, ErrInvalid) {
			t.Errorf("group %s: %v", id, err)
		}
		if _, err := Check(el(`,"boundElements":[{"id":"`+id+`","type":"arrow"}]`), links{}); !errors.Is(err, ErrInvalid) {
			t.Errorf("bound element %s: %v", id, err)
		}
		if _, err := Check([]byte(`{"id":"a","type":"arrow","x":0,"y":0,"startBinding":{"elementId":"`+id+`","focus":0,"gap":0}}`), links{}); !errors.Is(err, ErrInvalid) {
			t.Errorf("binding %s: %v", id, err)
		}
	}
	if _, err := Check(el(`,"version":9007199254740992`), links{}); !errors.Is(err, ErrTooLarge) {
		t.Errorf("version 2^53: %v", err)
	}
	for raw, want := range map[string]bool{
		`,"strokeColor":"#ff0000","version":1`:    false,
		`,"strokeColor":"#FF0000"`:                true,
		`,"link":"javascript:x"`:                  true,
		`,"customData":{"a":1}`:                   true,
		`,"roundness":{"type":2,"value":1,"x":1}`: true,
		`,"angle":1.0`:                            false,
	} {
		e, err := Check(el(raw), links{})
		if err != nil || e.Normalized != want {
			t.Errorf("%s: normalized %v, want %v (%v)", raw, e.Normalized, want, err)
		}
	}
}

// Elements as the real Excalidraw 0.18.1 made them, recorded by the
// browser test (bin/holotable-browser-test --record): the checker keeps
// each one exactly, so the page never sees its own elements come back
// rewritten, and the freehand stroke PR 7's renderer draws is among them.
func TestRecordedExcalidrawElements(t *testing.T) {
	raw, err := os.ReadFile("testdata/excalidraw-elements.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct{ Elements []json.RawMessage }
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	types := map[string]int{}
	for _, e := range f.Elements {
		el, err := Check(e, links{})
		if err != nil {
			t.Fatalf("%s: %v", e, err)
		}
		if el.Normalized {
			t.Errorf("%s %s: the checker rewrote it", el.Type, el.ID)
		}
		types[el.Type]++
		if el.Type == "freedraw" {
			var s struct{ Points [][2]float64 }
			_ = json.Unmarshal(e, &s)
			if len(s.Points) < 20 {
				t.Errorf("the recorded stroke has %d points", len(s.Points))
			}
		}
	}
	for _, typ := range []string{"freedraw", "rectangle", "diamond", "ellipse", "arrow", "line", "text", "image"} {
		if types[typ] == 0 {
			t.Errorf("no recorded %s", typ)
		}
	}
}

// A live text saved without fontFamily gets the hand-drawn font and is
// marked filled; an explicit font is kept and not marked; a tombstone gets
// none (#425).
func TestTextWithoutFontGetsTheHandDrawnFont(t *testing.T) {
	check := func(raw string) (Element, map[string]any) {
		t.Helper()
		e, err := Check([]byte(raw), links{})
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		_ = json.Unmarshal(e.JSON, &m)
		return e, m
	}
	e, m := check(`{"id":"t1","type":"text","x":0,"y":0,"text":"hi"}`)
	if m["fontFamily"] != float64(DefaultFontFamily) || !e.FontFilled || !e.Normalized {
		t.Fatalf("no font: %v filled %v normalized %v", m["fontFamily"], e.FontFilled, e.Normalized)
	}
	for _, f := range []int{1, 5} {
		e, m = check(fmt.Sprintf(`{"id":"t1","type":"text","x":0,"y":0,"text":"hi","fontFamily":%d}`, f))
		if m["fontFamily"] != float64(f) || e.FontFilled || e.Normalized {
			t.Fatalf("font %d: %v filled %v normalized %v", f, m["fontFamily"], e.FontFilled, e.Normalized)
		}
	}
	e, m = check(`{"id":"t1","type":"text","x":0,"y":0,"isDeleted":true}`)
	if _, ok := m["fontFamily"]; ok || e.FontFilled {
		t.Fatalf("tombstone: %v", m)
	}
	e, m = check(`{"id":"r1","type":"rectangle","x":0,"y":0}`)
	if _, ok := m["fontFamily"]; ok || e.FontFilled {
		t.Fatalf("rectangle: %v", m)
	}
}
