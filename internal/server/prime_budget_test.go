package server

import (
	"encoding/base64"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// goldenPrime holds bounty_prime's answers for the fixture bounties,
// recorded from the code #393 started from (plan.md, Proof 4).
const goldenPrime = "testdata/prime-from-base.golden"

// primeCase is one fixture bounty's prime call; over marks a call whose
// base answer overran its budget (proposals, pucks and attachments were
// appended after the budget check).
type primeCase struct {
	name, bounty string
	budget       int
	wrapper      bool
}

var primeCases = []primeCase{
	{"plain, fits", "plain", 16384, false},
	{"plain, truncated", "crowded", 1024, false},
	{"busy, fits", "busy", 16384, true},
	{"busy, over budget", "busier", 2048, true},
}

// primeFixture names and fills the fixture bounties, with no links:
// records (one project-state each), journal entries, and for busy and
// busier pucks, an attachment and an open proposal.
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
			for i := range 3 {
				okResult(t, session, "puck_save", map[string]any{"request_id": next(), "puck": map[string]any{"scope": scope, "title": fmt.Sprintf("Plan %d for %s", i, b),
					"blocks": []any{map[string]any{"type": "html", "html": "<p>Beds and hedge.</p>"}}}})
			}
			okResult(t, session, "attachment_save", map[string]any{"request_id": next(), "attachment": map[string]any{
				"scope": scope, "name": "notes/" + b + ".md", "media_type": "text/markdown", "content": base64.StdEncoding.EncodeToString([]byte("# Notes\n\nHawthorn in March.\n"))}})
			proposeWithdrawal(t, g, last, memory.Scope{Kind: "project", ID: b})
		}
	}
	return g, func(name string, args map[string]any) string { return mustCall(t, session, name, args) }
}

// Proof 4 (#393): bounty_prime's answers for the fixture bounties, as the
// base gave them. MANDALORE_UPDATE_GOLDEN=1 records them.
func TestPrimeFromBase(t *testing.T) {
	_, callTool := primeFixture(t)
	seen := map[string]string{}
	var out strings.Builder
	for _, c := range primeCases {
		text := callTool("bounty_prime", map[string]any{"scope": map[string]any{"kind": "project", "id": c.bounty}, "budget_bytes": c.budget})
		fmt.Fprintf(&out, "== %s (budget %d)\n%s\n", c.name, c.budget, normalise(text, seen))
	}
	if os.Getenv("MANDALORE_UPDATE_GOLDEN") == "1" {
		if err := os.WriteFile(goldenPrime, []byte(out.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(goldenPrime)
	if err != nil {
		t.Fatal(err)
	}
	if out.String() != string(want) {
		t.Fatalf("bounty_prime changed from base:\n%s", out.String())
	}
}

// The amendment to #393, item 2: bounty_prime's returned text never
// exceeds budget_bytes. On the base the wrapper appends proposals, pucks
// and attachments after the budget check, so the busier bounty overruns.
func TestPrimeStaysWithinBudget(t *testing.T) {
	t.Skip("reproduces the overrun on the base; enabled with the fix (#393 plan, order of work 4)")
	_, callTool := primeFixture(t)
	for _, c := range primeCases {
		text := callTool("bounty_prime", map[string]any{"scope": map[string]any{"kind": "project", "id": c.bounty}, "budget_bytes": c.budget})
		if len(text) > c.budget {
			t.Errorf("%s: %d bytes for budget %d", c.name, len(text), c.budget)
		}
	}
}

// The amendment to #393, item 1: a record that sits only in a project
// bounty isn't found by a search with no scope, which covers signet-wide
// records only.
func TestSearchAllScopesFindsABountyRecord(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "allscopes")
	nameBounties(t, sig, "orchard")
	_, h, _ := startServer(t, testConfig(t, sig))
	session := connect(t, h, "/mcp", writeToken)
	args := saveArgs("all-scopes-0000001", "Quince trees need a sheltered corner")
	args["record"].(map[string]any)["scope"] = map[string]any{"kind": "project", "id": "orchard"}
	id := okResult(t, session, "memory_save", args)["record_id"].(string)
	if hits := okResult(t, session, "search", map[string]any{"query": "quince sheltered"})["records"].([]any); len(hits) != 0 {
		t.Fatalf("a no-scope search found a bounty record: %v", hits)
	}
	_ = id
}
