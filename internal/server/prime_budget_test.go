package server

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// goldenPrime holds bounty_prime's answers for the fixture bounties,
// recorded from the code #393 started from (plan.md, Proof 4).
const goldenPrime = "testdata/prime-from-base.golden"

// primeCase is one fixture bounty's prime call; over marks a call whose
// base answer overran its budget: the base never counted the envelope,
// and appended proposals, pucks and attachments after its budget check.
// (4.0 has no pucks; withoutPucks takes them out of the base answers.)
type primeCase struct {
	name, bounty string
	budget       int
	over         bool
}

var primeCases = []primeCase{
	{"plain, fits", "plain", 16384, false},
	{"plain, truncated", "crowded", 1024, true},
	{"busy, fits", "busy", 16384, false},
	{"busy, over budget", "busier", 2048, true},
}

// primeFixture names and fills the fixture bounties, with no links:
// records (one project-state each), journal entries, and for busy and
// busier with an attachment and an open proposal.
func primeFixture(t *testing.T) (*signet, func(name string, args map[string]any) string) {
	t.Helper()
	sig := testfixture.NewServerSignet(t, "primebase")
	nameBounties(t, sig, "plain", "crowded", "busy", "busier")
	srv, h, _ := startServer(t, testConfig(t, sig))
	session := connect(t, h, "/mcp", writeToken)
	n := 0
	next := func() string { n++; return fmt.Sprintf("prime-base-%07d", n) }
	save := func(bounty, kind, summary string) string {
		args := saveArgs(next(), summary)
		r := args["record"].(map[string]any)
		r["kind"], r["scope"] = kind, map[string]any{"kind": "project", "id": bounty}
		r["body"] = strings.Repeat(summary+". ", 8)
		return okResult(t, session, "memory_save", args)["record_id"].(string)
	}
	g := srv.signets["/mcp"]
	for _, b := range []string{"plain", "crowded", "busy", "busier"} {
		scope := map[string]any{"kind": "project", "id": b}
		save(b, "project-state", "Where "+b+" stands: beds built, hedge planned")
		records := 4
		if b == "crowded" || b == "busier" {
			records = 30
		}
		var last string
		for i := range records {
			last = save(b, "decision", fmt.Sprintf("Decision %d in %s: water the beds on day %d", i, b, i))
		}
		for i := range 4 {
			okResult(t, session, "journal_add", map[string]any{"request_id": next(), "entry": map[string]any{"kind": "note", "scope": scope, "summary": fmt.Sprintf("Worked on %s, step %d", b, i)}})
		}
		if b == "busy" || b == "busier" {
			okResult(t, session, "attachment_save", map[string]any{"request_id": next(), "attachment": map[string]any{
				"scope": scope, "name": "notes/" + b + ".md", "media_type": "text/markdown", "content": base64.StdEncoding.EncodeToString([]byte("# Notes\n\nHawthorn in March.\n"))}})
			proposeWithdrawal(t, g, last, memory.Scope{Kind: "project", ID: b})
		}
	}
	return g, func(name string, args map[string]any) string { return mustCall(t, session, name, args) }
}

// placeholder is a normalised ID, renumbered per case by canon.
var placeholder = regexp.MustCompile(`<([a-z]+)-\d+>`)

// canon renumbers a normalised answer's placeholders in first-seen order,
// so one case compares alone.
func canon(text string) string {
	seen := map[string]string{}
	return placeholder.ReplaceAllStringFunc(text, func(p string) string {
		if c, ok := seen[p]; ok {
			return c
		}
		c := fmt.Sprintf("<%s-%d>", placeholder.FindStringSubmatch(p)[1], len(seen)+1)
		seen[p] = c
		return c
	})
}

// baseCases splits the base golden into its cases' answers.
func baseCases(t *testing.T) map[string]string {
	t.Helper()
	data, err := os.ReadFile(goldenPrime)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	for i := 0; i+1 < len(lines); i += 2 {
		out[strings.TrimPrefix(lines[i], "== ")] = canon(withoutPucks(withoutEmptyProposals(lines[i+1])))
	}
	return out
}

