package render

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"image"
	"image/color"
	_ "image/gif" // board images: their first frame
	_ "image/jpeg"
	"image/png"
	"math"
	"strconv"
	"strings"
	"sync"

	"github.com/srwiley/rasterx"
	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/gofont/goregular"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/f64"
	"golang.org/x/image/math/fixed"
	_ "golang.org/x/image/webp"
)

// Scene is what a render draws: a board's live elements, as the store
// holds them, and its images by fileId (their bytes).
type Scene struct {
	Elements [][]byte
	Files    map[string][]byte
	// Frame, if set, draws only that frame and the elements in it.
	Frame string
}

// size is the output's pixel size and the scale from scene units.
func (d drawing) size(maxSide int) (w, h int, scale float64) {
	if maxSide <= 0 || maxSide > MaxSide {
		maxSide = MaxSide
	}
	sw, sh := d.MaxX-d.MinX, d.MaxY-d.MinY
	scale = 1
	if longer := math.Max(sw, sh); longer > float64(maxSide) {
		scale = float64(maxSide) / longer
	}
	w = max(1, min(maxSide, int(math.Ceil(sw*scale))))
	h = max(1, min(maxSide, int(math.Ceil(sh*scale))))
	return w, h, scale
}

// Work bounds (#312 PR 7 review): every render has a budget.
const (
	// MaxWork bounds a PNG render's rasterizing, in output pixels: the
	// sum of each shape's box (twice for a filled and stroked one) plus
	// four times its stroke's length, eight times each image's drawn box
	// (scaling and rotating costs more per pixel), and each text run's
	// glyph area. About 1–2 s of drawing.
	MaxWork = 128 << 20
	// imageWeight and lengthWeight are the image and stroke-length terms.
	imageWeight  = 8
	lengthWeight = 4
	// MaxSVGBytes bounds an SVG render's size.
	MaxSVGBytes = 32 << 20
	// maxDashes bounds the dashes one shape is cut into; past it the
	// shape is stroked solid.
	maxDashes = 10_000
)

// Result is a render: its bytes, and whether a bound left part of the
// board undrawn (a note on the render says so too).
type Result struct {
	Data    []byte
	Partial bool
}

// partialNote is written on a render a bound cut short.
const partialNote = "Part of this board isn't drawn: it is larger than one render draws."

