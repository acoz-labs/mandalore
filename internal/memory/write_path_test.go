package memory

import (
	"context"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// freshGraph validates the whole stored graph, bypassing the read cache.
func freshGraph(t *testing.T, s *Store) ([]Revision, map[string]VisibilityState) {
	t.Helper()
	records, err := s.revisions()
	if err != nil {
		t.Fatal(err)
	}
	states, err := s.validateGraphState(records, nil)
	if err != nil {
		t.Fatal(err)
	}
	return records, states
}

// requireCurrentCache checks the read cache equals a fresh whole-graph
// validation, and that reading it didn't reload the graph.
func requireCurrentCache(t *testing.T, s *Store, step string) {
	t.Helper()
	before := work.revisions.Load()
	records, states, err := s.graph()
	if err != nil {
		t.Fatal(step, err)
	}
	if loaded := work.revisions.Load() - before; loaded != 0 {
		t.Fatalf("%s: the read reloaded %d revisions instead of using the advanced cache", step, loaded)
	}
	wantRecords, wantStates := freshGraph(t, s)
	if !reflect.DeepEqual(records, wantRecords) {
		t.Fatalf("%s: cached revisions differ from history", step)
	}
	if !reflect.DeepEqual(states, wantStates) {
		t.Fatalf("%s: cached states differ from history:\n%v\n%v", step, states, wantStates)
	}
}

func recordHeads(t *testing.T, s *Service, recordID string) VisibilityState {
	t.Helper()
	h, err := s.VisibilityHistory(recordID, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	return h.State
}

// A sole writer's cache advances across each kind of write and stays equal
// to the whole graph validated afresh; the derived tables agree with
// history after them all (#301, #320).
func TestAdvancedCacheMatchesFreshValidation(t *testing.T) {
	s := scalingService(t)
	nameBounty(t, s, Scope{Kind: "project", ID: "project-elsewhere"})
	seedRecords(t, s, 40)
	ctx := context.Background()
	if _, _, err := s.store.graph(); err != nil { // fill it once
		t.Fatal(err)
	}
	requireCurrentCache := func(step string) {
		t.Helper()
		requireCurrentCache(t, s.store, step)
	}
	requireCurrentCache("seeded")

	saved, err := s.RememberIdempotent("save", syntheticWrite(100))
	if err != nil {
		t.Fatal(err)
	}
	requireCurrentCache("save")
	fix := syntheticWrite(100)
	fix.Body, fix.RecordID, fix.Supersedes = "Corrected synthetic body", saved.RecordID, []string{saved.ID}
	corrected, err := s.RememberIdempotent("correct", fix)
	if err != nil {
		t.Fatal(err)
	}
	requireCurrentCache("correction")
	st := recordHeads(t, s, saved.RecordID)
	if _, err := s.ChangeVisibility(ctx, "withdraw", VisibilityWrite{RecordID: saved.RecordID, ContentHeads: st.ContentHeads, VisibilityHeads: st.VisibilityHeads, Reason: "Synthetic withdrawal"}); err != nil {
		t.Fatal(err)
	}
	requireCurrentCache("withdraw")
	withdrawn := recordHeads(t, s, saved.RecordID)
	// A withdrawal after the save: the old heads are refused.
	if _, err := s.ChangeVisibility(ctx, "restore", VisibilityWrite{RecordID: saved.RecordID, ContentHeads: st.ContentHeads, VisibilityHeads: st.VisibilityHeads, Reason: "Synthetic restore"}); err == nil {
		t.Fatal("a restore with stale visibility heads was accepted")
	}
	// A save after the withdrawal names the new visibility heads.
	fix.Body, fix.Supersedes = "Corrected again", []string{corrected.ID}
	again, err := s.RememberIdempotent("again", fix)
	if err != nil {
		t.Fatal(err)
	}
	if again.VisibilityRefs == nil || !sameHeads(*again.VisibilityRefs, withdrawn.VisibilityHeads) || len(withdrawn.VisibilityHeads) == 0 {
		t.Fatalf("a save after a withdrawal doesn't name its visibility heads: %v, want %v", again.VisibilityRefs, withdrawn.VisibilityHeads)
	}
	requireCurrentCache("save after withdrawal")
	st = recordHeads(t, s, saved.RecordID)
	if _, err := s.ChangeVisibility(ctx, "restore", VisibilityWrite{RecordID: saved.RecordID, ContentHeads: st.ContentHeads, VisibilityHeads: st.VisibilityHeads, Reason: "Synthetic restore"}); err != nil {
		t.Fatal(err)
	}
	requireCurrentCache("restore")
	elsewhere := Scope{Kind: "project", ID: "project-elsewhere"}
	if _, err := s.Move(MoveWrite{RecordID: saved.RecordID, Scope: elsewhere, ContentHeads: recordHeads(t, s, saved.RecordID).ContentHeads, MoveHeads: []string{}, Reason: "Synthetic move"}); err != nil {
		t.Fatal(err)
	}
	requireCurrentCache("move")
	// A foundling promotion of an origin two seeded records cite (#320).
	if _, err := s.RememberFromFoundling(Write{Kind: "fact", Summary: "Synthetic promoted fact", Body: "Synthetic.", Basis: "import", Reason: "Synthetic",
		ExternalOrigin: guardOrigin(seededRegistration(t, s))}, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	requireCurrentCache("promotion")
	// A correction after the move is placed in the moved scope.
	fix.Body, fix.Supersedes, fix.Scope = "Corrected after the move", []string{again.ID}, &elsewhere
	moved, err := s.RememberIdempotent("after move", fix)
	if err != nil {
		t.Fatal(err)
	}
	if moved.Scope != *syntheticWrite(100).Scope {
		t.Fatalf("a correction after a move left its record's saved scope: %v", moved.Scope)
	}
	requireCurrentCache("correction after move")
	// Stale content heads are refused and change nothing.
	fix.Body, fix.Supersedes = "Forked", []string{again.ID}
	if _, err := s.RememberIdempotent("stale", fix); err == nil {
		t.Fatal("a save with stale heads was accepted")
	}
	requireCurrentCache("refused save")
	// A journal or label write re-stamps the cache without reloading it.
	if _, err := s.AppendJournal("note", "Synthetic journal entry", nil); err != nil {
		t.Fatal(err)
	}
	requireCurrentCache("journal")
	if _, err := s.NameScope(ScopeLabelWrite{Scope: Scope{Kind: "project", ID: "project-named-later"}, Name: "Named later", Description: "A synthetic project.", Reason: "Synthetic name"}); err != nil {
		t.Fatal(err)
	}
	requireCurrentCache("label")

	check, err := CheckDB(s.Root())
	if err != nil || !check.OK() {
		t.Fatalf("derived tables disagree with history: %+v %v", check, err)
	}
}

// A write by another process, before or after this one's, makes the next
// read reload: the cache is stamped with this write's own version.
func TestCacheReloadsAfterAnotherProcessWrites(t *testing.T) {
	s := scalingService(t)
	seedRecords(t, s, 10)
	other, err := OpenServiceDB(s.Root(), Authorship{DeviceID: "device-laptop", Actor: "Other", Harness: "test"}, DBOptions{Via: signetdb.ViaCLI})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	has := func(recordID string) bool {
		records, _, err := s.store.graph()
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range records {
			if r.RecordID == recordID {
				return true
			}
		}
		return false
	}
	if _, _, err := s.store.graph(); err != nil {
		t.Fatal(err)
	}
	// The other write lands before this one's: this write doesn't advance a
	// cache that wasn't current.
	first, err := other.Remember(syntheticWrite(200))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RememberIdempotent("mine", syntheticWrite(201)); err != nil {
		t.Fatal(err)
	}
	if !has(first.RecordID) {
		t.Fatal("the cache missed a write another process made before this one")
	}
	requireCurrentCache(t, s.store, "after reload")
	// The other write lands after this one's commit, before its cache
	// advances.
	var second Revision
	afterCommit = func() {
		afterCommit = nil
		if second, err = other.Remember(syntheticWrite(203)); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { afterCommit = nil })
	if _, err := s.RememberIdempotent("mine again", syntheticWrite(202)); err != nil {
		t.Fatal(err)
	}
	if second.RecordID == "" || !has(second.RecordID) {
		t.Fatal("the cache missed a write another process made after this one")
	}
}

type saveWork struct {
	Revisions, Events, Moves, Sources, Registrations, StateRows, Derived int64
}

func countSave(t *testing.T, s *Service, w Write) saveWork {
	t.Helper()
	before := saveWork{work.revisions.Load(), work.events.Load(), work.moves.Load(), work.sources.Load(), work.registrations.Load(), work.stateRows.Load(), work.derived.Load()}
	if _, err := s.RememberIdempotent(NewID("request"), w); err != nil {
		t.Fatal(err)
	}
	return saveWork{work.revisions.Load() - before.Revisions, work.events.Load() - before.Events, work.moves.Load() - before.Moves,
		work.sources.Load() - before.Sources, work.registrations.Load() - before.Registrations, work.stateRows.Load() - before.StateRows, work.derived.Load() - before.Derived}
}

// A save reads, validates and derives the same rows at any signet size:
// its own record's history, never the signet's (#301). Deterministic, so
// it holds under any load.
func TestSaveWorkDoesNotGrowWithSignet(t *testing.T) {
	if raceEnabled {
		t.Skip("run on a plain build by bin/ci's write-scaling step")
	}
	var fresh, corrected []saveWork
	for _, n := range []int{500, 5000} {
		s := scalingService(t)
		nameBounty(t, s, Scope{Kind: "project", ID: "project-moved"})
		seeded := seedRecords(t, s, n)
		if _, _, err := s.store.graph(); err != nil {
			t.Fatal(err)
		}
		fresh = append(fresh, countSave(t, s, syntheticWrite(n)))
		// A correction into a record that was withdrawn, restored and
		// moved: its history has events and moves to load.
		w := syntheticWrite(0)
		w.Body, w.RecordID, w.Supersedes = "Synthetic correction", seeded[0].RecordID, []string{seeded[0].ID}
		w.Scope = &Scope{Kind: "project", ID: "project-moved"}
		corrected = append(corrected, countSave(t, s, w))
	}
	t.Logf("a new record's save: %+v; a correction: %+v", fresh[0], corrected[0])
	if fresh[0] != fresh[1] || corrected[0] != corrected[1] {
		t.Fatalf("a save's work grows with the signet: new record %+v at 500 records, %+v at 5,000; correction %+v and %+v", fresh[0], fresh[1], corrected[0], corrected[1])
	}
	// A new record's save: its one revision validated and derived, the
	// record re-derived once, one record_state row read, and no
	// registration (only a foundling citation loads them).
	if w := fresh[0]; w.Revisions > 4 || w.Sources > 4 || w.Derived != 1 || w.StateRows > 1 || w.Registrations != 0 || w.Events != 0 || w.Moves != 0 {
		t.Fatalf("a save did more work than its record: %+v", w)
	}
	// The correction loads its record's two events and one move, and no
	// one else's.
	if w := corrected[0]; w.Events == 0 || w.Moves == 0 || w.Events > 8 || w.Moves > 4 || w.Derived != 1 {
		t.Fatalf("a correction's work isn't its record's: %+v", w)
	}
}

// The cost of a save at 5,000 records is within twice its cost at 500
// (#301). A ratio of medians over interleaved rounds, not a wall-clock
// limit: on main before #301 it was about 10.
func TestSaveCostDoesNotGrowWithSignet(t *testing.T) {
	if raceEnabled {
		t.Skip("run on a plain build by bin/ci's write-scaling step")
	}
	sizes := []int{500, 5000}
	services := make([]*Service, len(sizes))
	targets := make([][]LinkWrite, len(sizes))
	for i, n := range sizes {
		services[i] = scalingService(t)
		targets[i] = sixteenLinks(seedRecords(t, services[i], n))
		timeWrites(t, services[i], n, 3) // warm the cache and connections
	}
	const rounds, per = 7, 5
	each := make([][]time.Duration, len(sizes))
	for r := 0; r < rounds; r++ {
		// Interleave the sizes so load affects both alike.
		for i, s := range services {
			start := time.Now()
			for k := 0; k < per; k++ {
				w := syntheticWrite(100000 + r*per + k)
				if k == 0 {
					// One save a round carries the most links a save may (#392).
					w.Links = targets[i]
				}
				if _, err := s.RememberIdempotent(NewID("request"), w); err != nil {
					t.Fatal(err)
				}
			}
			each[i] = append(each[i], time.Since(start)/per)
		}
	}
	medians := make([]time.Duration, len(sizes))
	for i, d := range each {
		sort.Slice(d, func(a, b int) bool { return d[a] < d[b] })
		medians[i] = d[len(d)/2]
	}
	ratio := float64(medians[1]) / float64(medians[0])
	t.Logf("a save at 5,000 records costs %.2f× one at 500 (%s vs %s)", ratio, medians[1], medians[0])
	if ratio > 2 {
		t.Fatalf("a save at 5,000 records costs %.1f× one at 500 (%s vs %s)", ratio, medians[1], medians[0])
	}
}

// sixteenLinks links to sixteen seeded records that stay visible and
// unconflicted, the most links a save may carry.
func sixteenLinks(seeded []Revision) []LinkWrite {
	var out []LinkWrite
	for i := 11; len(out) < MaxLinks; i++ {
		if d := i % 10; d == 1 || d == 2 || d == 6 || d == 9 {
			out = append(out, LinkWrite{To: seeded[i].RecordID, Type: "depends-on"})
		}
	}
	return out
}

// A link write reads the same rows at any signet size: its targets'
// state rows and the current links between its records (#392).
func TestLinkWorkDoesNotGrowWithSignet(t *testing.T) {
	if raceEnabled {
		t.Skip("run on a plain build by bin/ci's write-scaling step")
	}
	var saves, adds []int64
	var saveWorks []saveWork
	for _, n := range []int{500, 5000} {
		s := scalingService(t)
		seeded := seedRecords(t, s, n)
		w := syntheticWrite(n)
		w.Links = sixteenLinks(seeded)
		before := work.linkRows.Load()
		saveWorks = append(saveWorks, countSave(t, s, w))
		saves = append(saves, work.linkRows.Load()-before)
		before = work.linkRows.Load()
		if _, err := s.Link(LinkAdd{From: seeded[1].RecordID, To: seeded[6].RecordID, Type: "refines"}); err != nil {
			t.Fatal(err)
		}
		adds = append(adds, work.linkRows.Load()-before)
	}
	t.Logf("link rows: a 16-link save %d, a memory_link add %d; the save's work %+v", saves[0], adds[0], saveWorks[0])
	if saves[0] != saves[1] || adds[0] != adds[1] || saveWorks[0] != saveWorks[1] {
		t.Fatalf("a link write's work grows with the signet: saves %v, adds %v, %+v vs %+v", saves, adds, saveWorks[0], saveWorks[1])
	}
	// Each counter counts something: the save's 16 targets' state rows,
	// and the add's two ends' (no current link stands between them).
	if saves[0] != MaxLinks || adds[0] != 2 {
		t.Fatalf("link rows read: save %d, add %d", saves[0], adds[0])
	}
}