// basePucks matches a prime answer's pucks list, empty or not.
var basePucks = regexp.MustCompile(`"pucks":\[(?:\{[^}]*\}(?:,\{[^}]*\})*)?\],`)

// withoutPucks is a base answer as 4.0 gives it: the base fixture saved
// three pucks in the busy and busier bounties, and 4.0 has no canvas, so
// bounty_prime has no pucks list (#441). canon renumbers the IDs the
// pucks held. The fixture no longer saves a puck, so its saves are
// otherwise the base's.
func withoutPucks(answer string) string {
	return basePucks.ReplaceAllString(answer, "")
}

// primeBody matches a current or linked record's body in a prime answer: a
// state record's has no recorded_at after it.
var primeBody = regexp.MustCompile(`,"body":"(?:[^"\\]|\\.)*","recorded_at"`)

// withoutPrimeText is an answer with every record in it as releases before
// #471 gave it: no bodies outside state, and their notice.
func withoutPrimeText(answer string) string {
	return strings.Replace(primeBody.ReplaceAllString(answer, `,"recorded_at"`),
		"matching_counts gives the totals; omitted names some records left out", "current items omit bodies (recall the scope or read history for them)", 1)
}

// primeOrder is bounty_prime's packing order over the sections the fixture
// fills, up to the first journal entries. Record text packs after them, with
// gaps (#471); internal/memory's TestPrimeTextKeepsWhatMainShows holds the
// whole journal to the earlier packing.
var primeOrder = []string{"state", "proposals", "journal:first"}

// Proof 4 (#393): a bounty_prime answer that fit its budget on the base
// is unchanged, byte for byte, but for its records' bodies (#471); one that
// overran it now keeps to the budget, each section a newest-first prefix of
// the whole, cut only where its next item would not have fit when the
// section was packed, and its current records whole. The golden holds the
// base's answers, recorded before any #393 code.
func TestPrimeFromBase(t *testing.T) {
	_, callTool := primeFixture(t)
	base := baseCases(t)
	for _, c := range primeCases {
		scope := map[string]any{"kind": "project", "id": c.bounty}
		text := callTool("bounty_prime", map[string]any{"scope": scope, "budget_bytes": c.budget})
		key := fmt.Sprintf("%s (budget %d)", c.name, c.budget)
		want, ok := base[key]
		if !ok {
			t.Fatalf("no base answer for %s", key)
		}
		if len(text) > c.budget {
			t.Errorf("%s: %d bytes for budget %d", c.name, len(text), c.budget)
		}
		if !c.over {
			if strings.Contains(text, `"omitted"`) || !strings.Contains(text, `"body":"Decision 0 in `) {
				t.Errorf("%s: not every record is whole: %s", c.name, text)
			}
			if got := canon(normalise(withoutPrimeText(text), map[string]string{})); got != want {
				t.Errorf("%s changed from base:\n%s\nbase:\n%s", c.name, got, want)
			}
			continue
		}
		whole := callTool("bounty_prime", map[string]any{"scope": scope, "budget_bytes": 32768})
		checkPrimeOrder(t, c, text, whole)
	}
}

