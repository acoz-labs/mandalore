package memory

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// primeText is a synthetic bounty whose records and journal entries have
// fixed times, so its answers' sizes are the same in every run (a saved
// time drops trailing zeros). Extras stand in for bounty_prime's proposals
// and attachments.
type primeText struct {
	*graphService
	scope  Scope
	n      int
	bodies map[string]string // by record ID
	order  []string          // record IDs, oldest first
	extras PrimeExtras
	sizes  int // whole-answer measurements in the last answer
}

func newPrimeText(t *testing.T) *primeText {
	b := &primeText{graphService: newGraph(t), scope: Scope{Kind: "project", ID: "orchard"}, bodies: map[string]string{}}
	nameBounty(t, b.Service, b.scope, Scope{Kind: "project", ID: "shed"}, Scope{Kind: "project", ID: "barn"})
	b.CacheReads()
	return b
}

func (b *primeText) at() string {
	b.n++
	return time.Date(2026, 1, 2, 3, 0, b.n, 123456789, time.UTC).Format(time.RFC3339Nano)
}

func (b *primeText) saveIn(scope *Scope, kind, summary, body string) string {
	b.t.Helper()
	c := *b.Service
	c.at = b.at()
	r, src, err := c.prepareRemember(Write{Kind: kind, Summary: summary, Body: body, Basis: "observation", Reason: "test", Scope: scope})
	if err != nil {
		b.t.Fatal(err)
	}
	refs := []string{}
	r.Version, r.VisibilityRefs = 2, &refs
	inject(b.t, b.Service, func() error { return b.store.db.putSourced(r, src) })
	b.bodies[r.RecordID] = body
	b.order = append(b.order, r.RecordID)
	b.ids[summary], b.rev[summary] = r.RecordID, r
	return r.RecordID
}

func (b *primeText) save(kind, summary, body string) string {
	return b.saveIn(&b.scope, kind, summary, body)
}

func (b *primeText) journal(n int) {
	for i := range n {
		e := newJournalEntry("outcome", fmt.Sprintf("Step %03d: %s", i, strings.Repeat("hedge work ", 12)), &b.scope, b.author)
		e.RecordedAt = b.at()
		inject(b.t, b.Service, func() error { return b.store.db.putJournal(e) })
	}
}

// primeAnswer is an answer's JSON as a caller reads it: the test runs on
// code without the new fields too.
type primeAnswer struct {
	Result struct {
		State, Current, Linked, Omitted, Conflicts, Journal []map[string]any
		Proposals, Attachments                              []string
		MatchingCounts                                      map[string]int `json:"matching_counts"`
		Truncated                                           bool
	}
	text string
}

func (b *primeText) prime(budget int) primeAnswer {
	b.t.Helper()
	list := func(n int) []string {
		return slices.Repeat([]string{strings.Repeat("x", 300)}, n)
	}
	whole := func(p PrimePacket, k PrimeExtras) []byte {
		data, err := json.Marshal(map[string]any{"ok": true, "protocol_version": 1, "result": struct {
			PrimePacket
			Proposals   []string `json:"proposals,omitempty"`
			Attachments []string `json:"attachments"`
		}{p, list(k.Proposals), list(k.Attachments)}})
		if err != nil {
			b.t.Fatal(err)
		}
		return data
	}
	b.sizes = 0
	p, k, err := b.PrimeSized(b.scope, budget, b.extras, func(p PrimePacket, k PrimeExtras) int { b.sizes++; return len(whole(p, k)) })
	if err != nil {
		b.t.Fatal(err)
	}
	a := primeAnswer{text: string(whole(p, k))}
	if err := json.Unmarshal([]byte(a.text), &a); err != nil {
		b.t.Fatal(err)
	}
	if len(a.text) > budget {
		b.t.Fatalf("%d bytes for budget %d", len(a.text), budget)
	}
	return a
}

func recordIDs(items []map[string]any) []string {
	out := []string{}
	for _, i := range items {
		out = append(out, i["record_id"].(string))
	}
	return out
}

