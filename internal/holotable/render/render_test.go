package render

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"flag"
	"image"
	"image/color"
	"image/png"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

var update = flag.Bool("update", false, "rewrite the golden SVGs")

// recorded reads the elements the real Excalidraw made in the browser test
// (#312 PR 6, bin/holotable-browser-test --record).
func recorded(t *testing.T) map[string][]byte {
	t.Helper()
	raw, err := os.ReadFile("../board/testdata/excalidraw-elements.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct{ Elements []json.RawMessage }
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	out := map[string][]byte{}
	for _, e := range f.Elements {
		var head struct {
			Type        string
			ContainerID *string
		}
		_ = json.Unmarshal(e, &head)
		key := head.Type
		if head.ContainerID != nil {
			key = "label" // a label the page drew (#419), not the free text
		}
		if _, ok := out[key]; !ok {
			out[key] = e
		}
	}
	return out
}

func decodePNG(t *testing.T, b []byte) image.Image {
	t.Helper()
	img, err := png.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	return img
}

func dark(c color.Color) bool {
	r, g, b, _ := c.RGBA()
	return r+g+b < 3*0xc000
}

// ink is the bounding box of non-white pixels.
func ink(img image.Image) image.Rectangle {
	var box image.Rectangle
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			if r, g, bl, _ := img.At(x, y).RGBA(); r < 0xf000 || g < 0xf000 || bl < 0xf000 {
				box = box.Union(image.Rect(x, y, x+1, y+1))
			}
		}
	}
	return box
}

func testPNG(w, h int, c color.Color) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, c)
		}
	}
	var b bytes.Buffer
	_ = png.Encode(&b, img)
	return b.Bytes()
}

// Acceptance 2: the freehand stroke drawn with the real Excalidraw in the
// browser test renders with its pixels where the stroke was: every
// recorded point has ink within a pixel of it.
func TestFreehandStrokeRendersWhereItWasDrawn(t *testing.T) {
	stroke := recorded(t)["freedraw"]
	var e struct {
		X, Y   float64
		Points [][2]float64
	}
	if err := json.Unmarshal(stroke, &e); err != nil || len(e.Points) < 20 {
		t.Fatalf("the recorded stroke: %d points, %v", len(e.Points), err)
	}
	img := decodePNG(t, mustPNG(t, Scene{Elements: [][]byte{stroke}}, 0))
	d := geometry([][]byte{stroke})
	for i, p := range e.Points {
		x, y := int(math.Round(e.X+p[0]-d.MinX)), int(math.Round(e.Y+p[1]-d.MinY))
		found := false
		for dy := -1; dy <= 1 && !found; dy++ {
			for dx := -1; dx <= 1 && !found; dx++ {
				found = dark(img.At(x+dx, y+dy))
			}
		}
		if !found {
			t.Fatalf("point %d (%v) has no ink at (%d, %d)", i, p, x, y)
		}
	}
	// And nothing away from it: every pixel more than 4 px from the stroke's
	// polyline is white, so a filled box or a different curve fails.
	var pts []point
	for _, p := range e.Points {
		pts = append(pts, point{e.X + p[0] - d.MinX, e.Y + p[1] - d.MinY})
	}
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			if distance(point{float64(x) + 0.5, float64(y) + 0.5}, pts) > 4 && dark(img.At(x, y)) {
				t.Fatalf("ink at (%d, %d), more than 4 px from the stroke", x, y)
			}
		}
	}
	// And the ink stays within the stroke's box.
	if box, want := ink(img), image.Rect(padding-4, padding-4, int(d.MaxX-d.MinX)-padding+4, int(d.MaxY-d.MinY)-padding+4); !box.In(want) {
		t.Fatalf("ink %v outside the stroke's box %v", box, want)
	}
}

// distance is a point's distance to a polyline.
func distance(p point, line []point) float64 {
	best := math.Inf(1)
	for i := 1; i < len(line); i++ {
		a, b := line[i-1], line[i]
		dx, dy := b.X-a.X, b.Y-a.Y
		k := 0.0
		if l := dx*dx + dy*dy; l > 0 {
			k = math.Max(0, math.Min(1, ((p.X-a.X)*dx+(p.Y-a.Y)*dy)/l))
		}
		best = math.Min(best, math.Hypot(p.X-a.X-k*dx, p.Y-a.Y-k*dy))
	}
	return best
}

