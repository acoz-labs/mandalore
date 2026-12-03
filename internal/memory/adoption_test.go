package memory

import (
	"errors"
	"strings"
	"testing"
)

// A source `mandalore adopt` has changed keeps its 3.0 settings: the 2.x
// tools still see only 2.x registrations, and no 2.x registration can set
// the source back (#349 PR 1 review).
func TestAdoptManagedSourcesTakeNo2xRegistration(t *testing.T) {
	s := sqliteService(t)
	r, err := s.WriteFoundling(FoundlingWrite{Name: "Notes", Description: "Synthetic notes.", Source: FoundlingSource{Kind: "local", Locator: "notes-folder"},
		Pin: SourcePin{Algorithm: "sha256", Value: strings.Repeat("a", 64)}, State: "active", Reason: "added"})
	if err != nil {
		t.Fatal(err)
	}
	off := false
	if _, err := s.store.ChangeAdoptionSource(r.FoundlingID, SourceChange{InContext: &off}, s.author); err != nil {
		t.Fatal(err)
	}
	regs, err := s.store.db.registrations()
	if err != nil || len(regs) != 1 || regs[0].ID != r.ID {
		t.Fatalf("2.x registrations after a 3.0 change: %v %v", regs, err)
	}
	if _, err := s.WriteFoundling(FoundlingWrite{FoundlingID: r.FoundlingID, Supersedes: []string{r.ID}, Name: "Notes", Description: "Synthetic notes.",
		Source: FoundlingSource{Kind: "local", Locator: "notes-folder"}, Pin: SourcePin{Algorithm: "sha256", Value: strings.Repeat("a", 64)},
		State: "disconnected", Reason: "disconnect"}); !errors.Is(err, ErrAdoptManaged) {
		t.Fatalf("a 2.x registration changed an adopt-managed source: %v", err)
	}
	if _, err := s.store.RemoveAdoptionSource(r.FoundlingID, s.author); err != nil {
		t.Fatal(err)
	}
	src, err := s.store.AdoptionSourceByID(r.FoundlingID)
	if err != nil || src.State != "removed" || src.InContext {
		t.Fatalf("%+v %v", src, err)
	}
	if c, err := CheckDB(s.Root()); err != nil || !c.OK() {
		t.Fatalf("check: %+v %v", c, err)
	}
}
