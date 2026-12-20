package memory

import (
	"context"
	"slices"
	"testing"
	"time"
)

// A chain code is a removal candidate once no current version cites it
// and it is 7 days old: never cited, or cited only by a superseded
// revision or a withdrawn record. One a current version cites, a younger one, and a removed one aren't.
func TestRemovalCandidates(t *testing.T) {
	s := sqliteService(t).Typed()
	nameBounty(t, s, orchard)
	doc := func(key string) string {
		return capture(t, s, key, fetchedPage("https://example.com/"+key, "<p>"+key+"</p>", "Text of "+key)).ChaincodeID
	}
	cite := func(key, id string) Revision {
		w := validWrite()
		w.Summary, w.Cites = "Cites "+key, &[]CiteWrite{{ChaincodeID: id}}
		r, err := s.RememberIdempotent("rm-save-"+key, w)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	never, current, superseded, withdrawn, removed := doc("never"), doc("current"), doc("superseded"), doc("withdrawn"), doc("removed")
	cite("current", current)
	old := cite("superseded", superseded)
	fix := validWrite()
	fix.Summary, fix.RecordID, fix.Supersedes, fix.Cites = "Cites superseded", old.RecordID, []string{old.ID}, &[]CiteWrite{}
	if _, err := s.RememberIdempotent("rm-save-superseded-fix", fix); err != nil {
		t.Fatal(err)
	}
	gone := cite("withdrawn", withdrawn)
	st := currentHeads(t, s, gone.RecordID)
	if _, err := s.ChangeVisibility(context.Background(), "withdraw", VisibilityWrite{RecordID: gone.RecordID, ContentHeads: st.ContentHeads, VisibilityHeads: st.VisibilityHeads, Reason: "Synthetic"}); err != nil {
		t.Fatal(err)
	}
	removeChaincode(t, s, removed)

	ids := func(now time.Time) []string {
		cs, err := s.RemovalCandidates(now, 20, nil)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, c := range cs {
			out = append(out, c.ChaincodeID)
		}
		return out
	}
	if got := ids(time.Now()); len(got) != 0 {
		t.Fatalf("younger than 7 days: %v", got)
	}
	got := ids(time.Now().Add(RemovalAge + time.Hour))
	want := []string{never, superseded, withdrawn}
	if !slices.Equal(got, want) {
		t.Fatalf("candidates %v, want %v (oldest first)", got, want)
	}
	if cs, _ := s.RemovalCandidates(time.Now().Add(RemovalAge+time.Hour), 2, nil); len(cs) != 2 || cs[0].ChaincodeID != never {
		t.Fatalf("limit %v", cs)
	}
	if cs, _ := s.RemovalCandidates(time.Now().Add(RemovalAge+time.Hour), 20, []string{never}); len(cs) != 2 {
		t.Fatalf("excluded %v", cs)
	}
	for id, cited := range map[string]bool{current: true, never: false, superseded: false} {
		st, err := s.RemovalState(id)
		if err != nil || !st.Exists || st.Cited != cited || st.Removed {
			t.Errorf("%s: %+v %v", id, st, err)
		}
	}
	if st, _ := s.RemovalState(superseded); st.NewestCitation == "" {
		t.Error("a chain code once cited has a newest citation")
	}
	if st, _ := s.RemovalState(removed); !st.Removed {
		t.Error("removed")
	}
}

// A record restored after withdrawal cites again;
// capturing a page again restarts its 7 days.
func TestRemovalCandidatesFollowState(t *testing.T) {
	s := sqliteService(t).Typed()
	nameBounty(t, s, orchard)
	restored := capture(t, s, "follow-restored", fetchedPage("https://example.com/r", "<p>r</p>", "Restored text")).ChaincodeID
	again := capture(t, s, "follow-again", fetchedPage("https://example.com/a", "<p>a</p>", "Again text")).ChaincodeID
	w := validWrite()
	w.Cites = &[]CiteWrite{{ChaincodeID: restored}}
	r, err := s.RememberIdempotent("follow-save-0001", w)
	if err != nil {
		t.Fatal(err)
	}
	st := currentHeads(t, s, r.RecordID)
	if _, err := s.ChangeVisibility(context.Background(), "withdraw", VisibilityWrite{RecordID: r.RecordID, ContentHeads: st.ContentHeads, VisibilityHeads: st.VisibilityHeads, Reason: "x"}); err != nil {
		t.Fatal(err)
	}
	cited := func(id string) bool {
		st, err := s.RemovalState(id)
		if err != nil {
			t.Fatal(err)
		}
		return st.Cited
	}
	if cited(restored) {
		t.Fatal("withdrawn counts as citing")
	}
	st = currentHeads(t, s, r.RecordID)
	if _, err := s.ChangeVisibility(context.Background(), "restore", VisibilityWrite{RecordID: r.RecordID, ContentHeads: st.ContentHeads, VisibilityHeads: st.VisibilityHeads, Reason: "x"}); err != nil {
		t.Fatal(err)
	}
	if !cited(restored) {
		t.Fatal("a restored record doesn't cite")
	}
	before, _ := s.RemovalState(again)
	capture(t, s, "follow-again-2", fetchedPage("https://example.org/mirror", "<p>a</p>", "Again text"))
	after, _ := s.RemovalState(again)
	if after.LatestCapture == before.LatestCapture || !after.CapturedAt.After(before.CapturedAt) {
		t.Fatalf("a new capture: %+v %+v", before, after)
	}
	// Eight days after the first capture but not after the second: not yet.
	if cs, _ := s.RemovalCandidates(after.CapturedAt.Add(RemovalAge-time.Minute), 20, nil); slices.ContainsFunc(cs, func(c RemovalCandidate) bool { return c.ChaincodeID == again }) {
		t.Fatal("listed within 7 days of its newest capture")
	}
	if cs, _ := s.RemovalCandidates(after.CapturedAt.Add(RemovalAge+time.Minute), 20, nil); !slices.ContainsFunc(cs, func(c RemovalCandidate) bool { return c.ChaincodeID == again }) {
		t.Fatal("not listed 7 days after its newest capture")
	}
}

// The audit's scan reads every chain code once, inside one statement: a
// signet of 20,000 cited bookmarks lists none, within a measured bound.
func TestRemovalScanOverManyCitedChaincodes(t *testing.T) {
	if raceEnabled {
		t.Skip("run on a plain build by bin/ci's write-scaling step")
	}
	s := sqliteService(t).Typed()
	nameBounty(t, s, orchard)
	if _, err := s.ImportBookmarks(orchard, "bookmarks.html", "2026-12-02", bookmarkItems(20000)); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	cs, err := s.RemovalCandidates(time.Now().Add(RemovalAge+time.Hour), 20, nil)
	took := time.Since(start)
	if err != nil || len(cs) != 0 {
		t.Fatalf("%d candidates: %v", len(cs), err)
	}
	t.Logf("scanned 20,000 cited chain codes in %v", took)
	if took > 30*time.Second {
		t.Fatalf("the scan took %v, over 30 s", took)
	}
}