// SVG draws a scene as an SVG document, its longer side at most maxSide
// pixels (MaxSide if 0). Each image is decoded, written back as PNG data
// once and placed by reference; any other file draws a placeholder. It
// stops at MaxSVGBytes, or with ctx's error if ctx ends first.
func SVG(ctx context.Context, s Scene, maxSide int) (Result, error) {
	d := geometryOf(s.Elements, s.Frame)
	w, h, _ := d.size(maxSide)
	var b, defs bytes.Buffer
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="%d" viewBox="%s %s %s %s">`, w, h, num(d.MinX), num(d.MinY), num(d.MaxX-d.MinX), num(d.MaxY-d.MinY))
	fmt.Fprintf(&b, `<rect x="%s" y="%s" width="%s" height="%s" fill="#ffffff"/>`, num(d.MinX), num(d.MinY), num(d.MaxX-d.MinX), num(d.MaxY-d.MinY))
	images := newImages(s.Files)
	placed := map[string]string{} // fileId → the id of its <image> in <defs>
	partial := false
	for _, it := range d.Items {
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		if b.Len()+defs.Len() > MaxSVGBytes {
			partial = true
			break
		}
		switch {
		case it.Shape != nil:
			svgShape(&b, it.Shape)
		case it.Text != nil:
			svgText(&b, it.Text)
		case it.Picture != nil:
			p := it.Picture
			if p.W <= 0 || p.H <= 0 {
				continue
			}
			ref, ok := placed[p.FileID]
			if !ok {
				if data := images.svgPNG(p.FileID); data != nil {
					ref = "i" + strconv.Itoa(len(placed))
					fmt.Fprintf(&defs, `<image id="%s" width="1" height="1" preserveAspectRatio="none" href="data:image/png;base64,%s"/>`, ref, base64.StdEncoding.EncodeToString(data))
				}
				placed[p.FileID] = ref
			}
			if ref != "" {
				fmt.Fprintf(&b, `<use href="#%s" opacity="%s" transform="rotate(%s %s %s) translate(%s %s) scale(%s %s)"/>`,
					ref, num(p.Opacity), num(p.Angle*180/math.Pi), num(p.X+p.W/2), num(p.Y+p.H/2), num(p.X), num(p.Y), num(p.W), num(p.H))
				continue
			}
			for _, sh := range placeholder(p) {
				svgShape(&b, sh)
			}
		}
	}
	if partial {
		svgText(&b, noteRun(d, 1))
	}
	if defs.Len() > 0 {
		b.WriteString("<defs>")
		b.Write(defs.Bytes())
		b.WriteString("</defs>")
	}
	b.WriteString("</svg>\n")
	return Result{Data: b.Bytes(), Partial: partial}, nil
}

// noteRun is the partial-render note, at the drawing's top left, sized
// for the output's scale.
func noteRun(d drawing, scale float64) *textRun {
	size := 14 / scale
	return &textRun{X: d.MinX + 4/scale, Y: d.MinY + size, Size: size, Text: partialNote, Color: rgba{0xc6, 0x28, 0x28, 0xff}, Align: "start"}
}

func svgText(b *bytes.Buffer, t *textRun) {
	fmt.Fprintf(b, `<text x="%s" y="%s" font-family="Go, sans-serif" font-size="%s" fill="%s" fill-opacity="%s" text-anchor="%s" xml:space="preserve"`,
		num(t.X), num(t.Y), num(t.Size), hex(t.Color), opacity(t.Color.A), t.Align)
	if t.Angle != 0 {
		fmt.Fprintf(b, ` transform="rotate(%s %s %s)"`, num(t.Angle*180/math.Pi), num(t.CX), num(t.CY))
	}
	b.WriteString(">")
	_ = xml.EscapeText(b, []byte(t.Text))
	b.WriteString("</text>")
}

func svgShape(b *bytes.Buffer, s *shape) {
	if len(s.Path) == 0 {
		return
	}
	b.WriteString(`<path d="`)
	for _, sg := range s.Path {
		switch sg.Op {
		case 'M', 'L':
			fmt.Fprintf(b, "%c%s %s ", sg.Op, num(sg.P.X), num(sg.P.Y))
		case 'C':
			fmt.Fprintf(b, "C%s %s %s %s %s %s ", num(sg.C.X), num(sg.C.Y), num(sg.D.X), num(sg.D.Y), num(sg.P.X), num(sg.P.Y))
		}
	}
	if s.Closed {
		b.WriteString("Z")
	}
	b.WriteString(`"`)
	if s.Fill.A > 0 {
		fmt.Fprintf(b, ` fill="%s" fill-opacity="%s"`, hex(s.Fill), opacity(s.Fill.A))
	} else {
		b.WriteString(` fill="none"`)
	}
	if s.Stroke.A > 0 {
		fmt.Fprintf(b, ` stroke="%s" stroke-opacity="%s" stroke-width="%s" stroke-linecap="round" stroke-linejoin="round"`, hex(s.Stroke), opacity(s.Stroke.A), num(s.StrokeWidth))
		if len(s.Dash) > 0 {
			parts := make([]string, len(s.Dash))
			for i, v := range s.Dash {
				parts[i] = num(v)
			}
			fmt.Fprintf(b, ` stroke-dasharray="%s"`, strings.Join(parts, " "))
		}
	}
	b.WriteString("/>")
}

// placeholder is a missing or refused image: a grey box with a cross.
func placeholder(p *picture) []*shape {
	cx, cy := p.X+p.W/2, p.Y+p.H/2
	r := func(x, y float64) point { return rotate(point{x, y}, cx, cy, p.Angle) }
	grey := rgba{0x99, 0x99, 0x99, uint8(255 * p.Opacity)}
	box := &shape{Path: []segment{{Op: 'M', P: r(p.X, p.Y)}, {Op: 'L', P: r(p.X+p.W, p.Y)}, {Op: 'L', P: r(p.X+p.W, p.Y+p.H)}, {Op: 'L', P: r(p.X, p.Y+p.H)}},
		Closed: true, Fill: rgba{0xee, 0xee, 0xee, uint8(255 * p.Opacity)}, Stroke: grey, StrokeWidth: 1}
	cross := &shape{Path: []segment{{Op: 'M', P: r(p.X, p.Y)}, {Op: 'L', P: r(p.X+p.W, p.Y+p.H)}, {Op: 'M', P: r(p.X+p.W, p.Y)}, {Op: 'L', P: r(p.X, p.Y+p.H)}},
		Stroke: grey, StrokeWidth: 1}
	return []*shape{box, cross}
}

