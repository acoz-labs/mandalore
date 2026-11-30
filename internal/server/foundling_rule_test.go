package server

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/foundlings"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// The checks below read the hook's text line by line, apart from the
// server's own check (foundlingAllowed), against the rule in plan.md
// (R0–R3): with no foundling item the output is the base byte for byte;
// with one, a base item is missing only if strictly less relevant than every
// canon item shown and no legacy excerpt is shown, base items keep their
// order and identity and change only by packTop's clipping, unscored base
// lines stay, the scopes list is a prefix of the base's, and the foundling
// items keep within the caps.

func isFoundlingLine(line string) bool {
	return strings.HasPrefix(line, "- Foundling (canon ") || strings.HasPrefix(line, "- Foundling conflict (canon ") || strings.HasPrefix(line, "- Foundling excerpt (legacy ")
}

// tail is a line's identity: what follows its last " [".
func tail(line string) string { return line[strings.LastIndex(line, " [")+1:] }

var tailRecord = regexp.MustCompile(`record-[a-z0-9-]+`)

// lineRecord is the record a primary or canon line names, or a canon
// conflict line's record.
func lineRecord(line string) string {
	if strings.HasPrefix(line, "- Foundling conflict (canon ") {
		return tailRecord.FindString(line[strings.Index(line, "): "):])
	}
	return tailRecord.FindString(tail(line))
}

// scopeEntries are a scopes line's entries.
func scopeEntries(text string) []string {
	for _, line := range strings.Split(text, "\n") {
		if rest, ok := strings.CutPrefix(line, "Scopes:"); ok {
			return strings.Split(rest, ";")
		}
	}
	return nil
}

// checkRule checks one rendering with foundlings, with, against its base.
// primaryRel and canonRel give relevance by record ID; unscored lists the
// base's #264 additions.
func checkRule(t *testing.T, what string, budget int, base, with string, primaryRel, canonRel map[string]float64, unscored map[string]bool, full map[string]string) {
	t.Helper()
	fail := func(format string, args ...any) {
		t.Helper()
		t.Fatalf("%s at budget %d: "+format+"\nbase:\n%s\nwith:\n%s", append(append([]any{what, budget}, args...), base, with)...)
	}
	lines := strings.Split(with, "\n")
	found, foundBytes := 0, 0
	for _, l := range lines {
		if isFoundlingLine(l) {
			found++
			foundBytes += 1 + len(l)
		}
		if strings.HasPrefix(l, "- Foundlings skipped: ") {
			foundBytes += 1 + len(l)
		}
	}
	if found == 0 {
		if with != base {
			fail("no foundling item, yet the output differs from the base")
		}
		return
	}
	if len(with) > budget || found > foundlingLines || foundBytes > budget/4 {
		fail("over a cap: %d bytes, %d foundling lines, %d foundling bytes", len(with), found, foundBytes)
	}
	baseItems := []string{}
	for _, l := range strings.Split(base, "\n") {
		switch {
		case strings.HasPrefix(l, "- Conflict:"), unscored[l]:
			if !slices.Contains(lines, l) {
				fail("unscored base line missing or changed: %q", l)
			}
		case strings.HasPrefix(l, "- "):
			baseItems = append(baseItems, l)
		}
	}
	rel := func(m map[string]float64, line string) float64 {
		if v, ok := m[lineRecord(line)]; ok {
			return v
		}
		return math.Inf(1)
	}
	minCanon, legacy, legacyAt, lastItem := math.Inf(1), false, -1, -1
	shown := map[string]string{}
	order := []string{}
	for i, l := range lines {
		switch {
		case strings.HasPrefix(l, "- Foundling excerpt (legacy "):
			legacy = true
			if legacyAt < 0 {
				legacyAt = i
			}
		case isFoundlingLine(l):
			minCanon = min(minCanon, rel(canonRel, l))
			lastItem = i
			// Every primary line at least as relevant comes before it.
			for _, later := range lines[i+1:] {
				if strings.HasPrefix(later, "- ") && !isFoundlingLine(later) && !strings.HasPrefix(later, "- Conflict:") && !strings.HasPrefix(later, "- Foundlings skipped") && !unscored[later] && rel(primaryRel, later) >= rel(canonRel, l)-foundlingEpsilon {
					fail("a primary line at least as relevant follows a canon line: %q after %q", later, l)
				}
			}
		case strings.HasPrefix(l, "- ") && !strings.HasPrefix(l, "- Conflict:") && !strings.HasPrefix(l, "- Foundlings skipped") && !unscored[l]:
			shown[tail(l)] = l
			order = append(order, tail(l))
			lastItem = i
		}
	}
	if legacy && legacyAt < lastItem {
		fail("a legacy excerpt comes before another item")
	}
	baseOrder := []string{}
	for _, b := range baseItems {
		baseOrder = append(baseOrder, tail(b))
		w, ok := shown[tail(b)]
		if !ok {
			if legacy || !(rel(primaryRel, b) < minCanon-foundlingEpsilon) {
				fail("base line %q is gone without a strictly more relevant canon item", b)
			}
			continue
		}
		// The line is the record's whole line or packTop's clipping of it,
		// as in the base.
		if whole := full[tail(b)]; w != b && w != whole {
			claim := strings.TrimSuffix(strings.TrimPrefix(w[:len(w)-len(tail(w))-1], "- "), contextEllipsis)
			if !strings.HasSuffix(w[:len(w)-len(tail(w))-1], contextEllipsis) || !strings.HasPrefix(strings.TrimPrefix(whole, "- "), claim) {
				fail("base line changed other than by packTop's clipping: %q became %q", b, w)
			}
		}
	}
	at := 0
	for _, o := range order {
		i := slices.Index(baseOrder[at:], o)
		if i < 0 {
			fail("primary lines out of the base's order, or not from the base: %q", o)
		}
		at += i + 1
	}
	want, got := scopeEntries(base), scopeEntries(with)
	if len(got) > len(want) || !slices.Equal(got, want[:len(got)]) {
		fail("scopes %q are not a prefix of the base's %q", got, want)
	}
}

