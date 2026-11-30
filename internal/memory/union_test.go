package memory

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

func unionRemember(t *testing.T, s *Service, w Write) Revision {
	t.Helper()
	w.Basis, w.Reason = "observation", "Synthetic union fixture"
	r, err := s.Remember(w)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func ids(p Packet) []string {
	out := []string{}
	for _, r := range p.Current {
		out = append(out, r.RecordID)
	}
	return out
}

// #276: a record and its copy in another signet score alike, because one
// ranking takes its term statistics from both signets.
func TestRecallUnionScoresACopyAlike(t *testing.T) {
	primary, other := fixture(t), fixture(t)
	project := &Scope{Kind: "project", ID: "kestrel"}
	w := Write{Kind: "decision", Scope: project, Summary: "Kestrel paging tool", Body: "Kestrel pages through Heronbell after hours."}
	a, b := unionRemember(t, primary, w), unionRemember(t, other, w)
	unionRemember(t, primary, Write{Kind: "fact", Scope: project, Summary: "Kestrel office days", Body: "Open Tuesday to Thursday."})
	for i := range 6 {
		unionRemember(t, other, Write{Kind: "fact", Scope: project, Summary: fmt.Sprintf("Handbook note %d", i), Body: "Kestrel handbook page about paging etiquette."})
	}
	for _, q := range []UnionQuery{{Text: "Which paging tool does Kestrel use", AllScopes: true}, {Text: "paging tool", Scope: project}} {
		packets, err := primary.RecallUnion([]*Service{other}, q)
		if err != nil {
			t.Fatal(err)
		}
		p, o := packets[0], packets[1]
		if p.Strength[a.ID] == 0 || p.Strength[a.ID] != o.Strength[b.ID] || p.Evidence[a.ID] != o.Evidence[b.ID] || p.Anchor[a.ID] != o.Anchor[b.ID] {
			t.Fatalf("%q: copy scores differ: strength %v/%v evidence %v/%v anchor %v/%v", q.Text, p.Strength[a.ID], o.Strength[b.ID], p.Evidence[a.ID], o.Evidence[b.ID], p.Anchor[a.ID], o.Anchor[b.ID])
		}
	}
	// Alone, the primary signet's statistics differ: the union is a different
	// corpus, which is the point.
	alone, err := primary.RecallUnion(nil, UnionQuery{Text: "Which paging tool does Kestrel use", AllScopes: true})
	if err != nil {
		t.Fatal(err)
	}
	union, _ := primary.RecallUnion([]*Service{other}, UnionQuery{Text: "Which paging tool does Kestrel use", AllScopes: true})
	if alone[0].Strength[a.ID] == union[0].Strength[a.ID] && alone[0].Anchor[a.ID] == union[0].Anchor[a.ID] {
		t.Fatal("the other signet's records left the statistics unchanged")
	}
}

// A union of one signet measures and orders exactly as the store's recall,
// with every match and no limit.
func TestRecallUnionOfOneMatchesRecall(t *testing.T) {
	s := fixture(t)
	for i := range 30 {
		unionRemember(t, s, Write{Kind: "fact", Summary: fmt.Sprintf("Synthetic note %d", i), Body: fmt.Sprintf("Backup window %d covers the archive volume.", i)})
	}
	want, err := s.store.Recall(Query{Text: "backup archive window", AllScopes: true, Limit: 1000}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.RecallUnion(nil, UnionQuery{Text: "backup archive window", AllScopes: true})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids(got[0]), ids(want)) || len(got[0].Current) != 30 {
		t.Fatalf("union %v\nrecall %v", ids(got[0]), ids(want))
	}
	for _, r := range want.Current {
		if got[0].Strength[r.ID] != want.Strength[r.ID] || got[0].Evidence[r.ID] != want.Evidence[r.ID] || got[0].Anchor[r.ID] != want.Anchor[r.ID] {
			t.Fatalf("%s measured differently", r.RecordID)
		}
	}
}

// Every candidate gets its measures, however many the other signet holds:
// no limit cuts the union.
func TestRecallUnionCutsNothing(t *testing.T) {
	primary, other := fixture(t), fixture(t)
	a := unionRemember(t, primary, Write{Kind: "fact", Summary: "Kestrel standup", Body: "Weekdays at nine."})
	for i := range 14 {
		unionRemember(t, other, Write{Kind: "fact", Summary: fmt.Sprintf("Kestrel standup note %d", i), Body: "Kestrel standup at nine on weekdays, cameras optional."})
	}
	packets, err := primary.RecallUnion([]*Service{other}, UnionQuery{Text: "Kestrel standup weekdays", AllScopes: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(packets[1].Current) != 14 || len(packets[0].Current) != 1 || packets[0].Strength[a.ID] == 0 {
		t.Fatalf("got %d and %d records; primary strength %v", len(packets[0].Current), len(packets[1].Current), packets[0].Strength[a.ID])
	}
}

// A scoped union reads each signet's records in exactly that scope; a
// signet-wide one reads each signet's own bank-wide scope.
func TestRecallUnionScopes(t *testing.T) {
	primary, other := fixture(t), fixture(t)
	unionRemember(t, other, Write{Kind: "fact", Scope: &Scope{Kind: "project", ID: "tidepool"}, Summary: "Tidepool analytics", Body: "Analytics land in ClickHouse."})
	unionRemember(t, other, Write{Kind: "fact", Scope: &Scope{Kind: "project", ID: "orchard"}, Summary: "Orchard analytics", Body: "Analytics land in a spreadsheet."})
	unionRemember(t, other, Write{Kind: "fact", Summary: "Team analytics", Body: "Analytics dashboards are shared."})
	for _, c := range []struct {
		scope *Scope
		want  string
	}{{&Scope{Kind: "project", ID: "tidepool"}, "Tidepool analytics"}, {nil, "Team analytics"}, {&Scope{Kind: "signet", ID: primary.ID()}, "Team analytics"}} {
		packets, err := primary.RecallUnion([]*Service{other}, UnionQuery{Text: "analytics", Scope: c.scope})
		if err != nil {
			t.Fatal(err)
		}
		if got := packets[1].Current; len(got) != 1 || got[0].Summary != c.want {
			t.Fatalf("scope %v: %v", c.scope, got)
		}
	}
	if _, err := primary.RecallUnion([]*Service{other}, UnionQuery{Text: "analytics", Scope: &Scope{Kind: "signet", ID: other.ID()}}); err == nil {
		t.Fatal("another signet's bank-wide scope was accepted")
	}
}
