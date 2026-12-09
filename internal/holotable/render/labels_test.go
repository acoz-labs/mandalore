package render

import (
	"bytes"
	"encoding/json"
	"image"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Labels (#419): a text inside a shape or on an arrow is drawn right after
// its container and placed in it, as Excalidraw draws it. Each scene has a
// golden SVG (go test -run TestLabelGoldens ./internal/holotable/render
// -update), and its PNG is checked for ink where the label must be.
const (
	filledShape = `{"id":"shape-e","type":"ellipse","x":0,"y":0,"width":160,"height":80,"index":"a2","backgroundColor":"#a5d8ff","fillStyle":"solid","boundElements":[{"id":"label-b","type":"text"}]}`
	listedLabel = `{"id":"label-b","type":"text","containerId":"shape-e","text":"word","fontFamily":5,"fontSize":20,"textAlign":"center","verticalAlign":"middle","x":40.13,"y":27.72,"width":79.6,"height":25,"index":"a0"}`
	orphanLabel = `{"id":"label-a","type":"text","containerId":"shape-e","text":"word","fontFamily":5,"fontSize":20,"textAlign":"center","verticalAlign":"middle","x":40.13,"y":27.72,"width":79.6,"height":25,"index":"a1"}`
	arrow       = `{"id":"arrow-1","type":"arrow","x":0,"y":0,"width":300,"height":100,"points":[[0,0],[200,0],[300,100]],"endArrowhead":"triangle","startArrowhead":"dot","index":"a3","boundElements":[{"id":"arrow-label","type":"text"}]}`
	arrowLabel  = `{"id":"arrow-label","type":"text","containerId":"arrow-1","text":"flows","fontSize":20,"textAlign":"center","verticalAlign":"middle","x":-500,"y":-500,"width":50,"height":25,"index":"a0"}`
	freedLabel  = `{"id":"label-c","type":"text","containerId":"gone","text":"loose","fontSize":20,"textAlign":"left","verticalAlign":"top","x":10,"y":200,"width":50,"height":25,"index":"a5"}`
	frameA      = `{"id":"frame-a","type":"frame","x":-20,"y":-20,"width":220,"height":140,"name":"Roots","index":"a4"}`
	inFrameA    = `{"id":"in-a","type":"rectangle","x":0,"y":0,"width":40,"height":30,"frameId":"frame-a","index":"a6"}`
	outside     = `{"id":"out-a","type":"rectangle","x":900,"y":900,"width":40,"height":30,"index":"a7"}`
)

func scene(els ...string) Scene {
	s := Scene{}
	for _, e := range els {
		s.Elements = append(s.Elements, []byte(e))
	}
	return s
}

func golden(t *testing.T, name string, svg []byte) {
	t.Helper()
	path := filepath.Join("testdata", "golden", name+".svg")
	if *update {
		if err := os.WriteFile(path, svg, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(svg, want) {
		t.Fatalf("%s differs from its golden SVG (-update rewrites it):\n%s", name, svg)
	}
	wellFormed(t, svg)
}

// svgTextRun matches the SVG's text runs, in drawing order, with their x and y.
var svgTextRun = regexp.MustCompile(`<text x="([-0-9.]+)" y="([-0-9.]+)"[^>]*>([^<]*)</text>`)

type run struct {
	X, Y float64
	Text string
	At   int // its offset in the SVG
}

func runs(svg []byte) []run {
	var out []run
	for _, m := range svgTextRun.FindAllSubmatchIndex(svg, -1) {
		x, _ := strconv.ParseFloat(string(svg[m[2]:m[3]]), 64)
		y, _ := strconv.ParseFloat(string(svg[m[4]:m[5]]), 64)
		out = append(out, run{X: x, Y: y, Text: string(svg[m[6]:m[7]]), At: m[0]})
	}
	return out
}

// darkNear counts dark pixels in a small square of the PNG around a scene
// point.
func darkNear(t *testing.T, s Scene, x, y float64) int {
	t.Helper()
	d := geometryOf(s.Elements, s.Frame)
	_, _, scale := d.size(0)
	img := decodePNG(t, mustPNG(t, s, 0))
	px, py := int((x-d.MinX)*scale), int((y-d.MinY)*scale)
	n := 0
	for yy := py - 8; yy <= py+8; yy++ {
		for xx := px - 20; xx <= px+20; xx++ {
			if (image.Point{xx, yy}).In(img.Bounds()) && dark(img.At(xx, yy)) {
				n++
			}
		}
	}
	return n
}

func TestLabelGoldens(t *testing.T) {
	t.Run("label indexed before its filled shape", func(t *testing.T) {
		s := scene(listedLabel, filledShape)
		svg := mustSVG(t, s, 0)
		golden(t, "label-in-filled-shape", svg)
		r := runs(svg)
		shape := bytes.Index(svg, []byte(`fill="#a5d8ff"`))
		if len(r) != 1 || r[0].At < shape || r[0].X != 80 {
			t.Fatalf("the label must come after its shape, centred at x 80: %+v (shape at %d)", r, shape)
		}
		if n := darkNear(t, s, 80, 40); n == 0 {
			t.Fatal("the PNG has no ink where the label is: the shape painted over it")
		}
	})
	t.Run("orphan drawn on top of its filled shape", func(t *testing.T) {
		// label-a names the shape, which lists only label-b; both are
		// indexed before it. Both draw on top (the server and page delete
		// such an orphan when a write touches it).
		s := scene(orphanLabel, listedLabel, filledShape)
		svg := mustSVG(t, s, 0)
		golden(t, "label-orphan-on-top", svg)
		shape := bytes.Index(svg, []byte(`fill="#a5d8ff"`))
		r := runs(svg)
		if len(r) != 2 || r[0].At < shape || r[1].At < shape {
			t.Fatalf("both labels must come after the shape: %+v (shape at %d)", r, shape)
		}
		if n := darkNear(t, scene(orphanLabel, filledShape), 80, 40); n == 0 {
			t.Fatal("the PNG has no ink where the orphan is")
		}
	})
	t.Run("arrow label at the midpoint, heads drawn", func(t *testing.T) {
		s := scene(arrowLabel, arrow)
		svg := mustSVG(t, s, 0)
		golden(t, "label-on-arrow", svg)
		// The path is 200 + 141.42 long; half is 170.71, on the first
		// segment at x 170.71, y 0.
		r := runs(svg)
		if len(r) != 1 || r[0].X != 170.71 || r[0].Y < 0 || r[0].Y > 12 {
			t.Fatalf("the arrow's label: %+v", r)
		}
		// The line and both heads: an open chevron for every head type.
		if n := strings.Count(string(svg), "<path"); n != 3 {
			t.Fatalf("an arrow with two heads draws 3 paths, not %d", n)
		}
	})
	t.Run("label whose shape is gone", func(t *testing.T) {
		svg := mustSVG(t, scene(freedLabel), 0)
		golden(t, "label-shape-gone", svg)
		if r := runs(svg); len(r) != 1 || r[0].X != 10 {
			t.Fatalf("a label with no shape draws where it stands: %+v", r)
		}
	})
	t.Run("one frame", func(t *testing.T) {
		s := scene(frameA, inFrameA, outside, filledShape, listedLabel)
		s.Frame = "frame-a"
		svg := mustSVG(t, s, 0)
		golden(t, "frame-only", svg)
		if strings.Contains(string(svg), `x="900"`) || strings.Contains(string(svg), "#a5d8ff") || !strings.Contains(string(svg), ">Roots<") {
			t.Fatalf("a frame's render holds only the frame and what's in it:\n%s", svg)
		}
		if d := geometryOf(s.Elements, s.Frame); d.MaxX > 300 || d.MaxY > 300 {
			t.Fatalf("the frame's render reaches %v, %v", d.MaxX, d.MaxY)
		}
	})
}

// The label Excalidraw drew in the browser test, with its ellipse: drawn
// after the shape and centred in it, where Excalidraw stored it.
func TestRecordedLabel(t *testing.T) {
	els := recorded(t)
	var lbl struct {
		ContainerID string
		X, Width    float64
	}
	_ = json.Unmarshal(els["label"], &lbl)
	var shape []byte
	raw, _ := os.ReadFile("../board/testdata/excalidraw-elements.json")
	var f struct{ Elements []json.RawMessage }
	_ = json.Unmarshal(raw, &f)
	for _, e := range f.Elements {
		var head struct{ ID string }
		_ = json.Unmarshal(e, &head)
		if head.ID == lbl.ContainerID {
			shape = e
		}
	}
	if shape == nil {
		t.Fatal("no recorded container for the recorded label")
	}
	svg := mustSVG(t, Scene{Elements: [][]byte{els["label"], shape}}, 0)
	r := runs(svg)
	if len(r) == 0 || r[0].At < bytes.Index(svg, []byte("<path")) || math.Abs(r[0].X-(lbl.X+lbl.Width/2)) > 1 {
		t.Fatalf("the recorded label: %+v, stored at x %v width %v:\n%s", r, lbl.X, lbl.Width, svg)
	}
}