// ruleCase builds a prompt's context with and without the prepared
// foundlings once, then packs both at every hook budget.
type ruleCase struct {
	with, without contextBuild
	primaryRel    map[string]float64
	canonRel      map[string]float64
	unscored      map[string]bool
	full          map[string]string // whole primary lines by identity
}

func newRuleCase(t testing.TB, m *memory.Service, prompt string, f foundlings.Prepared) ruleCase {
	t.Helper()
	in := ContextInput{Event: "prompt", Prompt: prompt}
	with, err := buildContext(m, in, nil, f)
	if err != nil {
		t.Fatal(err)
	}
	without, err := buildContext(m, in, nil, foundlings.Prepared{})
	if err != nil {
		t.Fatal(err)
	}
	rc := ruleCase{with: with, without: without, primaryRel: map[string]float64{}, canonRel: map[string]float64{}, unscored: map[string]bool{}, full: map[string]string{}}
	for _, item := range with.plan.items {
		rc.full[tail(item.entry.line())] = item.entry.line()
		if v, ok := with.primary[item.ids[0]]; ok {
			rc.primaryRel[tailRecord.FindString(item.entry.meta)] = v
		}
	}
	for _, c := range with.candidates {
		rc.canonRel[c.key()] = max(rc.canonRel[c.key()], c.rel)
	}
	for _, unit := range with.plan.added {
		lines := []string{}
		for _, r := range unit {
			lines = append(lines, entryFor(r).line())
		}
		rc.unscored[strings.Join(lines, "\n")] = true
		for _, l := range lines {
			rc.unscored[l] = true
		}
	}
	for _, c := range with.plan.addedConflicts {
		rc.unscored[conflictLine(c)] = true
	}
	return rc
}

func (rc ruleCase) at(budget int) (base, with string) {
	return rc.without.pack(budget).text, rc.with.pack(budget).text
}

// ruleFixture is a small primary signet and a canon snapshot with a legacy
// reference, for the displacement cases.
type ruleFixture struct {
	m      *memory.Service
	canon  *memory.Service
	legacy *foundlings.Recaller
}

