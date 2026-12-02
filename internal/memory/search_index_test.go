package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/searchindex"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// indexRows dumps search_items and the FTS5 rows' text by item, for
// comparing an incremental index with a rebuilt one.
func indexRows(t *testing.T, q searchindex.Querier) []string {
	t.Helper()
	rows, err := q.QueryContext(context.Background(), `SELECT i.item_id, i.owner_id, i.class, i.scope, i.kind, i.chunk,
		i.summary, i.body, i.identifiers, f.summary, f.body, f.identifiers
		FROM search_items i JOIN search_fts f ON f.rowid = i.rowid ORDER BY i.item_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id, owner, class, summary, body, identifiers, ftsSummary, ftsBody, ftsIdentifiers string
		var scope, kind sql.NullString
		var chunk int
		if err := rows.Scan(&id, &owner, &class, &scope, &kind, &chunk, &summary, &body, &identifiers, &ftsSummary, &ftsBody, &ftsIdentifiers); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%s %s %s %v %v %d %q %q %q %q %q %q", id, owner, class, scope, kind, chunk, summary, body, identifiers, ftsSummary, ftsBody, ftsIdentifiers))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func checkIndex(t *testing.T, s *Store, when string) {
	t.Helper()
	diffs, err := searchindex.Check(context.Background(), s.db.db.Reader())
	if err != nil || len(diffs) > 0 {
		t.Fatalf("%s: index differs from history: %v %v", when, diffs, err)
	}
	if err := s.db.db.Transact(bg, func(tx *signetdb.Tx) error { return searchindex.CheckFTS(bg, tx) }); err != nil {
		t.Fatalf("%s: search_fts differs from search_items: %v", when, err)
	}
}

func keyword(t *testing.T, s *Store, query string, f searchindex.Filter) []string {
	t.Helper()
	hits, err := searchindex.Keyword(context.Background(), s.db.db.Reader(), query, f)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, h := range hits {
		ids = append(ids, h.OwnerID)
	}
	return ids
}

var everywhere = searchindex.Filter{AllScopes: true, Classes: []string{searchindex.ClassRecord, searchindex.ClassJournal}}

// After every write the scripted steps make (save, correct, name, journal,
// withdraw, restore, move, idempotent retries, promotions), the stored
// index equals the one history derives, and equals a full rebuild row for
// row.
func TestSearchIndexFollowsEveryWrite(t *testing.T) {
	s := newDB(t, "")
	svc := &Service{store: s, author: Authorship{DeviceID: "device-laptop", Actor: "Owner", Harness: "test"}}
	for _, st := range scriptedSteps() {
		st.run(svc)
		checkIndex(t, s, st.name)
	}
	before := indexRows(t, s.db.db.Reader())
	if len(before) == 0 {
		t.Fatal("nothing indexed")
	}
	if err := s.db.db.Transact(bg, func(tx *signetdb.Tx) error { return searchindex.Rebuild(bg, tx) }); err != nil {
		t.Fatal(err)
	}
	if after := indexRows(t, s.db.db.Reader()); !reflect.DeepEqual(before, after) {
		t.Fatalf("rebuild differs from the incremental index:\n%v\n%v", before, after)
	}
	// The scripted move put the raised-beds decision in the bank account.
	if got := keyword(t, s, "raised beds", searchindex.Filter{Scopes: []string{"account:bank"}}); len(got) != 1 {
		t.Errorf("moved record in its new scope: %v", got)
	}
	if got := keyword(t, s, "raised beds", searchindex.Filter{Scopes: []string{"project:garden"}}); len(got) != 0 {
		t.Errorf("moved record still in its old scope: %v", got)
	}
	if got := keyword(t, s, "garlic", searchindex.Filter{AllScopes: true, Classes: []string{searchindex.ClassJournal}}); len(got) != 1 {
		t.Errorf("journal entry: %v", got)
	}
	if got := keyword(t, s, "garlic", searchindex.Filter{AllScopes: true}); len(got) != 0 {
		t.Errorf("journal entries are found only when asked for: %v", got)
	}
}

// Only current, visible heads are hits: a superseded revision, a withdrawn
// record, a visibility conflict and unreviewed content never are; a content
// conflict shows every head; a move conflict has no current scope, so only
// an all-scope search finds it.
func TestSearchIndexHoldsOnlyVisibleCurrentHeads(t *testing.T) {
	s := sqliteService(t)
	scope := Scope{Kind: "project", ID: "states"}
	save := func(summary string) Revision {
		r, err := s.Remember(Write{Kind: "fact", Summary: summary, Body: summary + ".", Basis: "observation", Reason: "test", Scope: &scope})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	inject := func(put func() error) {
		if err := s.store.withLock(put); err != nil {
			t.Fatal(err)
		}
	}
	now := func() string { return time.Now().UTC().Format(time.RFC3339Nano) }
	clone := func(prev Revision, summary string, refs []string) Revision {
		r := prev
		r.ID, r.Summary, r.Body, r.Supersedes, r.RecordedAt, r.EffectiveFrom = NewID("revision"), summary, summary+".", []string{prev.ID}, now(), now()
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
	corrected := save("Kettle descales yearly")
	if _, err := s.Remember(Write{Kind: "fact", Summary: "Kettle descales monthly", Body: "Monthly now.", Basis: "observation", Reason: "corrected", Scope: &scope, RecordID: corrected.RecordID, Supersedes: []string{corrected.ID}}); err != nil {
		t.Fatal(err)
	}
	conflicted := save("Teapot glaze")
	clone(conflicted, "Teapot glaze blue", []string{})
	clone(conflicted, "Teapot glaze green", []string{})
	withdrawn := save("Withdrawn walnut")
	event(withdrawn.RecordID, "withdraw", []string{withdrawn.ID}, []string{})
	split := save("Split sorrel")
	event(split.RecordID, "withdraw", []string{split.ID}, []string{})
	event(split.RecordID, "restore", []string{split.ID}, []string{})
	unreviewed := save("Unreviewed umber")
	w := event(unreviewed.RecordID, "withdraw", []string{unreviewed.ID}, []string{})
	event(unreviewed.RecordID, "restore", []string{unreviewed.ID}, []string{w.ID})
	clone(unreviewed, "Unreviewed umber edited", []string{})
	moved := save("Moving marjoram")
	for _, to := range []Scope{{Kind: "project", ID: "left"}, {Kind: "project", ID: "right"}} {
		m := RecordMove{Version: 1, ID: NewID("move"), RecordID: moved.RecordID, Scope: to, Observed: []string{moved.ID}, Parents: []string{}, Reason: "clone", RecordedAt: now(), Authorship: s.author}
		inject(func() error { return s.store.db.putMove(m) })
	}
	checkIndex(t, s.store, "after the states")
	in := searchindex.Filter{Scopes: []string{"project:states"}}
	for query, want := range map[string][]string{
		"yearly":   {},
		"monthly":  {corrected.RecordID},
		"teapot":   {conflicted.RecordID, conflicted.RecordID},
		"walnut":   {},
		"sorrel":   {},
		"umber":    {},
		"marjoram": {},
	} {
		if got := keyword(t, s.store, query, in); !reflect.DeepEqual(got, want) {
			t.Errorf("%q in the scope: %v, want %v", query, got, want)
		}
	}
	if got := keyword(t, s.store, "marjoram", searchindex.Filter{AllScopes: true}); !reflect.DeepEqual(got, []string{moved.RecordID}) {
		t.Errorf("move conflict in an all-scope search: %v", got)
	}
	if got := keyword(t, s.store, "marjoram", searchindex.Filter{Scopes: []string{"project:left", "project:right"}}); len(got) != 0 {
		t.Errorf("move conflict in either destination: %v", got)
	}
}

// A write whose transaction fails changes nothing in the index.
func TestFailedWriteLeavesIndexUnchanged(t *testing.T) {
	s := sqliteService(t)
	if _, err := s.Remember(Write{Kind: "fact", Summary: "Stays put", Body: "x", Basis: "observation", Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	before := indexRows(t, s.store.db.db.Reader())
	r, src, err := s.prepareRemember(Write{Kind: "fact", Summary: "Half written", Body: "x", Basis: "observation", Reason: "test"})
	if err != nil {
		t.Fatal(err)
	}
	err = s.store.withLock(func() error {
		if err := s.store.db.putSourced(r, src); err != nil {
			return err
		}
		return errors.New("late failure")
	})
	if err == nil {
		t.Fatal("the write didn't fail")
	}
	if after := indexRows(t, s.store.db.db.Reader()); !reflect.DeepEqual(before, after) {
		t.Fatalf("a failed write changed the index:\n%v\n%v", before, after)
	}
}

// Identifiers match exactly, never by stem or by a longer version; prose
// matches by stem.
func TestKeywordIdentifiersMatchExactly(t *testing.T) {
	s := sqliteService(t)
	put := func(id, summary, body string) Revision {
		scope := Scope{Kind: "project", ID: id}
		r, err := s.Remember(Write{Kind: "fact", Summary: summary, Body: body, Basis: "observation", Reason: "test", Scope: &scope})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	inScope := put("garden", "Compost bins", "Two bins by the shed.")
	inBody := put("plants", "Bed layout", "The garden has four beds.")
	stemmed := put("gardening", "Tool shed", "Spades and forks.")
	v1 := put("release", "Server runs 2.5.1", "Pinned until 3.0.")
	v10 := put("staging", "Staging runs 2.5.10", "Ahead of the server.")
	all := searchindex.Filter{AllScopes: true}
	got := keyword(t, s.store, "garden", all)
	if len(got) == 0 || got[0] != inScope.RecordID || !slices.Contains(got, inBody.RecordID) {
		t.Errorf("garden: %v, want the garden scope's record first and the body match after it", got)
	}
	if slices.Contains(got, stemmed.RecordID) {
		t.Errorf("garden matched the gardening scope's record by stem: %v", got)
	}
	// "record" and "revision" are inside every record's and revision's ID,
	// split there by FTS5's tokenizer, but no ID is exactly either word.
	for _, q := range []string{"record", "revision", "records"} {
		if got := keyword(t, s.store, q, all); len(got) != 0 {
			t.Errorf("%q matched by a piece of an ID: %v", q, got)
		}
	}
	if got := keyword(t, s.store, "2.5.1", all); !reflect.DeepEqual(got, []string{v1.RecordID}) {
		t.Errorf("2.5.1: %v, want only %s, not %s", got, v1.RecordID, v10.RecordID)
	}
	if got := keyword(t, s.store, "planted beds", all); !slices.Contains(got, inBody.RecordID) {
		t.Errorf("stemmed prose: %v", got)
	}
	if got := keyword(t, s.store, inScope.RecordID, all); !reflect.DeepEqual(got, []string{inScope.RecordID}) {
		t.Errorf("record ID: %v", got)
	}
	// A record named by its ID ranks first even when common words in the
	// prompt match far more pieces than the text candidates hold.
	for i := range 20 {
		scope := Scope{Kind: "project", ID: "filler"}
		if _, err := s.Remember(Write{Kind: "fact", Summary: fmt.Sprintf("Shed note %d", i), Body: "The shed and the beds.", Basis: "observation", Reason: "test", Scope: &scope}); err != nil {
			t.Fatal(err)
		}
	}
	few := searchindex.Filter{AllScopes: true, Limit: 2} // 8 text candidates
	if got := keyword(t, s.store, "shed beds "+v10.RecordID, few); len(got) == 0 || got[0] != v10.RecordID {
		t.Errorf("record ID among common words: %v", got[:min(len(got), 3)])
	}
	// FTS5 syntax in a prompt is text, not a query.
	for _, q := range []string{`"`, `garden OR`, `NEAR(garden shed)`, `col:garden`, `*`, `^garden`} {
		if _, err := searchindex.Keyword(bg, s.store.db.db.Reader(), q, all); err != nil {
			t.Errorf("%q: %v", q, err)
		}
	}
}