func mustPNG(t *testing.T, s Scene, side int) []byte {
	t.Helper()
	r, err := PNG(context.Background(), s, side)
	if err != nil {
		t.Fatal(err)
	}
	return r.Data
}

func mustSVG(t *testing.T, s Scene, side int) []byte {
	t.Helper()
	r, err := SVG(context.Background(), s, side)
	if err != nil {
		t.Fatal(err)
	}
	return r.Data
}

// A golden SVG per element type, from the recorded elements (and a
// synthetic frame), and the PNG keeps to the SVG's box: both come from
// one geometry, the PNG has the SVG's size, and its ink sits inside the
// SVG's viewBox, reaching its padding on every side. (Nothing here
// rasterizes the SVG itself.)
func TestGoldenSVGAndBoundsPerType(t *testing.T) {
	els := recorded(t)
	els["frame"] = []byte(`{"id":"f1","type":"frame","x":10,"y":20,"width":200,"height":120,"name":"Plan"}`)
	files := map[string][]byte{}
	var img struct{ FileID string }
	_ = json.Unmarshal(els["image"], &img)
	files[img.FileID] = testPNG(24, 16, color.RGBA{0x20, 0x60, 0xa0, 0xff})
	for _, typ := range []string{"rectangle", "diamond", "ellipse", "arrow", "line", "freedraw", "text", "image", "frame"} {
		t.Run(typ, func(t *testing.T) {
			s := Scene{Elements: [][]byte{els[typ]}, Files: files}
			svg := mustSVG(t, s, 0)
			golden := filepath.Join("testdata", "golden", typ+".svg")
			if *update {
				_ = os.MkdirAll(filepath.Dir(golden), 0o755)
				if err := os.WriteFile(golden, svg, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(svg, want) {
				t.Fatalf("%s differs from its golden SVG (go test -run TestGoldenSVGAndBoundsPerType ./internal/holotable/render -update):\n%s", typ, svg)
			}
			wellFormed(t, svg)
			d := geometry(s.Elements)
			w, h, _ := d.size(0)
			pic := decodePNG(t, mustPNG(t, s, 0))
			if pic.Bounds().Dx() != w || pic.Bounds().Dy() != h {
				t.Fatalf("PNG %v, SVG %dx%d", pic.Bounds(), w, h)
			}
			box := ink(pic)
			if box.Empty() {
				t.Fatal("no ink")
			}
			// Ink reaches into the padding by at most the stroke, and comes
			// within the padding plus a stroke of every side it fills.
			slack := 6
			if box.Min.X < padding-slack || box.Min.Y < padding-slack || box.Max.X > w-padding+slack || box.Max.Y > h-padding+slack {
				t.Fatalf("ink %v outside the drawn box (%dx%d, padding %d)", box, w, h, padding)
			}
			if typ != "text" && typ != "frame" && (box.Min.X > padding+slack || box.Min.Y > padding+slack || box.Max.X < w-padding-slack || box.Max.Y < h-padding-slack) {
				t.Fatalf("ink %v doesn't fill the drawn box (%dx%d, padding %d)", box, w, h, padding)
			}
		})
	}
}

// wellFormed parses an SVG as XML to its end.
func wellFormed(t *testing.T, svg []byte) {
	t.Helper()
	dec := xml.NewDecoder(bytes.NewReader(svg))
	for {
		_, err := dec.Token()
		if err == io.EOF {
			return
		}
		if err != nil {
			t.Fatalf("SVG isn't well formed: %v\n%s", err, svg)
		}
	}
}

// Hostile text is escaped and hostile colours replaced: nothing from a
// scene reaches the SVG as markup or as an attribute value.
func TestHostileTextAndColours(t *testing.T) {
	hostile := []byte(`{"id":"h","type":"text","x":0,"y":0,"width":300,"height":40,"fontSize":20,
		"text":"</text><script>alert(1)</script><img src=x onerror=alert(2)> & \"q\" ']]>\u0000\u0007",
		"strokeColor":"red;}<script>","textAlign":"center\" onload=\"x"}`)
	shape := []byte(`{"id":"s","type":"rectangle","x":0,"y":60,"width":50,"height":50,
		"strokeColor":"url(javascript:alert(1))","backgroundColor":"#123\" onload=\"x","strokeStyle":"dashed\"/><script>"}`)
	svg := mustSVG(t, Scene{Elements: [][]byte{hostile, shape}}, 0)
	wellFormed(t, svg)
	// Outside the text's escaped content, nothing of the scene's strings.
	markup := regexp.MustCompile(`(?s)>[^<]*</text>`).ReplaceAll(svg, []byte("></text>"))
	for _, bad := range []string{"<script", "<img", "onerror", "onload", "javascript", "url(", "red;"} {
		if bytes.Contains(markup, []byte(bad)) {
			t.Fatalf("%q in the SVG:\n%s", bad, svg)
		}
	}
	if !bytes.Contains(svg, []byte("&lt;/text&gt;&lt;script&gt;")) || !bytes.Contains(svg, []byte(`fill="#1e1e1e"`)) || !bytes.Contains(svg, []byte(`text-anchor="start"`)) {
		t.Fatalf("text not escaped or colour not the default:\n%s", svg)
	}
	if strings.Count(string(svg), "<path") != 1 || !bytes.Contains(svg, []byte(`stroke="#1e1e1e"`)) || !bytes.Contains(svg, []byte(`fill="none"`)) {
		t.Fatalf("the shape's colours:\n%s", svg)
	}
	if _, err := PNG(context.Background(), Scene{Elements: [][]byte{hostile, shape}}, 0); err != nil {
		t.Fatal(err)
	}
}

// Images: raster files draw; a missing file, an SVG, HTML, a PNG claiming
// 100,000 pixels a side and a JPEG of too many scans draw placeholders.
func TestImagesAndPlaceholders(t *testing.T) {
	el := func(id, file string) []byte {
		return []byte(`{"id":"` + id + `","type":"image","x":0,"y":0,"width":40,"height":30,"fileId":"` + file + `"}`)
	}
	blue := color.RGBA{0x10, 0x40, 0xf0, 0xff}
	good := testPNG(40, 30, blue)
	huge := append([]byte(nil), good...)
	// Claim 100,000 × 100,000 in the header (the CRC doesn't matter: the
	// header check refuses it first).
	copy(huge[16:24], []byte{0, 1, 0x86, 0xa0, 0, 1, 0x86, 0xa0})
	scans := append([]byte("\xff\xd8\xff\xe0"), bytes.Repeat([]byte{0xff, 0xda, 0, 2}, maxJPEGScans+1)...)
	files := map[string][]byte{"good": good, "svg": []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`),
		"html": []byte("<html><script>alert(1)</script>"), "huge": huge, "scans": scans}
	pic := decodePNG(t, mustPNG(t, Scene{Elements: [][]byte{el("i", "good")}, Files: files}, 0))
	if r, g, b, _ := pic.At(padding+20, padding+15).RGBA(); r>>8 != 0x10 || g>>8 != 0x40 || b>>8 != 0xf0 {
		t.Fatalf("the image's pixel: %x %x %x", r>>8, g>>8, b>>8)
	}
	if svg := mustSVG(t, Scene{Elements: [][]byte{el("i", "good")}, Files: files}, 0); !bytes.Contains(svg, []byte(`href="data:image/png;base64,`)) {
		t.Fatalf("no image in the SVG:\n%s", svg)
	}
	for _, file := range []string{"missing", "svg", "html", "huge", "scans"} {
		s := Scene{Elements: [][]byte{el("i", file)}, Files: files}
		svg := mustSVG(t, s, 0)
		if bytes.Contains(svg, []byte("<image")) || bytes.Contains(svg, []byte("script")) || strings.Count(string(svg), "<path") != 2 {
			t.Errorf("%s: not a placeholder:\n%s", file, svg)
		}
		pic := decodePNG(t, mustPNG(t, s, 0))
		if r, g, b, _ := pic.At(padding+20, padding+8).RGBA(); r>>8 != 0xee || g>>8 != 0xee || b>>8 != 0xee {
			t.Errorf("%s: the placeholder's pixel: %x %x %x", file, r>>8, g>>8, b>>8)
		}
	}
}

// The render's bounds: the PNG's longer side is at most 4,096 pixels (or
// the asked size), a scene at the coordinate bounds still renders, the
// text budget holds, and a board at the store's bounds renders in time.
func TestRenderBounds(t *testing.T) {
	far := []byte(`{"id":"a","type":"rectangle","x":-1000000,"y":-1000000,"width":100000,"height":100000}`)
	far2 := []byte(`{"id":"b","type":"ellipse","x":900000,"y":900000,"width":100000,"height":100000}`)
	for _, side := range []int{0, 1000, 99999} {
		pic := decodePNG(t, mustPNG(t, Scene{Elements: [][]byte{far, far2}}, side))
		want := MaxSide
		if side == 1000 {
			want = 1000
		}
		if b := pic.Bounds(); max(b.Dx(), b.Dy()) != want {
			t.Fatalf("side %d: %v", side, b)
		}
	}
	// Text past the budget is left out.
	long := strings.Repeat("x", 1000)
	var many [][]byte
	for i := 0; i < MaxTextRunes/1000+50; i++ {
		raw, _ := json.Marshal(map[string]any{"id": "t" + string(rune('a'+i%26)) + strings.Repeat("0", i/26), "type": "text", "x": 0, "y": i * 30, "width": 9000, "height": 25, "text": long})
		many = append(many, raw)
	}
	runes := 0
	for _, it := range geometry(many).Items {
		if it.Text != nil {
			runes += len(it.Text.Text)
		}
	}
	if runes > MaxTextRunes {
		t.Fatalf("%d runes of text drawn, budget %d", runes, MaxTextRunes)
	}
}

// A board at the store's bounds, 8 MiB of freehand strokes at 2,000 points
// each, renders within 5 s. Single-goroutine and timed, so it skips under
// the race detector and runs in bin/ci's plain-build step.
func TestBoardAtTheBoundsRendersInTime(t *testing.T) {
	if raceEnabled {
		t.Skip("timed: run on a plain build by bin/ci's plain step")
	}
	var pts strings.Builder
	pts.WriteString("[")
	for i := 0; i < 2000; i++ {
		if i > 0 {
			pts.WriteString(",")
		}
		pts.WriteString("[" + num(float64(i%400)) + "," + num(float64(i/4)) + "]")
	}
	pts.WriteString("]")
	var board [][]byte
	total := 0
	for i := 0; total < 8<<20; i++ {
		raw := []byte(`{"id":"s` + num(float64(i)) + `","type":"freedraw","x":` + num(float64(i%50*400)) + `,"y":` + num(float64(i/50*500)) + `,"points":` + pts.String() + `}`)
		board = append(board, raw)
		total += len(raw)
	}
	start := time.Now()
	mustPNG(t, Scene{Elements: board}, 0)
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("a board at the bounds (%d strokes) took %v", len(board), took)
	} else {
		t.Logf("a board at the bounds: %d strokes, %d bytes, rendered in %v", len(board), total, took)
	}
}

// The review's boards (#312 PR 7 attacker review): work a board within the
// store's bounds can ask for stops at the render's budget, with a note,
// instead of holding the render slot for minutes. Each renders within a
// few seconds. Timed, so it skips under the race detector and runs in
// bin/ci's plain step.
func TestCostlyBoardsStopAtTheBudget(t *testing.T) {
	if raceEnabled {
		t.Skip("timed: run on a plain build by bin/ci's plain step")
	}
	var full, dotted, pictures [][]byte
	for i := 0; i < 10_000; i++ {
		full = append(full, []byte(`{"id":"r`+strconv.Itoa(i)+`","type":"rectangle","x":0,"y":0,"width":4000,"height":4000,"strokeStyle":"dashed","backgroundColor":"#ff0000"}`))
		pictures = append(pictures, []byte(`{"id":"p`+strconv.Itoa(i)+`","type":"image","x":0,"y":0,"width":4000,"height":4000,"angle":0.3,"fileId":"one"}`))
	}
	var zig strings.Builder
	for i := 0; i < 2000; i++ {
		if i > 0 {
			zig.WriteString(",")
		}
		y := 1000000
		if i%2 == 1 {
			y = -1000000
		}
		zig.WriteString("[" + strconv.Itoa(i*500) + "," + strconv.Itoa(y) + "]")
	}
	for i := 0; i < 300; i++ {
		dotted = append(dotted, []byte(`{"id":"z`+strconv.Itoa(i)+`","type":"line","x":0,"y":0,"strokeStyle":"dotted","strokeWidth":0.1,"points":[`+zig.String()+`]}`))
	}
	onePixel := testPNG(1, 1, color.RGBA{0, 0, 0, 0xff})
	big := []byte(`{"id":"w","type":"text","x":0,"y":0,"width":900000,"height":1000,"fontSize":1000,"text":"` + strings.Repeat("W", 1000) + `"}`)
	for name, s := range map[string]Scene{
		"10,000 full-canvas dashed rectangles": {Elements: full},
		"300 dotted zigzags":                   {Elements: dotted},
		"10,000 rotated 1-pixel images":        {Elements: pictures, Files: map[string][]byte{"one": onePixel}},
		"200 runs of large text":               {Elements: repeat(big, 200)},
	} {
		start := time.Now()
		r, err := PNG(context.Background(), s, 0)
		took := time.Since(start)
		if err != nil || took > 10*time.Second {
			t.Errorf("%s: %v in %v", name, err, took)
		}
		t.Logf("%s: %v, partial %v", name, took, r.Partial)
		start = time.Now()
		if _, err := SVG(context.Background(), s, 0); err != nil || time.Since(start) > 10*time.Second {
			t.Errorf("%s as SVG: %v in %v", name, err, time.Since(start))
		}
	}
	// A cancelled render stops.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := PNG(ctx, Scene{Elements: full}, 0); err == nil {
		t.Error("a cancelled render finished")
	}
}