func newRuleFixture(t *testing.T, primary, canon []memory.Write, notes map[string]string) ruleFixture {
	t.Helper()
	// Unrelated records give the corpus realistic term statistics.
	topics := []string{"garden hose", "kitchen lights", "bike lock", "router firmware", "tax receipts", "piano lessons", "car insurance", "dentist visit", "library card", "coffee beans", "winter tyres", "school run"}
	filler := []memory.Write{}
	for i, topic := range topics {
		filler = append(filler, memory.Write{Kind: "fact", Summary: "Note on " + topic, Body: fmt.Sprintf("Synthetic household note %d about the %s.", i, topic)})
	}
	m, _ := contextService(t, append(filler, primary...)...)
	store, err := memory.Create(filepath.Join(t.TempDir(), "canon"), "Synthetic canon", "device-canon", "Synthetic host")
	if err != nil {
		t.Fatal(err)
	}
	c, err := memory.OpenService(store.Root, memory.Authorship{DeviceID: "device-canon", Actor: "Synthetic canon owner", Harness: "test"})
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range canon {
		w.Basis, w.Reason = "observation", "Synthetic canon fixture"
		if _, err := c.Remember(w); err != nil {
			t.Fatal(err)
		}
	}
	c.CacheReads()
	fx := ruleFixture{m: m, canon: c}
	if len(notes) > 0 {
		root := t.TempDir()
		for name, text := range notes {
			if err := os.WriteFile(filepath.Join(root, name), []byte(text), 0600); err != nil {
				t.Fatal(err)
			}
		}
		source := memory.FoundlingSource{Kind: "local", Locator: "synthetic-rule-notes"}
		view, err := foundlings.Observe(context.Background(), source, root)
		if err != nil {
			t.Fatal(err)
		}
		reg, err := m.WriteFoundling(memory.FoundlingWrite{Name: "Synthetic notes", Description: "Pinned notes", Source: source, Pin: view.Pin, State: "active", Reason: "Synthetic legacy registration"})
		if err != nil {
			t.Fatal(err)
		}
		fx.legacy = foundlings.NewRecaller(m, foundlings.Config{Legacy: map[string]string{reg.FoundlingID: root}}, func(string) bool { return true })
	}
	m.CacheReads()
	return fx
}

func (fx ruleFixture) prepared(t testing.TB, name string, in any) foundlings.Prepared {
	t.Helper()
	var p foundlings.Prepared
	if fx.legacy != nil {
		raw, _ := json.Marshal(in)
		queries, _ := legacyQueries(name, raw)
		p = fx.legacy.Prepare(context.Background(), queries)
	}
	receipt := foundlings.CanonReceipt{Name: "Synthetic canon", FoundlingID: "foundling-rule-canon", RegistrationID: "registration-rule-canon", State: "available", Commit: strings.Repeat("ab", 20), ObservedAt: "2026-11-30T09:00:00Z"}
	p.Canon = []foundlings.CanonSource{{Receipt: receipt, Service: fx.canon}}
	return p
}

// #276 acceptance 3: a canon copy of a primary record ties with it; the
// primary line comes first and is never displaced, at any budget.
func TestFoundlingTieKeepsThePrimaryFirst(t *testing.T) {
	w := memory.Write{Kind: "decision", Scope: &memory.Scope{Kind: "project", ID: "kestrel"}, Summary: "Kestrel paging tool", Body: "Kestrel pages through Heronbell after hours."}
	other := memory.Write{Kind: "fact", Scope: &memory.Scope{Kind: "project", ID: "kestrel"}, Summary: "Kestrel office days", Body: "Open Tuesday to Thursday."}
	fx := newRuleFixture(t, []memory.Write{w, other}, []memory.Write{w, other}, nil)
	prompt := "Which paging tool does Kestrel use after hours?"
	rc := newRuleCase(t, fx.m, prompt, fx.prepared(t, "memory_context", ContextInput{Event: "prompt", Prompt: prompt}))
	var primaryID string
	for _, item := range rc.with.plan.items {
		if strings.Contains(item.entry.claim, "Heronbell") {
			primaryID = item.ids[0]
		}
	}
	tie := false
	for _, c := range rc.with.candidates {
		if c.revision.Summary == w.Summary {
			tie = c.rel == rc.with.primary[primaryID]
		}
	}
	if !tie {
		t.Fatal("the canon copy's shared relevance differs from the primary record's")
	}
	shownBoth := 0
	for budget := contextMinBytes; budget <= contextMaxBytes; budget++ {
		base, with := rc.at(budget)
		checkRule(t, "tie", budget, base, with, rc.primaryRel, rc.canonRel, rc.unscored, rc.full)
		if !strings.Contains(with, "Heronbell") {
			t.Fatalf("budget %d: the primary answer is gone", budget)
		}
		canonAt, primaryAt := -1, -1
		for i, l := range strings.Split(with, "\n") {
			switch {
			case !strings.Contains(l, "Heronbell"):
			case isFoundlingLine(l):
				canonAt = i
			default:
				primaryAt = i
			}
		}
		if canonAt >= 0 {
			shownBoth++
			if primaryAt < 0 || canonAt < primaryAt {
				t.Fatalf("budget %d: the canon copy comes first or alone\n%s", budget, with)
			}
		}
	}
	if shownBoth == 0 {
		t.Fatal("the canon copy never appears beside the primary record")
	}
}