// checkPrimeOrder checks a trimmed answer against the whole one: each
// section is a prefix of the whole section, and a cut section's next
// item didn't fit with every later-packed section empty.
func checkPrimeOrder(t *testing.T, c primeCase, text, whole string) {
	t.Helper()
	var got, all struct {
		Result map[string]any `json:"result"`
	}
	if err := json.Unmarshal([]byte(text), &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(whole), &all); err != nil {
		t.Fatal(err)
	}
	list := func(m map[string]any, key string) []any { v, _ := m[key].([]any); return v }
	firstJournal := min(3, len(list(all.Result, "journal")))
	// section is a section's items in an answer.
	section := func(m map[string]any, name string) []any {
		switch name {
		case "journal:first":
			j := list(m, "journal")
			return j[:min(len(j), firstJournal)]
		}
		return list(m, name)
	}
	at := 0
	for _, item := range list(got.Result, "current") {
		all := list(all.Result, "current")
		for at < len(all) && asJSON(all[at]) != asJSON(item) {
			at++
		}
		if at++; at > len(all) {
			t.Errorf("%s: current isn't whole records, newest first: %v", c.name, item)
		}
	}
	cut := false
	for i, name := range primeOrder {
		have, wantAll := section(got.Result, name), section(all.Result, name)
		if len(have) > len(wantAll) || asJSON(have) != asJSON(wantAll[:len(have)]) {
			t.Errorf("%s: %s isn't a newest-first prefix of the whole section", c.name, name)
			continue
		}
		if len(have) == len(wantAll) {
			continue
		}
		cut = true
		// The answer as it stood when this section was packed: every
		// later section empty, this one with its next item.
		trial := map[string]any{}
		for k, v := range got.Result {
			trial[k] = v
		}
		trial["current"], trial["attachments"] = []any{}, []any{}
		var names []any // of state records, packed before the journal
		if name == "journal:first" {
			for _, o := range list(got.Result, "omitted") {
				if o.(map[string]any)["kind"] == "project-state" {
					names = append(names, o)
				}
			}
		}
		if delete(trial, "omitted"); names != nil {
			trial["omitted"] = names
		}
		journal := []any{}
		for _, later := range primeOrder[i+1:] {
			if later == "proposals" {
				delete(trial, later)
			}
		}
		next := append(append([]any{}, have...), wantAll[len(have)])
		if name == "journal:first" {
			journal = next
		} else {
			trial[name] = next
		}
		trial["journal"] = journal
		if n := len(asJSON(map[string]any{"protocol_version": 1, "ok": true, "result": trial})); n <= c.budget {
			t.Errorf("%s: %s was cut, but its next item fit (%d bytes of %d)", c.name, name, n, c.budget)
		}
	}
	if !cut || got.Result["truncated"] != true {
		t.Errorf("%s: an over-budget answer that cut nothing, or isn't marked truncated", c.name)
	}
}

