package memory

// Built into a v3.8.0 checkout by bin/canvas-removal-fixture, never into
// this tree: it opens the v3.4.0-made puck fixture with v3.8.0's own code
// (its one-canvas step retires the HTML and record blocks and the later
// boards, and archives pucks), adds pucks, boards, record references and
// citations through v3.8.0's own writes, and writes the signet and what it
// made to MANDALORE_CANVAS_OUT, for the 4.0 canvas removal's tests (#441).
// All content is synthetic.

import (
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/holotable/board"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// Two different 1×1 PNGs, one per recorded image element.
const (
	fixturePNGRed  = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8DwHwAFBQIAX8jx0gAAAABJRU5ErkJggg=="
	fixturePNGBlue = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="
)

func TestWriteCanvasFixture(t *testing.T) {
	dir := os.Getenv("MANDALORE_CANVAS_OUT")
	if dir == "" {
		t.Skip("MANDALORE_CANVAS_OUT is unset")
	}
	ids := map[string]string{}
	raw, err := os.ReadFile(filepath.Join("testdata", "v3.4.0-pucks", "ids.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &ids); err != nil {
		t.Fatal(err)
	}
	gz, err := os.Open(filepath.Join("testdata", "v3.4.0-pucks", "signet.db.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	zr, err := gzip.NewReader(gz)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "signet.db")
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, zr); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := OpenServiceDB(path, Authorship{DeviceID: "device-laptop", Actor: "Example", Harness: "test"}, DBOptions{Via: signetdb.ViaMCP})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	typed := s.Typed()
	for _, name := range []string{"garden", "dup", "odd"} {
		nameBounty(t, s, Scope{Kind: "project", ID: name})
	}
	links, err := board.NewLinks("https://mandalore.example")
	if err != nil {
		t.Fatal(err)
	}

	// A board as Excalidraw 0.18.1 made it (the board package's recorded
	// elements: shapes, a bound label, an arrow with its caption, free
	// text, a line, a freedraw and two images), plus a frame holding one
	// rectangle, checked by the server's own checker.
	var rec struct {
		Elements []map[string]any `json:"elements"`
	}
	raw, err = os.ReadFile(filepath.Join("..", "holotable", "board", "testdata", "excalidraw-elements.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}
	frame := map[string]any{"id": "fixtureFrame0000000001", "type": "frame", "x": 0, "y": 0, "width": 900, "height": 700, "name": "Beds",
		"angle": 0, "strokeColor": "#bbb", "backgroundColor": "transparent", "fillStyle": "solid", "strokeWidth": 2, "strokeStyle": "solid",
		"roughness": 0, "opacity": 100, "groupIds": []any{}, "frameId": nil, "index": "a0", "roundness": nil, "seed": 1, "version": 1,
		"versionNonce": 1, "isDeleted": false, "boundElements": nil, "updated": 1796790719000, "link": nil, "locked": false}
	elements := append([]map[string]any{frame}, rec.Elements...)
	files := map[string]string{}
	pngs := []string{fixturePNGRed, fixturePNGBlue}
	for _, el := range elements {
		if el["type"] == "rectangle" && el["frameId"] == nil && ids["element:framed"] == "" {
			el["frameId"] = frame["id"]
			ids["element:framed"] = el["id"].(string)
		}
		if el["type"] == "image" {
			files[el["fileId"].(string)] = pngs[len(files)%2]
		}
	}
	ids["element:frame"] = frame["id"].(string)
	scene := func(els []map[string]any) BlockWrite {
		b := BlockWrite{Type: "board", Elements: els}
		for _, el := range els {
			j, _ := json.Marshal(el)
			e, err := board.Check(j, links)
			if err != nil {
				t.Fatalf("board element %v: %v", el["id"], err)
			}
			b.Board = append(b.Board, BoardElement{ID: e.ID, Version: e.Version, Nonce: e.Nonce, IsDeleted: e.IsDeleted, FileID: e.FileID, JSON: string(e.JSON), Normalized: e.Normalized, FontFilled: e.FontFilled})
		}
		return b
	}

	url := "https://example.com/board-source"
	text := "Synthetic board source about espaliered pears."
	c, err := typed.SaveChaincodeIdempotent("fixture38-chc-board", ChaincodeWrite{Request: map[string]string{"url": url}, Kind: "page", Title: "Pear espalier",
		Origin: "supplied", URL: &url, MediaType: "text/plain", Content: []byte(text), Text: &text})
	if err != nil {
		t.Fatal(err)
	}
	ids["chaincode:board"] = c.ChaincodeID
	quote := "espaliered pears"

	save := func(key string, w PuckWrite) PuckReceipt {
		t.Helper()
		r, err := typed.SavePuckIdempotent(key, w)
		if err != nil {
			t.Fatalf("%s: %v", key, err)
		}
		time.Sleep(5 * time.Millisecond)
		return r
	}
	garden := Scope{Kind: "project", ID: "garden"}
	b := scene(elements)
	for _, id := range fileKeys(files) {
		data, _ := base64.StdEncoding.DecodeString(files[id])
		if _, err := board.CheckFile(data); err != nil {
			t.Fatal(err)
		}
		b.BoardFiles = append(b.BoardFiles, BoardFile{FileID: id, Data: data})
	}
	b.Files = files
	b.Cites = &[]CiteWrite{{ChaincodeID: c.ChaincodeID, Quote: &quote}}
	r := save("fixture38-garden", PuckWrite{Scope: &garden, Title: str("Garden map"), Blocks: []BlockWrite{b}})
	ids["puck:garden"], ids["block:garden:0"] = r.PuckID, r.Blocks[0].BlockID
	// A later agent change: one element moved, one deleted, so the board's
	// history holds changes and a tombstone the conversion must leave out.
	moved := map[string]any{}
	for k, v := range elements[1] {
		moved[k] = v
	}
	moved["x"] = 333.0
	var deleted string
	gone := map[string]any{}
	for _, el := range elements {
		if el["type"] == "freedraw" {
			deleted = el["id"].(string)
			for k, v := range el {
				gone[k] = v
			}
		}
	}
	gone["isDeleted"] = true
	ids["element:deleted"] = deleted
	seq := r.Seq
	partial := scene([]map[string]any{moved, gone})
	partial.Type, partial.BlockID, partial.BaseSeq, partial.Partial = "", r.Blocks[0].BlockID, &seq, true
	save("fixture38-garden-edit", PuckWrite{PuckID: r.PuckID, Blocks: []BlockWrite{partial}})

	// Records that reference the canvas: one at its frame, one at the puck.
	for i, el := range []string{ids["element:frame"], ""} {
		w := Write{Kind: "fact", Scope: &garden, Summary: []string{"The pear bed sits in the east frame", "Pears were drawn on the garden map"}[i],
			Body: "Synthetic.", Basis: "observation", Reason: "Synthetic fixture", Puck: &PuckLink{PuckID: r.PuckID, Element: el}}
		rr, err := typed.RememberIdempotent([]string{"fixture38-ref-frame", "fixture38-ref-puck"}[i], w)
		if err != nil {
			t.Fatal(err)
		}
		ids[[]string{"record:ref-frame", "record:ref-puck"}[i]] = rr.RecordID
	}

	// The same title twice in one bounty (an archived puck and its
	// successor), and a title that is all characters a file name can't hold.
	dup := Scope{Kind: "project", ID: "dup"}
	r = save("fixture38-dup-a", PuckWrite{Scope: &dup, Title: str("Seed list"), Blocks: []BlockWrite{scene(elements[2:4])}})
	ids["puck:dup-a"] = r.PuckID
	save("fixture38-dup-a-archive", PuckWrite{PuckID: r.PuckID, Archived: boolPtr(true)})
	// Free text on two more boards, so findability has several board
	// pieces to offer.
	note := func(id, text string) []map[string]any {
		for _, el := range rec.Elements {
			if el["type"] == "text" && el["containerId"] == nil {
				c := map[string]any{}
				for k, v := range el {
					c[k] = v
				}
				c["id"], c["text"], c["originalText"] = id, text, text
				return []map[string]any{c}
			}
		}
		t.Fatal("no free text element")
		return nil
	}
	r = save("fixture38-dup-b", PuckWrite{Scope: &dup, Title: str("Seed list"), Blocks: []BlockWrite{scene(note("fixtureNoteSeeds00001", "Sow broad beans in late autumn"))}})
	ids["puck:dup-b"] = r.PuckID
	odd := Scope{Kind: "project", ID: "odd"}
	r = save("fixture38-odd", PuckWrite{Scope: &odd, Title: str("/:*?<>|"), Blocks: []BlockWrite{scene(note("fixtureNoteOdd000001", "Compost turned every fortnight"))}})
	ids["puck:odd"] = r.PuckID

	if _, err := s.store.db.db.Writer().Exec("VACUUM INTO ?", filepath.Join(dir, "signet.db")); err != nil {
		t.Fatal(err)
	}
	raw, _ = json.MarshalIndent(ids, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, "ids.json"), append(raw, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

func fileKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if out[j] < out[i] {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}