// A canon record strictly more relevant than the only primary answer takes
// its place where both don't fit and comes first where both do; a less
// relevant one never displaces it and comes after it.
func TestFoundlingDisplacesOnlyWhenStrictlyMoreRelevant(t *testing.T) {
	project := &memory.Scope{Kind: "project", ID: "kestrel"}
	primary := []memory.Write{
		{Kind: "fact", Scope: project, Summary: "Kestrel pager rotation", Body: "The pager rotation changes hands at the old bridge on Mondays."},
		{Kind: "fact", Scope: project, Summary: "Kestrel pager handbook", Body: "The pager rotation handbook lives in the shared drive, with the escalation contacts for every weekday and the holiday cover list."},
		{Kind: "fact", Scope: project, Summary: "Kestrel pager batteries", Body: "Spare pager batteries for the rotation sit in the top drawer of the team cabinet beside the first-aid kit and the spare keys."},
		{Kind: "fact", Scope: project, Summary: "Kestrel pager history", Body: "Before the current rotation the Kestrel pager was carried by whoever closed the office, which is why the old schedule still mentions it."},
	}
	canon := []memory.Write{
		{Kind: "decision", Scope: project, Summary: "Kestrel paging tool for the pager rotation", Body: "Heronbell is the paging tool that runs the Kestrel pager rotation; it escalates after ten minutes."},
		{Kind: "fact", Scope: project, Summary: "Kestrel badge", Body: "Badges are blue."},
	}
	fx := newRuleFixture(t, primary, canon, nil)
	prompt := "Which paging tool runs the Kestrel pager rotation?"
	rc := newRuleCase(t, fx.m, prompt, fx.prepared(t, "memory_context", ContextInput{Event: "prompt", Prompt: prompt}))
	displaced, both := false, false
	for budget := contextMinBytes; budget <= contextMaxBytes; budget++ {
		base, with := rc.at(budget)
		checkRule(t, "strictly higher", budget, base, with, rc.primaryRel, rc.canonRel, rc.unscored, rc.full)
		hasCanon, hasPrimary := strings.Contains(with, "Heronbell"), strings.Contains(with, "old bridge")
		for _, l := range strings.Split(base, "\n") {
			if hasCanon && strings.HasPrefix(l, "- ") && !strings.Contains(with, tail(l)) {
				displaced = true
			}
		}
		if hasCanon && hasPrimary {
			both = true
			if strings.Index(with, "Heronbell") > strings.Index(with, "old bridge") {
				t.Fatalf("budget %d: the more relevant canon record follows\n%s", budget, with)
			}
		}
	}
	if !displaced || !both {
		t.Fatalf("displaced %v, shown together %v", displaced, both)
	}
	// Lower: the canon record is less relevant than the primary answer.
	fx = newRuleFixture(t, canon[:1], primary[:1], nil)
	rc = newRuleCase(t, fx.m, prompt, fx.prepared(t, "memory_context", ContextInput{Event: "prompt", Prompt: prompt}))
	for budget := contextMinBytes; budget <= contextMaxBytes; budget++ {
		base, with := rc.at(budget)
		checkRule(t, "lower", budget, base, with, rc.primaryRel, rc.canonRel, rc.unscored, rc.full)
		if !strings.Contains(with, "Heronbell") {
			t.Fatalf("budget %d: a less relevant canon record displaced the primary answer", budget)
		}
		if i := strings.Index(with, "old bridge"); i >= 0 && i < strings.Index(with, "Heronbell") {
			t.Fatalf("budget %d: the less relevant canon record comes first", budget)
		}
	}
}