// The amendment to #393, item 2: bounty_prime's returned text never
// exceeds budget_bytes, whatever its proposals, attachments and
// linked records: a property over random budgets from 1024 to 32768, with
// a bounty whose records link out and whose text JSON escapes or holds
// multibyte runes. Single-goroutine calls on one server: a plain build
// only (bin/ci's plain step).
func TestPrimeStaysWithinBudget(t *testing.T) {
	plainBuildOnly(t)
	g, callTool := primeFixture(t)
	mustOK := func(name string, args map[string]any) map[string]any {
		t.Helper()
		text := callTool(name, args)
		var v struct {
			OK     bool           `json:"ok"`
			Result map[string]any `json:"result"`
		}
		if err := json.Unmarshal([]byte(text), &v); err != nil || !v.OK {
			t.Fatalf("%s: %s", name, text)
		}
		return v.Result
	}
	tangled := map[string]any{"kind": "project", "id": "tangled"}
	mustOK("bounty_save", map[string]any{"request_id": "tangled-label-00001", "label": map[string]any{"scope": tangled, "name": "Tangled <&> café", "description": "Links everywhere: 日本語 😀", "reason": "Named in a synthetic test"}})
	others := map[string]any{"kind": "project", "id": "plain"}
	var targets []string
	for i := range 12 {
		args := saveArgs(fmt.Sprintf("tangled-target-%05d", i), fmt.Sprintf("Target %d <beds> & \"hedge\" naïve 日本語 😀", i))
		args["record"].(map[string]any)["scope"] = others
		targets = append(targets, mustOK("memory_save", args)["record_id"].(string))
	}
	var last string
	types := []string{"because", "depends-on", "refines", "contradicts", "see-also"}
	for i := range 20 {
		args := saveArgs(fmt.Sprintf("tangled-record-%05d", i), fmt.Sprintf("Tangled %d: <R&D> café 😀", i))
		r := args["record"].(map[string]any)
		r["body"] = strings.Repeat("<b> \"hedge\" & café 😀\n", 1+i*i%37)
		r["scope"] = tangled
		if i == 0 {
			r["kind"] = "project-state"
		}
		var links []any
		for j := range i % 4 {
			links = append(links, map[string]any{"to": targets[(i+j)%len(targets)], "type": types[(i+j)%len(types)]})
		}
		if links != nil {
			args["links"] = links
		}
		last = mustOK("memory_save", args)["record_id"].(string)
	}
	for i := range 12 {
		mustOK("journal_add", map[string]any{"request_id": fmt.Sprintf("tangled-journal-%04d", i), "entry": map[string]any{"kind": "note", "scope": tangled, "summary": fmt.Sprintf("Step %d <&> 😀", i)}})
	}
	for i := range 5 {
		mustOK("attachment_save", map[string]any{"request_id": fmt.Sprintf("tangled-attachment-%d", i), "attachment": map[string]any{
			"scope": tangled, "name": fmt.Sprintf("notes/<%d>.md", i), "media_type": "text/markdown", "content": base64.StdEncoding.EncodeToString([]byte("# Notes\n"))}})
	}
	proposeWithdrawal(t, g, last, memory.Scope{Kind: "project", ID: "tangled"})
	if prime := mustOK("bounty_prime", map[string]any{"scope": tangled, "budget_bytes": 32768}); len(prime["linked"].([]any)) == 0 {
		t.Fatalf("no linked records: %v", prime)
	}
	rng := rand.New(rand.NewPCG(393, 7))
	for _, bounty := range []string{"plain", "crowded", "busy", "busier", "tangled"} {
		for range 150 {
			budget := 1024 + rng.IntN(32768-1024+1)
			text := callTool("bounty_prime", map[string]any{"scope": map[string]any{"kind": "project", "id": bounty}, "budget_bytes": budget})
			if len(text) > budget || !utf8.ValidString(text) {
				t.Fatalf("%s: %d bytes for budget %d", bounty, len(text), budget)
			}
			// mandalore call's memory_prime, with its envelope (#471).
			data, err := json.Marshal(api.New(g.memory, true).Call(t.Context(), "memory_prime", fmt.Appendf(nil, `{"scope":{"kind":"project","id":%q},"budget_bytes":%d}`, bounty, budget)))
			if err != nil || len(data) > budget || !strings.HasPrefix(string(data), `{"protocol_version":1,"ok":true`) {
				t.Fatalf("memory_prime %s: %d bytes for budget %d, %v", bounty, len(data), budget, err)
			}
		}
	}
}