// PNG draws a scene as a PNG, its longer side at most maxSide pixels
// (MaxSide if 0), on white. It stops drawing at MaxWork, or with ctx's
// error if ctx ends first.
func PNG(ctx context.Context, s Scene, maxSide int) (Result, error) {
	d := geometryOf(s.Elements, s.Frame)
	w, h, scale := d.size(maxSide)
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := range img.Pix {
		img.Pix[i] = 0xff
	}
	work := 0
	// spend takes cost from the budget; false once it's spent.
	spend := func(cost int) bool {
		if work+cost > MaxWork {
			return false
		}
		work += cost
		return true
	}
	// px is a scene point in output pixels.
	px := func(p point) (float64, float64) { return (p.X - d.MinX) * scale, (p.Y - d.MinY) * scale }
	draw := func(sh *shape) bool {
		if len(sh.Path) == 0 {
			return true
		}
		// Each shape rasterizes within its own box: the rasterizer's work
		// is the box's area, which the budget counts.
		width := math.Max(sh.StrokeWidth*scale, 0.75)
		minX, minY, maxX, maxY := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
		length := 0.0
		var lx, ly float64
		for i, sg := range sh.Path {
			ps := []point{sg.P}
			if sg.Op == 'C' {
				ps = []point{sg.C, sg.D, sg.P}
			}
			for _, p := range ps {
				x, y := px(p)
				if i > 0 && sg.Op != 'M' {
					length += math.Hypot(x-lx, y-ly)
				}
				lx, ly = x, y
				minX, minY, maxX, maxY = math.Min(minX, x), math.Min(minY, y), math.Max(maxX, x), math.Max(maxY, y)
			}
		}
		pad := width + 2
		box := image.Rect(int(math.Floor(math.Max(minX-pad, -1))), int(math.Floor(math.Max(minY-pad, -1))),
			int(math.Ceil(math.Min(maxX+pad, float64(w+1)))), int(math.Ceil(math.Min(maxY+pad, float64(h+1))))).Intersect(img.Bounds())
		if box.Empty() {
			return true
		}
		passes := 0
		if sh.Fill.A > 0 && sh.Closed {
			passes++
		}
		if sh.Stroke.A > 0 {
			passes++
		}
		cost := passes * box.Dx() * box.Dy()
		if sh.Stroke.A > 0 {
			cost += int(math.Min(length*lengthWeight, float64(MaxWork)+1))
		}
		if !spend(cost) {
			return false
		}
		dst := img.SubImage(box).(*image.RGBA)
		bw, bh := box.Dx(), box.Dy()
		tr := func(p point) fixed.Point26_6 {
			x, y := px(p)
			// Points far outside the box are pulled in: the rasterizer's
			// fixed-point coordinates must not overflow.
			x = math.Max(-1e6, math.Min(1e6, x-float64(box.Min.X)))
			y = math.Max(-1e6, math.Min(1e6, y-float64(box.Min.Y)))
			return fixed.Point26_6{X: fixed.Int26_6(x * 64), Y: fixed.Int26_6(y * 64)}
		}
		trace := func(a rasterx.Adder) {
			var last fixed.Point26_6
			for i, sg := range sh.Path {
				switch sg.Op {
				case 'M':
					if i > 0 {
						a.Stop(false) // a path of several pieces: end the last one
					}
					last = tr(sg.P)
					a.Start(last)
				case 'L':
					// A point within half a pixel of the last one drawn adds
					// nothing visible but work; the path's last point is kept.
					p := tr(sg.P)
					if near(p, last) && i+1 < len(sh.Path) && sh.Path[i+1].Op == 'L' {
						continue
					}
					last = p
					a.Line(p)
				case 'C':
					last = tr(sg.P)
					a.CubeBezier(tr(sg.C), tr(sg.D), last)
				}
			}
			a.Stop(sh.Closed)
		}
		scanner := rasterx.NewScannerGV(bw, bh, dst, dst.Bounds())
		if sh.Fill.A > 0 && sh.Closed {
			filler := rasterx.NewFiller(bw, bh, scanner)
			filler.SetColor(nrgba(sh.Fill))
			trace(filler)
			filler.Draw()
			filler.Clear()
		}
		if sh.Stroke.A == 0 {
			return true
		}
		sw := fixed.Int26_6(width * 64)
		dash := 0.0
		dashes := make([]float64, len(sh.Dash))
		for i, v := range sh.Dash {
			dashes[i] = math.Max(v*scale, 1)
			dash += dashes[i]
		}
		if len(dashes) > 0 && length/dash*float64(len(dashes)) <= maxDashes {
			dasher := rasterx.NewDasher(bw, bh, scanner)
			dasher.SetStroke(sw, 4*64, rasterx.RoundCap, rasterx.RoundCap, rasterx.RoundGap, rasterx.Round, dashes, 0)
			dasher.SetColor(nrgba(sh.Stroke))
			trace(dasher)
			dasher.Draw()
			return true
		}
		// Solid: no dashes, or more than maxDashes of them.
		stroker := rasterx.NewStroker(bw, bh, scanner)
		stroker.SetStroke(sw, 4*64, rasterx.RoundCap, rasterx.RoundCap, rasterx.RoundGap, rasterx.Round)
		stroker.SetColor(nrgba(sh.Stroke))
		trace(stroker)
		stroker.Draw()
		return true
	}
	images := newImages(s.Files)
	partial := false
items:
	for _, it := range d.Items {
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		switch {
		case it.Shape != nil:
			if !draw(it.Shape) {
				partial = true
				break items
			}
		case it.Text != nil:
			cost, visible := textCost(it.Text, d, scale, w, h)
			if !visible {
				continue
			}
			if !spend(cost) {
				partial = true
				break items
			}
			drawText(img, it.Text, d, scale)
		case it.Picture != nil:
			p := it.Picture
			if p.W <= 0 || p.H <= 0 {
				continue
			}
			if src := images.decode(p.FileID); src != nil {
				box := pictureBox(p, d, scale).Intersect(img.Bounds())
				if box.Empty() {
					continue
				}
				if !spend(imageWeight * box.Dx() * box.Dy()) {
					partial = true
					break items
				}
				drawPicture(img, src, p, d, scale)
				continue
			}
			for _, sh := range placeholder(p) {
				if !draw(sh) {
					partial = true
					break items
				}
			}
		}
	}
	if partial {
		drawText(img, noteRun(d, scale), d, scale)
	}
	var out bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&out, img); err != nil {
		return Result{}, err
	}
	return Result{Data: out.Bytes(), Partial: partial}, nil
}

