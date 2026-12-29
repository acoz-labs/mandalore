package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/signetdb/signettest"
)

// ---- helpers --------------------------------------------------------------

// plantedWrites names the tests that insert writes without rows themselves,
// or roll back the tables that held them.
var plantedWrites sync.Map

func plantsWrites(t *testing.T) { plantedWrites.Store(t.Name(), true) }

func newDB(t *testing.T, signetID string) *Store {
	t.Helper()
	s, err := CreateDB(filepath.Join(t.TempDir(), "signet.db"), CreateDBInput{SignetID: signetID, Name: "Example", DeviceID: "device-laptop", DeviceLabel: "Laptop"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.Close()
		if _, planted := plantedWrites.Load(t.Name()); !planted {
			signettest.EveryWriteHasRows(t, s.Root)
		}
	})
	return s
}

func copyFixture(t *testing.T, name string) *Store {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "signet")
	if err := os.CopyFS(dir, os.DirFS(filepath.Join("testdata", "compat", name))); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func lockedPut(t *testing.T, dst *Store, what string, fn func() error) {
	t.Helper()
	if err := dst.withLock(fn); err != nil {
		t.Fatalf("copy %s: %v", what, err)
	}
}

// copyToDB copies every object of a file signet into a SQLite one with the
// backend's own writes, one write per object, in causal order. It is the
// test's stand-in for the migration PR 3 builds.
func copyToDB(t *testing.T, src, dst *Store) {
	t.Helper()
	ids, err := src.DeviceIDs()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		var d Device
		if err := readJSON(filepath.Join(src.Root, "provenance/devices", id+".json"), &d); err != nil {
			t.Fatal(err)
		}
		lockedPut(t, dst, id, func() error { return dst.db.putDevice(d) })
	}
	regs, err := src.FoundlingRegistrations()
	if err != nil {
		t.Fatal(err)
	}
	sort.SliceStable(regs, func(i, j int) bool { return regs[i].RecordedAt < regs[j].RecordedAt })
	prior := []FoundlingRegistration{}
	for _, r := range regs {
		lockedPut(t, dst, r.ID, func() error { return dst.db.putRegistration(r, prior) })
		prior = append(prior, r)
	}
	entries, err := os.ReadDir(filepath.Join(src.Root, "memory/sources"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok {
			continue
		}
		var source Source
		if err := src.readSource(id, &source); err != nil {
			t.Fatal(err)
		}
		lockedPut(t, dst, id, func() error { return dst.db.putSource(source) })
	}
	type item struct {
		at  string
		id  string
		put func() error
	}
	var items []item
	records, err := src.revisions()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range records {
		items = append(items, item{r.RecordedAt, r.ID, func() error { return dst.db.putRevision(r) }})
	}
	events, err := src.visibilityEvents()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		items = append(items, item{e.RecordedAt, e.ID, func() error { return dst.db.putVisibility(e) }})
	}
	moves, err := src.moves()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range moves {
		items = append(items, item{m.RecordedAt, m.ID, func() error { return dst.db.putMove(m) }})
	}
	labels, err := src.ScopeLabels()
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range labels {
		items = append(items, item{l.RecordedAt, l.ID, func() error { return dst.db.putLabel(l) }})
	}
	journal, err := src.journalEntries("", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range journal {
		items = append(items, item{e.RecordedAt, e.ID, func() error { return dst.db.putJournal(e) }})
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].at < items[j].at })
	for _, it := range items {
		lockedPut(t, dst, it.id, it.put)
	}
}