// The default budget is one number (#471): in the schema's text, in
// bounty_prime, in memory_prime and in docs/server.md. Both descriptions
// say records come whole.
func TestPrimeDefaultBudgetAndDescriptions(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "primedefault")
	nameBounties(t, sig, "large")
	srv, h, _ := startServer(t, testConfig(t, sig))
	session := connect(t, h, "/mcp", writeToken)
	scope := map[string]any{"kind": "project", "id": "large"}
	for i := range 40 {
		args := saveArgs(fmt.Sprintf("prime-default-%05d", i), fmt.Sprintf("Decision %d", i))
		r := args["record"].(map[string]any)
		r["scope"], r["body"] = scope, strings.Repeat("Water the beds. ", 60)
		okResult(t, session, "memory_save", args)
	}
	a := api.New(srv.signets["/mcp"].memory, true)
	answers := map[string]func(map[string]any) string{
		"bounty_prime": func(in map[string]any) string { return mustCall(t, session, "bounty_prime", in) },
		"memory_prime": func(in map[string]any) string {
			return asJSON(a.Call(t.Context(), "memory_prime", []byte(asJSON(in))))
		},
	}
	for name, answer := range answers {
		got := answer(map[string]any{"scope": scope})
		if want := answer(map[string]any{"scope": scope, "budget_bytes": 16384}); got != want || got == answer(map[string]any{"scope": scope, "budget_bytes": 16383 / 2}) {
			t.Errorf("%s without a budget gives %d bytes; at 16384, %d", name, len(got), len(want))
		}
	}
	const states = "Default 16384; range 1024–32768"
	if d := listTools(t, h, readToken)["bounty_prime"]["budget_bytes"].(map[string]any)["description"].(string); !strings.HasPrefix(d, states) {
		t.Errorf("bounty_prime's schema says %q", d)
	}
	descriptions := map[string]string{"bounty_prime": descriptions3["bounty_prime"]}
	for _, op := range api.Catalog() {
		if op.Name == "memory_prime" {
			descriptions[op.Name] = op.Description
			if s := asJSON(op.InputSchema); !strings.Contains(s, states) {
				t.Errorf("memory_prime's schema: %s", s)
			}
		}
	}
	for _, name := range []string{"bounty_prime", "memory_prime"} {
		d := descriptions[name]
		if !strings.Contains(d, "Records come in full, except a linked one in conflict") || !strings.Contains(d, "listed in omitted") || strings.Contains(d, "without bodies") || strings.Contains(d, "as summaries") {
			t.Errorf("%s's description: %q", name, d)
		}
	}
	doc, err := os.ReadFile("../../docs/server.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(strings.Fields(string(doc)), " "), "`bounty_prime` (read) takes a `scope` and `budget_bytes` (1024–32768, default 16384)") {
		t.Error("docs/server.md doesn't state bounty_prime's default of 16384")
	}
}

// The amendment to #393, item 1: a record that sits only in a project
// bounty isn't found by a search with no scope, which covers signet-wide
// records only, but is by search's all_scopes and by a query-only
// memory_compile; both on keyword search alone and with meaning search.
func TestSearchAllScopesFindsABountyRecord(t *testing.T) {
	for _, embed := range []bool{false, true} {
		sig := testfixture.NewServerSignet(t, fmt.Sprintf("allscopes-%v", embed))
		nameBounties(t, sig, "orchard")
		c := testConfig(t, sig)
		var f *fakeEndpoint
		if embed {
			f = newFakeEndpoint(t)
			c = embedConfig(t, f, "synthetic-v1", sig)
		}
		srv, h, _ := startServer(t, c)
		session := connect(t, h, "/mcp", writeToken)
		args := saveArgs("all-scopes-0000001", "Quince trees need a sheltered corner")
		args["record"].(map[string]any)["scope"] = map[string]any{"kind": "project", "id": "orchard"}
		id := okResult(t, session, "memory_save", args)["record_id"].(string)
		okResult(t, session, "memory_save", saveArgs("all-scopes-0000002", "Pears are picked in September"))
		if embed {
			eventually(t, 10*time.Second, "the records' vectors", func() bool { n, _ := vectorCount(t, srv, "synthetic-v1"); return n >= 2 })
		}
		before := int64(0)
		if f != nil {
			before = f.requests.Load()
		}
		found := func(hits []any) bool {
			return slices.ContainsFunc(hits, func(h any) bool { return h.(map[string]any)["record_id"] == id })
		}
		if hits := okResult(t, session, "search", map[string]any{"query": "quince sheltered"})["records"].([]any); found(hits) {
			t.Fatalf("embed %v: a no-scope search found a bounty record: %v", embed, hits)
		}
		if hits := okResult(t, session, "search", map[string]any{"query": "quince sheltered", "all_scopes": true})["records"].([]any); !found(hits) {
			t.Fatalf("embed %v: all_scopes: %v", embed, hits)
		}
		if f != nil && f.requests.Load() == before {
			t.Fatalf("meaning search never ran")
		}
		text := okResult(t, session, "memory_compile", map[string]any{"query": "quince sheltered"})["text"].(string)
		if !strings.Contains(text, "## "+id+" · decision · project:orchard") || !strings.Contains(text, "Records: 1 in full") {
			t.Fatalf("embed %v: compile:\n%s", embed, text)
		}
		_, refused := call(t, session, "search", map[string]any{"query": "quince", "all_scopes": true, "scope": map[string]any{"kind": "project", "id": "orchard"}})
		if ok, _, code := envelope(t, refused); ok || code != "input.invalid" {
			t.Fatalf("all_scopes with scope: %s", refused)
		}
	}
}