// A legacy excerpt never displaces a primary item and always comes last.
func TestLegacyExcerptNeverDisplaces(t *testing.T) {
	primary := []memory.Write{{Kind: "fact", Summary: "Dinghy mooring", Body: "The dinghy Wren is moored at pontoon C by the slipway, keys in the blue lockbox."}}
	notes := map[string]string{"sailing.md": "The dinghy Wren is moored at pontoon C. Keys are kept in the blue lockbox.\n"}
	fx := newRuleFixture(t, primary, nil, notes)
	prompt := "Where is the dinghy Wren moored?"
	rc := newRuleCase(t, fx.m, prompt, fx.prepared(t, "memory_context", ContextInput{Event: "prompt", Prompt: prompt}))
	shown := 0
	for budget := contextMinBytes; budget <= contextMaxBytes; budget++ {
		base, with := rc.at(budget)
		checkRule(t, "legacy", budget, base, with, rc.primaryRel, rc.canonRel, rc.unscored, rc.full)
		if !strings.Contains(with, "slipway") {
			t.Fatalf("budget %d: the primary answer is gone", budget)
		}
		shown += b2i(strings.Contains(with, "Foundling excerpt (legacy "))
	}
	if shown == 0 {
		t.Fatal("the legacy excerpt never appears")
	}
}

// ruleStride is 1, every budget and query, on a plain build, which bin/ci
// runs; the race detector, several times slower, checks a sample.
func ruleStride() int {
	if raceEnabled {
		return 61
	}
	return 1
}

// The rule over every evaluation prompt and the foundling prompts, at every
// hook budget, without a session. Where a foundling case's base is empty,
// its answer must appear at every budget whose cap fits its line.
func TestFoundlingRuleOnTheEvaluation(t *testing.T) {
	if testing.Short() {
		t.Skip("every budget for every prompt")
	}
	fx := loadFoundlingFixture(t)
	e := fx.e
	prompts := map[string]string{}
	add := func(expect string, ps ...string) {
		for _, p := range ps {
			if _, ok := prompts[p]; !ok || expect != "" {
				prompts[p] = expect
			}
		}
	}
	for _, c := range e.Cases {
		add("", c.Question, c.Paraphrase)
	}
	add("", e.NoMemory.Tune...)
	add("", e.Collisions.Tune...)
	add("", e.GenericTwoWord.Tune...)
	add("", e.Session...)
	for _, s := range e.Short.Tune {
		add("", s.Prompt)
	}
	for _, set := range [][]testfixture.EvaluationPrompt{e.GenericGuard.Tune, e.NamedGuard.Tune, e.EitherOrLimit.Tune, e.FillerShort.Tune} {
		for _, p := range set {
			add("", p.Prompt)
		}
	}
	add("", foundlingNoAnswer(e, false)...)
	for _, c := range e.Foundlings.Cases {
		add(c.Expect, c.Question)
		add("", c.Paraphrase)
	}
	positive := 0
	for prompt, expect := range prompts {
		rc := newRuleCase(t, fx.m, prompt, fx.prepared(t, "memory_context", ContextInput{Event: "prompt", Prompt: prompt}))
		need := math.MaxInt
		for budget := contextMinBytes; budget <= contextMaxBytes; budget += ruleStride() {
			base, with := rc.at(budget)
			checkRule(t, prompt, budget, base, with, rc.primaryRel, rc.canonRel, rc.unscored, rc.full)
			if expect == "" || base != "" {
				continue
			}
			if budget == contextMinBytes {
				need = answerLineBytes(t, rc.with.pack(contextMaxBytes).text, expect) * 4
			}
			if budget >= need && rankOf(contextOrder(with), expect) == 0 {
				t.Fatalf("%q at budget %d (cap fits from %d): its answer %s is missing\n%s", prompt, budget, need, expect, with)
			}
			positive += b2i(budget >= need)
		}
	}
	if positive == 0 {
		t.Fatal("no positive case was checked")
	}
	t.Logf("%d prompts at every budget; %d budget checks with a foundling answer expected", len(prompts), positive)
}

