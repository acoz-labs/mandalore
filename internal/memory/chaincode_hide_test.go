package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/searchindex"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// hideState is everything a hide may touch of a chain code: its text, its
// snapshot's bytes, its search pieces (with their labels) and its context
// labels, as rows.
func hideState(t *testing.T, s *Service, id string) string {
	t.Helper()
	db := s.store.db.db.Reader()
	var b strings.Builder
	for _, q := range []string{
		"SELECT text FROM chaincode_text WHERE chaincode_id = ?",
		"SELECT b.sha256 || ':' || length(b.data) FROM chaincodes c JOIN blobs b ON b.sha256 = c.blob_sha256 WHERE c.chaincode_id = ?",
		"SELECT item_id || '|' || chunk || '|' || COALESCE(label, '') || '|' || summary || '|' || body FROM search_items WHERE owner_id = ? ORDER BY item_id",
		"SELECT chunk || '|' || label || '|' || write_id FROM context_labels WHERE owner_id = ? ORDER BY chunk, write_id",
	} {
		rows, err := db.Query(q, id)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintln(&b, v)
		}
		rows.Close()
		fmt.Fprintln(&b, "--")
	}
	return b.String()
}

func hide(t *testing.T, s *Service, id string) string {
	t.Helper()
	var event string
	if err := s.Batch(func(b *Batch) (err error) {
		event, err = b.HideChaincode(id, "upkeep: organisation-audit: uncited")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return event
}

func hidden(t *testing.T, s *Service, id string) bool {
	t.Helper()
	st, err := s.RemovalState(id)
	if err != nil {
		t.Fatal(err)
	}
	return st.Hidden
}

// lastUnhideWrite is the write of a chain code's newest event, which must
// be an unhide.
func lastUnhideWrite(t *testing.T, s *Service, id string) string {
	t.Helper()
	var action, write string
	if err := s.store.db.db.Reader().QueryRow(`SELECT h.action, h.write_id FROM chaincode_hides h WHERE h.chaincode_id = ?
		AND NOT EXISTS (SELECT 1 FROM chaincode_hides c WHERE c.parent_id = h.event_id)`, id).Scan(&action, &write); err != nil {
		t.Fatal(err)
	}
	if action != "unhide" {
		t.Fatalf("%s's newest event is %s", id, action)
	}
	return write
}

// A hide keeps the text, the snapshot's bytes and the context labels, and
// takes the chain code out of search, get's text, the snapshot route and
// labelling; unhiding it puts back exactly what was there. A cited,
// removed or already hidden chain code isn't hidden, and only the newest
// hide is undone.
func TestHideKeepsEverythingAndUnhideRestoresIt(t *testing.T) {
	s := sqliteService(t).Typed()
	id := capture(t, s, "hide-page", fetchedPage("https://example.com/hide", "<p>hide</p>", "# Hedges\nLay the hedge in winter.")).ChaincodeID
	piece := Piece{ItemID: id + "#0", Class: searchindex.ClassChaincode, OwnerID: id, Chunk: 0}
	if err := s.Batch(func(b *Batch) error { return b.LabelPiece(piece, "Laying a hedge in winter") }); err != nil {
		t.Fatal(err)
	}
	before := hideState(t, s, id)
	if !strings.Contains(before, "Laying a hedge in winter") {
		t.Fatalf("the label isn't indexed: %s", before)
	}
	view, err := s.GetChaincode(id, 5, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	sha := *view.SHA256

	event := hide(t, s, id)
	if !hidden(t, s, id) {
		t.Fatal("not hidden")
	}
	var pieces int
	if err := s.store.db.db.Reader().QueryRow("SELECT count(*) FROM search_items WHERE owner_id = ?", id).Scan(&pieces); err != nil || pieces != 0 {
		t.Fatalf("%d pieces indexed while hidden: %v", pieces, err)
	}
	if v, err := s.GetChaincode(id, 5, 0, 1000); err != nil || !v.Hidden || v.Text != nil || v.Removed {
		t.Fatalf("get while hidden: %+v %v", v, err)
	}
	if _, err := s.store.db.db.ServedBlob(context.Background(), sha); !errors.Is(err, signetdb.ErrSnapshotRemoved) {
		t.Fatalf("the snapshot was served while hidden: %v", err)
	}
	if err := s.Batch(func(b *Batch) error { return b.LabelPiece(piece, "Again") }); !errors.Is(err, ErrStaleHeads) {
		t.Fatalf("labelled while hidden: %v", err)
	}
	var text int
	if err := s.store.db.db.Reader().QueryRow("SELECT count(*) FROM chaincode_text WHERE chaincode_id = ?", id).Scan(&text); err != nil || text != 1 {
		t.Fatalf("the text went: %d %v", text, err)
	}
	if err := s.Batch(func(b *Batch) error { _, err := b.HideChaincode(id, "again"); return err }); !errors.Is(err, ErrStaleHeads) {
		t.Fatalf("hidden twice: %v", err)
	}
	if err := s.Batch(func(b *Batch) error { _, err := b.UnhideChaincode(id, "hide-other", "revert"); return err }); !errors.Is(err, ErrStaleHeads) {
		t.Fatalf("unhid by another hide: %v", err)
	}

	if err := s.Batch(func(b *Batch) error { _, err := b.UnhideChaincode(id, event, "revert upkeep job job-x"); return err }); err != nil {
		t.Fatal(err)
	}
	if after := hideState(t, s, id); after != before {
		t.Fatalf("unhiding didn't restore the chain code exactly:\nbefore %s\nafter  %s", before, after)
	}
	if v, err := s.GetChaincode(id, 5, 0, 1000); err != nil || v.Hidden || v.Text == nil {
		t.Fatalf("get after unhiding: %+v %v", v, err)
	}
	if data, err := s.store.db.db.ServedBlob(context.Background(), sha); err != nil || string(data) != "<p>hide</p>" {
		t.Fatalf("the snapshot after unhiding: %q %v", data, err)
	}
	if err := s.Batch(func(b *Batch) error { _, err := b.UnhideChaincode(id, event, "again"); return err }); !errors.Is(err, ErrStaleHeads) {
		t.Fatalf("unhid twice: %v", err)
	}

	cited := capture(t, s, "hide-cited", fetchedPage("https://example.com/cited", "<p>cited</p>", "Cited text")).ChaincodeID
	w := validWrite()
	w.Cites = &[]CiteWrite{{ChaincodeID: cited}}
	if _, err := s.RememberIdempotent("hide-cite-0001", w); err != nil {
		t.Fatal(err)
	}
	removed := capture(t, s, "hide-removed", fetchedPage("https://example.com/removed", "<p>removed</p>", "Removed text")).ChaincodeID
	removeChaincode(t, s, removed)
	for name, other := range map[string]string{"cited": cited, "removed before 3.4": removed} {
		if err := s.Batch(func(b *Batch) error { _, err := b.HideChaincode(other, "x"); return err }); !errors.Is(err, ErrStaleHeads) {
			t.Errorf("%s: hidden: %v", name, err)
		}
	}
	if check, err := CheckDB(s.Root()); err != nil || !check.OK() {
		t.Fatalf("database check: %+v %v", check, err)
	}
}

// Every write that makes a hidden chain code cited again, or captures its
// bytes again, unhides it in that same write: a save citing it, a save
// carrying a withdrawn record's citation forward, a restore of the record
// that cited it, an unarchive of the puck that cited it, a capture of the
// same bytes and a bookmark import that reuses it. Withdrawing the citing
// record again doesn't hide it again.
func TestCitingAHiddenChaincodeUnhidesIt(t *testing.T) {
	s := sqliteService(t).Typed()
	nameBounty(t, s, orchard)
	page := func(key string) string {
		return capture(t, s, "unhide-"+key, fetchedPage("https://example.com/"+key, "<p>"+key+"</p>", "Text of "+key)).ChaincodeID
	}
	withdraw := func(recordID string) {
		st := currentHeads(t, s, recordID)
		if _, err := s.ChangeVisibility(context.Background(), "withdraw", VisibilityWrite{RecordID: recordID, ContentHeads: st.ContentHeads, VisibilityHeads: st.VisibilityHeads, Reason: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	citing := func(key, id string) Revision {
		w := validWrite()
		w.Summary, w.Cites = "Cites "+key, &[]CiteWrite{{ChaincodeID: id}}
		r, err := s.RememberIdempotent("unhide-save-"+key, w)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	unhiddenBy := func(name, id, write string) {
		t.Helper()
		if hidden(t, s, id) {
			t.Fatalf("%s: still hidden", name)
		}
		if got := lastUnhideWrite(t, s, id); write != "" && got != write {
			t.Fatalf("%s: unhidden by write %s, not the citing write %s", name, got, write)
		}
	}
	writeOf := func(table, key, id string) string {
		var w string
		if err := s.store.db.db.Reader().QueryRow("SELECT write_id FROM "+table+" WHERE "+key+" = ? ORDER BY rowid DESC LIMIT 1", id).Scan(&w); err != nil {
			t.Fatal(err)
		}
		return w
	}

	// A new save citing it.
	saved := page("saved")
	hide(t, s, saved)
	r := citing("saved", saved)
	unhiddenBy("a save", saved, writeOf("revisions", "revision_id", r.ID))
	withdraw(r.RecordID)
	if hidden(t, s, saved) {
		t.Fatal("withdrawing the citing record hid it again")
	}

	// A restore of the record that cited it.
	restored := page("restored")
	gone := citing("restored", restored)
	withdraw(gone.RecordID)
	hide(t, s, restored)
	st := currentHeads(t, s, gone.RecordID)
	v, err := s.ChangeVisibility(context.Background(), "restore", VisibilityWrite{RecordID: gone.RecordID, ContentHeads: st.ContentHeads, VisibilityHeads: st.VisibilityHeads, Reason: "x"})
	if err != nil {
		t.Fatal(err)
	}
	unhiddenBy("a restore", restored, writeOf("visibility_events", "event_id", v.EventID))

	// A correction of the withdrawn record, carrying its citation forward.
	carried := page("carried")
	old := citing("carried", carried)
	withdraw(old.RecordID)
	hide(t, s, carried)
	fix := validWrite()
	fix.Summary, fix.RecordID, fix.Supersedes = "Cites carried, corrected", old.RecordID, []string{old.ID}
	next, err := s.RememberIdempotent("unhide-carry", fix)
	if err != nil {
		t.Fatal(err)
	}
	unhiddenBy("a carried citation", carried, writeOf("revisions", "revision_id", next.ID))

	// An unarchive of the puck that cited it.
	drawn := page("drawn")
	p := savePuck(t, s, "unhide-puck-1", PuckWrite{Scope: &orchard, Title: str("P"), Blocks: []BlockWrite{{Type: "html", HTML: str("<p>x</p>"), Cites: &[]CiteWrite{{ChaincodeID: drawn}}}}})
	savePuck(t, s, "unhide-puck-2", PuckWrite{PuckID: p.PuckID, Archived: ptrTo(true)})
	hide(t, s, drawn)
	savePuck(t, s, "unhide-puck-3", PuckWrite{PuckID: p.PuckID, Archived: ptrTo(false)})
	unhiddenBy("an unarchive", drawn, writeOf("puck_versions", "puck_id", p.PuckID))

	// A capture of the same bytes.
	again := page("again")
	hide(t, s, again)
	re := capture(t, s, "unhide-again-2", fetchedPage("https://example.org/mirror", "<p>again</p>", "Text of again"))
	if re.ChaincodeID != again || !re.Deduplicated {
		t.Fatalf("the capture didn't reuse the hidden chain code: %+v", re)
	}
	unhiddenBy("a capture", again, writeOf("chaincode_captures", "chaincode_id", again))

	// A bookmark import reusing a hidden bookmark.
	first, err := s.ImportBookmarks(orchard, "bookmarks.html", "2026-12-01", bookmarkItems(1))
	if err != nil {
		t.Fatal(err)
	}
	withdraw(first.RecordID)
	var mark string
	if err := s.store.db.db.Reader().QueryRow("SELECT chaincode_id FROM chaincodes WHERE kind = 'bookmark'").Scan(&mark); err != nil {
		t.Fatal(err)
	}
	hide(t, s, mark)
	second, err := s.ImportBookmarks(orchard, "bookmarks.html", "2026-12-02", bookmarkItems(1))
	if err != nil || second.Reused != 1 {
		t.Fatalf("the import didn't reuse the hidden bookmark: %+v %v", second, err)
	}
	unhiddenBy("a bookmark import", mark, writeOf("revisions", "revision_id", second.RevisionID))

	// A new block in a live puck citing it (code review round 1).
	blocked := page("blocked")
	hide(t, s, blocked)
	bp := savePuck(t, s, "unhide-puck-4", PuckWrite{Scope: &orchard, Title: str("Q"), Blocks: []BlockWrite{{Type: "html", HTML: str("<p>y</p>"), Cites: &[]CiteWrite{{ChaincodeID: blocked}}}}})
	unhiddenBy("a block version", blocked, writeOf("puck_versions", "puck_id", bp.PuckID))

	// A droid revert restoring a revision that cited it (RestoreRevision).
	earlier := page("earlier")
	cited := citing("earlier", earlier)
	drop := validWrite()
	drop.Summary, drop.RecordID, drop.Supersedes, drop.Cites = "Cites nothing now", cited.RecordID, []string{cited.ID}, &[]CiteWrite{}
	plain, err := s.RememberIdempotent("unhide-drop", drop)
	if err != nil {
		t.Fatal(err)
	}
	hide(t, s, earlier)
	var back Revision
	if err := s.Batch(func(b *Batch) error {
		var err error
		back, err = b.RestoreRevision(cited.RecordID, plain.ID, cited.ID, plain.Scope, "revert upkeep job job-x")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	unhiddenBy("a restored revision", earlier, writeOf("revisions", "revision_id", back.ID))

	// One write naming a hidden chain code twice unhides it once (the
	// save de-duplicates its citations; unhideAmong's DISTINCT is a
	// second guard).
	twice := page("twice")
	hide(t, s, twice)
	w := validWrite()
	w.Summary, w.Cites = "Cites twice", &[]CiteWrite{{ChaincodeID: twice}, {ChaincodeID: twice}}
	r2, err := s.RememberIdempotent("unhide-save-twice", w)
	if err != nil {
		t.Fatalf("citing a hidden chain code twice: %v", err)
	}
	unhiddenBy("two citations in one write", twice, writeOf("revisions", "revision_id", r2.ID))

	if check, err := CheckDB(s.Root()); err != nil || !check.OK() {
		t.Fatalf("database check: %+v %v", check, err)
	}
}

// The database check names a hidden chain code a current version cites:
// a write path that missed its unhide.
func TestCheckFindsACitedHiddenChaincode(t *testing.T) {
	s := sqliteService(t).Typed()
	id := capture(t, s, "check-hidden", fetchedPage("https://example.com/c", "<p>c</p>", "Checked text")).ChaincodeID
	w := validWrite()
	w.Cites = &[]CiteWrite{{ChaincodeID: id}}
	if _, err := s.RememberIdempotent("check-hidden-save", w); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", "file:"+s.Root())
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`INSERT INTO chaincode_hides (event_id, chaincode_id, action, reason, write_id)
		SELECT 'hide-planted', ?, 'hide', 'planted', write_id FROM writes ORDER BY rowid DESC LIMIT 1`, id); err != nil {
		t.Fatal(err)
	}
	check, err := CheckDB(s.Root())
	if err != nil {
		t.Fatal(err)
	}
	if check.OK() || !slices.ContainsFunc(check.Items, func(p string) bool { return strings.Contains(p, "hidden chain code that a current version cites: "+id) }) {
		t.Fatalf("the check didn't name the planted hide: %+v", check)
	}
}

// The audit's scan leaves out, in its statement, every chain code ever
// hidden and those named to exclude (#415 plan review M2): 250 hidden or
// unhidden chain codes older than a real candidate don't fill its limit.
func TestRemovalScanSkipsHiddenInTheStatement(t *testing.T) {
	s := sqliteService(t).Typed()
	var ids []string
	for i := range 252 {
		ids = append(ids, capture(t, s, fmt.Sprintf("scan-%03d", i), fetchedPage(fmt.Sprintf("https://example.com/scan/%d", i), fmt.Sprintf("<p>%d</p>", i), fmt.Sprintf("Text %d", i))).ChaincodeID)
	}
	for i, id := range ids[:250] {
		event := hide(t, s, id)
		if i%2 == 1 {
			if err := s.Batch(func(b *Batch) error { _, err := b.UnhideChaincode(id, event, "revert upkeep job job-x"); return err }); err != nil {
				t.Fatal(err)
			}
		}
	}
	later := time.Now().Add(RemovalAge + time.Hour)
	cs, err := s.RemovalCandidates(later, 20, nil)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range cs {
		got = append(got, c.ChaincodeID)
	}
	if !slices.Equal(got, ids[250:]) {
		t.Fatalf("candidates %v, want the two never hidden %v", got, ids[250:])
	}
	if cs, err := s.RemovalCandidates(later, 20, []string{ids[250]}); err != nil || len(cs) != 1 || cs[0].ChaincodeID != ids[251] {
		t.Fatalf("excluded: %+v %v", cs, err)
	}
	plan := queryPlan(t, s.store.db.db.Reader(), sqlRemovalScan, later.UnixNano(), "[]", 20)
	if !strings.Contains(plan, "INDEX chaincode_hides_by_chaincode") {
		t.Fatalf("the scan doesn't read hides by their index:\n%s", plan)
	}
}

// Code review round 1, M3: the database check, which import runs, refuses
// every hide chain the write path never makes, as it does link events'.
func TestDatabaseCheckRefusesBadHideChains(t *testing.T) {
	const latest = " FROM writes ORDER BY rowid DESC LIMIT 1"
	event := func(id, chaincode, parent, action string) string {
		return "INSERT INTO chaincode_hides (event_id, chaincode_id, parent_id, action, reason, write_id) SELECT '" + id + "', '" + chaincode + "', " + parent + ", '" + action + "', 'r', write_id" + latest
	}
	plants := map[string][]string{
		"a first unhide":                 {event("chh-x", "$B", "NULL", "unhide")},
		"two first events":               {event("chh-x", "$B", "NULL", "hide"), event("chh-y", "$B", "NULL", "hide")},
		"two hides in a row":             {event("chh-x", "$B", "NULL", "hide"), event("chh-y", "$B", "'chh-x'", "hide")},
		"an event of another chain code": {event("chh-x", "$B", "'$E'", "unhide")},
		"events with no first event": {"BEGIN; PRAGMA defer_foreign_keys = ON; " + event("chh-x", "$B", "'chh-y'", "hide") + "; " +
			event("chh-y", "$B", "'chh-x'", "unhide") + "; COMMIT"},
		"an unknown chain code": {"PRAGMA foreign_keys = OFF", event("chh-x", "chc-unknown", "NULL", "hide"), "PRAGMA foreign_keys = ON"},
	}
	for name, stmts := range plants {
		t.Run(name, func(t *testing.T) {
			s := sqliteService(t).Typed()
			a := capture(t, s, "chain-a", fetchedPage("https://example.com/a", "<p>a</p>", "# A\nOne.")).ChaincodeID
			b := capture(t, s, "chain-b", fetchedPage("https://example.com/b", "<p>b</p>", "# B\nTwo.")).ChaincodeID
			e := hide(t, s, a)
			if check, err := CheckDB(s.Root()); err != nil || !check.OK() {
				t.Fatalf("check before: %+v %v", check, err)
			}
			raw := rawDB(t, s)
			for _, stmt := range stmts {
				stmt = strings.NewReplacer("$B", b, "$E", e).Replace(stmt)
				if _, err := raw.Exec(stmt); err != nil {
					t.Fatalf("plant %q: %v", stmt, err)
				}
			}
			check, err := CheckDB(s.Root())
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(check.Items, func(i string) bool { return strings.Contains(i, "hide event") }) {
				t.Fatalf("the check passed %s: %+v", name, check)
			}
		})
	}
}
