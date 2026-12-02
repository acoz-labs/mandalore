package memory

import (
	"context"
	"slices"
	"testing"
	"time"
)

// A chain code is a removal candidate once no current version cites it
// and it is 7 days old: never cited, cited only by a superseded revision,
// a withdrawn record, an archived puck or a removed block. One a current
// version cites, a younger one, and a removed one aren't.
func TestRemovalCandidates(t *testing.T) {
	s := sqliteService(t).Typed()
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
	never, current, superseded, withdrawn, archived, block, removedBlock, removed := doc("never"), doc("current"), doc("superseded"), doc("withdrawn"), doc("archived"), doc("block"), doc("removed-block"), doc("removed")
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
	blocks := func(key, id string) PuckReceipt {
		return savePuck(t, s, "rm-puck-"+key, PuckWrite{Scope: &orchard, Title: str(key), Blocks: []BlockWrite{{Type: "html", HTML: str("<p>x</p>"), Cites: &[]CiteWrite{{ChaincodeID: id}}}}})
	}
	blocks("block", block)
	a := blocks("archived", archived)
	savePuck(t, s, "rm-puck-archive", PuckWrite{PuckID: a.PuckID, Archived: ptrTo(true)})
	rb := blocks("removed-block", removedBlock)
	savePuck(t, s, "rm-puck-remove", PuckWrite{PuckID: rb.PuckID, Blocks: []BlockWrite{{BlockID: rb.Blocks[0].BlockID, BaseVersion: rb.Blocks[0].VersionID, Remove: true}}})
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
	want := []string{never, superseded, withdrawn, archived, removedBlock}
	if !slices.Equal(got, want) {
		t.Fatalf("candidates %v, want %v (oldest first)", got, want)
	}
	if cs, _ := s.RemovalCandidates(time.Now().Add(RemovalAge+time.Hour), 2, nil); len(cs) != 2 || cs[0].ChaincodeID != never {
		t.Fatalf("limit %v", cs)
	}
	if cs, _ := s.RemovalCandidates(time.Now().Add(RemovalAge+time.Hour), 20, func(c RemovalCandidate) bool { return c.ChaincodeID == never }); len(cs) != 4 {
		t.Fatalf("skip %v", cs)
	}
	for id, cited := range map[string]bool{current: true, block: true, never: false, superseded: false} {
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

func ptrTo[T any](v T) *T { return &v }
