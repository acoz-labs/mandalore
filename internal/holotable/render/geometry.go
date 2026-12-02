// Package render draws a board's elements for agents and the owner
// (docs/design/3.0/07-pucks-and-holotable.md, "Render"): one geometry layer
// per element type, written out as SVG or rasterized to PNG. It draws
// positions, shapes and marks, not Excalidraw's hand-drawn look. Text is
// escaped, colours are parsed to RGBA before they're written, and no
// string from a scene is copied into the SVG except escaped text.
package render

import (
	"encoding/json"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Bounds on a render (the plan's "Render bounds").
const (
	MaxSide       = 4096      // the PNG's longer side, in pixels
	MaxCoordinate = 1_000_000 // the drawn area is clipped to this
	// MaxTextRunes bounds the text drawn in one render; beyond it, text
	// elements are drawn as their box only.
	MaxTextRunes = 200_000
	// MaxImagePixels bounds the decoded image pixels in one render; images
	// beyond it draw as placeholders.
	MaxImagePixels = 64 << 20
	padding        = 16
)

// point is a point in scene coordinates.
type point struct{ X, Y float64 }

// segment is one step of a path: a move, a line, or a cubic Bézier with
// its two control points.
type segment struct {
	Op      byte // 'M', 'L', 'C'
	P, C, D point
}

// shape is a path drawn with a stroke, a fill, or both.
type shape struct {
	Path        []segment
	Closed      bool
	Stroke      rgba // zero alpha: none
	Fill        rgba
	StrokeWidth float64
	Dash        []float64
}

// textRun is text drawn at a baseline, one line.
type textRun struct {
	X, Y   float64 // the baseline's start, after alignment
	Size   float64
	Text   string
	Color  rgba
	Angle  float64 // radians, about (CX, CY)
	CX, CY float64
	Align  string // start, middle or end (SVG's text-anchor)
}

// picture is an image element's box and the file it shows.
type picture struct {
	X, Y, W, H float64
	Angle      float64
	FileID     string
	Opacity    float64
}

// drawing is a scene's geometry: what both outputs draw, in order.
type drawing struct {
	Items  []item
	MinX   float64
	MinY   float64
	MaxX   float64
	MaxY   float64
	Bounds bool // whether any element set the bounds
}

// item is one drawn thing: a shape, a text run or a picture.
type item struct {
	Shape   *shape
	Text    *textRun
	Picture *picture
}

// element is what the renderer reads of an element. The server's checker
// has already bounded every field (internal/holotable/board); the
// renderer checks again where a value reaches its output.
type element struct {
	ID              string       `json:"id"`
	Type            string       `json:"type"`
	X               float64      `json:"x"`
	Y               float64      `json:"y"`
	Width           float64      `json:"width"`
	Height          float64      `json:"height"`
	Angle           float64      `json:"angle"`
	StrokeColor     string       `json:"strokeColor"`
	BackgroundColor string       `json:"backgroundColor"`
	StrokeWidth     float64      `json:"strokeWidth"`
	StrokeStyle     string       `json:"strokeStyle"`
	Opacity         *float64     `json:"opacity"`
	Roundness       *struct{}    `json:"roundness"`
	Points          [][2]float64 `json:"points"`
	Text            string       `json:"text"`
	FontSize        float64      `json:"fontSize"`
	TextAlign       string       `json:"textAlign"`
	VerticalAlign   string       `json:"verticalAlign"`
	LineHeight      float64      `json:"lineHeight"`
	FileID          string       `json:"fileId"`
	Name            *string      `json:"name"`
	IsDeleted       bool         `json:"isDeleted"`
	Index           string       `json:"index"`
	StartArrowhead  *string      `json:"startArrowhead"`
	EndArrowhead    *string      `json:"endArrowhead"`
	ContainerID     *string      `json:"containerId"`
}

// geometry builds a scene's drawing from its elements' JSON, in
// Excalidraw's order (the fractional index, then the ID). Deleted
// elements and ones that don't parse are skipped.
func geometry(raws [][]byte) drawing {
	var els []element
	for _, raw := range raws {
		var e element
		if json.Unmarshal(raw, &e) != nil || e.IsDeleted || !finite(e.X, e.Y, e.Width, e.Height, e.Angle) {
			continue
		}
		els = append(els, e)
	}
	// Excalidraw's order: the fractional index; elements without one (older
	// data) keep their stored order.
	sort.SliceStable(els, func(i, j int) bool {
		return els[i].Index != "" && els[j].Index != "" && els[i].Index < els[j].Index
	})
	var d drawing
	textLeft := MaxTextRunes
	for _, e := range els {
		d.add(e, &textLeft)
	}
	if !d.Bounds {
		d.MinX, d.MinY, d.MaxX, d.MaxY = 0, 0, 1, 1
	}
	d.MinX, d.MinY = clamp(d.MinX-padding), clamp(d.MinY-padding)
	d.MaxX, d.MaxY = clamp(d.MaxX+padding), clamp(d.MaxY+padding)
	return d
}

func (d *drawing) add(e element, textLeft *int) {
	stroke := parseColor(e.StrokeColor, rgba{0x1e, 0x1e, 0x1e, 255})
	fill := parseColor(e.BackgroundColor, rgba{})
	alpha := 1.0
	if e.Opacity != nil {
		alpha = math.Max(0, math.Min(100, *e.Opacity)) / 100
	}
	stroke.A = uint8(float64(stroke.A) * alpha)
	fill.A = uint8(float64(fill.A) * alpha)
	width := e.StrokeWidth
	if !(width > 0) || width > 1000 {
		width = 2
	}
	x, y, w, h := e.X, e.Y, e.Width, e.Height
	if w < 0 {
		x, w = x+w, -w
	}
	if h < 0 {
		y, h = y+h, -h
	}
	cx, cy := x+w/2, y+h/2
	if (e.Type == "line" || e.Type == "arrow" || e.Type == "freedraw") && len(e.Points) > 0 {
		// Excalidraw rotates a linear element about the centre of its
		// points' box, which differs from x+w/2 when points go negative.
		minX, minY, maxX, maxY := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
		for _, p := range e.Points {
			if finite(p[0], p[1]) {
				minX, minY, maxX, maxY = math.Min(minX, p[0]), math.Min(minY, p[1]), math.Max(maxX, p[0]), math.Max(maxY, p[1])
			}
		}
		if finite(minX, maxX) && !math.IsInf(minX, 0) {
			cx, cy = e.X+(minX+maxX)/2, e.Y+(minY+maxY)/2
		}
	}
	rot := func(p point) point { return rotate(p, cx, cy, e.Angle) }
	dash := dashFor(e.StrokeStyle, width)
	addShape := func(path []segment, closed bool, fill rgba) {
		for i := range path {
			path[i].P, path[i].C, path[i].D = rot(path[i].P), rot(path[i].C), rot(path[i].D)
			d.include(path[i].P, width)
			if path[i].Op == 'C' {
				d.include(path[i].C, width)
				d.include(path[i].D, width)
			}
		}
		d.Items = append(d.Items, item{Shape: &shape{Path: path, Closed: closed, Stroke: stroke, Fill: fill, StrokeWidth: width, Dash: dash}})
	}
	switch e.Type {
	case "rectangle", "frame":
		r := 0.0
		if e.Roundness != nil && e.Type == "rectangle" {
			r = math.Min(32, math.Min(w, h)*0.25)
		}
		if e.Type == "frame" {
			stroke, fill = rgba{0xbb, 0xbb, 0xbb, uint8(255 * alpha)}, rgba{}
			width, dash = 1, nil
		}
		addShape(roundRect(x, y, w, h, r), true, fill)
		if e.Type == "frame" && e.Name != nil && *e.Name != "" {
			// The name sits above the frame, level.
			d.text(*e.Name, x, y-6, 14, rgba{0x88, 0x88, 0x88, uint8(255 * alpha)}, 0, cx, cy, "start", textLeft)
			d.include(point{x, y - 6 - 14}, 0)
		}
	case "diamond":
		addShape([]segment{{Op: 'M', P: point{cx, y}}, {Op: 'L', P: point{x + w, cy}}, {Op: 'L', P: point{cx, y + h}}, {Op: 'L', P: point{x, cy}}}, true, fill)
	case "ellipse":
		addShape(ellipse(cx, cy, w/2, h/2), true, fill)
	case "line", "arrow", "freedraw":
		pts := make([]point, 0, len(e.Points))
		for _, p := range e.Points {
			if finite(p[0], p[1]) {
				pts = append(pts, point{e.X + p[0], e.Y + p[1]})
			}
		}
		if len(pts) == 0 {
			return
		}
		if len(pts) == 1 {
			pts = append(pts, point{pts[0].X + 0.01, pts[0].Y})
		}
		// Rotation is about the element's box, as Excalidraw's.
		path := make([]segment, len(pts))
		for i, p := range pts {
			op := byte('L')
			if i == 0 {
				op = 'M'
			}
			path[i] = segment{Op: op, P: p}
		}
		closed := e.Type == "line" && len(pts) > 2 && pts[0] == pts[len(pts)-1]
		f := rgba{}
		if closed {
			f = fill
		}
		if e.Type == "freedraw" {
			dash = nil
		}
		addShape(path, closed, f)
		if e.Type == "arrow" {
			if e.EndArrowhead != nil && len(pts) >= 2 {
				addShape(arrowhead(pts[len(pts)-2], pts[len(pts)-1], width), false, rgba{})
			}
			if e.StartArrowhead != nil && len(pts) >= 2 {
				addShape(arrowhead(pts[1], pts[0], width), false, rgba{})
			}
		}
	case "text":
		size := e.FontSize
		if !(size > 0) || size > 1000 {
			size = 20
		}
		lh := e.LineHeight
		if !(lh >= 0.1) || lh > 10 {
			lh = 1.25
		}
		anchor, ax := "start", x
		switch e.TextAlign {
		case "center":
			anchor, ax = "middle", cx
		case "right":
			anchor, ax = "end", x+w
		}
		lines := strings.Split(e.Text, "\n")
		top := y
		if e.VerticalAlign == "middle" && e.ContainerID != nil {
			top = cy - float64(len(lines))*size*lh/2
		}
		for i, line := range lines {
			baseline := top + float64(i)*size*lh + size*lh*0.8
			d.text(line, ax, baseline, size, stroke, e.Angle, cx, cy, anchor, textLeft)
		}
		d.include(rot(point{x, y}), 0)
		d.include(rot(point{x + w, y + h}), 0)
		d.include(rot(point{x + w, y}), 0)
		d.include(rot(point{x, y + h}), 0)
	case "image":
		d.Items = append(d.Items, item{Picture: &picture{X: x, Y: y, W: w, H: h, Angle: e.Angle, FileID: e.FileID, Opacity: alpha}})
		for _, p := range []point{{x, y}, {x + w, y}, {x, y + h}, {x + w, y + h}} {
			d.include(rot(p), 0)
		}
	}
}

// text adds one line of text, within the render's text budget.
func (d *drawing) text(s string, x, y, size float64, c rgba, angle, cx, cy float64, anchor string, left *int) {
	n := len([]rune(s))
	if n == 0 {
		return
	}
	if n > *left {
		return
	}
	*left -= n
	d.Items = append(d.Items, item{Text: &textRun{X: x, Y: y, Size: size, Text: s, Color: c, Angle: angle, CX: cx, CY: cy, Align: anchor}})
}

func (d *drawing) include(p point, width float64) {
	if !finite(p.X, p.Y) {
		return
	}
	if !d.Bounds {
		d.MinX, d.MinY, d.MaxX, d.MaxY, d.Bounds = p.X, p.Y, p.X, p.Y, true
	}
	d.MinX, d.MinY = math.Min(d.MinX, p.X-width), math.Min(d.MinY, p.Y-width)
	d.MaxX, d.MaxY = math.Max(d.MaxX, p.X+width), math.Max(d.MaxY, p.Y+width)
}

func rotate(p point, cx, cy, angle float64) point {
	if angle == 0 {
		return p
	}
	s, c := math.Sincos(angle)
	dx, dy := p.X-cx, p.Y-cy
	return point{cx + dx*c - dy*s, cy + dx*s + dy*c}
}

// kappa places a cubic Bézier's control points to approximate a
// quarter circle.
const kappa = 0.5522847498

func ellipse(cx, cy, rx, ry float64) []segment {
	kx, ky := rx*kappa, ry*kappa
	return []segment{
		{Op: 'M', P: point{cx + rx, cy}},
		{Op: 'C', C: point{cx + rx, cy + ky}, D: point{cx + kx, cy + ry}, P: point{cx, cy + ry}},
		{Op: 'C', C: point{cx - kx, cy + ry}, D: point{cx - rx, cy + ky}, P: point{cx - rx, cy}},
		{Op: 'C', C: point{cx - rx, cy - ky}, D: point{cx - kx, cy - ry}, P: point{cx, cy - ry}},
		{Op: 'C', C: point{cx + kx, cy - ry}, D: point{cx + rx, cy - ky}, P: point{cx + rx, cy}},
	}
}

func roundRect(x, y, w, h, r float64) []segment {
	if r <= 0 {
		return []segment{{Op: 'M', P: point{x, y}}, {Op: 'L', P: point{x + w, y}}, {Op: 'L', P: point{x + w, y + h}}, {Op: 'L', P: point{x, y + h}}}
	}
	k := r * (1 - kappa)
	return []segment{
		{Op: 'M', P: point{x + r, y}},
		{Op: 'L', P: point{x + w - r, y}},
		{Op: 'C', C: point{x + w - k, y}, D: point{x + w, y + k}, P: point{x + w, y + r}},
		{Op: 'L', P: point{x + w, y + h - r}},
		{Op: 'C', C: point{x + w, y + h - k}, D: point{x + w - k, y + h}, P: point{x + w - r, y + h}},
		{Op: 'L', P: point{x + r, y + h}},
		{Op: 'C', C: point{x + k, y + h}, D: point{x, y + h - k}, P: point{x, y + h - r}},
		{Op: 'L', P: point{x, y + r}},
		{Op: 'C', C: point{x, y + k}, D: point{x + k, y}, P: point{x + r, y}},
	}
}

// arrowhead is two strokes back from tip, away from the direction from
// "from".
func arrowhead(from, tip point, width float64) []segment {
	l := math.Hypot(tip.X-from.X, tip.Y-from.Y)
	if l == 0 {
		return nil
	}
	size := math.Min(30, math.Max(10, width*6))
	if size > l {
		size = l
	}
	ux, uy := (tip.X-from.X)/l, (tip.Y-from.Y)/l
	s, c := math.Sincos(math.Pi / 7)
	left := point{tip.X - size*(ux*c-uy*s), tip.Y - size*(uy*c+ux*s)}
	right := point{tip.X - size*(ux*c+uy*s), tip.Y - size*(uy*c-ux*s)}
	return []segment{{Op: 'M', P: left}, {Op: 'L', P: tip}, {Op: 'L', P: right}}
}

func dashFor(style string, width float64) []float64 {
	switch style {
	case "dashed":
		return []float64{8 + width, 8 + width}
	case "dotted":
		return []float64{1.5, 6 + width}
	}
	return nil
}

func finite(vs ...float64) bool {
	for _, v := range vs {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return false
		}
	}
	return true
}

func clamp(v float64) float64 { return math.Max(-MaxCoordinate, math.Min(MaxCoordinate, v)) }

// rgba is a colour the renderer writes: never a string from a scene.
type rgba struct{ R, G, B, A uint8 }

var hexColor = regexp.MustCompile(`^#(?:[0-9a-fA-F]{3,4}|[0-9a-fA-F]{6}|[0-9a-fA-F]{8})$`)

// names are the colour names the server's checker keeps.
var names = map[string]rgba{
	"black": {0, 0, 0, 255}, "white": {255, 255, 255, 255}, "red": {255, 0, 0, 255}, "green": {0, 128, 0, 255},
	"blue": {0, 0, 255, 255}, "yellow": {255, 255, 0, 255}, "orange": {255, 165, 0, 255}, "purple": {128, 0, 128, 255},
	"pink": {255, 192, 203, 255}, "gray": {128, 128, 128, 255}, "grey": {128, 128, 128, 255}, "brown": {165, 42, 42, 255},
	"cyan": {0, 255, 255, 255}, "magenta": {255, 0, 255, 255}, "transparent": {},
}

// parseColor reads a # hex colour or a known name; anything else is the
// default.
func parseColor(s string, def rgba) rgba {
	s = strings.ToLower(s)
	if c, ok := names[s]; ok {
		return c
	}
	if !hexColor.MatchString(s) {
		return def
	}
	h := s[1:]
	if len(h) <= 4 {
		var b strings.Builder
		for _, r := range h {
			b.WriteRune(r)
			b.WriteRune(r)
		}
		h = b.String()
	}
	v := func(i int) uint8 { n, _ := strconv.ParseUint(h[i:i+2], 16, 8); return uint8(n) }
	c := rgba{v(0), v(2), v(4), 255}
	if len(h) == 8 {
		c.A = v(6)
	}
	return c
}