// answerLineBytes is the fewest bytes the answer's line can take: its claim
// clipped to contextMinClaim, as packTop allows.
func answerLineBytes(t *testing.T, text, expect string) int {
	t.Helper()
	for _, l := range strings.Split(text, "\n") {
		if isFoundlingLine(l) && (strings.Contains(tail(l), expect+",") || strings.Contains(tail(l), ", "+expect+",")) {
			claimStart := strings.Index(l, "): ") + 3
			claim := len(l) - len(tail(l)) - 1 - claimStart
			return 1 + len(l) - claim + min(claim, contextMinClaim)
		}
	}
	return math.MaxInt / 8
}

// The rule for memory_recall over the budget and limit grid: with no
// foundling item the JSON is the base's byte for byte, but for skip notes;
// with one, base entries keep their order and bytes, a missing one is
// strictly less relevant than every canon entry, none is missing beside a
// legacy excerpt, base conflicts all stay, and the caps hold.
func TestFoundlingRuleOnRecall(t *testing.T) {
	if testing.Short() {
		t.Skip("the whole grid")
	}
	fx := loadFoundlingFixture(t)
	e := fx.e
	type query struct {
		text   string
		scope  *memory.Scope
		expect string
	}
	queries := []query{}
	for _, c := range e.Cases {
		s := e.Scopes[c.Expect]
		queries = append(queries, query{c.Question, &s, ""}, query{c.Paraphrase, nil, ""})
	}
	for _, c := range e.Foundlings.Cases {
		queries = append(queries, query{c.Question, scopeFor(fx, c.Source, c.Expect), c.Expect}, query{c.Paraphrase, scopeFor(fx, c.Source, c.Expect), ""})
	}
	for _, p := range foundlingNoAnswer(e, false) {
		queries = append(queries, query{p, nil, ""})
	}
	positive := 0
	for i, q := range queries {
		if i%ruleStride() != 0 {
			continue
		}
		f := fx.prepared(t, "memory_recall", api.RecallInput{Query: q.text, Scope: q.scope})
		for _, budget := range []int{1024, 2048, 4096, 8192, 32768} {
			for _, limit := range []int{1, 3, 5, 50} {
				in := api.RecallInput{Query: q.text, Scope: q.scope, Limit: &limit, BudgetBytes: &budget}
				base, err := fx.m.Recall(q.text, q.scope, limit, budget)
				if err != nil {
					t.Fatal(err)
				}
				want, _ := json.Marshal(base)
				if alone, _ := json.Marshal(recallWithFoundlings(fx.m, in, base, foundlings.Prepared{})); string(alone) != string(want) {
					t.Fatalf("%q: without foundlings the JSON changed:\n%s\n%s", q.text, alone, want)
				}
				got := recallWithFoundlings(fx.m, in, base, f)
				what := fmt.Sprintf("%q budget %d limit %d", q.text, budget, limit)
				checkRecallRule(t, what, fx, in, base, got, budget, limit)
				if q.expect != "" && rankOf(recallOrder(got), q.expect) > 0 {
					positive++
				}
				// Per case, with room for it (limit 3, the largest budget):
				// every legacy answer, and every canon answer that
				// qualifies, is returned.
				if q.expect != "" && budget == 32768 && limit == 3 && rankOf(recallOrder(got), q.expect) == 0 && (!strings.HasPrefix(q.expect, "record-") || qualifies(t, fx, in, q.expect)) {
					t.Errorf("%s: the foundling answer %s is missing: %v", what, q.expect, recallOrder(got))
				}
			}
		}
	}
	if positive == 0 {
		t.Fatal("no foundling answer was ever returned")
	}
	t.Logf("%d queries on the grid; %d results returned their foundling answer", len(queries), positive)
}

// qualifies reports whether the canon record passes memory_recall's bar
// for the query, by the server's own shared relevance and guard.
func qualifies(t *testing.T, fx foundlingFixture, in api.RecallInput, record string) bool {
	t.Helper()
	_, candidates, err := sharedRelevance(fx.m, []memory.UnionQuery{{Text: in.Query, Scope: in.Scope}}, []foundlings.CanonSource{fx.canon}, foundlingGuard)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range candidates {
		if c.key() == record {
			return c.rel >= recallFoundlingBar
		}
	}
	return false
}

