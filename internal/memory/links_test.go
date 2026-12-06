package memory

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// linked is a SQLite service with three visible records, in signet scope.
func linked(t *testing.T) (*Service, []Revision) {
	t.Helper()
	s := sqliteService(t)
	var out []Revision
	for _, summary := range []string{"Beds are cedar", "Cedar lasts ten years", "Beds were built in May"} {
		r, err := s.Remember(Write{Kind: "fact", Summary: summary, Body: summary + ".", Basis: "observation", Reason: "Seen"})
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return s, out
}

// rawDB opens the service's signet.db beside it.
func rawDB(t *testing.T, s *Service) *sql.DB {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+s.Root()+"?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { raw.Close() })
	return raw
}

func linkPage(t *testing.T, s *Service, id string) LinkPage {
	t.Helper()
	p, err := s.RecordLinks(id, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func linkIDsOf(views []LinkView) []string {
	out := []string{}
	for _, v := range views {
		out = append(out, v.LinkID)
	}
	return out
}

// Acceptance 1 (#392): a save adds its links in its own transaction, and
// memory_link adds and withdraws one; get's page shows outgoing links and
// backlinks with the other record's summary and the note.
func TestSaveAndLinkWriteLinks(t *testing.T) {
	s, recs := linked(t)
	r, err := s.Remember(Write{Kind: "decision", Summary: "Keep the cedar beds", Body: "Keep them.", Basis: "user-direction", Reason: "Decided",
		Links: []LinkWrite{{To: recs[1].RecordID, Type: "because", Note: "Cedar lasts"}, {To: recs[0].RecordID, Type: "refines"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.LinkIDs()) != 2 {
		t.Fatalf("link IDs: %v", r.LinkIDs())
	}
	p := linkPage(t, s, r.RecordID)
	if p.OutgoingCount != 2 || p.BacklinkCount != 0 || len(p.Outgoing) != 2 || p.NextAfter != "" {
		t.Fatalf("outgoing: %+v", p)
	}
	byTarget := map[string]LinkView{}
	for _, v := range p.Outgoing {
		byTarget[v.RecordID] = v
	}
	if v := byTarget[recs[1].RecordID]; v.Type != "because" || v.Summary != "Cedar lasts ten years" || v.Note != "Cedar lasts" {
		t.Errorf("because link: %+v", v)
	}
	back := linkPage(t, s, recs[0].RecordID)
	if back.BacklinkCount != 1 || back.Backlinks[0].RecordID != r.RecordID || back.Backlinks[0].Summary != "Keep the cedar beds" || back.Backlinks[0].Type != "refines" {
		t.Fatalf("backlinks: %+v", back)
	}
	// The links were written by the save's own write.
	raw := rawDB(t, s)
	var writes int
	if err := raw.QueryRow("SELECT count(DISTINCT l.write_id) FROM record_links l JOIN revisions r ON r.write_id = l.write_id WHERE r.revision_id = ?", r.ID).Scan(&writes); err != nil || writes != 1 {
		t.Fatalf("links not in the save's write: %d %v", writes, err)
	}

	add, err := s.Link(LinkAdd{From: recs[2].RecordID, To: recs[0].RecordID, Type: "see-also", Note: "Same beds"})
	if err != nil || add.State != "current" || !strings.HasPrefix(add.LinkID, "lnk-") {
		t.Fatalf("add: %+v %v", add, err)
	}
	if p := linkPage(t, s, recs[0].RecordID); p.BacklinkCount != 2 {
		t.Fatalf("after add: %+v", p)
	}
	w, err := s.WithdrawLink(add.LinkID, "")
	if err != nil || w.State != "withdrawn" || w.From != recs[2].RecordID || w.Note != "Same beds" {
		t.Fatalf("withdraw: %+v %v", w, err)
	}
	if p := linkPage(t, s, recs[0].RecordID); p.BacklinkCount != 1 || slices.Contains(linkIDsOf(p.Backlinks), add.LinkID) {
		t.Fatalf("a withdrawn link is still shown: %+v", p)
	}
	// Withdrawn, the same link can be added again, as a new link.
	again, err := s.Link(LinkAdd{From: recs[2].RecordID, To: recs[0].RecordID, Type: "see-also"})
	if err != nil || again.LinkID == add.LinkID {
		t.Fatalf("add again: %+v %v", again, err)
	}
	if check, err := CheckDB(s.Root()); err != nil || !check.OK() {
		t.Fatalf("check: %+v %v", check, err)
	}
}

// Acceptance 1: every refusal names its cause and leaves the store byte for
// byte as it was, through a save and through memory_link.
func TestLinkRefusalsWriteNothing(t *testing.T) {
	s, recs := linked(t)
	a, b, c := recs[0].RecordID, recs[1].RecordID, recs[2].RecordID
	if _, err := s.Link(LinkAdd{From: a, To: b, Type: "refines"}); err != nil {
		t.Fatal(err)
	}
	gone, err := s.Remember(Write{Kind: "fact", Summary: "Withdrawn", Body: "Withdrawn.", Basis: "observation", Reason: "Seen"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ChangeVisibility(t.Context(), "withdraw", VisibilityWrite{RecordID: gone.RecordID, ContentHeads: []string{gone.ID}, VisibilityHeads: []string{}, Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	raw := rawDB(t, s)
	// Conflicts arise only in migrated 2.x history; record_state, which
	// the checks read, is set to each.
	conflicted := map[string]string{}
	for i, set := range []string{"visibility = 'conflict'", "content_conflict = 1", "move_conflict = 1"} {
		r, err := s.Remember(Write{Kind: "fact", Summary: fmt.Sprintf("Conflicted %d", i), Body: "c.", Basis: "observation", Reason: "Seen"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.Exec("UPDATE record_state SET "+set+" WHERE record_id = ?", r.RecordID); err != nil {
			t.Fatal(err)
		}
		conflicted[set] = r.RecordID
	}
	many := make([]LinkWrite, MaxLinks+1)
	for i := range many {
		many[i] = LinkWrite{To: a, Type: LinkTypes[i%len(LinkTypes)].Name}
	}
	save := func(links ...LinkWrite) func() error {
		return func() error {
			_, err := s.Remember(Write{Kind: "fact", Summary: "With links", Body: "w.", Basis: "observation", Reason: "Seen", Links: links})
			return err
		}
	}
	correct := func(links ...LinkWrite) func() error {
		return func() error {
			_, err := s.Remember(Write{Kind: "fact", RecordID: c, Supersedes: []string{recs[2].ID}, Summary: "Beds were built in May", Body: "Corrected.", Basis: "observation", Reason: "Fix", Links: links})
			return err
		}
	}
	correctA := func(links ...LinkWrite) func() error {
		return func() error {
			_, err := s.Remember(Write{Kind: "fact", RecordID: a, Supersedes: []string{recs[0].ID}, Summary: "Beds are cedar", Body: "Corrected.", Basis: "observation", Reason: "Fix", Links: links})
			return err
		}
	}
	link := func(from, to, typ, note string) func() error {
		return func() error { _, err := s.Link(LinkAdd{From: from, To: to, Type: typ, Note: note}); return err }
	}
	cases := []struct {
		name string
		do   func() error
		want string
	}{
		{"save: missing target", save(LinkWrite{To: "rec-missing0000000000000000000", Type: "refines"}), "names no record"},
		{"save: one bad link among good ones", save(LinkWrite{To: a, Type: "because"}, LinkWrite{To: c, Type: "see-also"}, LinkWrite{To: "rec-missing0000000000000000000", Type: "refines"}), "links[2].to names no record"},
		{"save: a revision ID", save(LinkWrite{To: recs[1].ID, Type: "refines"}), "is a revision ID; give its record_id, " + b},
		{"save: withdrawn target", save(LinkWrite{To: gone.RecordID, Type: "because"}), "withdrawn record"},
		{"save: visibility conflict", save(LinkWrite{To: conflicted["visibility = 'conflict'"], Type: "because"}), "in a conflict"},
		{"save: content conflict", save(LinkWrite{To: conflicted["content_conflict = 1"], Type: "because"}), "in a conflict"},
		{"save: move conflict", save(LinkWrite{To: conflicted["move_conflict = 1"], Type: "because"}), "in a conflict"},
		{"save: self-link", correct(LinkWrite{To: c, Type: "refines"}), "to itself"},
		{"save: unknown type", save(LinkWrite{To: a, Type: "supports"}), "type must be"},
		{"save: duplicate of a current link", correctA(LinkWrite{To: c, Type: "see-also"}, LinkWrite{To: b, Type: "refines"}), "links[1] is already a current link"},
		// Two links to one target, one a duplicate (#392 review high).
		{"save: duplicate beside another type to its target", correctA(LinkWrite{To: b, Type: "refines"}, LinkWrite{To: b, Type: "because"}), "links[0] is already a current link"},
		{"save: duplicate after another type to its target", correctA(LinkWrite{To: b, Type: "because"}, LinkWrite{To: b, Type: "refines"}), "links[1] is already a current link"},
		{"save: repeated in one save", save(LinkWrite{To: a, Type: "refines"}, LinkWrite{To: a, Type: "refines"}), "repeats"},
		{"save: 17 links", save(many...), "the limit is 16"},
		{"save: 257-byte note", save(LinkWrite{To: a, Type: "refines", Note: strings.Repeat("n", 257)}), "note must be"},
		{"save: blank note", save(LinkWrite{To: a, Type: "refines", Note: "   "}), "note must be"},
		{"save: note with a newline", save(LinkWrite{To: a, Type: "refines", Note: "one\ntwo"}), "note must be"},
		{"save: note with an ANSI escape", save(LinkWrite{To: a, Type: "refines", Note: "\x1b[31mred"}), "note must be"},
		{"save: note with U+2028", save(LinkWrite{To: a, Type: "refines", Note: "one two"}), "note must be"},
		{"save: note not UTF-8", save(LinkWrite{To: a, Type: "refines", Note: "bad \xff"}), "note must be"},
		{"link: missing from", link("rec-missing0000000000000000000", a, "refines", ""), "from names no record"},
		{"link: withdrawn from", link(gone.RecordID, a, "refines", ""), "from names a withdrawn record"},
		{"link: conflicted target", link(a, conflicted["content_conflict = 1"], "refines", ""), "to names a record in a conflict"},
		{"link: self-link", link(a, a, "refines", ""), "to itself"},
		{"link: unknown type", link(a, c, "related", ""), "type must be"},
		{"link: duplicate of a current link", link(a, b, "refines", ""), "already a current link"},
		{"link: 257-byte note", link(a, c, "refines", strings.Repeat("n", 257)), "note must be"},
		{"withdraw: unknown link", func() error { _, err := s.WithdrawLink("lnk-missing000000000000000000", ""); return err }, "no link has the ID"},
		{"withdraw: reason over 4096 bytes", func() error {
			_, err := s.WithdrawLink("lnk-missing000000000000000000", strings.Repeat("r", 4097))
			return err
		}, "reason must be"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := dumpTables(t, raw)
			err := c.do()
			if !errors.Is(err, ErrInvalidInput) || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want input.invalid with %q", err, c.want)
			}
			if dumpTables(t, raw) != before {
				t.Fatal("a refused write changed the store")
			}
		})
	}
	// A second withdrawal of one link.
	l, err := s.Link(LinkAdd{From: c, To: a, Type: "because"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.WithdrawLink(l.LinkID, "Wrong"); err != nil {
		t.Fatal(err)
	}
	before := dumpTables(t, raw)
	if _, err := s.WithdrawLink(l.LinkID, "Again"); !errors.Is(err, ErrInvalidInput) || !strings.Contains(err.Error(), "already withdrawn") {
		t.Fatalf("second withdrawal: %v", err)
	}
	if dumpTables(t, raw) != before {
		t.Fatal("a refused withdrawal changed the store")
	}
}

// Acceptance 2 and issue item 5: withdrawing either end hides a link from
// every read, restoring shows it again, and a move keeps it.
func TestLinksFollowTheirRecordsVisibility(t *testing.T) {
	s, recs := linked(t)
	a, b := recs[0], recs[1]
	l, err := s.Link(LinkAdd{From: a.RecordID, To: b.RecordID, Type: "depends-on"})
	if err != nil {
		t.Fatal(err)
	}
	shown := func(want bool) {
		t.Helper()
		for _, id := range []string{a.RecordID, b.RecordID} {
			p := linkPage(t, s, id)
			if got := p.OutgoingCount+p.BacklinkCount == 1 && len(p.Outgoing)+len(p.Backlinks) == 1; got != want {
				t.Fatalf("link on %s shown %v, want %v: %+v", id, got, want, p)
			}
		}
		counts, err := s.LinkCounts([]string{a.RecordID, b.RecordID})
		if err != nil {
			t.Fatal(err)
		}
		if (counts[a.RecordID] == 1 && counts[b.RecordID] == 1) != want {
			t.Fatalf("counts %v, want shown %v", counts, want)
		}
		st, err := s.LinkStatus(time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if (st.Current == 1) != want {
			t.Fatalf("status %+v, want shown %v", st, want)
		}
	}
	shown(true)
	for _, end := range []Revision{a, b} {
		w, err := s.ChangeVisibility(t.Context(), "withdraw", VisibilityWrite{RecordID: end.RecordID, ContentHeads: []string{end.ID}, VisibilityHeads: visibilityHeads(t, s, end.RecordID), Reason: "test"})
		if err != nil {
			t.Fatal(err)
		}
		shown(false)
		if _, err := s.ChangeVisibility(t.Context(), "restore", VisibilityWrite{RecordID: end.RecordID, ContentHeads: []string{end.ID}, VisibilityHeads: []string{w.EventID}, Reason: "test"}); err != nil {
			t.Fatal(err)
		}
		shown(true)
	}
	// A withdrawn link to a withdrawn record can still be withdrawn.
	w, err := s.ChangeVisibility(t.Context(), "withdraw", VisibilityWrite{RecordID: b.RecordID, ContentHeads: []string{b.ID}, VisibilityHeads: visibilityHeads(t, s, b.RecordID), Reason: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.WithdrawLink(l.LinkID, "No longer holds"); err != nil {
		t.Fatalf("withdraw a link to a withdrawn record: %v", err)
	}
	if _, err := s.ChangeVisibility(t.Context(), "restore", VisibilityWrite{RecordID: b.RecordID, ContentHeads: []string{b.ID}, VisibilityHeads: []string{w.EventID}, Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	shown(false)
	// A move keeps links, which name records; a correction keeps them too.
	m, err := s.Link(LinkAdd{From: a.RecordID, To: b.RecordID, Type: "see-also"})
	if err != nil {
		t.Fatal(err)
	}
	scope := Scope{Kind: "project", ID: "garden"}
	nameScope(t, s, scope)
	moved(t, s, a.RecordID, scope, []string{a.ID}, []string{})
	corrected(t, s, scope, a, "Beds are cedar, oiled yearly")
	if p := linkPage(t, s, b.RecordID); p.BacklinkCount != 1 || p.Backlinks[0].LinkID != m.LinkID || p.Backlinks[0].Summary != "Synthetic codename" {
		t.Fatalf("after a move and a correction: %+v", p)
	}
	st, err := s.LinkStatus(time.Now())
	if err != nil || st.Current != 1 || st.Unlinked != 1 {
		t.Fatalf("status: %+v %v", st, err)
	}
}

// visibilityHeads are a record's current visibility heads.
func visibilityHeads(t *testing.T, s *Service, recordID string) []string {
	t.Helper()
	h, err := s.VisibilityHistory(recordID, 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	return append([]string{}, h.State.VisibilityHeads...)
}

// nameScope names scope as a bounty, so a move into it is allowed.
func nameScope(t *testing.T, s *Service, scope Scope) {
	t.Helper()
	if _, err := s.NameScope(ScopeLabelWrite{Scope: scope, Name: "Garden", Description: "The garden.", Reason: "test"}); err != nil {
		t.Fatal(err)
	}
}

// A retry with the same key returns the first receipt, a changed retry is
// refused, and a save's replay names the links it added.
func TestLinkWritesAreIdempotent(t *testing.T) {
	s, recs := linked(t)
	a, b := recs[0].RecordID, recs[1].RecordID
	first, err := s.LinkIdempotent("link-key-0000000001", LinkAdd{From: a, To: b, Type: "refines"})
	if err != nil {
		t.Fatal(err)
	}
	if again, err := s.LinkIdempotent("link-key-0000000001", LinkAdd{From: a, To: b, Type: "refines"}); err != nil || again != first {
		t.Fatalf("replay: %+v %v", again, err)
	}
	if _, err := s.LinkIdempotent("link-key-0000000001", LinkAdd{From: a, To: b, Type: "because"}); !errors.Is(err, ErrRequestMismatch) {
		t.Fatalf("changed retry: %v", err)
	}
	w, err := s.WithdrawLinkIdempotent("link-key-0000000002", first.LinkID, "Wrong")
	if err != nil {
		t.Fatal(err)
	}
	if again, err := s.WithdrawLinkIdempotent("link-key-0000000002", first.LinkID, "Wrong"); err != nil || again != w {
		t.Fatalf("withdraw replay: %+v %v", again, err)
	}
	in := Write{Kind: "fact", Summary: "Linked save", Body: "l.", Basis: "observation", Reason: "Seen", Links: []LinkWrite{{To: a, Type: "because"}, {To: b, Type: "see-also"}}}
	saved, err := s.RememberIdempotent("save-key-0000000001", in)
	if err != nil {
		t.Fatal(err)
	}
	replay, err := s.RememberIdempotent("save-key-0000000001", in)
	if err != nil || !slices.Equal(replay.LinkIDs(), saved.LinkIDs()) || len(saved.LinkIDs()) != 2 {
		t.Fatalf("save replay: %v %v %v", replay.LinkIDs(), saved.LinkIDs(), err)
	}
	changed := in
	changed.Links = []LinkWrite{{To: a, Type: "because"}}
	if _, err := s.RememberIdempotent("save-key-0000000001", changed); !errors.Is(err, ErrRequestMismatch) {
		t.Fatalf("changed links: %v", err)
	}
}

// Plan review medium 3: a save without links keeps the digest the base
// computed, so a request stored before this change still matches its
// retry; links join the digest only when given. baseSaveJSON is the base
// code's encoding of the input (recorded from commit 82f7470); the digest
// is the base formula over it.
func TestSaveDigestWithoutLinksIsTheBases(t *testing.T) {
	const baseSaveJSON = `{"kind":"fact","summary":"No links","body":"n.","basis":"observation","reason":"Seen"}`
	s := sqliteService(t)
	in := Write{Kind: "fact", Summary: "No links", Body: "n.", Basis: "observation", Reason: "Seen"}
	if _, err := s.RememberIdempotent("digest-key-00000001", in); err != nil {
		t.Fatal(err)
	}
	author := s.author
	author.SessionID = nil
	b, err := json.Marshal([]any{"remember", s.ID(), author, json.RawMessage(baseSaveJSON)})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	key := sha256.Sum256([]byte("digest-key-00000001"))
	var stored string
	if err := rawDB(t, s).QueryRow("SELECT digest FROM requests WHERE request_key = ?", hex.EncodeToString(key[:])).Scan(&stored); err != nil || stored != hex.EncodeToString(sum[:]) {
		t.Fatalf("stored digest %q, the base's %x: %v", stored, sum, err)
	}
	// Retried without links: the stored receipt.
	if r, err := s.RememberIdempotent("digest-key-00000001", in); err != nil || r.Summary != "No links" {
		t.Fatalf("retry: %+v %v", r, err)
	}
}

// Plan review medium 1: get's cursor never skips or repeats a shown link
// when links change between pages.
func TestLinkCursorAcrossChanges(t *testing.T) {
	s, recs := linked(t)
	hub := recs[0].RecordID
	var others []Revision
	for i := range 9 {
		r, err := s.Remember(Write{Kind: "fact", Summary: fmt.Sprintf("Bed %d", i), Body: "b.", Basis: "observation", Reason: "Seen",
			Links: []LinkWrite{{To: hub, Type: "refines"}}})
		if err != nil {
			t.Fatal(err)
		}
		others = append(others, r)
	}
	for _, r := range recs[1:] {
		if _, err := s.Link(LinkAdd{From: hub, To: r.RecordID, Type: "see-also"}); err != nil {
			t.Fatal(err)
		}
	}
	first, err := s.RecordLinks(hub, "", 4)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Outgoing) != 2 || len(first.Backlinks) != 2 || first.NextAfter == "" || first.BacklinkCount != 9 {
		t.Fatalf("first page: %+v", first)
	}
	seen := map[string]bool{}
	for _, id := range append(linkIDsOf(first.Outgoing), linkIDsOf(first.Backlinks)...) {
		seen[id] = true
	}
	// Between pages: withdraw a link already shown, hide one not yet shown
	// by withdrawing its far end, and add a backlink in a later
	// millisecond than the last shown, so its ULID sorts after the cursor.
	if _, err := s.WithdrawLink(first.Backlinks[0].LinkID, ""); err != nil {
		t.Fatal(err)
	}
	all, err := s.RecordLinks(hub, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	hidden := all.Backlinks[len(all.Backlinks)-1]
	var far Revision
	for _, r := range others {
		if r.RecordID == hidden.RecordID {
			far = r
		}
	}
	if _, err := s.ChangeVisibility(t.Context(), "withdraw", VisibilityWrite{RecordID: far.RecordID, ContentHeads: []string{far.ID}, VisibilityHeads: []string{}, Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	for last := first.Backlinks[1].LinkID[4:14]; ; time.Sleep(time.Millisecond) {
		if probe := strings.ToLower(ulidTime(time.Now())); probe > last {
			break
		}
	}
	late, err := s.Remember(Write{Kind: "fact", Summary: "A late bed", Body: "b.", Basis: "observation", Reason: "Seen", Links: []LinkWrite{{To: hub, Type: "because"}}})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{late.LinkIDs()[0]: true}
	for _, v := range all.Backlinks {
		if !seen[v.LinkID] && v.LinkID != hidden.LinkID {
			want[v.LinkID] = true
		}
	}
	got := map[string]bool{}
	for after := first.NextAfter; after != ""; {
		p, err := s.RecordLinks(hub, after, 3)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range append(linkIDsOf(p.Outgoing), linkIDsOf(p.Backlinks)...) {
			if got[id] || seen[id] {
				t.Fatalf("link %s repeated", id)
			}
			got[id] = true
		}
		after = p.NextAfter
	}
	if len(got) != len(want) {
		t.Fatalf("pages after the change gave %d links, want %d: %v %v", len(got), len(want), got, want)
	}
	for id := range want {
		if !got[id] {
			t.Fatalf("link %s skipped", id)
		}
	}
	if got[hidden.LinkID] {
		t.Fatal("a link to a withdrawn record was shown")
	}
	for _, bad := range []string{"sideways:" + hub, "outgoing:", "backlinks:" + first.Outgoing[0].LinkID, "outgoing:lnk-missing000000000000000000"} {
		if _, err := s.RecordLinks(hub, bad, 3); !errors.Is(err, ErrBadLinkCursor) {
			t.Errorf("cursor %q: %v", bad, err)
		}
	}
}

// ulidTime is the first ten characters of a ULID minted at t: its
// milliseconds in Crockford base32.
func ulidTime(t time.Time) string {
	const crockford = "0123456789abcdefghjkmnpqrstvwxyz"
	ms := uint64(t.UnixMilli())
	out := make([]byte, 10)
	for i := 9; i >= 0; i-- {
		out[i] = crockford[ms&31]
		ms >>= 5
	}
	return string(out)
}

// Plan review medium 2: the database check, which import runs, refuses
// every link row the write path would: one planted row per rule.
func TestDatabaseCheckRefusesBadLinks(t *testing.T) {
	const latest = " FROM writes ORDER BY rowid DESC LIMIT 1"
	// link plants a link from B to A with the note and date given as SQL.
	link := func(id, typ, note, at string) string {
		return "INSERT INTO record_links (link_id, from_record, to_record, type, note, write_id, created_at) SELECT '" + id + "', '$B', '$A', '" + typ + "', " + note + ", write_id, " + at + latest
	}
	// event plants an event of link L.
	event := func(id, parent, action, reason string) string {
		return "INSERT INTO link_events (event_id, link_id, parent_id, action, reason, write_id) SELECT '" + id + "', '$L', " + parent + ", '" + action + "', " + reason + ", write_id" + latest
	}
	plants := map[string][]string{
		"an unknown type":          {link("lnk-x", "supports", "NULL", "at")},
		"a misdated link":          {link("lnk-x", "because", "NULL", "at + 1")},
		"an empty note":            {link("lnk-x", "because", "''", "at")},
		"a blank note":             {link("lnk-x", "because", "'   '", "at")},
		"a 257-byte note":          {link("lnk-x", "because", "'"+strings.Repeat("n", 257)+"'", "at")},
		"a note with a C0 control": {link("lnk-x", "because", "'one' || char(7)", "at")},
		"a note with an ANSI code": {link("lnk-x", "because", "char(27) || '[31mred'", "at")},
		"a note with U+2028":       {link("lnk-x", "because", "'one' || char(8232) || 'two'", "at")},
		"a note with U+2029":       {link("lnk-x", "because", "'one' || char(8233) || 'two'", "at")},
		"a note not UTF-8":         {link("lnk-x", "because", "CAST(x'62616420ff' AS TEXT)", "at")},
		"a reason over 4096 bytes": {event("lev-x", "NULL", "withdraw", "'"+strings.Repeat("r", 4097)+"'")},
		"a reason with NUL":        {event("lev-x", "NULL", "withdraw", "CAST(x'610062' AS TEXT)")},
		"a reason not UTF-8":       {event("lev-x", "NULL", "withdraw", "CAST(x'ff' AS TEXT)")},
		"a first restore":          {event("lev-x", "NULL", "restore", "''")},
		"two first events":         {event("lev-x", "NULL", "withdraw", "''"), event("lev-y", "NULL", "withdraw", "''")},
		"two withdrawals in a row": {event("lev-x", "NULL", "withdraw", "''"), event("lev-y", "'lev-x'", "withdraw", "''")},
		"an event of another link": {link("lnk-x", "because", "NULL", "at"), event("lev-x", "NULL", "withdraw", "''"),
			"INSERT INTO link_events (event_id, link_id, parent_id, action, reason, write_id) SELECT 'lev-y', 'lnk-x', 'lev-x', 'restore', '', write_id" + latest},
		"a link ID that isn't an identifier":   {link("Lnk Bad", "because", "NULL", "at")},
		"an event ID that isn't an identifier": {event("Lev Bad", "NULL", "withdraw", "''")},
		// Two events naming each other, as only a crafted archive (with
		// deferred foreign keys) could hold (#392 review low).
		"events with no first event": {"BEGIN; PRAGMA defer_foreign_keys = ON; " + event("lev-x", "'lev-y'", "withdraw", "''") + "; " + event("lev-y", "'lev-x'", "restore", "''") + "; COMMIT"},
		"two current equal links":    {"INSERT INTO record_links (link_id, from_record, to_record, type, write_id, created_at) SELECT 'lnk-x', '$A', '$B', 'refines', write_id, at" + latest},
	}
	for name, stmts := range plants {
		t.Run(name, func(t *testing.T) {
			s, recs := linked(t)
			l, err := s.Link(LinkAdd{From: recs[0].RecordID, To: recs[1].RecordID, Type: "refines"})
			if err != nil {
				t.Fatal(err)
			}
			if check, err := CheckDB(s.Root()); err != nil || !check.OK() {
				t.Fatalf("check before: %+v %v", check, err)
			}
			raw := rawDB(t, s)
			for _, stmt := range stmts {
				stmt = strings.NewReplacer("$A", recs[0].RecordID, "$B", recs[1].RecordID, "$L", l.LinkID).Replace(stmt)
				if _, err := raw.Exec(stmt); err != nil {
					t.Fatalf("plant %q: %v", stmt, err)
				}
			}
			check, err := CheckDB(s.Root())
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(check.Items, func(i string) bool { return strings.Contains(i, "link") }) {
				t.Fatalf("the check passed %s: %+v", name, check)
			}
		})
	}
}

// Plan, Proof 4: every link query a write or read runs uses its index, and
// fails the check without it.
func TestLinkQueriesUseTheirIndexes(t *testing.T) {
	s, recs := linked(t)
	for i := range 20 {
		r, err := s.Remember(Write{Kind: "fact", Summary: fmt.Sprintf("Seed %d", i), Body: "s.", Basis: "observation", Reason: "Seen",
			Links: []LinkWrite{{To: recs[i%3].RecordID, Type: "see-also"}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Link(LinkAdd{From: recs[i%3].RecordID, To: r.RecordID, Type: "because"}); err != nil {
			t.Fatal(err)
		}
	}
	db := s.store.db.db.Reader()
	cases := []struct {
		name    string
		query   string
		args    []any
		indexes []string
	}{
		{"current links to targets", sqlCurrentLinksTo(2), []any{"rec-a", "rec-b", "rec-c"}, []string{"record_links_by_pair", "link_events_by_link"}},
		// A count may take the pair index's from_record prefix; a scan of
		// record_links still shows as "SCAN l".
		{"a record's link totals", sqlLinkTotals, []any{"rec-a"}, []string{"record_links_by_to", "link_events_by_link"}},
		{"a page of outgoing links", sqlLinkRows("from_record", "to_record"), []any{"rec-a", "", 20}, []string{"record_links_by_from", "link_events_by_link"}},
		{"a page of backlinks", sqlLinkRows("to_record", "from_record"), []any{"rec-a", "", 20}, []string{"record_links_by_to", "link_events_by_link"}},
		{"search's link counts", sqlLinkCounts(2), []any{"rec-a", "rec-b"}, []string{"record_links_by_to", "link_events_by_link"}},
	}
	// The counts' VALUES list, its CTE and their LIMIT subqueries aren't
	// tables.
	notTables := regexp.MustCompile(`(?m)^SCAN (\d+ CONSTANT ROWS|ids|\(subquery-\d+\))$\n?`)
	plan := func(db *sql.DB, query string, args ...any) string {
		return notTables.ReplaceAllString(queryPlan(t, db, query, args...), "")
	}
	for _, c := range cases {
		if problem := indexed(plan(db, c.query, c.args...), c.indexes); problem != "" {
			t.Errorf("%s %s:\n%s", c.name, problem, queryPlan(t, db, c.query, c.args...))
		}
	}
	w := rawDB(t, s)
	for _, ix := range []string{"record_links_by_pair", "record_links_by_from", "record_links_by_to", "link_events_by_link"} {
		def := ""
		if err := w.QueryRow("SELECT sql FROM sqlite_schema WHERE type = 'index' AND name = ?", ix).Scan(&def); err != nil {
			t.Fatalf("%s: %v", ix, err)
		}
		if _, err := w.Exec("DROP INDEX " + ix); err != nil {
			t.Fatal(err)
		}
		for _, c := range cases {
			if slices.Contains(c.indexes, ix) && indexed(plan(w, c.query, c.args...), c.indexes) == "" {
				t.Errorf("%s passes without %s", c.name, ix)
			}
		}
		if _, err := w.Exec(def); err != nil {
			t.Fatal(err)
		}
	}
}

// Plan, Proof 2: search's link counts are one statement for a page of 50
// hits, and a hit with more than MaxLinkCount backlinks shows the cap.
func TestSearchLinkCountsBounded(t *testing.T) {
	s := scalingService(t)
	seeded := seedRecords(t, s, 1300)
	hub := seeded[11].RecordID
	raw := rawDB(t, s)
	// Every other seeded record links to the hub, planted in one statement.
	if _, err := raw.Exec(`INSERT INTO record_links (link_id, from_record, to_record, type, write_id, created_at)
		SELECT 'lnk-' || printf('%026d', r.rowid), r.record_id, ?1, 'refines', w.write_id, w.at
		FROM record_state r, (SELECT write_id, at FROM writes ORDER BY rowid DESC LIMIT 1) w
		WHERE r.record_id <> ?1`, hub); err != nil {
		t.Fatal(err)
	}
	var shown int
	if err := raw.QueryRow(`SELECT count(*) FROM record_links l JOIN record_state f ON f.record_id = l.from_record
		WHERE l.to_record = ? AND f.visibility = 'visible' AND NOT f.content_conflict AND NOT f.move_conflict`, hub).Scan(&shown); err != nil || shown <= MaxLinkCount {
		t.Fatalf("planted %d shown backlinks, want over %d: %v", shown, MaxLinkCount, err)
	}
	ids := []string{hub}
	for _, r := range seeded[20:69] {
		ids = append(ids, r.RecordID)
	}
	before := work.linkCounts.Load()
	counts, err := s.LinkCounts(ids)
	if err != nil {
		t.Fatal(err)
	}
	if n := work.linkCounts.Load() - before; n != 1 {
		t.Fatalf("%d statements for 50 hits", n)
	}
	// Over a thousand backlinks and its own see-also link: the cap.
	if counts[hub] != MaxLinkCount {
		t.Fatalf("hub count %d, want %d", counts[hub], MaxLinkCount)
	}
	// Record 21's seeded see-also link and its planted link to the hub.
	if counts[seeded[21].RecordID] != 2 {
		t.Fatalf("a seeded record's count: %d", counts[seeded[21].RecordID])
	}
}