// pictureBox is an image's drawn box in output pixels, rotation included.
func pictureBox(p *picture, d drawing, scale float64) image.Rectangle {
	cx, cy := p.X+p.W/2, p.Y+p.H/2
	minX, minY, maxX, maxY := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
	for _, c := range []point{{p.X, p.Y}, {p.X + p.W, p.Y}, {p.X, p.Y + p.H}, {p.X + p.W, p.Y + p.H}} {
		r := rotate(c, cx, cy, p.Angle)
		x, y := (r.X-d.MinX)*scale, (r.Y-d.MinY)*scale
		minX, minY, maxX, maxY = math.Min(minX, x), math.Min(minY, y), math.Max(maxX, x), math.Max(maxY, y)
	}
	clampPx := func(v float64) int { return int(math.Max(-1, math.Min(1e7, v))) }
	return image.Rect(clampPx(math.Floor(minX)), clampPx(math.Floor(minY)), clampPx(math.Ceil(maxX)), clampPx(math.Ceil(maxY)))
}

// textCost is a text run's glyph area in output pixels, and whether any of
// it lands on the image.
func textCost(t *textRun, d drawing, scale float64, w, h int) (int, bool) {
	size := t.Size * scale
	if size < 1 {
		return 0, false
	}
	runes := float64(len([]rune(t.Text)))
	start := rotate(point{t.X, t.Y}, t.CX, t.CY, t.Angle)
	x, y := (start.X-d.MinX)*scale, (start.Y-d.MinY)*scale
	span := runes * size * 0.7
	switch t.Align {
	case "middle":
		x -= span / 2
	case "end":
		x -= span
	}
	if x > float64(w) || x+span < 0 || y-size > float64(h) || y+size*0.3 < 0 {
		return 0, false
	}
	return int(math.Min(runes*size*size*0.7, float64(MaxWork)+1)), true
}

