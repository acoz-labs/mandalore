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

// On a bare either-or prompt the gate path runs #264's pass as 4.0.2
// does, and the records it finds are more of today's picks, under the same
// keep rule: a record only that pass finds in lowercase ("kopia or borg?"),
// and the first pass finds when capitalised, is given in both forms when it
// passes a bar (0.36, or 0.28 in the top ten), and dropped below them, where
// 4.0.2's rules give it (#478 code round 2, acceptance 1). At 0.40 or less
// it can't be a meaning addition (0.50).
func TestGatePathRuns264(t *testing.T) {
	for _, c := range []struct {
		name  string
		score float64
		want  bool
	}{
		{"kept at 0.40", 0.40, true},
		{"kept at 0.30, first by meaning", 0.30, true},
		{"dropped at 0.20", 0.20, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			records := []gateRecord{{"Kopia retention", "Kopia keeps 14 daily snapshots.", c.score, ""}}
			for i := range 30 { // IDF needs a signet of realistic size
				records = append(records, gateRecord{fmt.Sprintf("Session notes %d", i), "Checked the garden, the shed and the kitchen lights again this year.", 0.05, ""})
			}
			r := newGateRig(t, records, nil)
			r.waitFilled()
			for _, prompt := range []string{"kopia or borg?", "Kopia or Borg?"} {
				if rules := r.rules(prompt); !r.gives(rules, "Kopia retention") {
					t.Fatalf("setup: 4.0.2's rules don't give the record for %q:\n%s", prompt, rules)
				}
				if text := r.ask(prompt); r.gives(text, "Kopia retention") != c.want {
					t.Fatalf("%q gave the record %v, want %v:\n%s", prompt, !c.want, c.want, text)
				}
			}
		})
	}
}