// whole checks items are exactly these records, in order, each with its
// saved body.
func (b *primeText) whole(what string, items []map[string]any, want ...string) {
	b.t.Helper()
	if got := recordIDs(items); !slices.Equal(got, want) {
		b.t.Fatalf("%s: %d records %v, want %v", what, len(got), got, want)
	}
	for _, i := range items {
		if i["body"] != b.bodies[i["record_id"].(string)] {
			b.t.Fatalf("%s: %v isn't the saved body", what, i["record_id"])
		}
	}
}

func prose(n int) string { return strings.Repeat("Water the beds. ", n/16+1)[:n] }

// A large bounty at 8,192 bytes: newest first, whole, past a misfit.
func TestPrimeTextLargeBounty(t *testing.T) {
	b := newPrimeText(t)
	b.extras.Attachments, b.extras.Proposals = 6, 2
	for i := range 100 {
		b.save("fact", fmt.Sprintf("Older %03d", i), prose(1500))
	}
	small := b.save("fact", "Small after the misfit", prose(400))
	big := b.save("procedure", "Pruning calendar", prose(7900))
	second := b.save("decision", "Second", prose(1000))
	first := b.save("decision", "First", prose(1200))
	b.journal(20)
	state := b.save("project-state", "Where it stands", prose(600))
	a := b.prime(8192).Result
	b.whole("state", a.State, state)
	b.whole("current", a.Current, first, second, small)
	if len(a.Proposals) != 2 || len(a.Attachments) < 3 || len(a.Journal) != 3 || !a.Truncated || a.MatchingCounts["current"] != 104 {
		t.Fatalf("proposals %d attachments %d journal %d truncated %v counts %v", len(a.Proposals), len(a.Attachments), len(a.Journal), a.Truncated, a.MatchingCounts)
	}
	if slices.Contains(recordIDs(a.Current), big) {
		t.Fatal("the misfit is in current")
	}
}

// More misfits in a row than any give-up count, then records that fit; and
// a middle record alone missing is named and still sets truncated.
func TestPrimeTextSkips(t *testing.T) {
	b := newPrimeText(t)
	old2, old1 := b.save("fact", "Old 2", prose(100)), b.save("fact", "Old 1", prose(100))
	for i := range 12 {
		b.save("fact", fmt.Sprintf("Oversized %d", i), prose(8000))
	}
	b.whole("after 12 misfits", b.prime(8192).Result.Current, old1, old2)

	b = newPrimeText(t)
	c, mid, d := b.save("fact", "Oldest", prose(600)), b.save("procedure", "Middle", prose(5000)), b.save("fact", "Newest", prose(600))
	a := b.prime(4096).Result
	b.whole("no state record", a.Current, d, c)
	if !slices.Equal(recordIDs(a.Omitted), []string{mid}) || a.Omitted[0]["summary"] != "Middle" || a.Omitted[0]["body"] != nil || !a.Truncated || a.MatchingCounts["current"] != 3 {
		t.Fatalf("omitted %v truncated %v counts %v", a.Omitted, a.Truncated, a.MatchingCounts)
	}
	// A name that doesn't fit is skipped, and the next is tried.
	n := newPrimeText(t)
	short := n.save("fact", "Short name", prose(5000))
	n.save("fact", strings.Repeat("<", 256), prose(5000)) // 1,536 bytes in JSON
	if o := n.prime(2048).Result.Omitted; !slices.Equal(recordIDs(o), []string{short}) {
		t.Fatalf("omitted %v, want the short name alone", o)
	}
	// A record that fits to the byte is packed, first in its list and later
	// in it. Packing measures truncated as false, a byte longer than true.
	for _, want := range [][]string{{d}, {d, c}} {
		budget := 1024
		for budget < 4096 && (len(b.prime(budget).Result.Current) < len(want) || b.prime(budget).Result.Current[0]["body"] == nil) {
			budget++
		}
		a := b.prime(budget)
		b.whole("least budget", a.Result.Current, want...)
		if len(a.text) != budget-1 {
			t.Fatalf("%d records first fit at budget %d, in %d bytes: an exact fit was refused", len(want), budget, len(a.text))
		}
	}
}

