package memory

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"testing"
	"time"
)

// Withdraw, restore, move and foundling promotion on a SQLite signet check
// only the records they touch, and still refuse the cross-record
// invariants they can break (docs/changes/320-per-record-history-writes/plan.md).

// nextID makes NewID's next ID predictable and returns its hex part.
func nextID(t *testing.T) string {
	t.Helper()
	old := idSource
	t.Cleanup(func() { idSource = old })
	b := make([]byte, 16)
	rand.New(rand.NewSource(320)).Read(b)
	idSource = rand.New(rand.NewSource(320))
	return hex.EncodeToString(b)
}

// Row 7: a new event or move ID that another item type already has is
// refused, with nothing written.
func TestHistoryWriteRefusesAReusedID(t *testing.T) {
	for _, c := range []struct {
		prefix, storedAs string
		write            func(x rowSignet, st VisibilityState) error
	}{
		{"visibility", "move", func(x rowSignet, st VisibilityState) error {
			_, err := x.s.ChangeVisibility(context.Background(), "withdraw", VisibilityWrite{RecordID: x.target.RecordID, ContentHeads: st.ContentHeads, VisibilityHeads: st.VisibilityHeads, Reason: "x"})
			return err
		}},
		{"move", "revision", func(x rowSignet, st VisibilityState) error {
			_, err := x.s.Move(MoveWrite{RecordID: x.target.RecordID, Scope: Scope{Kind: "project", ID: "project-third"}, ContentHeads: st.ContentHeads, MoveHeads: st.Placement.MoveHeads, Reason: "x"})
			return err
		}},
	} {
		t.Run(c.prefix, func(t *testing.T) {
			x := newRowSignet(t)
			st := currentHeads(t, x.s, x.target.RecordID)
			id := c.prefix + "-" + nextID(t)
			corrupt(t, x.s, "INSERT INTO item_ids (id, type) VALUES ('"+id+"', '"+c.storedAs+"')")
			before := x.stored(t)
			if err := c.write(x, st); err == nil || !strings.Contains(err.Error(), "reuses a stored ID") {
				t.Fatalf("a %s reusing %s's ID: %v", c.prefix, c.storedAs, err)
			}
			if x.stored(t) != before {
				t.Fatal("a refused write stored rows")
			}
			// Without the collision the same write passes.
			nextID(t)
			corrupt(t, x.s, "DELETE FROM item_ids WHERE id = '"+id+"' AND type = '"+c.storedAs+"'")
			if err := c.write(x, st); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// promotionSignet is a SQLite signet with one active foundling
// registration.
type promotionSignet struct {
	s   *Service
	reg FoundlingRegistration
}

func newPromotionSignet(t *testing.T) promotionSignet {
	t.Helper()
	s := scalingService(t)
	seedRecords(t, s, 5)
	reg, err := s.WriteFoundling(foundlingWrite())
	if err != nil {
		t.Fatal(err)
	}
	return promotionSignet{s, reg}
}

// origin is the i-th synthetic file in the registration's source.
func (p promotionSignet) origin(i int) *ExternalOrigin {
	return &ExternalOrigin{FoundlingID: p.reg.FoundlingID, RegistrationRevisionID: p.reg.ID, SourceIdentity: p.reg.Source, SourcePin: p.reg.Pin,
		RelativeLocator: fmt.Sprintf("notes/%d.md", i), ContentSHA256: fmt.Sprintf("%064x", i)}
}

func (p promotionSignet) promote(o *ExternalOrigin, recordID string, supersedes ...string) (Revision, error) {
	return p.s.RememberFromFoundling(Write{Kind: "fact", Summary: "Synthetic promoted fact", Body: "Synthetic " + o.RelativeLocator, Basis: "import", Reason: "Synthetic",
		ExternalOrigin: o, RecordID: recordID, Supersedes: supersedes}, func() error { return nil })
}

func (p promotionSignet) withdraw(t *testing.T, recordID string) {
	t.Helper()
	st := currentHeads(t, p.s, recordID)
	if _, err := p.s.ChangeVisibility(context.Background(), "withdraw", VisibilityWrite{RecordID: recordID, ContentHeads: st.ContentHeads, VisibilityHeads: st.VisibilityHeads, Reason: "Synthetic withdrawal"}); err != nil {
		t.Fatal(err)
	}
}

func (p promotionSignet) revisions(t *testing.T) int {
	t.Helper()
	var n int
	if err := p.s.store.db.db.Reader().QueryRowContext(bg, "SELECT count(*) FROM revisions").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// refused requires a promotion to be refused with want (or, with want nil,
// not as a withheld origin), storing nothing.
func (p promotionSignet) refused(t *testing.T, want error, o *ExternalOrigin, recordID string, supersedes ...string) {
	t.Helper()
	before := p.revisions(t)
	_, err := p.promote(o, recordID, supersedes...)
	switch {
	case err == nil:
		t.Fatal("the promotion was accepted")
	case want != nil && !errors.Is(err, want):
		t.Fatalf("refused with %v, want %v", err, want)
	case want == nil && errors.Is(err, ErrVisibilityWithheld):
		t.Fatalf("refused as withheld, want a validation failure: %v", err)
	}
	if p.revisions(t) != before {
		t.Fatal("a refused promotion stored a revision")
	}
}

// Rows 9 and 10: promotion into a withheld record, or of an origin a
// withheld record anywhere cites, is refused; a restore lifts it.
func TestPromotionRefusesAWithheldOrigin(t *testing.T) {
	p := newPromotionSignet(t)

	// A withdrawn record citing the origin in its only revision.
	a, err := p.promote(p.origin(1), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.promote(p.origin(1), ""); err != nil {
		t.Fatalf("a visible record's origin: %v", err)
	}
	p.withdraw(t, a.RecordID)
	p.refused(t, ErrVisibilityWithheld, p.origin(1), "")
	// Row 9: a correction into the withdrawn record, with another origin.
	p.refused(t, ErrVisibilityWithheld, p.origin(9), a.RecordID, a.ID)
	// The same file content at another path is another origin.
	other := p.origin(1)
	other.RelativeLocator = "notes/elsewhere.md"
	if _, err := p.promote(other, ""); err != nil {
		t.Fatalf("the same content at another path: %v", err)
	}

	// A withdrawn record citing the origin only in an older revision.
	c, err := p.promote(p.origin(2), "")
	if err != nil {
		t.Fatal(err)
	}
	fix := syntheticWrite(2)
	fix.RecordID, fix.Supersedes, fix.Scope = c.RecordID, []string{c.ID}, &c.Scope
	if _, err := p.s.Remember(fix); err != nil {
		t.Fatal(err)
	}
	p.withdraw(t, c.RecordID)
	p.refused(t, ErrVisibilityWithheld, p.origin(2), "")

	// A record in a visibility conflict: two withdrawals of the same head.
	d, err := p.promote(p.origin(3), "")
	if err != nil {
		t.Fatal(err)
	}
	at := p.s.writeTime()
	if err := p.s.store.withLock(func() error {
		for i := 0; i < 2; i++ {
			e := VisibilityEvent{Version: 1, ID: NewID("visibility"), RecordID: d.RecordID, Action: "withdraw", Observed: []string{d.ID}, Parents: []string{}, Reason: "Synthetic conflict", RecordedAt: at, Authorship: p.s.author}
			if err := p.s.store.db.putVisibility(e); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if st := currentHeads(t, p.s, d.RecordID); st.State != "visibility-conflict" {
		t.Fatalf("the conflict fixture is %s", st.State)
	}
	p.refused(t, ErrVisibilityWithheld, p.origin(3), "")

	// A restore makes the origin promotable again.
	st := currentHeads(t, p.s, a.RecordID)
	if _, err := p.s.ChangeVisibility(context.Background(), "restore", VisibilityWrite{RecordID: a.RecordID, ContentHeads: st.ContentHeads, VisibilityHeads: st.VisibilityHeads, Reason: "Synthetic restore"}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.promote(p.origin(1), ""); err != nil {
		t.Fatalf("an origin whose record was restored: %v", err)
	}
	if check, err := CheckDB(p.s.Root()); err != nil || !check.OK() {
		t.Fatalf("%+v %v", check, err)
	}
}

// moveCycle is SQL that gives a record two moves parented on each other.
func moveCycle(revisionID string) []string {
	return []string{
		`INSERT INTO record_moves (move_id, record_id, to_scope, reason, write_id) SELECT 'move-cyclea', r.record_id, rec.saved_scope, 'x', r.write_id FROM revisions r JOIN records rec USING (record_id) WHERE r.revision_id = '` + revisionID + `'`,
		`INSERT INTO record_moves (move_id, record_id, to_scope, reason, write_id) SELECT 'move-cycleb', r.record_id, rec.saved_scope, 'x', r.write_id FROM revisions r JOIN records rec USING (record_id) WHERE r.revision_id = '` + revisionID + `'`,
		`INSERT INTO record_move_parents (move_id, parent_id) VALUES ('move-cyclea', 'move-cycleb'), ('move-cycleb', 'move-cyclea')`,
		`INSERT INTO record_move_observed (move_id, revision_id) VALUES ('move-cyclea', '` + revisionID + `'), ('move-cycleb', '` + revisionID + `')`,
	}
}

// A promotion validates the withheld records that cite its content: one
// with invalid history refuses it. A fault in a record that doesn't cite
// it doesn't (#320).
func TestPromotionValidatesOnlyItsCandidates(t *testing.T) {
	for name, fault := range map[string]func(e Revision) []string{
		"a stored revision fails the schema": func(e Revision) []string {
			return append(copyRevision(e.ID, "revision-badschema", "''"), "INSERT INTO revision_parents (revision_id, parent_id) VALUES ('revision-badschema', '"+e.ID+"')")
		},
		"a second root": func(e Revision) []string { return copyRevision(e.ID, "revision-secondroot", "summary") },
		"a move cycle":  func(e Revision) []string { return moveCycle(e.ID) },
	} {
		t.Run(name, func(t *testing.T) {
			p := newPromotionSignet(t)
			e, err := p.promote(p.origin(4), "")
			if err != nil {
				t.Fatal(err)
			}
			p.withdraw(t, e.RecordID)
			corrupt(t, p.s, fault(e)...)
			p.refused(t, nil, p.origin(4), "")
			if _, err := p.promote(p.origin(5), ""); err != nil {
				t.Fatalf("a promotion with a fault in an unrelated record: %v", err)
			}
			if check, err := CheckDB(p.s.Root()); err != nil || check.Validation == "" {
				t.Fatalf("signet check missed the fault: %+v %v", check, err)
			}
		})
	}
}

// The promotion lookup reads by the step's indexes, never by a table scan:
// only a cost ratio would otherwise catch an unindexed scan inside SQLite.
func TestPromotionLookupUsesItsIndexes(t *testing.T) {
	s := scalingService(t)
	rows, err := s.store.db.db.Reader().QueryContext(bg, "EXPLAIN QUERY PLAN "+originCitations, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	all := strings.Join(plan, "\n")
	for _, step := range plan {
		if strings.HasPrefix(step, "SCAN") {
			t.Errorf("the lookup scans a table: %s", step)
		}
	}
	for _, index := range originIndexes {
		if !strings.Contains(all, index) {
			t.Errorf("the lookup doesn't use %s:\n%s", index, all)
		}
	}
}

// historyWrites are the four writes the guards measure, each on a target
// that guardTargets made before the count or clock starts.
var historyWrites = []string{"withdraw", "restore", "move", "promotion"}

// guardTarget is one write's input: a visible record for withdraw (then
// restore) and for move, and the origin to promote.
type guardTarget struct {
	withdrawn, moved Revision
	origin           *ExternalOrigin
	withdrawal       string // the withdrawal's event, which the restore names
}

// guardTargets makes k targets with fresh records. The promotions use fresh
// content hashes from base, so none becomes a candidate for a later one;
// with first set, the first promotes guardOrigin and finds its two seeded
// candidates.
func guardTargets(t testing.TB, s *Service, k, base int, first bool) []guardTarget {
	t.Helper()
	reg := seededRegistration(t, s)
	out := make([]guardTarget, k)
	for i := range out {
		var err error
		if out[i].withdrawn, err = s.Remember(syntheticWrite(base + 2*i)); err != nil {
			t.Fatal(err)
		}
		if out[i].moved, err = s.Remember(syntheticWrite(base + 2*i + 1)); err != nil {
			t.Fatal(err)
		}
		out[i].origin = seededOrigin(reg, fmt.Sprintf("notes/fresh-%d.md", base+i), base+i)
	}
	if first {
		out[0].origin = guardOrigin(reg)
	}
	return out
}

// historyWrite runs one of the four writes on its target.
func historyWrite(s *Service, write string, x *guardTarget) error {
	var err error
	switch write {
	case "withdraw", "restore":
		heads := []string{}
		if write == "restore" {
			heads = []string{x.withdrawal}
		}
		var receipt VisibilityReceipt
		receipt, err = s.ChangeVisibility(context.Background(), write, VisibilityWrite{RecordID: x.withdrawn.RecordID, ContentHeads: []string{x.withdrawn.ID}, VisibilityHeads: heads, Reason: "Synthetic"})
		if write == "withdraw" {
			x.withdrawal = receipt.EventID
		}
	case "move":
		_, err = s.Move(MoveWrite{RecordID: x.moved.RecordID, Scope: Scope{Kind: "project", ID: "project-elsewhere"}, ContentHeads: []string{x.moved.ID}, MoveHeads: []string{}, Reason: "Synthetic"})
	case "promotion":
		_, err = s.RememberFromFoundling(Write{Kind: "fact", Summary: "Synthetic promoted fact", Body: "Synthetic " + x.origin.RelativeLocator, Basis: "import", Reason: "Synthetic", ExternalOrigin: x.origin}, func() error { return nil })
	}
	return err
}

type historyWork struct {
	Revisions, Events, Moves, Sources, Registrations, Origins, StateRows, Derived int64
}

func readWork() historyWork {
	return historyWork{work.revisions.Load(), work.events.Load(), work.moves.Load(), work.sources.Load(), work.registrations.Load(), work.origins.Load(), work.stateRows.Load(), work.derived.Load()}
}

func (a historyWork) minus(b historyWork) historyWork {
	return historyWork{a.Revisions - b.Revisions, a.Events - b.Events, a.Moves - b.Moves, a.Sources - b.Sources, a.Registrations - b.Registrations, a.Origins - b.Origins, a.StateRows - b.StateRows, a.Derived - b.Derived}
}

// Withdraw, restore, move and promotion read, validate and derive the same
// rows at any signet size (#320). The seed has every row kind they read,
// and every counter must count something in one of them, so a counter for
// a row kind the seed lacks can't pass at zero. Deterministic, so it holds
// under any load.
func TestHistoryWriteWorkDoesNotGrowWithSignet(t *testing.T) {
	if raceEnabled {
		t.Skip("run on a plain build by bin/ci's write-scaling step")
	}
	counts := map[string][]historyWork{}
	for _, n := range []int{500, 5000} {
		s := scalingService(t)
		seedRecords(t, s, n)
		if _, _, err := s.store.graph(); err != nil {
			t.Fatal(err)
		}
		x := &guardTargets(t, s, 1, n, true)[0]
		for _, write := range historyWrites {
			before := readWork()
			if err := historyWrite(s, write, x); err != nil {
				t.Fatal(write, err)
			}
			counts[write] = append(counts[write], readWork().minus(before))
		}
		if n == 500 {
			if check, err := CheckDB(s.Root()); err != nil || !check.OK() {
				t.Fatalf("the seeded signet doesn't check clean: %+v %v", check, err)
			}
		}
	}
	var any historyWork
	for _, write := range historyWrites {
		c := counts[write]
		t.Logf("%s: %+v", write, c[0])
		if c[0] != c[1] {
			t.Errorf("a %s's work grows with the signet: %+v at 500 records, %+v at 5,000", write, c[0], c[1])
		}
		w := c[0]
		for _, pair := range [][2]*int64{{&any.Revisions, &w.Revisions}, {&any.Events, &w.Events}, {&any.Moves, &w.Moves}, {&any.Sources, &w.Sources},
			{&any.Registrations, &w.Registrations}, {&any.Origins, &w.Origins}, {&any.StateRows, &w.StateRows}, {&any.Derived, &w.Derived}} {
			*pair[0] += *pair[1]
		}
	}
	for name, v := range map[string]int64{"revisions": any.Revisions, "events": any.Events, "moves": any.Moves, "sources": any.Sources,
		"registrations": any.Registrations, "origins": any.Origins, "state rows": any.StateRows, "derived": any.Derived} {
		if v == 0 {
			t.Errorf("no write counted any %s: the seed or the counter misses that row kind", name)
		}
	}
	// The promotion finds the two seeded records citing its origin.
	if got := counts["promotion"][0].Origins; got != 2 {
		t.Errorf("the promotion matched %d citations, want the 2 seeded", got)
	}
}

// Each of the four writes at 5,000 records costs within twice its cost at
// 500 (#320). A ratio of medians over interleaved rounds, not a wall-clock
// limit; it catches what a row count can't, such as a scan inside SQLite
// that costs a write more than its own work. A lost origin index costs
// promotion too little at these sizes to show here (about 2 ms at 5,000
// records); TestPromotionLookupUsesItsIndexes holds those indexes.
func TestHistoryWriteCostDoesNotGrowWithSignet(t *testing.T) {
	if raceEnabled {
		t.Skip("run on a plain build by bin/ci's write-scaling step")
	}
	const rounds, per = 7, 5
	sizes := []int{500, 5000}
	services := make([]*Service, len(sizes))
	targets := make([][]guardTarget, len(sizes))
	for i, n := range sizes {
		services[i] = scalingService(t)
		seedRecords(t, services[i], n)
		timeWrites(t, services[i], n, 3) // warm the cache and connections
		targets[i] = guardTargets(t, services[i], rounds*per, 200000, false)
	}
	each := map[string][][]time.Duration{}
	for r := 0; r < rounds; r++ {
		for _, write := range historyWrites {
			// Interleave the sizes so load affects both alike.
			for i, s := range services {
				start := time.Now()
				for k := 0; k < per; k++ {
					if err := historyWrite(s, write, &targets[i][r*per+k]); err != nil {
						t.Fatal(write, err)
					}
				}
				if each[write] == nil {
					each[write] = make([][]time.Duration, len(sizes))
				}
				each[write][i] = append(each[write][i], time.Since(start)/per)
			}
		}
	}
	for _, write := range historyWrites {
		medians := make([]time.Duration, len(sizes))
		for i, d := range each[write] {
			sort.Slice(d, func(a, b int) bool { return d[a] < d[b] })
			medians[i] = d[len(d)/2]
		}
		ratio := float64(medians[1]) / float64(medians[0])
		t.Logf("a %s at 5,000 records costs %.2f× one at 500 (%s vs %s)", write, ratio, medians[1], medians[0])
		if ratio > 2 {
			t.Errorf("a %s at 5,000 records costs %.1f× one at 500 (%s vs %s)", write, ratio, medians[1], medians[0])
		}
	}
}

// A stored external origin in any form but the one the store writes is
// refused by the database check and by import's graph validation:
// promotion's lookup reads origins with SQLite's JSON functions, which
// read key case and duplicate keys differently from Go, so such a row could
// hide a withheld record from it (#320 review).
func TestStoredOriginMustBeCanonical(t *testing.T) {
	p := newPromotionSignet(t)
	a, err := p.promote(p.origin(6), "")
	if err != nil {
		t.Fatal(err)
	}
	p.withdraw(t, a.RecordID)
	ref := a.Evidence.SourceRefs[0]
	var stored string
	if err := p.s.store.db.db.Reader().QueryRowContext(bg, "SELECT external_origin FROM evidence_sources WHERE source_ref = ?", ref).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	corrupt(t, p.s, "DROP TRIGGER evidence_sources_no_update")
	set := func(origin string) {
		t.Helper()
		corrupt(t, p.s, "UPDATE evidence_sources SET external_origin = '"+strings.ReplaceAll(origin, "'", "''")+"' WHERE source_ref = '"+ref+"'")
	}
	for name, origin := range map[string]string{
		"a key in another case": strings.Replace(stored, `"content_sha256"`, `"Content_SHA256"`, 1),
		"a duplicate key":       `{"content_sha256":"` + strings.Repeat("0", 64) + `",` + stored[1:],
		"spacing":               " " + stored,
	} {
		t.Run(name, func(t *testing.T) {
			set(origin)
			defer set(stored)
			if check, err := CheckDB(p.s.Root()); err != nil || check.Validation == "" {
				t.Fatalf("the database check accepted it: %+v %v", check, err)
			}
			tx, err := p.s.store.db.db.Reader().BeginTx(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if err := ValidateGraph(context.Background(), tx, p.s.ID()); err == nil || !strings.Contains(err.Error(), "canonical") {
				t.Fatalf("import's graph validation: %v", err)
			}
		})
	}
	if check, err := CheckDB(p.s.Root()); err != nil || !check.OK() {
		t.Fatalf("the stored form back: %+v %v", check, err)
	}
}
