package memory

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// goldenScope is the scope-only compile golden, recorded from main
// (75d7e10) before the evaluation fix's code (#393): a bounty compile
// with no query and no seeds must stay byte-identical.
const goldenScope = "testdata/compile-scope-only.golden"

// written saves a record with its own summary and body, after the clock
// passes the previous ID's millisecond so IDs and times keep their order.
func (g *graphService) written(name string, scope *Scope, kind, summary, body string) {
	g.t.Helper()
	time.Sleep(2 * time.Millisecond)
	if scope != nil {
		nameBounty(g.t, g.Service, *scope)
	}
	r, err := g.Remember(Write{Kind: kind, Summary: summary, Body: body, Basis: "observation", Reason: "test", Scope: scope})
	if err != nil {
		g.t.Fatal(err)
	}
	g.ids[name], g.rev[name] = r.RecordID, r
}

// orderedLink links after the clock passes the previous link ID's
// millisecond, so link order is fixed.
func (g *graphService) orderedLink(from, typ, to string) {
	g.t.Helper()
	time.Sleep(2 * time.Millisecond)
	g.link(from, typ, to)
}

// scopeFixture is a bounty with a long state record, decisions linked
// among themselves and out of the bounty, and a move-conflicted record.
func scopeFixture(t *testing.T) (*graphService, Scope) {
	g := newGraph(t)
	orchard := Scope{Kind: "project", ID: "orchard"}
	shed := Scope{Kind: "project", ID: "shed"}
	g.written("state", &orchard, "project-state", "Where the orchard stands", strings.Repeat("The quince beds are built and mulched; the hedge is planned for March. ", 40))
	for i := range 7 {
		g.written(fmt.Sprintf("d%d", i), &orchard, "decision", fmt.Sprintf("Decision %d about the orchard", i), strings.Repeat(fmt.Sprintf("Reasoning for decision %d. ", i), 10+i*5))
	}
	g.written("supplier", nil, "fact", "The supplier delivers on Tuesdays", "Deliveries come before noon.")
	g.written("tool", &shed, "fact", "The ladder is in the shed", "Second hook from the left.")
	g.written("wanderer", &shed, "fact", "A record moved twice at once", "It was filed in the shed.")
	g.orderedLink("state", "because", "d0")
	g.orderedLink("state", "because", "d1")
	g.orderedLink("d1", "depends-on", "supplier")
	g.orderedLink("d2", "refines", "d1")
	g.orderedLink("d3", "contradicts", "d2")
	g.orderedLink("supplier", "see-also", "tool")
	g.orderedLink("d4", "see-also", "wanderer")
	moveConflict(t, g, "wanderer", Scope{Kind: "project", ID: "barn"}, Scope{Kind: "project", ID: "loft"})
	return g, orchard
}

var (
	goldenTime = regexp.MustCompile(`\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?Z`)
	goldenRev  = regexp.MustCompile(`\brev-[0-9a-z]{26}\b`)
)

// named replaces a compile's record IDs with the fixture's names and its
// times and revision IDs with placeholders.
func (g *graphService) named(text string) string {
	for name, id := range g.ids {
		text = strings.ReplaceAll(text, id, "<"+name+">")
	}
	text = goldenRev.ReplaceAllString(text, "<rev>")
	return goldenTime.ReplaceAllString(text, "<time>")
}

// scopeOnlyAnswers are the fixture's scope-only compiles at several hops
// and budgets, named, one after another.
func scopeOnlyAnswers(t *testing.T) string {
	g, orchard := scopeFixture(t)
	var b strings.Builder
	for _, hops := range []int{1, 2, 3} {
		for _, budget := range []int{2048, 4096, 16384} {
			text := compileText(t, g.Service, CompileInput{Scope: &orchard, Hops: &hops, BudgetBytes: &budget})
			fmt.Fprintf(&b, "=== hops %d, budget %d\n%s\n", hops, budget, g.named(text))
		}
	}
	return b.String()
}

