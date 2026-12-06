package memory

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// bounty_prime follows links (#393, R2): state and current items carry
// their link counts, records outside the bounty that links reach are
// listed under linked with the link lines that reached them, a
// content-conflicted one without a summary, and a withdrawn one not at
// all. A bounty with no links has no linked section and no counts.
func TestPrimeShowsLinkedRecords(t *testing.T) {
	g := newGraph(t)
	orchard := Scope{Kind: "project", ID: "orchard"}
	shed := Scope{Kind: "project", ID: "shed"}
	g.add("state", &orchard, "project-state")
	g.add("decision", &orchard, "decision")
	g.add("lone", &shed, "decision")
	plain, err := g.Prime(shed, 32768)
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := json.Marshal(plain); strings.Contains(string(data), `"linked"`) || strings.Contains(string(data), `"links"`) {
		t.Fatalf("a bounty with no links: %s", data)
	}
	g.add("supplier", &Scope{Kind: "account", ID: "supplier"}, "fact")
	g.add("far", nil, "")
	g.add("gone", nil, "")
	g.add("forked", nil, "")
	g.link("state", "because", "decision")
	g.link("decision", "depends-on", "supplier")
	g.link("far", "see-also", "supplier")
	g.link("state", "refines", "gone")
	g.link("forked", "contradicts", "state")
	gone := g.rev["gone"]
	if _, err := g.ChangeVisibility(t.Context(), "withdraw", VisibilityWrite{RecordID: gone.RecordID, ContentHeads: []string{gone.ID}, VisibilityHeads: visibilityHeads(t, g.Service, gone.RecordID), Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	fork(t, g.Service, g.rev["forked"], "One side")
	fork(t, g.Service, g.rev["forked"], "Other side")
	p, err := g.Prime(orchard, 32768)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.State) != 1 || p.State[0].Links != 2 || len(p.Current) != 1 || p.Current[0].Links != 2 {
		t.Fatalf("counts: state %+v current %+v", p.State, p.Current)
	}
	byID := map[string]PrimeLinked{}
	var order []string
	for _, l := range p.Linked {
		byID[l.RecordID] = l
		order = append(order, l.RecordID)
	}
	// supplier 0.7×0.5 = 0.35 and forked 1.0×0.5×0.9 = 0.45 at one hop;
	// far 0.35×0.5×0.5 at two.
	if !slices.Equal(order, []string{g.ids["forked"], g.ids["supplier"], g.ids["far"]}) || p.MatchingCounts.Linked != 3 {
		t.Fatalf("linked %+v", p.Linked)
	}
	// via lists the links a record was reached by.
	if s := byID[g.ids["supplier"]]; s.Summary != "Record supplier" || s.Scope.ID != "supplier" || !slices.Equal(s.Via, []string{"← depends-on " + g.ids["decision"]}) {
		t.Fatalf("supplier %+v", s)
	}
	if f := byID[g.ids["far"]]; !slices.Equal(f.Via, []string{"→ see-also " + g.ids["supplier"]}) {
		t.Fatalf("far %+v", f)
	}
	if f := byID[g.ids["forked"]]; !f.Conflict || f.Summary != "" {
		t.Fatalf("a content conflict picked a side: %+v", f)
	}
}

// Plan review M3 (#393): prime keeps 3.1.0's order for state and current
// items, newest first, then by revision ID, even where revision-ID and
// record-ID orders disagree.
func TestPrimeKeepsTheBaseTieBreak(t *testing.T) {
	g := newGraph(t)
	orchard := Scope{Kind: "project", ID: "orchard"}
	g.add("a", &orchard, "fact")
	g.add("b", &orchard, "fact")
	first, second := g.rev["a"], g.rev["b"]
	if first.RecordID > second.RecordID {
		first, second = second, first
	}
	// Corrections at one time, the record that sorts first getting the
	// revision ID that sorts last.
	low, high := NewID("revision"), NewID("revision")
	if low > high {
		low, high = high, low
	}
	at := time.Now().UTC().Format(time.RFC3339Nano)
	correct := func(prev Revision, id string) {
		r := prev
		r.ID, r.Summary, r.Supersedes, r.RecordedAt, r.EffectiveFrom = id, "Corrected", []string{prev.ID}, at, at
		r.Evidence.SourceRefs = []string{}
		refs := []string{}
		r.VisibilityRefs = &refs
		inject(t, g.Service, func() error { return g.store.db.putRevision(r) })
	}
	correct(first, high)
	correct(second, low)
	p, err := g.Prime(orchard, 32768)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range p.Current {
		got = append(got, c.ID)
	}
	if !slices.Equal(got, []string{low, high}) {
		t.Fatalf("equal times ordered %v, want by revision ID %v", got, []string{low, high})
	}
}

// A bounty too large for the traversal's caps says its linked section may
// be incomplete with truncated, but only when its records have links
// (#393 review).
func TestPrimeSaysWhenTheTraversalWasCapped(t *testing.T) {
	g := newGraph(t)
	defer func(n int) { compileFrontier = n }(compileFrontier)
	compileFrontier = 2
	orchard := Scope{Kind: "project", ID: "orchard"}
	for i := range 4 {
		g.add(fmt.Sprint(i), &orchard, "")
	}
	if p, err := g.Prime(orchard, 32768); err != nil || p.Truncated {
		t.Fatalf("capped with no links: truncated %v, %v", p.Truncated, err)
	}
	g.add("outside", nil, "")
	g.link("0", "because", "outside")
	if p, err := g.Prime(orchard, 32768); err != nil || !p.Truncated {
		t.Fatalf("capped with links: truncated %v, %v", p.Truncated, err)
	}
	compileFrontier = 1000
	if p, err := g.Prime(orchard, 32768); err != nil || p.Truncated || len(p.Linked) != 1 {
		t.Fatalf("not capped: %+v, %v", p, err)
	}
}

// moveConflict moves a record to two scopes at once, as two clones would.
func moveConflict(t *testing.T, g *graphService, name string, to ...Scope) {
	t.Helper()
	r := g.rev[name]
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, scope := range to {
		nameBounty(t, g.Service, scope)
		m := RecordMove{Version: 1, ID: NewID("move"), RecordID: r.RecordID, Scope: scope, Observed: []string{r.ID}, Parents: []string{},
			Reason: "Synthetic move", RecordedAt: now, Authorship: g.author}
		inject(t, g.Service, func() error { return g.store.db.putMove(m) })
	}
}

// A linked record nothing has settled shows as a conflict, never as one
// side (#393 code review M1, L2): a move conflict gives the contested
// scopes and no scope; a content conflict gives its head IDs and no
// revision ID or summary.
func TestPrimeLinkedShowsConflicts(t *testing.T) {
	g := newGraph(t)
	orchard := Scope{Kind: "project", ID: "orchard"}
	x, y, z := Scope{Kind: "project", ID: "example-x"}, Scope{Kind: "project", ID: "example-y"}, Scope{Kind: "project", ID: "example-z"}
	g.add("state", &orchard, "project-state")
	g.add("moved", &x, "")
	g.add("forked", nil, "")
	g.link("moved", "because", "state")
	g.link("forked", "because", "state")
	moveConflict(t, g, "moved", y, z)
	a, b := fork(t, g.Service, g.rev["forked"], "One side"), fork(t, g.Service, g.rev["forked"], "Other side")
	p, err := g.Prime(orchard, 32768)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]PrimeLinked{}
	for _, l := range p.Linked {
		byID[l.RecordID] = l
	}
	m := byID[g.ids["moved"]]
	if !m.Conflict || m.Scope != nil || !slices.Equal(m.MoveScopes, []Scope{y, z}) || m.Summary != "Record moved" {
		t.Fatalf("move conflict: %+v", m)
	}
	f := byID[g.ids["forked"]]
	heads := []string{a.ID, b.ID}
	slices.Sort(heads)
	got := slices.Clone(f.HeadIDs)
	slices.Sort(got)
	if !f.Conflict || f.ID != "" || f.Summary != "" || !slices.Equal(got, heads) || f.Scope == nil || f.Kind != "fact" {
		t.Fatalf("content conflict: %+v", f)
	}
	data, _ := json.Marshal(m)
	if strings.Contains(string(data), `"scope"`) || !strings.Contains(string(data), `"move_scopes"`) {
		t.Fatalf("move conflict JSON: %s", data)
	}
}