func checkRecallRule(t *testing.T, what string, fx foundlingFixture, in api.RecallInput, base memory.RecallPacket, got recallPacket, budget, limit int) {
	t.Helper()
	encoded, _ := json.Marshal(got)
	found := len(got.FoundlingExcerpts)
	foundBytes := 0
	for _, h := range got.Current {
		if h.Foundling != nil {
			found++
			b, _ := json.Marshal(h)
			foundBytes += len(b) + 1
		}
	}
	for _, c := range got.Conflicts {
		if c.Foundling != nil {
			found++
			b, _ := json.Marshal(c)
			foundBytes += len(b) + 1
		}
	}
	for _, x := range got.FoundlingExcerpts {
		b, _ := json.Marshal(x)
		foundBytes += len(b) + 1
	}
	if found == 0 {
		stripped := got
		stripped.FoundlingNotes = nil
		a, _ := json.Marshal(stripped)
		b, _ := json.Marshal(base)
		if string(a) != string(b) {
			t.Fatalf("%s: no foundling item, yet the JSON differs:\n%s\n%s", what, a, b)
		}
		return
	}
	// The foundling items' share is the bytes they add to the result.
	stripped := got
	stripped.Current, stripped.Conflicts, stripped.FoundlingExcerpts = nil, nil, nil
	for _, h := range got.Current {
		if h.Foundling == nil {
			stripped.Current = append(stripped.Current, h)
		}
	}
	for _, c := range got.Conflicts {
		if c.Foundling == nil {
			stripped.Conflicts = append(stripped.Conflicts, c)
		}
	}
	if stripped.Current == nil {
		stripped.Current = []recallHit{}
	}
	if stripped.Conflicts == nil {
		stripped.Conflicts = []recallConflict{}
	}
	plain, _ := json.Marshal(stripped)
	foundBytes = len(encoded) - len(plain)
	if len(encoded) > budget || len(got.Current) > limit || found > min(limit, foundlingLines) || foundBytes > budget/4 {
		t.Fatalf("%s: over a cap: %d bytes, %d entries, %d foundling items, %d foundling bytes", what, len(encoded), len(got.Current), found, foundBytes)
	}
	for i, c := range base.Conflicts {
		a, _ := json.Marshal(got.Conflicts[i].Conflict)
		b, _ := json.Marshal(c)
		if got.Conflicts[i].Foundling != nil || string(a) != string(b) {
			t.Fatalf("%s: base conflict %d changed", what, i)
		}
	}
	primary, candidates, err := sharedRelevance(fx.m, []memory.UnionQuery{{Text: in.Query, Scope: in.Scope}}, []foundlings.CanonSource{fx.canon}, foundlingGuard)
	if err != nil {
		t.Fatal(err)
	}
	canonRel := map[string]float64{}
	for _, c := range candidates {
		canonRel[c.key()] = max(canonRel[c.key()], c.rel)
	}
	rel := func(id string) float64 {
		if v, ok := primary[id]; ok {
			return v
		}
		return math.Inf(1)
	}
	minCanon := math.Inf(1)
	for _, c := range got.Conflicts {
		if c.Foundling != nil {
			minCanon = min(minCanon, canonRel[c.RecordID])
		}
	}
	shown, order := map[string]bool{}, []string{}
	for i, h := range got.Current {
		if h.Foundling != nil {
			minCanon = min(minCanon, canonRel[h.RecordID])
			for _, later := range got.Current[i+1:] {
				if later.Foundling == nil && rel(later.ID) >= canonRel[h.RecordID]-foundlingEpsilon {
					t.Fatalf("%s: a base entry at least as relevant follows a canon entry", what)
				}
			}
			continue
		}
		shown[h.ID] = true
		order = append(order, h.ID)
	}
	baseOrder := []string{}
	for _, h := range base.Current {
		if !shown[h.ID] {
			if len(got.FoundlingExcerpts) > 0 || !(rel(h.ID) < minCanon-foundlingEpsilon) {
				t.Fatalf("%s: base entry %s is gone without a strictly more relevant canon entry", what, h.RecordID)
			}
			continue
		}
		baseOrder = append(baseOrder, h.ID)
	}
	if !slices.Equal(order, baseOrder) {
		t.Fatalf("%s: base entries out of order", what)
	}
	for _, h := range got.Current {
		if h.Foundling == nil {
			a, _ := json.Marshal(h)
			b, _ := json.Marshal(h.Hit)
			if string(a) != string(b) {
				t.Fatalf("%s: a base entry changed", what)
			}
		}
	}
}