// The first linked record and the first name in omitted, which bring their
// list with them, are given as soon as they fit to the byte.
func TestPrimeTextFirstOfAList(t *testing.T) {
	linked := newPrimeText(t)
	linked.save("project-state", "State", prose(200))
	linked.saveIn(&Scope{Kind: "project", ID: "shed"}, "fact", "Outside", prose(600))
	linked.link("State", "because", "Outside")
	named := newPrimeText(t)
	named.save("fact", strings.Repeat("<", 100), prose(8000)) // 600 bytes in JSON
	for _, c := range []struct {
		name string
		b    *primeText
		list func(primeAnswer) []map[string]any
	}{
		{"linked", linked, func(a primeAnswer) []map[string]any { return a.Result.Linked }},
		{"omitted", named, func(a primeAnswer) []map[string]any { return a.Result.Omitted }},
	} {
		budget := 1024
		for budget < 4096 && len(c.list(c.b.prime(budget))) == 0 {
			budget++
		}
		if budget == 1024 || budget == 4096 {
			t.Fatalf("%s: no least budget in range", c.name)
		}
		a := c.b.prime(budget)
		// Packing measures truncated as false, a byte longer than true.
		want := budget
		if a.Result.Truncated {
			want--
		}
		if len(a.text) != want {
			t.Fatalf("%s: first given at budget %d, in %d bytes: an exact fit was refused", c.name, budget, len(a.text))
		}
	}
}

// A state record that nearly fills the budget: whole, then only what fits.
func TestPrimeTextStateNearlyFills(t *testing.T) {
	b := newPrimeText(t)
	small, big := b.save("fact", "Small", prose(100)), b.save("fact", "Big", prose(1500))
	state := b.save("project-state", "Where it stands", prose(6300))
	r := b.prime(8192).Result
	b.whole("state", r.State, state)
	b.whole("current", r.Current, small)
	if !slices.Equal(recordIDs(r.Omitted), []string{big}) || !r.Truncated || r.MatchingCounts["current"] != 2 {
		t.Fatalf("omitted %v truncated %v counts %v", r.Omitted, r.Truncated, r.MatchingCounts)
	}
}

// Empty bounty: nothing to list, count or disclose.
func TestPrimeTextEmpty(t *testing.T) {
	a := newPrimeText(t).prime(8192)
	r := a.Result
	if len(r.State)+len(r.Current)+len(r.Journal)+len(r.Conflicts) != 0 || r.Truncated || strings.Contains(a.text, `"omitted"`) || !strings.Contains(a.text, `"current":[]`) {
		t.Fatal(a.text)
	}
}

// State records left out are named after conflicts and proposals.
func TestPrimeTextStateNames(t *testing.T) {
	b := newPrimeText(t)
	b.extras.Proposals = 2
	small := b.save("project-state", "Older, small", prose(100))
	big := b.save("project-state", "Newest, oversized", prose(8000))
	b.save("fact", "A fact", prose(500))
	b.journal(30)
	a := b.prime(8192).Result
	if len(a.State) != 0 || !slices.Equal(recordIDs(a.Omitted)[:min(2, len(a.Omitted))], []string{big, small}) || len(a.Proposals) != 2 || !a.Truncated || a.MatchingCounts["state"] != 2 {
		t.Fatalf("state %v omitted %v proposals %d counts %v", recordIDs(a.State), a.Omitted, len(a.Proposals), a.MatchingCounts)
	}

	// Only a state record, no room for its name.
	b = newPrimeText(t)
	b.save("project-state", strings.Repeat("<", 256), prose(3000)) // 1,536 bytes in JSON
	for budget := 1024; budget < 1400; budget += 4 {
		a := b.prime(budget)
		if !a.Result.Truncated || a.Result.MatchingCounts["state"] != 1 || !strings.Contains(a.text, "A synthetic bounty.") {
			t.Fatalf("budget %d: %s", budget, a.text)
		}
		if len(a.Result.Omitted) != 0 {
			t.Fatalf("budget %d: a name that can't fit: %s", budget, a.text)
		}
	}
	if o := b.prime(2600).Result.Omitted; len(o) != 1 {
		t.Fatalf("omitted %v, want the state record's name", o)
	}

	// A state record that fits stays whole, though the next has no room for
	// its name.
	newest := b.save("project-state", "Newest", prose(1200))
	for budget := 2800; budget < 3400; budget += 20 {
		r := b.prime(budget).Result
		b.whole("state beside a name that can't fit", r.State, newest)
		if len(r.Omitted) != 0 || !r.Truncated || r.MatchingCounts["state"] != 2 {
			t.Fatalf("budget %d: omitted %v truncated %v counts %v", budget, r.Omitted, r.Truncated, r.MatchingCounts)
		}
	}
}

