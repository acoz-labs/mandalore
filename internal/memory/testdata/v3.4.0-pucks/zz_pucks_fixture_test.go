package memory

// Built into a v3.4.0 checkout by bin/puck-migration-fixture, never into
// this tree: it makes pucks in every shape 3.4 allowed, through 3.4.0's
// own puck writes, then writes the signet and what it made to
// MANDALORE_PUCKS_OUT (#419, the one-canvas migration's tests). All
// content is synthetic.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWritePucksFixture(t *testing.T) {
	dir := os.Getenv("MANDALORE_PUCKS_OUT")
	if dir == "" {
		t.Skip("MANDALORE_PUCKS_OUT is unset")
	}
	s := sqliteService(t)
	topics := map[string]Scope{}
	for _, name := range []string{"multi", "two", "noboard", "htmlonly", "shelved"} {
		topics[name] = Scope{Kind: "project", ID: name}
		nameBounty(t, s, topics[name])
	}
	typed := s.Typed()
	ids := map[string]string{}
	rec, err := typed.RememberIdempotent("fixture-record", Write{Kind: "fact", Scope: &Scope{Kind: "project", ID: "multi"},
		Summary: "Quince trees fruit in their third year", Body: "Synthetic.", Basis: "observation", Reason: "Synthetic fixture"})
	if err != nil {
		t.Fatal(err)
	}
	ids["record"] = rec.RecordID
	// Chain codes the blocks cite, each with its own text (the step
	// carries a retired block's citations to the canvas's board, PR 2
	// review L1): "shared" is cited by a canvas's board and a block it
	// retires; "canvas" only by a block the canvas retires; "added" only by
	// the HTML block of a canvas that gets a new board; "archived" only by
	// a puck the step archives.
	for _, name := range []string{"shared", "canvas", "added", "archived"} {
		url := "https://example.com/" + name
		text := "Synthetic " + name + " source about medlars."
		c, err := typed.SaveChaincodeIdempotent("fixture-chc-"+name, ChaincodeWrite{Request: map[string]string{"url": url}, Kind: "page", Title: "Medlar " + name,
			Origin: "supplied", URL: &url, MediaType: "text/plain", Content: []byte(text), Text: &text})
		if err != nil {
			t.Fatalf("chain code %s: %v", name, err)
		}
		ids["chaincode:"+name] = c.ChaincodeID
	}
	citing := func(names ...string) *[]CiteWrite {
		var out []CiteWrite
		for _, n := range names {
			q := n + " source"
			out = append(out, CiteWrite{ChaincodeID: ids["chaincode:"+n], Quote: &q})
		}
		return &out
	}
	html := func(text string, cites ...string) BlockWrite {
		b := BlockWrite{Type: "html", HTML: str("<p>" + text + "</p>")}
		if len(cites) > 0 {
			b.Cites = citing(cites...)
		}
		return b
	}
	board := func(id string, cites ...string) BlockWrite {
		raws, checked := agentScene(bel(id, 10, 0, 0, false))
		b := BlockWrite{Type: "board", Elements: raws, Board: checked}
		if len(cites) > 0 {
			b.Cites = citing(cites...)
		}
		return b
	}
	n := 0
	save := func(name, topic, title string, blocks ...BlockWrite) {
		t.Helper()
		n++
		scope := topics[topic]
		r, err := typed.SavePuckIdempotent("fixture-puck-"+name, PuckWrite{Scope: &scope, Title: str(title), Blocks: blocks})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		ids["puck:"+name] = r.PuckID
		for i, b := range r.Blocks {
			ids["block:"+name+":"+string(rune('0'+i))] = b.BlockID
		}
		// Creation times decide which puck is newest: keep them apart.
		time.Sleep(5 * time.Millisecond)
	}
	archive := func(name string) {
		t.Helper()
		if _, err := typed.SavePuckIdempotent("fixture-archive-"+name, PuckWrite{PuckID: ids["puck:"+name], Archived: boolPtr(true)}); err != nil {
			t.Fatalf("archive %s: %v", name, err)
		}
	}
	// A multi-block puck: HTML, a board, a record block, a second board.
	save("multi", "multi", "Orchard plan", html("quince multi notes", "shared", "canvas"), board("m1", "shared"), BlockWrite{Type: "record", RecordID: str(rec.RecordID)}, board("m2"))
	// A topic with two board pucks: the newer becomes the canvas.
	save("two-old", "two", "Old beds", board("o1"))
	save("two-new", "two", "New beds", board("n1"))
	// A topic whose newest puck has no board: the older one is the canvas.
	save("noboard-old", "noboard", "Hedges", board("h1"))
	save("noboard-new", "noboard", "Hedge notes", html("quince hedge notes", "archived"))
	// An HTML-only topic (a new board is added), beside an archived
	// HTML-only puck whose block is retired.
	save("htmlonly-archived", "htmlonly", "Old greenhouse", html("quince greenhouse archive"))
	archive("htmlonly-archived")
	save("htmlonly", "htmlonly", "Greenhouse", html("quince greenhouse notes", "added"))
	// A topic whose pucks are all archived.
	save("shelved-a", "shelved", "Shelved A", html("quince shelved a"))
	save("shelved-b", "shelved", "Shelved B", html("quince shelved b"))
	archive("shelved-a")
	archive("shelved-b")

	if _, err := s.store.db.db.Writer().Exec("VACUUM INTO ?", filepath.Join(dir, "signet.db")); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.MarshalIndent(ids, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, "ids.json"), append(raw, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}