func drawPicture(dst *image.RGBA, src image.Image, p *picture, d drawing, scale float64) {
	b := src.Bounds()
	if b.Dx() == 0 || b.Dy() == 0 {
		return
	}
	// Source pixels to output pixels: scale into the box, rotate about its
	// centre, then place in the output.
	sx, sy := p.W*scale/float64(b.Dx()), p.H*scale/float64(b.Dy())
	cx, cy := (p.X+p.W/2-d.MinX)*scale, (p.Y+p.H/2-d.MinY)*scale
	sn, cs := math.Sincos(p.Angle)
	hw, hh := float64(b.Dx())/2, float64(b.Dy())/2
	m := f64.Aff3{
		cs * sx, -sn * sy, cx - cs*sx*(hw+float64(b.Min.X)) + sn*sy*(hh+float64(b.Min.Y)),
		sn * sx, cs * sy, cy - sn*sx*(hw+float64(b.Min.X)) - cs*sy*(hh+float64(b.Min.Y)),
	}
	opts := &xdraw.Options{SrcMask: image.NewUniform(color.Alpha{A: uint8(255 * p.Opacity)})}
	xdraw.ApproxBiLinear.Transform(dst, m, src, b, xdraw.Over, opts)
}

var (
	fontOnce sync.Once
	goFont   *opentype.Font
	facesMu  sync.Mutex
	faces    = map[int]font.Face{}
)

// face is the Go font at a size, in quarter pixels, cached.
func face(px float64) font.Face {
	fontOnce.Do(func() { goFont, _ = opentype.Parse(goregular.TTF) })
	if goFont == nil {
		return nil
	}
	key := int(math.Round(px * 4))
	facesMu.Lock()
	defer facesMu.Unlock()
	if f, ok := faces[key]; ok {
		return f
	}
	if len(faces) > 256 {
		faces = map[int]font.Face{}
	}
	f, err := opentype.NewFace(goFont, &opentype.FaceOptions{Size: float64(key) / 4, DPI: 72, Hinting: font.HintingNone})
	if err != nil {
		return nil
	}
	faces[key] = f
	return f
}

// drawText draws a line of text level at its (rotated) baseline position.
func drawText(dst *image.RGBA, t *textRun, d drawing, scale float64) {
	px := t.Size * scale
	if px < 1 {
		return
	}
	f := face(math.Min(px, 2000))
	if f == nil {
		return
	}
	facesMu.Lock()
	defer facesMu.Unlock()
	dr := &font.Drawer{Dst: dst, Src: image.NewUniform(nrgba(t.Color)), Face: f}
	start := rotate(point{t.X, t.Y}, t.CX, t.CY, t.Angle)
	x := (start.X - d.MinX) * scale
	switch t.Align {
	case "middle":
		x -= float64(dr.MeasureString(t.Text)) / 64 / 2
	case "end":
		x -= float64(dr.MeasureString(t.Text)) / 64
	}
	dr.Dot = fixed.Point26_6{X: fixed.Int26_6(x * 64), Y: fixed.Int26_6((start.Y - d.MinY) * scale * 64)}
	dr.DrawString(t.Text)
}

// near reports whether two points are within half a pixel.
func near(a, b fixed.Point26_6) bool {
	dx, dy := a.X-b.X, a.Y-b.Y
	return dx > -32 && dx < 32 && dy > -32 && dy < 32
}

func nrgba(c rgba) color.NRGBA { return color.NRGBA{c.R, c.G, c.B, c.A} }

func hex(c rgba) string { return fmt.Sprintf("#%02x%02x%02x", c.R, c.G, c.B) }

func opacity(a uint8) string { return num(float64(a) / 255) }

// num writes a coordinate with at most two decimals, within ±1e9.
func num(v float64) string {
	if !finite(v) {
		return "0"
	}
	v = math.Max(-1e9, math.Min(1e9, v))
	return strconv.FormatFloat(math.Round(v*100)/100, 'f', -1, 64)
}