// Small records of the bounty's own take the room after the 3 newest
// attachments, before other attachments and linked records, which are larger.
func TestPrimeTextOrder(t *testing.T) {
	b := newPrimeText(t)
	b.extras.Attachments = 6
	b.save("project-state", "State", prose(200))
	for i := range 3 {
		n := fmt.Sprintf("Outside %d", i)
		b.saveIn(&Scope{Kind: "project", ID: "shed"}, "fact", n, prose(500))
		b.link("State", "because", n)
	}
	for i := range 60 {
		b.save("fact", fmt.Sprintf("Own %02d", i), prose(20))
	}
	r := b.prime(8192).Result
	if len(r.Current) == 0 || len(r.Current) >= 60 || len(r.Attachments) != 3 || len(r.Linked) != 0 {
		t.Fatalf("%d of 60 current, %d attachments, %d linked; want some, 3 and 0", len(r.Current), len(r.Attachments), len(r.Linked))
	}
}

// goldenPrimeSweep holds, for each bounty below and each budget, how many
// journal entries, conflicts and proposals 4.1.0's packing gave, recorded
// from main at 1443763f before any #471 code.
// MANDALORE_RECORD_PRIME_SWEEP=FILE writes it, only ever from that code.
const goldenPrimeSweep = "testdata/prime-sweep-from-1443763f.json"

