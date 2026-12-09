package memory

import (
	"errors"
	"testing"
)

// A takeaway names the board element it came from (#419): saved with a
// live element of the puck's board, listed on the puck with it, marked
// deleted once the board deletes it, and carried on by a restore even
// then. An unknown or deleted element, or one with no board, is refused.
func TestTakeawayNamesItsElement(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	raws, checked := agentScene(bel("frame-a", 0, 0, 0, false), bel("note-b", 1, 0, 0, false))
	p := savePuck(t, s, "refs-puck-0001", PuckWrite{Scope: &orchard, Title: str("Plan"), Blocks: []BlockWrite{{Type: "board", Elements: raws, Board: checked}}})
	board := p.Blocks[0].BlockID
	save := func(key, summary string, link PuckLink, recordID string, supersedes ...string) (Revision, error) {
		w := validWrite()
		w.Summary, w.Scope, w.Puck, w.RecordID, w.Supersedes = summary, &orchard, &link, recordID, supersedes
		return s.RememberIdempotent(key, w)
	}
	first, err := save("refs-save-0001", "From the frame", PuckLink{PuckID: p.PuckID, Element: "frame-a"}, "")
	if err != nil {
		t.Fatal(err)
	}
	for name, link := range map[string]PuckLink{
		"unknown element": {PuckID: p.PuckID, Element: "nowhere"},
		"long element":    {PuckID: p.PuckID, Element: string(make([]byte, 65))},
		"another block":   {PuckID: p.PuckID, BlockID: "blk-elsewhere", Element: "frame-a"},
	} {
		if _, err := save("refs-bad-"+name, "Refused", link, ""); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%s: %v", name, err)
		}
	}
	got, err := s.Puck(p.PuckID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Takeaways) != 1 || got.Takeaways[0].Element != "frame-a" || got.Takeaways[0].BlockID != board || got.Takeaways[0].Deleted {
		t.Fatalf("takeaways: %+v", got.Takeaways)
	}
	// The frame is deleted: the takeaway says so, a new save naming it is
	// refused, and a later revision without a puck link, restored back,
	// carries the element on.
	seq := got.Seq
	raws, checked = agentScene(bel("note-b", 1, 0, 0, false))
	savePuck(t, s, "refs-puck-0002", PuckWrite{PuckID: p.PuckID, Blocks: []BlockWrite{{BlockID: board, BaseSeq: &seq, Elements: raws, Board: checked}}})
	if got, _ = s.Puck(p.PuckID); len(got.Takeaways) != 1 || !got.Takeaways[0].Deleted {
		t.Fatalf("after the delete: %+v", got.Takeaways)
	}
	if _, err := save("refs-save-0002", "Refused", PuckLink{PuckID: p.PuckID, Element: "frame-a"}, ""); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("a deleted element: %v", err)
	}
	w := validWrite()
	w.Summary, w.Scope, w.RecordID, w.Supersedes = "Plain", &orchard, first.RecordID, []string{first.ID}
	plain, err := s.RememberIdempotent("refs-save-0003", w)
	if err != nil {
		t.Fatal(err)
	}
	var back Revision
	if err := s.Batch(func(b *Batch) error {
		var err error
		back, err = b.RestoreRevision(first.RecordID, plain.ID, first.ID, orchard, "revert upkeep job job-x")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	got, _ = s.Puck(p.PuckID)
	if len(got.Takeaways) != 2 || got.Takeaways[0].RevisionID != back.ID || got.Takeaways[0].Element != "frame-a" || !got.Takeaways[0].Deleted {
		t.Fatalf("after the restore: %+v", got.Takeaways)
	}
	check, err := CheckDB(s.Root())
	if err != nil || !check.OK() {
		t.Fatalf("check: %+v %v", check, err)
	}
}

// A puck with no board can't name an element: an archived puck whose
// blocks the one-canvas migration retired has none.
func TestElementNeedsABoard(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	p := savePuck(t, s, "refs-noboard-01", PuckWrite{Scope: &orchard, Title: str("Plan")})
	w := validWrite()
	w.Summary, w.Scope, w.Puck = "From nowhere", &orchard, &PuckLink{PuckID: p.PuckID, Element: "frame-a"}
	if _, err := s.RememberIdempotent("refs-noboard-02", w); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("an element of an empty board: %v", err)
	}
}