// #264's records come after the first pass's picks and count toward the
// three kept: in lowercase the first pass finds only the drill log, and
// #264's pass the three Kopia records, all over the bar; the log and the
// first two Kopia records are kept, in that order, and the third isn't
// (#478 code round 2).
func TestGatePath264AfterTheFirstPass(t *testing.T) {
	records := []gateRecord{
		{"Offsite drill log", strings.Repeat("Ran kopia against the bucket. ", 20), 0.40, ""},
		{"Kopia backup schedule", "Snapshots the NAS nightly to the offsite bucket.", 0.40, ""},
		{"Kopia retention", "Keep 14 daily and 8 weekly snapshots.", 0.40, ""},
		{"Kopia repository password", "Stored in the password manager under the NAS entry.", 0.40, ""},
	}
	for i := range 30 {
		records = append(records, gateRecord{fmt.Sprintf("Session notes %d", i), "Checked the garden, the shed and the kitchen lights again this year.", 0.05, ""})
	}
	r := newGateRig(t, records, nil)
	r.waitFilled()
	prompt := "kopia or borg?"
	picks, err := todaysPicks(r.g.memory, prompt, nil)
	if err != nil {
		t.Fatal(err)
	}
	var first, second []string
	for _, p := range picks.picks {
		if picks.eitherOr[p.ID] {
			second = append(second, p.Summary)
		} else {
			first = append(first, p.Summary)
		}
	}
	if !slices.Equal(first, []string{"Offsite drill log"}) || len(second) != 3 || picks.picks[0].Summary != "Offsite drill log" {
		t.Fatalf("setup: first pass %v, #264's pass %v", first, second)
	}
	var given []string
	text := r.ask(prompt)
	for _, line := range strings.Split(text, "\n") {
		for _, s := range append([]string{"Offsite drill log"}, second...) {
			if strings.HasPrefix(line, "- "+s+":") {
				given = append(given, s)
			}
		}
	}
	if want := []string{"Offsite drill log", second[0], second[1]}; !slices.Equal(given, want) {
		t.Fatalf("the gate gave %v, want %v:\n%s", given, want, text)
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

// gateContext is the gate path's answer for prompt on m, in session (nil
// for none), with gateMatrix's scores.
func gateContext(t *testing.T, m *memory.Service, prompt string, session *contextSession, scores map[string]float32) string {
	t.Helper()
	matrix, q := gateMatrix(t, m, scores)
	res, err := memoryContextGated(m, ContextInput{Event: "prompt", Prompt: prompt, meaning: &meaningPrompt{query: q, matrix: matrix}}, session, nil, defaultGate)
	if err != nil {
		t.Fatal(err)
	}
	session.delivered(res)
	return res.text
}

// On the gate path #264's conflicts show as 4.0.2 shows them: as the
// answer's conflicts when nothing else is given (the conflicted record is
// found only by #264's pass, in lowercase), and after the kept records when
// the first pass gives one (#478 code round 2).
func TestGatePath264Conflicts(t *testing.T) {
	for _, c := range []struct {
		name     string
		drillLog bool
	}{{"nothing else given", false}, {"after a kept record", true}} {
		t.Run(c.name, func(t *testing.T) {
			var record string
			m := migratedService(t, func(m *memory.Service) {
				writes := []memory.Write{{Kind: "decision", Summary: "Kopia retention", Body: "Keep 14 daily snapshots."}}
				if c.drillLog {
					writes = append(writes, memory.Write{Kind: "project-state", Summary: "Offsite drill log", Body: strings.Repeat("Ran kopia against the bucket. ", 20)})
				}
				for i := range 30 {
					writes = append(writes, memory.Write{Kind: "project-state", Summary: fmt.Sprintf("Session notes %d", i), Body: "Checked the garden, the shed and the kitchen lights again this year."})
				}
				record = rememberAll(t, m, writes...)[0]
				h, err := m.HistoryPage(record, 0, 50)
				if err != nil {
					t.Fatal(err)
				}
				r, err := m.Remember(memory.Write{Kind: "decision", RecordID: record, Supersedes: []string{h.Items[0].ID}, Summary: "Kopia retention", Body: "Keep 7 daily snapshots.", Basis: "user-direction", Reason: "Synthetic fork"})
				if err != nil {
					t.Fatal(err)
				}
				writeFork(t, m.Root(), r, "Keep 30 daily snapshots.")
			})
			prompt := "kopia or borg?"
			conflict := "- Conflict: " + record + " has 2 competing revisions"
			rules, err := memoryContext(m, ContextInput{Event: "prompt", Prompt: prompt}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(rules.text, conflict) {
				t.Fatalf("setup: 4.0.2's rules don't flag the conflict:\n%s", rules.text)
			}
			picks, err := todaysPicks(m, prompt, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(picks.conflicts) != 0 || len(picks.addedConflicts) != 1 {
				t.Fatalf("setup: the first pass found %d conflicts and #264's pass %d, want 0 and 1", len(picks.conflicts), len(picks.addedConflicts))
			}
			text := gateContext(t, m, prompt, nil, map[string]float32{"Offsite drill log": 0.40})
			if got, want := linesWith(text, "- Conflict:"), linesWith(rules.text, "- Conflict:"); !slices.Equal(got, want) {
				t.Fatalf("the gate's conflict lines %q, 4.0.2's %q:\n%s", got, want, text)
			}
			if c.drillLog && !strings.Contains(text, "- Offsite drill log:") {
				t.Fatalf("setup: the drill log wasn't kept:\n%s", text)
			}
		})
	}
}

// The pair and session rulings for picks apply to #264's records: an older
// decision only #264's pass finds, passing at 0.40, brings its newer one
// (0.10, failing alone) just ahead of it; and in a session that was given
// both, the lowercase prompt gives neither again (#478 code round 2).
func TestGatePath264PairAndSession(t *testing.T) {
	var older, newer string
	m := migratedService(t, func(m *memory.Service) {
		writes := []memory.Write{
			{Kind: "decision", Summary: "Kopia snapshot retention policy", Body: "Keep 14 daily snapshots of the NAS in the offsite bucket."},
			{Kind: "decision", Summary: "Snapshot retention policy", Body: "Keep 30 daily snapshots of the NAS in the offsite bucket."},
		}
		for i := range 30 {
			writes = append(writes, memory.Write{Kind: "project-state", Summary: fmt.Sprintf("Session notes %d", i), Body: "Checked the garden, the shed and the kitchen lights again this year."})
		}
		ids := rememberAll(t, m, writes...)
		older, newer = ids[0], ids[1]
	})
	scores := map[string]float32{"Kopia snapshot": 0.40}
	order := func(text string) []string {
		var out []string
		for _, line := range strings.Split(text, "\n") {
			switch {
			case strings.HasPrefix(line, "- Kopia snapshot retention policy:"):
				out = append(out, older)
			case strings.HasPrefix(line, "- Snapshot retention policy:"):
				out = append(out, newer)
			}
		}
		return out
	}
	prompt := "kopia or borg?"
	picks, err := todaysPicks(m, prompt, nil)
	if err != nil {
		t.Fatal(err)
	}
	var marked []string
	for _, p := range picks.picks {
		if picks.eitherOr[p.ID] {
			marked = append(marked, p.RecordID)
		}
	}
	if !slices.Equal(marked, []string{newer, older}) || len(picks.picks) != 2 {
		t.Fatalf("setup: #264's pass gave %v of %d picks, want the newer then the older only", marked, len(picks.picks))
	}
	if got := order(gateContext(t, m, prompt, nil, scores)); !slices.Equal(got, []string{newer, older}) {
		t.Fatalf("the gate gave %v, want the newer %s then the older %s", got, newer, older)
	}
	session := &contextSession{injected: map[string]bool{}}
	if got := order(gateContext(t, m, "Kopia or Borg?", session, scores)); !slices.Equal(got, []string{newer, older}) {
		t.Fatalf("setup: the capitalised prompt gave %v in the session", got)
	}
	if text := gateContext(t, m, prompt, session, scores); len(order(text)) != 0 {
		t.Fatalf("the session was given %v again:\n%s", order(text), text)
	}
}

// A sensitive or restricted record only #264's pass finds is a pick, and
// picks keep such records: passing at 0.40, it is given, where meaning
// additions never give one (#478 code round 2; the round 2 review's low).
func TestGatePath264KeepsSensitivePicks(t *testing.T) {
	for _, label := range []string{"sensitive", "restricted"} {
		t.Run(label, func(t *testing.T) {
			m := migratedService(t, func(m *memory.Service) {
				writes := []memory.Write{{Kind: "decision", Summary: "Kopia retention", Body: "Keep 14 daily snapshots.", Sensitivity: label}}
				for i := range 30 {
					writes = append(writes, memory.Write{Kind: "project-state", Summary: fmt.Sprintf("Session notes %d", i), Body: "Checked the garden, the shed and the kitchen lights again this year."})
				}
				rememberAll(t, m, writes...)
			})
			prompt := "kopia or borg?"
			picks, err := todaysPicks(m, prompt, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(picks.picks) != 1 || picks.picks[0].Sensitivity != label || !picks.eitherOr[picks.picks[0].ID] {
				t.Fatalf("setup: #264's pass must give the %s record as the only pick", label)
			}
			if text := gateContext(t, m, prompt, nil, map[string]float32{"Kopia retention": 0.40}); !strings.Contains(text, "- Kopia retention:") {
				t.Fatalf("the %s pick wasn't kept:\n%s", label, text)
			}
		})
	}
}

// A long bare either-or prompt (47 options) holds #264's picks to the long
// prompt's bar: the Kopia record only that pass finds is dropped at 0.40
// and kept at 0.55 (#478 code round 2; the round 2 review's low).
func TestGatePath264LongPromptBar(t *testing.T) {
	m := migratedService(t, func(m *memory.Service) {
		writes := []memory.Write{{Kind: "decision", Summary: "Kopia retention", Body: "Keep 14 daily snapshots."}}
		for i := range 30 {
			writes = append(writes, memory.Write{Kind: "project-state", Summary: fmt.Sprintf("Session notes %d", i), Body: "Checked the garden, the shed and the kitchen lights again this year."})
		}
		rememberAll(t, m, writes...)
	})
	words := []string{"kopia"}
	for i := 0; len(words) < 47; i++ {
		words = append(words, fmt.Sprintf("zq%c%c", 'a'+i/26, 'a'+i%26))
	}
	prompt := strings.Join(words, " or ") + "?"
	picks, err := todaysPicks(m, prompt, nil)
	if err != nil {
		t.Fatal(err)
	}
	if distinctWords(prompt) <= meaningLongWords || len(picks.picks) != 1 || !picks.eitherOr[picks.picks[0].ID] {
		t.Fatalf("setup: %d distinctive words, %d picks; want a long prompt whose only pick is #264's", distinctWords(prompt), len(picks.picks))
	}
	for _, c := range []struct {
		score float32
		want  bool
	}{{0.40, false}, {0.55, true}} {
		if text := gateContext(t, m, prompt, nil, map[string]float32{"Kopia retention": c.score}); strings.Contains(text, "- Kopia retention:") != c.want {
			t.Fatalf("at %.2f the record was given %v, want %v:\n%s", c.score, !c.want, c.want, text)
		}
	}
}