// When bounty_prime's budget cuts open proposals, the newest stay:
// proposal IDs are random, so 3.1's listing order says nothing of age
// (#393 review). Listed in 3.1's order whenever all fit.
func TestPrimeKeepsTheNewestProposals(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "primeproposals")
	nameBounties(t, sig, "props")
	srv, h, _ := startServer(t, testConfig(t, sig))
	session := connect(t, h, "/mcp", writeToken)
	g := srv.signets["/mcp"]
	scope := memory.Scope{Kind: "project", ID: "props"}
	var made []string
	for i := range 6 {
		args := saveArgs(fmt.Sprintf("prime-props-%07d", i), fmt.Sprintf("Decision %d about the props bounty", i))
		args["record"].(map[string]any)["scope"] = map[string]any{"kind": "project", "id": "props"}
		made = append(made, proposeWithdrawal(t, g, okResult(t, session, "memory_save", args)["record_id"].(string), scope))
	}
	ids := func(budget int) ([]string, int) {
		var v struct {
			Result struct {
				Proposals []struct {
					ID string `json:"proposal_id"`
				} `json:"proposals"`
			} `json:"result"`
		}
		text := mustCall(t, session, "bounty_prime", map[string]any{"scope": map[string]any{"kind": "project", "id": "props"}, "budget_bytes": budget})
		if err := json.Unmarshal([]byte(text), &v); err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, p := range v.Result.Proposals {
			out = append(out, p.ID)
		}
		return out, len(text)
	}
	all, size := ids(32768)
	sorted := slices.Sorted(slices.Values(made))
	if !slices.Equal(all, sorted) {
		t.Fatalf("all fit: %v, want 3.1's order %v", all, sorted)
	}
	cut := false
	// Proposals pack ahead of the records' text, so only budgets well under
	// the whole answer cut one, then more.
	for budget := size - 1; budget >= 1024; budget -= 300 {
		got, _ := ids(budget)
		if len(got) == len(made) {
			continue
		}
		cut = true
		want := slices.Sorted(slices.Values(made[len(made)-len(got):]))
		if !slices.Equal(got, want) {
			t.Fatalf("budget %d kept %v, want the newest %d: %v", budget, got, len(got), want)
		}
	}
	if !cut {
		t.Fatal("no budget cut a proposal")
	}
}

// search all_scopes' meaning half on its own: a bounty record that only
// meaning search finds (no keyword match) is ranked when every scope is
// allowed, and a scoped search's filter still keeps it out (#393 review).
func TestAllScopesMeaningHalf(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "allscopesmeaning")
	nameBounties(t, sig, "orchard")
	srv, h, _ := startServer(t, testConfig(t, sig))
	session := connect(t, h, "/mcp", writeToken)
	args := saveArgs("all-scopes-meaning-1", "Quince trees need a sheltered corner")
	args["record"].(map[string]any)["scope"] = map[string]any{"kind": "project", "id": "orchard"}
	id := okResult(t, session, "memory_save", args)["record_id"].(string)
	m := srv.signets["/mcp"].memory
	vectors := func(_ string, allow func(string) bool) []string {
		if allow("project:orchard") {
			return []string{id}
		}
		return nil
	}
	got, err := hybridSearchIn(m, vectors, "pome windbreak hawthorn", nil, 5, 8192)
	if err != nil || !slices.Contains(got, id) {
		t.Fatalf("all scopes: %v %v", got, err)
	}
	got, err = hybridSearchIn(m, vectors, "pome windbreak hawthorn", &memory.Scope{Kind: "signet", ID: m.ID()}, 5, 8192)
	if err != nil || slices.Contains(got, id) {
		t.Fatalf("signet-wide: %v %v", got, err)
	}
}