func repeat(e []byte, n int) [][]byte {
	out := make([][]byte, n)
	for i := range out {
		out[i] = []byte(strings.Replace(string(e), `"id":"w"`, `"id":"w`+strconv.Itoa(i)+`"`, 1))
	}
	return out
}

// A board past the budget says so: the render is marked partial and
// carries the note.
func TestPartialRenderSaysSo(t *testing.T) {
	var full [][]byte
	for i := 0; i < 40; i++ {
		full = append(full, []byte(`{"id":"r`+strconv.Itoa(i)+`","type":"rectangle","x":0,"y":0,"width":4000,"height":4000,"backgroundColor":"#ff0000"}`))
	}
	r, err := PNG(context.Background(), Scene{Elements: full}, 0)
	if err != nil || !r.Partial {
		t.Fatalf("a board past the budget: partial %v, %v", r.Partial, err)
	}
	if r, _ := PNG(context.Background(), Scene{Elements: full[:2]}, 0); r.Partial {
		t.Fatal("a small board marked partial")
	}
}

// Lines, arrows and strokes rotate about their points' centre, as
// Excalidraw's do: a line drawn leftwards, turned half a turn, lies where
// Excalidraw draws it.
func TestLinearElementsRotateAboutTheirPoints(t *testing.T) {
	d := geometry([][]byte{[]byte(`{"id":"l","type":"line","x":200,"y":0,"width":100,"height":0,"angle":3.141592653589793,"points":[[0,0],[-100,0]]}`)})
	sh := d.Items[0].Shape
	xs := []float64{sh.Path[0].P.X, sh.Path[1].P.X}
	if math.Abs(math.Min(xs[0], xs[1])-100) > 0.01 || math.Abs(math.Max(xs[0], xs[1])-200) > 0.01 {
		t.Fatalf("the line lies at x %v, want 100..200", xs)
	}
}