// seedsOnlyAnswers are the fixture's seeds-only compiles: one tier, no
// backfill, so unchanged too (#393 plan check L4).
func seedsOnlyAnswers(t *testing.T) string {
	g, _ := scopeFixture(t)
	var b strings.Builder
	for _, seeds := range [][]string{{"d1"}, {"state", "supplier"}, {"wanderer", "d3"}} {
		var ids []string
		for _, n := range seeds {
			ids = append(ids, g.ids[n])
		}
		for _, hops := range []int{1, 3} {
			for _, budget := range []int{2048, 16384} {
				text := compileText(t, g.Service, CompileInput{Seeds: ids, Hops: &hops, BudgetBytes: &budget})
				fmt.Fprintf(&b, "=== seeds %v, hops %d, budget %d\n%s\n", seeds, hops, budget, g.named(text))
			}
		}
	}
	return b.String()
}

const goldenSeeds = "testdata/compile-seeds-only.golden"

// A seeds-only compile is unchanged by the evaluation fix: its answers
// equal those recorded from main (MANDALORE_UPDATE_SCOPE_GOLDEN=1 records
// both goldens, on main's code only).
func TestCompileSeedsOnlyUnchanged(t *testing.T) {
	got := seedsOnlyAnswers(t)
	if os.Getenv("MANDALORE_UPDATE_SCOPE_GOLDEN") == "1" {
		if err := os.WriteFile(goldenSeeds, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(goldenSeeds)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Fatalf("seeds-only compile changed:\n%s", got)
	}
}

// A scope-only compile is unchanged by the evaluation fix (#393): its
// answers equal those recorded from main. MANDALORE_UPDATE_SCOPE_GOLDEN=1
// records them, on main's code only.
func TestCompileScopeOnlyUnchanged(t *testing.T) {
	got := scopeOnlyAnswers(t)
	if os.Getenv("MANDALORE_UPDATE_SCOPE_GOLDEN") == "1" {
		if err := os.WriteFile(goldenScope, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(goldenScope)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Fatalf("scope-only compile changed:\n%s", got)
	}
}

const goldenQuery = "testdata/compile-query-no-scope.golden"

// queryAnswers are the fixture's compiles with a query and no scope (some
// with seeds too), and with seeds and a scope but no query: evaluation fix
// 2 (#393) changes only compiles with both a query and a scope, so these
// stay as recorded from 189e9af. "decision" matches more records than the
// five query seeds, so its answers include a backfill; "supplier" and
// "ladder" match records outside the orchard bounty.
func queryAnswers(t *testing.T) string {
	g, orchard := scopeFixture(t)
	var b strings.Builder
	for _, query := range []string{"decision", "orchard decision", "supplier ladder", "quince"} {
		for _, hops := range []int{1, 2} {
			for _, budget := range []int{2048, 16384} {
				text := compileText(t, g.Service, CompileInput{Query: query, Hops: &hops, BudgetBytes: &budget})
				fmt.Fprintf(&b, "=== query %q, hops %d, budget %d\n%s\n", query, hops, budget, g.named(text))
			}
		}
	}
	for _, budget := range []int{2048, 16384} {
		text := compileText(t, g.Service, CompileInput{Query: "supplier", Seeds: []string{g.ids["d3"]}, BudgetBytes: &budget})
		fmt.Fprintf(&b, "=== query \"supplier\", seeds [d3], budget %d\n%s\n", budget, g.named(text))
	}
	for _, seeds := range [][]string{{"d1"}, {"supplier", "wanderer"}} {
		var ids []string
		for _, n := range seeds {
			ids = append(ids, g.ids[n])
		}
		for _, hops := range []int{1, 3} {
			for _, budget := range []int{2048, 16384} {
				text := compileText(t, g.Service, CompileInput{Seeds: ids, Scope: &orchard, Hops: &hops, BudgetBytes: &budget})
				fmt.Fprintf(&b, "=== seeds %v, scope orchard, hops %d, budget %d\n%s\n", seeds, hops, budget, g.named(text))
			}
		}
	}
	return b.String()
}

// Compiles without both a query and a scope are unchanged by evaluation
// fix 2: their answers equal those recorded from 189e9af
// (MANDALORE_UPDATE_SCOPE_GOLDEN=1 records every golden here, on that
// commit's code only).
func TestCompileQueryWithoutScopeUnchanged(t *testing.T) {
	got := queryAnswers(t)
	if os.Getenv("MANDALORE_UPDATE_SCOPE_GOLDEN") == "1" {
		if err := os.WriteFile(goldenQuery, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(goldenQuery)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Fatalf("a compile without both query and scope changed:\n%s", got)
	}
}
