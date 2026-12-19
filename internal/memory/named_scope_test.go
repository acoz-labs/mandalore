package memory

import (
	"database/sql"
	"errors"
	"github.com/acoz-labs/mandalore/internal/searchindex"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// nameBounty names each scope that has no name yet as a bounty, as a
// test's setup does before writing into it (#389).
func nameBounty(t testing.TB, s *Service, scopes ...Scope) {
	t.Helper()
	labels, err := s.store.ScopeLabels()
	if err != nil {
		t.Fatal(err)
	}
	for _, scope := range scopes {
		if slices.ContainsFunc(labels, func(l ScopeLabel) bool { return l.Scope == scope }) {
			continue
		}
		if _, err := s.NameScope(ScopeLabelWrite{Scope: scope, Name: scope.ID, Description: "A synthetic bounty.", Reason: "Named in a synthetic test"}); err != nil {
			t.Fatal(err)
		}
	}
}

// #389: near bounties come from named scopes only, by scope ID or name:
// containment first, then edit distance, the same kind first, then ID,
// at most three.
func TestNearBounties(t *testing.T) {
	named := map[Scope][]string{
		{Kind: "project", ID: "atlas"}:        {"Atlas"},
		{Kind: "project", ID: "atlas-launch"}: {"Atlas launch"},
		{Kind: "task", ID: "atlas-launch"}:    {"Launch review"},
		{Kind: "project", ID: "p-42"}:         {"Atlas lunch"},
		{Kind: "project", ID: "orchard"}:      {"Orchard"},
		{Kind: "account", ID: "ab"}:           {"A"},
	}
	for _, c := range []struct {
		id   string
		want []string
	}{
		// atlas is contained; atlas-launch (both kinds) and p-42 (by name)
		// are one edit away, the same kind first: three at most.
		{"atlas-lanch", []string{"project/atlas", "project/atlas-launch", "project/p-42"}},
		// Contained the other way: the requested ID holds a name.
		{"project-orchard", []string{"project/orchard"}},
		{"orchrd", []string{"project/orchard"}},
		// A one-letter name doesn't match everything.
		{"zzzz-unrelated", []string{}},
	} {
		if got := nearBounties(Scope{Kind: "project", ID: c.id}, named); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.id, got, c.want)
		}
	}
	if got := nearBounties(Scope{Kind: "task", ID: "atlas-lanch"}, named); got[1] != "task/atlas-launch" {
		t.Errorf("the same kind first: %v", got)
	}
	if slug("  Atlas — Launch!! ") != "atlas-launch" {
		t.Error(slug("  Atlas — Launch!! "))
	}
}

// #389: a request accepted before its scope's check existed (a 3.0.1
// write into a scope with no label) is retried after the upgrade with the
// same key and returns its first result, writing nothing; a new request
// into that scope is refused, in either store.
func TestRetryOfAnAcceptedWriteIntoAnUnnamedScope(t *testing.T) {
	stray := Scope{Kind: "project", ID: "project-stray"}
	for name, unname := range map[string]func(*Service){
		// As 3.0.1 left it: the scope's label never existed.
		"files": func(s *Service) {
			if err := os.RemoveAll(filepath.Join(s.Root(), scopePath(stray), "labels")); err != nil {
				t.Fatal(err)
			}
		},
		// signet.db's labels are append-only; this copy drops its guard.
		"sqlite": func(s *Service) {
			db, err := sql.Open("sqlite", "file:"+s.Root())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			for _, q := range []string{"DROP TRIGGER bounty_labels_no_delete", "DROP TRIGGER bounty_label_parents_no_delete",
				"DELETE FROM bounty_label_parents", "DELETE FROM bounty_labels"} {
				if _, err := db.Exec(q); err != nil {
					t.Fatal(q, err)
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := formatTwoService(t)
			if name == "sqlite" {
				s = sqliteService(t)
			}
			nameBounty(t, s, stray)
			in := validWrite()
			in.Scope = &stray
			first, err := s.RememberIdempotent("accepted-before", in)
			if err != nil {
				t.Fatal(err)
			}
			unname(s)
			before := written(t, s.Root())
			again, err := s.RememberIdempotent("accepted-before", in)
			if err != nil || again.ID != first.ID {
				t.Fatalf("retry: %v %v", again.ID, err)
			}
			refused(t, s, "new-request", in, ErrInvalidInput, "scope project/project-stray has no bounty name")
			if after := written(t, s.Root()); !slices.Equal(after, before) {
				t.Fatalf("the retry wrote %v", after)
			}
		})
	}
}

// #389: the owner's bookmark import refuses a bounty with no name.
func TestImportBookmarksIntoAnUnnamedBounty(t *testing.T) {
	s := sqliteService(t).Typed()
	nameBounty(t, s, Scope{Kind: "project", ID: "orchards"})
	before, chaincodes := written(t, s.Root()), count(t, s, "chaincodes")
	_, err := s.ImportBookmarks(orchard, "bookmarks.html", "2026-12-02", bookmarkItems(3))
	if !errors.Is(err, ErrInvalidInput) || !strings.Contains(err.Error(), "scope project/orchard has no bounty name") || !strings.Contains(err.Error(), "nearest bounties: project/orchards") {
		t.Fatal(err)
	}
	if !slices.Equal(written(t, s.Root()), before) || count(t, s, "chaincodes") != chaincodes {
		t.Fatal("a refused import wrote")
	}
}

// count counts a table's rows in a SQLite signet.
func count(t *testing.T, s *Service, table string) int {
	t.Helper()
	var n int
	if err := s.store.db.db.Reader().QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// orchard is the synthetic bounty many tests write into.
var orchard = Scope{Kind: "project", ID: "orchard"}

// indexExact checks the search index equals one rebuilt from history.
func indexExact(t *testing.T, s *Service) {
	t.Helper()
	if diffs, err := searchindex.Check(bg, s.store.db.db.Reader()); err != nil || len(diffs) != 0 {
		t.Fatalf("index differs from history: %v %v", diffs, err)
	}
}

// str is a pointer to s, for optional string fields.
func str(s string) *string { return &s }