var rfc3339 = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?(Z|[+-]\d\d:\d\d)$`)

// norm renders a result for comparison: generated_at dropped and, when
// maskTimes is set, every timestamp replaced. Lists keep the order each
// store returns, so an ordering difference fails the comparison.
func norm(t *testing.T, v any, maskTimes bool) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	var walk func(any) any
	walk = func(x any) any {
		switch y := x.(type) {
		case map[string]any:
			delete(y, "generated_at")
			for k, v := range y {
				y[k] = walk(v)
			}
		case []any:
			for i, v := range y {
				y[i] = walk(v)
			}
		case string:
			if maskTimes && rfc3339.MatchString(y) {
				return "<time>"
			}
		}
		return x
	}
	out, _ := json.MarshalIndent(walk(doc), "", " ")
	return string(out)
}

type result struct {
	Value any
	Err   string
}

func call[T any](v T, err error) result {
	r := result{Value: v}
	if err != nil {
		r.Err = err.Error()
	}
	return r
}

// reads runs every read the 2.x tools serve and returns their results by name.
func reads(t *testing.T, s *Service, queries []string) map[string]result {
	t.Helper()
	out := map[string]result{}
	scopes, err := s.Scopes()
	out["scopes"] = call(scopes, err)
	out["scope page"] = call(s.ScopePage("", 0, 50))
	out["journal"] = call(s.JournalPage("", nil, 50))
	out["withheld"] = call(s.WithheldRecords("", nil, 0, 50))
	out["foundlings"] = call(s.FoundlingsPage(0, 50))
	out["validate"] = call(0, s.Validate())
	records, listings, err := s.store.MoveConflicts()
	out["move conflicts"] = call([]int{records, listings}, err)
	selected := []*Scope{nil}
	for _, info := range scopes {
		sc := info.Scope
		selected = append(selected, &sc)
		out["prime "+scopeKey(sc)] = call(s.Prime(sc, 16000))
		out["journal "+scopeKey(sc)] = call(s.JournalPage("", &sc, 50))
		out["withheld "+scopeKey(sc)] = call(s.WithheldRecords("", &sc, 0, 50))
	}
	for _, q := range queries {
		out["scopes query "+q] = call(s.ScopePage(q, 0, 50))
		out["recall all "+q] = call(s.RecallAllNamed(q, nil, nil, 20))
		out["journal query "+q] = call(s.JournalPage(q, nil, 50))
		for _, sc := range selected {
			key := "signet-wide"
			if sc != nil {
				key = scopeKey(*sc)
			}
			out["recall "+q+" in "+key] = call(s.Recall(q, sc, 20, 64000))
		}
	}
	all, err := s.store.revisions()
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, r := range all {
		if seen[r.RecordID] {
			continue
		}
		seen[r.RecordID] = true
		out["history "+r.RecordID] = call(s.HistoryPage(r.RecordID, 0, 50))
		out["visibility "+r.RecordID] = call(s.VisibilityHistory(r.RecordID, 0, 50))
		out["record scopes "+r.RecordID] = call(s.RecordScopes(r.RecordID))
	}
	foundlings, err := s.FoundlingsPage(0, 50)
	if err == nil {
		for _, f := range foundlings.Items {
			out["foundling "+f.FoundlingID] = call(s.Foundling(f.FoundlingID))
			out["foundling history "+f.FoundlingID] = call(s.FoundlingHistoryPage(f.FoundlingID, 0, 50))
		}
	}
	return out
}

func compareReads(t *testing.T, file, db map[string]result, maskTimes bool) {
	t.Helper()
	if len(file) != len(db) {
		t.Errorf("file signet has %d reads, signet.db %d", len(file), len(db))
	}
	names := make([]string, 0, len(file))
	for name := range file {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		a, b := norm(t, file[name], maskTimes), norm(t, db[name], maskTimes)
		if a != b {
			t.Errorf("%s differs:\nfile:   %s\nsqlite: %s", name, a, b)
		}
	}
}

func queriesFrom(t *testing.T, s *Store) []string {
	t.Helper()
	records, err := s.revisions()
	if err != nil {
		t.Fatal(err)
	}
	set := map[string]bool{"": true, "project": true, "decision": true, "no-such-word": true}
	for _, r := range records {
		words := strings.Fields(r.Summary)
		if len(words) > 0 {
			set[strings.ToLower(strings.Trim(words[0], ".,:;"))] = true
		}
		if len(words) > 2 {
			set[strings.Join(words[:3], " ")] = true
		}
	}
	out := []string{}
	for q := range set {
		out = append(out, q)
	}
	sort.Strings(out)
	return out
}

// ---- differential tests -----------------------------------------------------

// Every 2.x read gives the same result on a signet copied into signet.db as
// on the original files: the same rules and ranking, stored differently.
func TestFixtureReadsMatchOnSQLite(t *testing.T) {
	for _, fixture := range []string{"format2", "v2.2.0/format2"} {
		t.Run(fixture, func(t *testing.T) {
			src := copyFixture(t, fixture)
			dst := newDB(t, src.Signet.ID)
			copyToDB(t, src, dst)
			author := Authorship{DeviceID: "device-laptop", Actor: "Owner", Harness: "test"}
			fileSvc, dbSvc := &Service{store: src, author: author}, &Service{store: dst, author: author}
			queries := queriesFrom(t, src)
			compareReads(t, reads(t, fileSvc, queries), reads(t, dbSvc, queries), false)
			if err := dst.Validate(); err != nil {
				t.Fatal(err)
			}
			report, err := CheckDB(dst.Root)
			if err != nil || !report.OK() {
				t.Fatalf("check after copy: %+v, %v", report, err)
			}
		})
	}
}

// seeded makes NewID replay the same IDs, so two signets written in the same
// order get the same IDs and sort the same way.
func seeded(t *testing.T, seed int64) {
	t.Helper()
	old := idSource
	idSource = rand.New(rand.NewSource(seed))
	t.Cleanup(func() { idSource = old })
}

type step struct {
	name string
	run  func(s *Service) any
}

func scriptedSteps() []step {
	project := Scope{Kind: "project", ID: "garden"}
	other := Scope{Kind: "account", ID: "bank"}
	var first, second Revision
	var label ScopeLabel
	var registration FoundlingRegistration
	heads := func(s *Service, recordID string) ([]string, []string) {
		h, _ := s.VisibilityHistory(recordID, 0, 10)
		return h.State.ContentHeads, h.State.VisibilityHeads
	}
	return []step{
		{"remember signet-wide", func(s *Service) any {
			r, err := s.Remember(Write{Kind: "preference", Summary: "Prefers tea over coffee", Body: "Green tea in the morning.", Basis: "user-direction", Reason: "said so"})
			first = r
			return call(r, err)
		}},
		{"remember in project", func(s *Service) any {
			r, err := s.Remember(Write{Kind: "decision", Summary: "Garden uses raised beds", Body: "Cedar raised beds, 1.2 m wide.", Basis: "observation", Reason: "planned", Scope: &project})
			second = r
			return call(r, err)
		}},
		{"remember elsewhere", func(s *Service) any {
			return call(s.Remember(Write{Kind: "fact", Summary: "Bank account closes Fridays", Body: "Branch closes early.", Basis: "observation", Reason: "seen", Scope: &other}))
		}},
		{"correct", func(s *Service) any {
			r, err := s.Remember(Write{Kind: "preference", Summary: "Prefers tea, sometimes coffee", Body: "Coffee on weekends.", Basis: "user-direction", Reason: "corrected", RecordID: first.RecordID, Supersedes: []string{first.ID}})
			return call(r, err)
		}},
		{"stale correction refused", func(s *Service) any {
			return call(s.Remember(Write{Kind: "preference", Summary: "Stale", Body: "Stale.", Basis: "user-direction", Reason: "stale", RecordID: first.RecordID, Supersedes: []string{first.ID}}))
		}},
		{"name scope", func(s *Service) any {
			l, err := s.NameScope(ScopeLabelWrite{Scope: project, Name: "Garden", Description: "The vegetable garden.", Reason: "named"})
			label = l
			return call(l, err)
		}},
		{"rename scope", func(s *Service) any {
			return call(s.NameScope(ScopeLabelWrite{Scope: project, Name: "Kitchen garden", Description: "The vegetable garden.", Reason: "renamed", Supersedes: []string{label.ID}}))
		}},
		{"stale rename refused", func(s *Service) any {
			return call(s.NameScope(ScopeLabelWrite{Scope: project, Name: "Old", Description: "x", Reason: "stale", Supersedes: []string{label.ID}}))
		}},
		{"journal unscoped", func(s *Service) any { return call(s.AppendJournal("note", "Planted garlic", nil)) }},
		{"journal scoped", func(s *Service) any { return call(s.AppendJournal("note", "Built the beds", &project)) }},
		{"withdraw", func(s *Service) any {
			c, v := heads(s, second.RecordID)
			return call(s.ChangeVisibility(context.Background(), "withdraw", VisibilityWrite{RecordID: second.RecordID, ContentHeads: c, VisibilityHeads: v, Reason: "wrong"}))
		}},
		{"stale withdraw refused", func(s *Service) any {
			return call(s.ChangeVisibility(context.Background(), "withdraw", VisibilityWrite{RecordID: second.RecordID, ContentHeads: []string{second.ID}, VisibilityHeads: []string{}, Reason: "again"}))
		}},
		{"restore", func(s *Service) any {
			c, v := heads(s, second.RecordID)
			return call(s.ChangeVisibility(context.Background(), "restore", VisibilityWrite{RecordID: second.RecordID, ContentHeads: c, VisibilityHeads: v, Reason: "right after all"}))
		}},
		{"stale restore refused", func(s *Service) any {
			return call(s.ChangeVisibility(context.Background(), "restore", VisibilityWrite{RecordID: second.RecordID, ContentHeads: []string{second.ID}, VisibilityHeads: []string{}, Reason: "stale"}))
		}},
		{"move", func(s *Service) any {
			c, _ := heads(s, second.RecordID)
			return call(s.Move(MoveWrite{RecordID: second.RecordID, Scope: other, ContentHeads: c, MoveHeads: []string{}, Reason: "misfiled"}))
		}},
		{"stale move refused", func(s *Service) any {
			return call(s.Move(MoveWrite{RecordID: second.RecordID, Scope: project, ContentHeads: []string{second.ID}, MoveHeads: []string{}, Reason: "stale"}))
		}},
		{"idempotent remember", func(s *Service) any {
			return call(s.RememberIdempotent("key-remember-000001", Write{Kind: "fact", Summary: "Compost turns monthly", Body: "Turn it.", Basis: "observation", Reason: "seen", Scope: &project}))
		}},
		{"idempotent remember retry", func(s *Service) any {
			return call(s.RememberIdempotent("key-remember-000001", Write{Kind: "fact", Summary: "Compost turns monthly", Body: "Turn it.", Basis: "observation", Reason: "seen", Scope: &project}))
		}},
		{"idempotent remember mismatch", func(s *Service) any {
			return call(s.RememberIdempotent("key-remember-000001", Write{Kind: "fact", Summary: "Different", Body: "x", Basis: "observation", Reason: "seen"}))
		}},
		{"idempotent journal and retry", func(s *Service) any {
			a, err := s.AppendJournalIdempotent("key-journal-0000001", "note", "Watered", &project)
			b, err2 := s.AppendJournalIdempotent("key-journal-0000001", "note", "Watered", &project)
			return []result{call(a, err), call(b, err2)}
		}},
		{"idempotent name and retry", func(s *Service) any {
			in := ScopeLabelWrite{Scope: other, Name: "Bank", Description: "Accounts.", Reason: "named"}
			a, err := s.NameScopeIdempotent("key-label-00000001", in)
			b, err2 := s.NameScopeIdempotent("key-label-00000001", in)
			return []result{call(a, err), call(b, err2)}
		}},
		{"idempotent move and retry", func(s *Service) any {
			c, _ := heads(s, first.RecordID)
			in := MoveWrite{RecordID: first.RecordID, Scope: project, ContentHeads: c, MoveHeads: []string{}, Reason: "belongs to the garden"}
			a, err := s.MoveIdempotent("key-move-000000001", in)
			b, err2 := s.MoveIdempotent("key-move-000000001", in)
			return []result{call(a, err), call(b, err2)}
		}},
		{"register foundlings", func(s *Service) any {
			legacy, err := s.WriteFoundling(FoundlingWrite{Name: "Notes", Description: "Old notes.", Source: FoundlingSource{Kind: "local", Locator: "notes-folder"}, Pin: SourcePin{Algorithm: "sha256", Value: strings.Repeat("a", 64)}, State: "active", Reason: "added"})
			registration = legacy
			return call(legacy, err)
		}},
		{"promote from foundling", func(s *Service) any {
			origin := &ExternalOrigin{FoundlingID: registration.FoundlingID, RegistrationRevisionID: registration.ID, SourceIdentity: registration.Source,
				SourcePin: registration.Pin, RelativeLocator: "notes/seeds.md", ContentSHA256: strings.Repeat("b", 64), OriginalAuthor: "Owner"}
			return call(s.RememberFromFoundling(Write{Kind: "fact", Summary: "Seeds come from the co-op", Body: "Heirloom seeds.", Basis: "import", Reason: "promoted", ExternalOrigin: origin, Scope: &project}, func() error { return nil }))
		}},
		{"re-promotion of a withdrawn origin refused", func(s *Service) any {
			promoted, err := s.Recall("seeds", &project, 5, 8000)
			if err != nil || len(promoted.Current) != 1 {
				return call(0, fmt.Errorf("setup: %v %d", err, len(promoted.Current)))
			}
			c, v := heads(s, promoted.Current[0].RecordID)
			if _, err := s.ChangeVisibility(context.Background(), "withdraw", VisibilityWrite{RecordID: promoted.Current[0].RecordID, ContentHeads: c, VisibilityHeads: v, Reason: "wrong source"}); err != nil {
				return call(0, fmt.Errorf("setup withdraw: %v", err))
			}
			origin := &ExternalOrigin{FoundlingID: registration.FoundlingID, RegistrationRevisionID: registration.ID, SourceIdentity: registration.Source,
				SourcePin: registration.Pin, RelativeLocator: "notes/seeds.md", ContentSHA256: strings.Repeat("b", 64), OriginalAuthor: "Owner"}
			_, err = s.RememberFromFoundling(Write{Kind: "fact", Summary: "Seeds come from the co-op", Body: "Heirloom seeds.", Basis: "import", Reason: "promoted again", ExternalOrigin: origin, Scope: &project}, func() error { return nil })
			if !errors.Is(err, ErrVisibilityWithheld) {
				return call(0, fmt.Errorf("want withheld, got %v", err))
			}
			return call(0, err)
		}},
		{"promotion from an unknown registration refused", func(s *Service) any {
			origin := &ExternalOrigin{FoundlingID: registration.FoundlingID, RegistrationRevisionID: "registration-unknown", SourceIdentity: registration.Source,
				SourcePin: registration.Pin, RelativeLocator: "notes/seeds.md", ContentSHA256: strings.Repeat("b", 64)}
			return call(s.RememberFromFoundling(Write{Kind: "fact", Summary: "Forged citation", Body: "x", Basis: "import", Reason: "promoted", ExternalOrigin: origin}, func() error { return nil }))
		}},
		{"device enrollment", func(s *Service) any {
			return call(true, s.EnrollClientDevice(NewID("device"), "Laptop"))
		}},
	}
}

// One sequence of writes on a file signet and on signet.db gives the same
// receipts, the same refusals and the same reads.
func TestScriptedWritesMatchOnSQLite(t *testing.T) {
	fileStore := visibilityStore(t, fixtureStore(t))
	dbStore := newDB(t, fileStore.Signet.ID)
	author := Authorship{DeviceID: "device-laptop", Actor: "Owner", Harness: "test"}
	run := func(store *Store) ([]string, map[string]result) {
		seeded(t, 283)
		svc := &Service{store: store, author: author}
		var outs []string
		for _, st := range scriptedSteps() {
			got := st.run(svc)
			// The comparison means something only if each step did what it
			// says: refusals fail, everything else succeeds.
			want := strings.Contains(st.name, "refused") || strings.Contains(st.name, "mismatch")
			results := []result{}
			switch r := got.(type) {
			case result:
				results = append(results, r)
			case []result:
				results = r
			}
			for _, r := range results {
				if (r.Err != "") != want {
					t.Errorf("%s on %s: error %q", st.name, filepath.Base(store.Root), r.Err)
				}
			}
			outs = append(outs, st.name+": "+norm(t, got, true))
		}
		return outs, reads(t, svc, []string{"", "tea", "garden", "bank", "compost", "seeds"})
	}
	fileOut, fileReads := run(fileStore)
	dbOut, dbReads := run(dbStore)
	for i := range fileOut {
		if fileOut[i] != dbOut[i] {
			t.Errorf("step differs:\nfile:   %s\nsqlite: %s", fileOut[i], dbOut[i])
		}
	}
	compareReads(t, fileReads, dbReads, true)
	report, err := CheckDB(dbStore.Root)
	if err != nil || !report.OK() {
		t.Fatalf("check after writes: %+v, %v", report, err)
	}
}

// ---- SQLite-only behaviour ----------------------------------------------------

func TestFailedWriteLeavesNoRows(t *testing.T) {
	s := newDB(t, "")
	author := Authorship{DeviceID: "device-laptop", Actor: "Owner", Harness: "test"}
	svc := &Service{store: s, author: author}
	r, src, err := svc.prepareRemember(Write{Kind: "fact", Summary: "Half written", Body: "x", Basis: "observation", Reason: "test"})
	if err != nil {
		t.Fatal(err)
	}
	count := func(table string) int {
		var n int
		if err := s.db.db.Reader().QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	writes := count("writes")
	err = s.withLock(func() error {
		if err := s.db.putSourced(r, src); err != nil {
			return err
		}
		return errors.New("late failure")
	})
	if err == nil || count("writes") != writes || count("revisions") != 0 || count("evidence_sources") != 0 || count("record_state") != 0 {
		t.Fatalf("a failed write left rows: %v", err)
	}
}

func TestSecondWriterInProcessIsBusy(t *testing.T) {
	s := newDB(t, "")
	err := s.withLock(func() error {
		return s.withLock(func() error { return nil })
	})
	if !errors.Is(err, ErrWriterBusy) {
		t.Fatalf("nested write: %v", err)
	}
}

func TestCachedReadsSeeAnotherProcessWrite(t *testing.T) {
	s := newDB(t, "")
	author := Authorship{DeviceID: "device-laptop", Actor: "Owner", Harness: "test"}
	server := &Service{store: s, author: author}
	server.CacheReads()
	if p, err := server.Recall("violin", nil, 10, 8000); err != nil || len(p.Current) != 0 {
		t.Fatalf("setup: %+v %v", p, err)
	}
	other, err := OpenServiceDB(s.Root, author, DBOptions{Via: signetdb.ViaCLI})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := other.Remember(Write{Kind: "fact", Summary: "Plays the violin", Body: "Since childhood.", Basis: "observation", Reason: "said"}); err != nil {
		t.Fatal(err)
	}
	if p, err := server.Recall("violin", nil, 10, 8000); err != nil || len(p.Current) != 1 {
		t.Fatalf("cached read missed another writer: %+v %v", p, err)
	}
}

func TestCheckFindsTamperedDerivedState(t *testing.T) {
	s := newDB(t, "")
	svc := &Service{store: s, author: Authorship{DeviceID: "device-laptop", Actor: "Owner", Harness: "test"}}
	r, err := svc.Remember(Write{Kind: "fact", Summary: "Owns a bicycle", Body: "Blue.", Basis: "observation", Reason: "seen"})
	if err != nil {
		t.Fatal(err)
	}
	if report, err := CheckDB(s.Root); err != nil || !report.OK() {
		t.Fatalf("fresh check: %+v %v", report, err)
	}
	raw, err := sql.Open("sqlite", "file:"+s.Root)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec("UPDATE record_state SET visibility = 'withdrawn' WHERE record_id = ?", r.RecordID); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("DELETE FROM item_ids WHERE id = ?", r.ID); err != nil {
		t.Fatal(err)
	}
	report, err := CheckDB(s.Root)
	if err != nil || report.OK() || len(report.RecordState) != 1 || len(report.ItemIDs) != 1 {
		t.Fatalf("tampering not found: %+v %v", report, err)
	}
	if !strings.Contains(fmt.Sprint(report.RecordState), r.RecordID) {
		t.Fatalf("report doesn't name the record: %+v", report)
	}
}

func TestNonUTCTimesAreRefusedNotRewritten(t *testing.T) {
	s := newDB(t, "")
	r := Revision{RecordedAt: "2026-01-02T03:04:05+02:00"}
	err := s.withLock(func() error {
		return s.db.record(s.db.tx, Authorship{DeviceID: "device-laptop", Actor: "Owner", Harness: "test"}, r.RecordedAt)
	})
	if err == nil || !strings.Contains(err.Error(), "UTC") {
		t.Fatalf("offset time: %v", err)
	}
}

// record_state agrees with the 2.x rules for every visibility and move
// state, checked against a mapping written here, not deriveStates's own.
func TestRecordStateMatchesTwoXStates(t *testing.T) {
	s := sqliteService(t)
	scope := Scope{Kind: "project", ID: "states"}
	save := func(summary string) Revision {
		r, err := s.Remember(Write{Kind: "fact", Summary: summary, Body: summary + ".", Basis: "observation", Reason: "test", Scope: &scope})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	// inject writes a document as another clone would, without the guards.
	inject := func(put func() error) {
		if err := s.store.withLock(put); err != nil {
			t.Fatal(err)
		}
	}
	now := func() string { return time.Now().UTC().Format(time.RFC3339Nano) }
	clone := func(prev Revision, summary string, refs []string) Revision {
		r := prev
		r.ID, r.Summary, r.Supersedes, r.RecordedAt, r.EffectiveFrom = NewID("revision"), summary, []string{prev.ID}, now(), now()
		r.Evidence.SourceRefs = []string{}
		r.VisibilityRefs = &refs
		inject(func() error { return s.store.db.putRevision(r) })
		return r
	}
	event := func(recordID, action string, observed, parents []string) VisibilityEvent {
		e := VisibilityEvent{Version: 1, ID: NewID("visibility"), RecordID: recordID, Action: action, Observed: observed, Parents: parents, Reason: "clone", RecordedAt: now(), Authorship: s.author}
		inject(func() error { return s.store.db.putVisibility(e) })
		return e
	}
	visible := save("Plain visible record")
	conflicted := save("Content conflict record")
	clone(conflicted, "Clone A", []string{})
	clone(conflicted, "Clone B", []string{})
	withdrawn := save("Withdrawn record")
	event(withdrawn.RecordID, "withdraw", []string{withdrawn.ID}, []string{})
	split := save("Visibility conflict record")
	event(split.RecordID, "withdraw", []string{split.ID}, []string{})
	event(split.RecordID, "restore", []string{split.ID}, []string{})
	unreviewed := save("Unreviewed record")
	w := event(unreviewed.RecordID, "withdraw", []string{unreviewed.ID}, []string{})
	event(unreviewed.RecordID, "restore", []string{unreviewed.ID}, []string{w.ID})
	clone(unreviewed, "Correction that never saw the restore", []string{})
	moved := save("Move conflict record")
	for _, to := range []Scope{{Kind: "project", ID: "left"}, {Kind: "project", ID: "right"}} {
		m := RecordMove{Version: 1, ID: NewID("move"), RecordID: moved.RecordID, Scope: to, Observed: []string{moved.ID}, Parents: []string{}, Reason: "clone", RecordedAt: now(), Authorship: s.author}
		inject(func() error { return s.store.db.putMove(m) })
	}

	records, err := s.store.revisions()
	if err != nil {
		t.Fatal(err)
	}
	states, err := s.store.validateGraphState(records, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		visible.RecordID: "visible", conflicted.RecordID: "visible", withdrawn.RecordID: "withdrawn",
		split.RecordID: "conflict", unreviewed.RecordID: "withdrawn", moved.RecordID: "visible",
	}
	twoX := map[string]string{
		visible.RecordID: "visible", conflicted.RecordID: "content-conflict", withdrawn.RecordID: "withdrawn",
		split.RecordID: "visibility-conflict", unreviewed.RecordID: "unreviewed-content", moved.RecordID: "visible",
	}
	stored, err := storedStates(s.store.db.db.Reader())
	if err != nil {
		t.Fatal(err)
	}
	for id, visibility := range want {
		if states[id].State != twoX[id] {
			t.Fatalf("setup: %s is %s in 2.x, want %s", id, states[id].State, twoX[id])
		}
		row := stored[id]
		if row.visibility != visibility {
			t.Errorf("%s (2.x %s): record_state visibility %s, want %s", id, twoX[id], row.visibility, visibility)
		}
		if row.content != (id == conflicted.RecordID) {
			t.Errorf("%s: content_conflict %v", id, row.content)
		}
		if row.move != (id == moved.RecordID) || row.scope.Valid == (id == moved.RecordID) {
			t.Errorf("%s: move_conflict %v, scope %v", id, row.move, row.scope)
		}
		if !row.move && row.scope.String != scopeKey(scope) {
			t.Errorf("%s: current_scope %q", id, row.scope.String)
		}
		var heads []string
		if err := json.Unmarshal([]byte(row.heads), &heads); err != nil || !reflect.DeepEqual(heads, states[id].ContentHeads) {
			t.Errorf("%s: heads %s, want %v", id, row.heads, states[id].ContentHeads)
		}
	}
	if report, err := CheckDB(s.store.Root); err != nil || !report.OK() {
		t.Fatalf("check: %+v %v", report, err)
	}
}

// A second writer connection (to SQLite, the same as another process) gets
// the 2.x busy refusal, not a raw SQLite error, once the busy timeout ends.
func TestSecondWriterProcessIsBusy(t *testing.T) {
	s := newDB(t, "")
	held, err := sql.Open("sqlite", "file:"+s.Root+"?_pragma=busy_timeout(0)")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	conn, err := held.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer conn.ExecContext(context.Background(), "ROLLBACK")
	svc := &Service{store: s, author: Authorship{DeviceID: "device-laptop", Actor: "Owner", Harness: "test"}}
	if _, err := svc.Remember(Write{Kind: "fact", Summary: "Blocked", Body: "x", Basis: "observation", Reason: "test"}); !errors.Is(err, ErrWriterBusy) {
		t.Fatalf("second writer: %v", err)
	}
}

// A visibility decision whose transaction fails to commit isn't reported
// as saved.
func TestFailedVisibilityCommitIsNotDurable(t *testing.T) {
	s := sqliteService(t)
	r, err := s.Remember(Write{Kind: "fact", Summary: "Owns a kayak", Body: "Red.", Basis: "observation", Reason: "seen"})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", "file:"+s.Root())
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	// The write's own derived-state update now fails, after the event insert.
	if _, err := raw.Exec("DROP TABLE record_state"); err != nil {
		t.Fatal(err)
	}
	out, err := s.ChangeVisibility(context.Background(), "withdraw", VisibilityWrite{RecordID: r.RecordID, ContentHeads: []string{r.ID}, VisibilityHeads: []string{}, Reason: "test"})
	if err == nil || out.DurableLocally || out.State != nil {
		t.Fatalf("failed commit reported %+v, %v", out, err)
	}
	var n int
	if err := raw.QueryRow("SELECT count(*) FROM visibility_events").Scan(&n); err != nil || n != 0 {
		t.Fatalf("events after a failed commit: %d %v", n, err)
	}
}