// search_fts maps to search_items by implicit rowid. The pre-upgrade
// snapshot is taken with VACUUM INTO; the copy must still find the right
// pieces after rows were deleted from the index.
func TestIndexSurvivesVacuumInto(t *testing.T) {
	s := sqliteService(t)
	var kept []Revision
	for _, summary := range []string{"Alpha anise", "Bravo basil", "Charlie chive", "Delta dill", "Echo endive"} {
		r, err := s.Remember(Write{Kind: "fact", Summary: summary, Body: summary + ".", Basis: "observation", Reason: "test"})
		if err != nil {
			t.Fatal(err)
		}
		kept = append(kept, r)
	}
	for _, r := range kept[:3] {
		h, err := s.VisibilityHistory(r.RecordID, 0, 10)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.ChangeVisibility(context.Background(), "withdraw", VisibilityWrite{RecordID: r.RecordID, ContentHeads: h.State.ContentHeads, VisibilityHeads: h.State.VisibilityHeads, Reason: "test"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Remember(Write{Kind: "fact", Summary: "Foxtrot fennel", Body: "Fennel.", Basis: "observation", Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	copyPath := filepath.Join(t.TempDir(), "snapshot.db")
	// As the upgrade snapshot does: VACUUM INTO through its own connection.
	conn, err := sql.Open("sqlite", s.store.Root)
	if err != nil {
		t.Fatal(err)
	}
	_, err = conn.Exec("VACUUM INTO ?", copyPath)
	if cerr := conn.Close(); err != nil || cerr != nil {
		t.Fatal(err, cerr)
	}
	c, err := OpenDB(copyPath, DBOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	checkIndex(t, c, "the snapshot")
	for query, want := range map[string]int{"anise": 0, "basil": 0, "dill": 1, "endive": 1, "fennel": 1} {
		if got := keyword(t, c, query, searchindex.Filter{AllScopes: true}); len(got) != want {
			t.Errorf("%s in the snapshot: %v, want %d", query, got, want)
		}
	}
}

// A signet whose index is missing or wrong (written before the index
// existed, or tampered with) gets a fresh one when it is opened to serve.
func TestOpenRebuildsAStaleIndex(t *testing.T) {
	s := newDB(t, "")
	svc := &Service{store: s, author: Authorship{DeviceID: "device-laptop", Actor: "Owner", Harness: "test"}}
	for _, st := range scriptedSteps()[:10] {
		st.run(svc)
	}
	want := indexRows(t, s.db.db.Reader())
	path := s.Root
	if err := s.db.db.Transact(bg, func(tx *signetdb.Tx) error {
		if _, err := tx.Exec("INSERT INTO search_fts (search_fts) VALUES ('delete-all')"); err != nil {
			return err
		}
		_, err := tx.Exec("DELETE FROM search_items WHERE class = 'record'")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if diffs, err := searchindex.Check(bg, s.db.db.Reader()); err != nil || len(diffs) == 0 {
		t.Fatalf("check missed the emptied index: %v %v", diffs, err)
	}
	s.Close()
	opened, err := OpenServiceDB(path, Authorship{DeviceID: "device-laptop", Actor: "Owner", Harness: "test"}, DBOptions{Via: signetdb.ViaCLI})
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	if got := indexRows(t, opened.store.db.db.Reader()); !reflect.DeepEqual(got, want) {
		t.Fatalf("reopened index:\n%v\nwant\n%v", got, want)
	}
}

// Another process holding the write lock doesn't stop a signet with an
// exact index from opening: only the FTS5 check needed the lock, and it is
// skipped after the write wait.
func TestOpenWithAnExactIndexBesideAWriter(t *testing.T) {
	s := newDB(t, "")
	svc := &Service{store: s, author: Authorship{DeviceID: "device-laptop", Actor: "Owner", Harness: "test"}}
	if _, err := svc.Remember(Write{Kind: "fact", Summary: "Indexed", Body: "x", Basis: "observation", Reason: "test"}); err != nil {
		t.Fatal(err)
	}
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
	opened, err := OpenServiceDB(s.Root, svc.author, DBOptions{Via: signetdb.ViaCLI, WriteWait: 50 * time.Millisecond})
	if err != nil {
		t.Fatalf("open beside a writer: %v", err)
	}
	opened.Close()
}

// A search_fts that disagrees with an exact search_items (as a rowid change
// would leave it) fails FTS5's check, and opening rebuilds it.
func TestOpenRebuildsADriftedFTSTable(t *testing.T) {
	s := sqliteService(t)
	r, err := s.Remember(Write{Kind: "fact", Summary: "Quince jelly", Body: "Set with lemon.", Basis: "observation", Reason: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.db.db.Transact(bg, func(tx *signetdb.Tx) error {
		_, err := tx.Exec("INSERT INTO search_fts (search_fts) VALUES ('delete-all')")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if diffs, err := searchindex.Check(bg, s.store.db.db.Reader()); err != nil || len(diffs) != 0 {
		t.Fatalf("setup: search_items should still be exact: %v %v", diffs, err)
	}
	if err := s.store.db.db.Transact(bg, func(tx *signetdb.Tx) error { return searchindex.CheckFTS(bg, tx) }); err == nil {
		t.Fatal("FTS5's check missed the drift")
	}
	path := s.store.Root
	s.Close()
	opened, err := OpenServiceDB(path, s.author, DBOptions{Via: signetdb.ViaCLI})
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	checkIndex(t, opened.store, "after reopening")
	if got := keyword(t, opened.store, "quince", searchindex.Filter{AllScopes: true}); !reflect.DeepEqual(got, []string{r.RecordID}) {
		t.Errorf("quince: %v", got)
	}
}

// RecallableRecords holds exactly what explicit search may return in a
// scope: no content conflict, no head that isn't in effect yet, nothing
// withdrawn, nothing moved elsewhere (#296 PR 4a review).
func TestRecallableRecords(t *testing.T) {
	s := sqliteService(t)
	scope := Scope{Kind: "project", ID: "states"}
	save := func(summary string) Revision {
		r, err := s.Remember(Write{Kind: "fact", Summary: summary, Body: summary + ".", Basis: "observation", Reason: "test", Scope: &scope})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	inject := func(put func() error) {
		if err := s.store.withLock(put); err != nil {
			t.Fatal(err)
		}
	}
	at := func(d time.Duration) string { return time.Now().Add(d).UTC().Format(time.RFC3339Nano) }
	clone := func(prev Revision, summary string, effective string) Revision {
		r := prev
		r.ID, r.Summary, r.Supersedes, r.RecordedAt, r.EffectiveFrom = NewID("revision"), summary, []string{prev.ID}, at(0), effective
		r.Evidence.SourceRefs = []string{}
		refs := []string{}
		r.VisibilityRefs = &refs
		inject(func() error { return s.store.db.putRevision(r) })
		return r
	}
	plain := save("Plain")
	conflicted := save("Conflicted")
	clone(conflicted, "Conflicted A", at(0))
	clone(conflicted, "Conflicted B", at(0))
	future := save("Future")
	// A record corrected by a revision that takes effect tomorrow: the
	// index holds tomorrow's text, recall today's.
	clone(future, "Future, effective tomorrow", at(24*time.Hour))
	withdrawn := save("Withdrawn")
	wh, _ := s.VisibilityHistory(withdrawn.RecordID, 0, 10)
	if _, err := s.ChangeVisibility(context.Background(), "withdraw", VisibilityWrite{RecordID: withdrawn.RecordID, ContentHeads: wh.State.ContentHeads, VisibilityHeads: wh.State.VisibilityHeads, Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	moved := save("Moved")
	mh, _ := s.VisibilityHistory(moved.RecordID, 0, 10)
	if _, err := s.Move(MoveWrite{RecordID: moved.RecordID, Scope: Scope{Kind: "project", ID: "elsewhere"}, ContentHeads: mh.State.ContentHeads, MoveHeads: []string{}, Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	got, err := s.RecallableRecords(&scope)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got[plain.RecordID]; !ok || len(got) != 1 {
		t.Errorf("recallable: %v; want only %s (conflicted %s, future %s, withdrawn %s, moved %s)", got, plain.RecordID, conflicted.RecordID, future.RecordID, withdrawn.RecordID, moved.RecordID)
	}
	elsewhere, _ := s.RecallableRecords(&Scope{Kind: "project", ID: "elsewhere"})
	if _, ok := elsewhere[moved.RecordID]; !ok {
		t.Errorf("the moved record in its new scope: %v", elsewhere)
	}
}