// At every budget the journal, conflicts and proposals are today's (#471).
// Only a left-out state record's name may cost journal entries, and only
// ones that don't fit beside it; it never costs a conflict or a proposal.
func TestPrimeTextKeepsWhatMainShows(t *testing.T) {
	if raceEnabled {
		t.Skip("run on a plain build by bin/ci's plain step; single-goroutine, and slow under the race detector")
	}
	const entries, step = 50, 48
	bounties := []struct {
		name string
		fill func(*primeText)
	}{
		{"long journal", func(b *primeText) {
			b.save("project-state", "Where it stands", prose(640))
			for i := range 12 {
				b.save("decision", fmt.Sprintf("Record %02d", i), prose(640))
			}
		}},
		{"linked", func(b *primeText) {
			b.save("project-state", "Where it stands", prose(500))
			for i := range 8 {
				b.saveIn(&Scope{Kind: "project", ID: "shed"}, "fact", fmt.Sprintf("Outside %d", i), prose(900))
				b.link("Where it stands", "because", fmt.Sprintf("Outside %d", i))
			}
		}},
		{"state left out", func(b *primeText) {
			for i := range 12 {
				b.save("fact", fmt.Sprintf("Fact %02d", i), prose(300))
			}
			b.save("project-state", "Older state", prose(200))
			b.save("project-state", "Newest state", prose(8100))
		}},
		{"names and conflicts compete", func(b *primeText) {
			b.extras.Proposals = 1
			for i := range 10 {
				b.save("project-state", fmt.Sprintf("State %d", i), prose(1700))
			}
			for _, n := range []string{"Forked 1", "Forked 2"} {
				b.save("fact", n, prose(50))
				fork(b.t, b.Service, b.rev[n], n+" one side")
				fork(b.t, b.Service, b.rev[n], n+" other side")
			}
		}},
	}
	record := os.Getenv("MANDALORE_RECORD_PRIME_SWEEP")
	var golden map[string][][3]int
	if record == "" {
		data, err := os.ReadFile(goldenPrimeSweep)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &golden); err != nil {
			t.Fatal(err)
		}
	}
	got := map[string][][3]int{}
	for _, c := range bounties {
		b := newPrimeText(t)
		b.extras.Attachments = 2
		c.fill(b)
		b.journal(entries)
		// Entries are all one size.
		entry := len(asText(t, b.prime(32768).Result.Journal[0]))
		some, short, named, unnamed := 0, 0, 0, 0
		for budget := 1024; budget <= 32768; budget += step {
			a := b.prime(budget)
			r := a.Result
			now := [3]int{len(r.Journal), len(r.Conflicts), len(r.Proposals)}
			i := len(got[c.name])
			got[c.name] = append(got[c.name], now)
			if now[0] > 3 && now[0] < entries {
				some++
			}
			if record != "" {
				continue
			}
			main := golden[c.name][i]
			if now[1] != main[1] || now[2] != main[2] {
				t.Errorf("%s at %d: %d conflicts and %d proposals, main %d and %d", c.name, budget, now[1], now[2], main[1], main[2])
			}
			var names []map[string]any
			for _, o := range r.Omitted {
				if o["kind"] == "project-state" {
					names = append(names, o)
				}
			}
			if c.name == "names and conflicts compete" && len(names) < len(r.Omitted) {
				t.Errorf("%s at %d: omitted names a conflicted record of the bounty: %v", c.name, budget, r.Omitted)
			}
			if len(r.State) < r.MatchingCounts["state"] {
				if !r.Truncated {
					t.Errorf("%s at %d: a state record is left out, but truncated is false", c.name, budget)
				}
				if len(names) > 0 {
					named++
				} else {
					unnamed++
				}
			}
			if now[0] == main[0] {
				continue
			}
			if now[0] > main[0] || len(names) == 0 {
				t.Errorf("%s at %d: %d journal entries, main %d", c.name, budget, now[0], main[0])
				continue
			}
			short++
			var v struct {
				OK      bool           `json:"ok"`
				Version int            `json:"protocol_version"`
				Result  map[string]any `json:"result"`
			}
			if err := json.Unmarshal([]byte(a.text), &v); err != nil {
				t.Fatal(err)
			}
			v.Result["current"], v.Result["attachments"], v.Result["omitted"] = []any{}, []any{}, names
			v.Result["truncated"] = false // as packing measures it
			delete(v.Result, "linked")
			if n := len(asText(t, v)) + entry + min(1, now[0]); n <= budget {
				t.Errorf("%s at %d: %d journal entries, main %d, but the next fits (%d bytes)", c.name, budget, now[0], main[0], n)
			}
		}
		if some == 0 {
			t.Errorf("%s: no budget gives more than 3 entries but not all", c.name)
		}
		if c.name == "names and conflicts compete" && record == "" && (named == 0 || unnamed == 0) {
			t.Errorf("%s: %d budgets with a name, %d without; the sweep must reach both", c.name, named, unnamed)
		}
		if c.name == "state left out" && record == "" && (short == 0 || short == named) {
			t.Errorf("%s: a name costs an entry at %d of %d budgets; the sweep must reach both", c.name, short, named)
		}
		t.Logf("%s: %d budgets; %d with 4 to %d entries, %d fewer than main; a state record named at %d, unnamed at %d", c.name, len(got[c.name]), some, entries-1, short, named, unnamed)
	}
	if record != "" {
		if err := os.WriteFile(record, []byte(asText(t, got)+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func asText(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// Linked records in full after the bounty's own; conflicts never as text.
func TestPrimeTextLinked(t *testing.T) {
	b := newPrimeText(t)
	shed := Scope{Kind: "project", ID: "shed"}
	state := b.save("project-state", "State", prose(200))
	own := b.save("decision", "Own", prose(200))
	for _, n := range []string{"Out 1", "Out big", "Out 2", "Forked", "Moved", "Gone"} {
		size := 300
		if n == "Out big" {
			size = 7900
		}
		b.saveIn(&shed, "fact", n, "SECRET "+n+" "+prose(size))
	}
	for _, n := range []string{"Out 1", "Out big", "Out 2", "Forked", "Moved", "Gone"} {
		b.link("State", "because", n)
	}
	b.link("State", "because", "Own")
	fork(t, b.Service, b.rev["Forked"], "One side")
	fork(t, b.Service, b.rev["Forked"], "Other side")
	moveConflict(t, b.graphService, "Moved", Scope{Kind: "project", ID: "barn"}, Scope{Kind: "project", ID: "field"})
	gone := b.rev["Gone"]
	if _, err := b.ChangeVisibility(t.Context(), "withdraw", VisibilityWrite{RecordID: gone.RecordID, ContentHeads: []string{gone.ID}, VisibilityHeads: visibilityHeads(t, b.Service, gone.RecordID), Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	conflicted, scoped := 0, 0
	for budget := 1024; budget <= 8192; budget += 16 {
		a := b.prime(budget)
		for _, bad := range []string{gone.RecordID, "SECRET Gone", "SECRET Forked", "SECRET Moved", "One side", "Other side"} {
			if strings.Contains(a.text, bad) {
				t.Fatalf("budget %d shows %q", budget, bad)
			}
		}
		for _, o := range a.Result.Omitted {
			if id := o["record_id"]; id == b.ids["Out 1"] || id == b.ids["Out big"] || id == b.ids["Out 2"] {
				scoped++
				if asText(t, o["scope"]) != `{"id":"shed","kind":"project"}` {
					t.Fatalf("budget %d: omitted linked record without its scope: %v", budget, o)
				}
			}
			if o["conflict"] == true {
				conflicted++
				if o["summary"] != nil || o["record_id"] == b.ids["Moved"] && (o["scope"] != nil || o["move_scopes"] == nil) {
					t.Fatalf("budget %d: omitted conflict %v", budget, o)
				}
			}
		}
	}
	if conflicted == 0 || scoped == 0 {
		t.Fatalf("omitted named %d conflicts and %d other linked records; the budgets must reach both", conflicted, scoped)
	}
	a := b.prime(8192).Result
	b.whole("state", a.State, state)
	b.whole("current", a.Current, own)
	var full []map[string]any
	conflicts := 0
	for _, l := range a.Linked {
		if l["conflict"] == true {
			conflicts++
		} else {
			full = append(full, l)
		}
	}
	b.whole("linked", full, b.ids["Out 2"], b.ids["Out 1"])
	if conflicts != 2 || !slices.Contains(recordIDs(a.Omitted), b.ids["Out big"]) {
		t.Fatalf("%d linked conflicts, omitted %v", conflicts, a.Omitted)
	}
}

func TestPrimeTextCostAndNotice(t *testing.T) {
	if len(primeNotice) != 228 {
		t.Errorf("the notice is %d bytes; it must stay as long as 4.1.0's, which the journal's packing measures (#471)", len(primeNotice))
	}
	b := newPrimeText(t)
	for i := range 500 {
		b.save("fact", fmt.Sprintf("Fact %03d", i), prose(200+i%7*300))
	}
	r := b.prime(16384).Result
	if b.sizes > 150 {
		t.Fatalf("%d whole-answer measurements for %d items", b.sizes, len(r.Current)+len(r.Omitted))
	}
	t.Logf("%d measurements, %d current, %d omitted", b.sizes, len(r.Current), len(r.Omitted))

	// Records of one size: wherever the room ends, a refused one isn't
	// measured, or every record left out would be.
	b = newPrimeText(t)
	for i := range 200 {
		b.save("fact", fmt.Sprintf("Fact %03d", i), prose(700))
	}
	for budget := 8192; budget < 8192+1100; budget += 4 {
		if b.prime(budget); b.sizes > 80 {
			t.Fatalf("budget %d: %d whole-answer measurements in a bounty of 200", budget, b.sizes)
		}
	}
}
