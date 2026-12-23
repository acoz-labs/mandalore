package server

import (
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/embedder"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/searchindex"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// On an either-or prompt the gate path runs no #264 pass: a record only
// that pass finds, at 0.40, is neither kept (it isn't a pick) nor added
// (under 0.50), where 4.0.2's rules give it (#478 ruling 3; plan R9).
func TestGatePathSkips264(t *testing.T) {
	records := []gateRecord{{"Kopia retention", "Kopia keeps 14 daily snapshots.", 0.40, ""}}
	for i := range 30 { // IDF needs a signet of realistic size
		records = append(records, gateRecord{fmt.Sprintf("Session notes %d", i), "Checked the garden, the shed and the kitchen lights again this year.", 0.05, ""})
	}
	r := newGateRig(t, records, nil)
	r.waitFilled()
	prompt := "kopia or borg?"
	if rules := r.rules(prompt); !r.gives(rules, "Kopia retention") {
		t.Fatalf("setup: 4.0.2's #264 pass doesn't give the record:\n%s", rules)
	}
	if text := r.ask(prompt); r.gives(text, "Kopia retention") {
		t.Fatalf("the gate path ran the #264 pass:\n%s", text)
	}
}

// The gate path doesn't fuse: two picks kept in today's relevance order
// even when meaning ranks them the other way, then the addition (#478
// ruling 3; plan R4).
func TestGatePathNoFusion(t *testing.T) {
	records := []gateRecord{
		{"Cedar bed width", "The cedar bed width is 1.2 m.", 0.40, ""},
		{"Cedar bed edging", "The cedar bed edging is 10 cm wide.", 0.60, ""},
		{"Watering schedule", "Drip lines run at dawn in summer.", 0.55, ""},
	}
	for i := range 30 { // IDF needs a signet of realistic size
		records = append(records, gateRecord{fmt.Sprintf("Session notes %d", i), "Checked the garden, the shed and the kitchen lights again this year.", 0.05, ""})
	}
	r := newGateRig(t, records, nil)
	r.waitFilled()
	prompt := "What about the cedar bed?"
	order := func(text string) []string {
		var out []string
		for _, line := range strings.Split(text, "\n") {
			for _, s := range []string{"Cedar bed width", "Cedar bed edging", "Watering schedule"} {
				if strings.HasPrefix(line, "- "+s+":") {
					out = append(out, s)
				}
			}
		}
		return out
	}
	if got := order(r.rules(prompt)); !slices.Equal(got, []string{"Cedar bed width", "Cedar bed edging"}) {
		t.Fatalf("setup: the rules give %v", got)
	}
	if got := order(r.ask(prompt)); !slices.Equal(got, []string{"Cedar bed width", "Cedar bed edging", "Watering schedule"}) {
		t.Fatalf("the gate gave %v, want today's order, then the addition", got)
	}
}

// A prompt with no distinctive word runs no recall, but it is still scored,
// and a record at 0.50 or more is added (#478 ruling M4).
func TestAdditionsWithNoDistinctiveWord(t *testing.T) {
	r := newGateRig(t, []gateRecord{
		{"Watering schedule", "Drip lines run at dawn in summer.", 0.62, ""},
		{"Kettle descaling", "Citric acid on the first Sunday.", 0.20, ""},
	}, nil)
	r.waitFilled()
	prompt := "ok, thanks, go ahead"
	if rules := r.rules(prompt); rules != "" {
		t.Fatalf("setup: the rules answer:\n%s", rules)
	}
	if text := r.ask(prompt); !r.gives(text, "Watering schedule") || r.gives(text, "Kettle descaling") {
		t.Fatalf("the gate's answer:\n%s", text)
	}
}

// Additions come only from this signet's recallable records: never a
// withdrawn record, nor one of another signet on the same server, though
// both have vectors at 0.90 (#478; plan R13, L3).
func TestAdditionsExclude(t *testing.T) {
	other := testfixture.NewServerSignet(t, "other")
	om := openSignetService(t, other)
	rememberAll(t, om, synthWrite("Other signet note", "Drip lines in the other signet."))
	om.Close()
	r := newGateRig(t, []gateRecord{
		{"Withdrawn note", "A note that is withdrawn.", 0.90, ""},
		{"Watering schedule", "Drip lines run at dawn in summer.", 0.62, ""},
	}, nil, func(c *Config) {
		c.Signets = append(c.Signets, SignetConfig{Slug: "b", Database: other.Database, SignetID: other.SignetID})
	})
	r.vectors[r.recordText("Other signet note", "Drip lines in the other signet.")] = r.vectorAt(0.90)
	r.writeVectors()
	r.waitFilled()
	vis := okResult(t, r.session, "get", map[string]any{"id": r.ids["Withdrawn note"]})["visibility"].(map[string]any)["visibility"].(map[string]any)
	okResult(t, r.session, "memory_withdraw", map[string]any{"request_id": "gate-withdraw-001", "record_id": r.ids["Withdrawn note"],
		"expected_content_heads": vis["content_heads"], "expected_visibility_heads": vis["visibility_heads"], "reason": "Withdrawn in a test"})
	text := r.ask("ok, thanks, go ahead")
	switch {
	case !r.gives(text, "Watering schedule"):
		t.Fatalf("setup: the gate added nothing:\n%s", text)
	case r.gives(text, "Withdrawn note"):
		t.Errorf("a withdrawn record was added:\n%s", text)
	case r.gives(text, "Other signet note"):
		t.Errorf("another signet's record was added:\n%s", text)
	}
}

// A record with a content conflict or a move conflict is never added, even
// with a current vector at 0.90 for its text (#478; plan B16–B19). The
// migrated fixture's own records score 0.10.
func TestAdditionsExcludeConflicts(t *testing.T) {
	x, y, z := memory.Scope{Kind: "project", ID: "example-x"}, memory.Scope{Kind: "project", ID: "example-y"}, memory.Scope{Kind: "account", ID: "example-z"}
	m := migratedService(t, func(m *memory.Service) {
		save := func(scope *memory.Scope, summary, body string) memory.Revision {
			r, err := m.Remember(memory.Write{Kind: "decision", Scope: scope, Summary: summary, Body: body, Basis: "user-direction", Reason: "Synthetic"})
			if err != nil {
				t.Fatal(err)
			}
			return r
		}
		save(nil, "Watering schedule", "Drip lines run at dawn in summer.")
		forked := save(nil, "Kopia retention", "Keep 14 daily snapshots.")
		next, err := m.Remember(memory.Write{Kind: "decision", RecordID: forked.RecordID, Supersedes: []string{forked.ID}, Summary: "Kopia retention", Body: "Keep 7 daily snapshots.", Basis: "user-direction", Reason: "Synthetic fork"})
		if err != nil {
			t.Fatal(err)
		}
		writeFork(t, m.Root(), next, "Keep 30 daily snapshots.")
		moved := save(&x, "Heron release checklist", "Synthetic body for the checklist.")
		if _, err := m.Move(memory.MoveWrite{RecordID: moved.RecordID, Scope: y, ContentHeads: []string{moved.ID}, MoveHeads: []string{}, Reason: "Misfiled"}); err != nil {
			t.Fatal(err)
		}
		writeConcurrentMove(t, m.Root(), moved.Authorship, moved.RecordID, z, []string{moved.ID}, []string{})
	})
	// Every indexed record piece gets a vector at 0.90, its hash current.
	store, err := m.Store()
	if err != nil {
		t.Fatal(err)
	}
	rows, err := store.DB().Reader().Query("SELECT item_id, summary, body, label, COALESCE(scope, '') FROM search_items WHERE class = ?", searchindex.ClassRecord)
	if err != nil {
		t.Fatal(err)
	}
	matrix := embedder.NewMatrix(4)
	q := []float32{1, 0, 0, 0}
	for rows.Next() {
		var id, summary, body, scope string
		var label sql.NullString
		if err := rows.Scan(&id, &summary, &body, &label, &scope); err != nil {
			t.Fatal(err)
		}
		v := []float32{0.1, 0.99498744, 0, 0}
		if strings.Contains("Watering schedule|Kopia retention|Heron release checklist", summary) {
			v = []float32{0.9, 0.43588989, 0, 0}
		}
		matrix.Set(id, searchindex.ContentSHA256(searchindex.EmbedText(summary, body, label)), scope, v)
	}
	rows.Close()
	c, err := meaningChoose(m, "ok, thanks, go ahead", nil, matrix, q)
	if err != nil {
		t.Fatal(err)
	}
	recallable, _ := m.RecallableRecordsAll()
	var added []string
	for _, o := range c.decision.Added {
		added = append(added, recallable[o.RecordID].Summary)
	}
	if !slices.Equal(added, []string{"Watering schedule"}) {
		t.Fatalf("added %v, want only the record with no conflict", added)
	}
}

// packRig is a started rig for the packing tests: three cedar picks at
// 0.40 and two additions at 0.62 and 0.60, each about 900 bytes, among
// thirty short fillers.
func packRig(t *testing.T) *gateRig {
	t.Helper()
	pad := strings.Repeat(" Notes on timber, screws and the spring planting plan.", 15)
	records := []gateRecord{
		{"Cedar bed width", "The cedar bed width is 1.2 m." + pad, 0.40, ""},
		{"Cedar bed edging", "The cedar bed edging is 10 cm." + pad, 0.40, ""},
		{"Cedar bed soil", "The cedar bed soil is loam." + pad, 0.40, ""},
		{"Watering schedule", "Drip lines run at dawn in summer." + pad, 0.62, ""},
		{"Seed order", "Tomato seeds are ordered in February." + pad, 0.60, ""},
	}
	for i := range 30 {
		records = append(records, gateRecord{fmt.Sprintf("Session notes %d", i), "Checked the garden, the shed and the kitchen lights again this year.", 0.05, ""})
	}
	r := newGateRig(t, records, nil)
	r.waitFilled()
	return r
}

func (r *gateRig) askBudget(sid, prompt string, budget int) string {
	r.t.Helper()
	r.queryVector(embedder.EmbeddingGemma.QueryPrefix + prompt)
	args := map[string]any{"event": "prompt", "prompt": prompt, "shape": "text", "budget_bytes": budget}
	if sid != "" {
		args["session"] = sid
	}
	_, text := call(r.t, r.session, "memory_context", args)
	return text
}

// When the five don't fit, packing drops from the end, so the additions go
// before the kept records are clipped further; a record packing left out
// isn't counted as given, and the session's next prompt offers it again
// (#478 ruling M5).
func TestGatePackingDropsFromTheEnd(t *testing.T) {
	r := packRig(t)
	prompt := "What about the cedar bed?"
	kept := []string{"Cedar bed width", "Cedar bed edging", "Cedar bed soil"}
	added := []string{"Watering schedule", "Seed order"}
	if full := r.ask(prompt); !allIn(r, full, append(kept, added...)) {
		t.Fatalf("setup: the gate doesn't choose all five:\n%s", full)
	}
	r.startSession("pack")
	small := r.askBudget("pack", prompt, 512)
	if !allIn(r, small, kept) || r.gives(small, added[0]) || r.gives(small, added[1]) {
		t.Fatalf("at 512 bytes, want the three kept records and no addition:\n%s", small)
	}
	next := r.askBudget("pack", prompt, contextMaxBytes)
	if !allIn(r, next, added) || r.gives(next, kept[0]) || r.gives(next, kept[1]) || r.gives(next, kept[2]) {
		t.Fatalf("the next prompt, want the two additions packing left out and none of the given:\n%s", next)
	}
}

func allIn(r *gateRig, text string, summaries []string) bool {
	for _, s := range summaries {
		if !r.gives(text, s) {
			return false
		}
	}
	return true
}

// At every budget from 256 to 4,096 bytes the gate's answer stays within the
// budget and holds at most five records (#478; plan B15).
func TestBudgetProperty(t *testing.T) {
	r := packRig(t)
	for budget := 256; budget <= 4096; budget += 64 {
		text := r.askBudget("", "What about the cedar bed?", budget)
		lines := 0
		for _, line := range strings.Split(text, "\n") {
			if strings.HasPrefix(line, "- ") && !strings.HasPrefix(line, "- Conflict:") {
				lines++
			}
		}
		if len(text) > budget || lines > meaningTotalMax {
			t.Fatalf("budget %d: %d bytes, %d records:\n%s", budget, len(text), lines, text)
		}
	}
}
