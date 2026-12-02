package memory

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
)

// Each check a SQLite save makes against its own record (the table in
// docs/changes/301-write-scaling/plan.md) refuses a save that breaks it,
// with nothing written.

// rowSignet is a SQLite signet with a corrected target record, another
// record that was withdrawn and restored, and a moved record.
type rowSignet struct {
	s                     *Service
	target, head, other   Revision
	moved                 Revision
	otherEvent, otherMove string
}

func newRowSignet(t *testing.T) rowSignet {
	t.Helper()
	s := scalingService(t)
	seedRecords(t, s, 5)
	var x rowSignet
	x.s = s
	var err error
	if x.target, err = s.Remember(syntheticWrite(100)); err != nil {
		t.Fatal(err)
	}
	fix := syntheticWrite(100)
	fix.Body, fix.RecordID, fix.Supersedes = "Corrected", x.target.RecordID, []string{x.target.ID}
	if x.head, err = s.Remember(fix); err != nil {
		t.Fatal(err)
	}
	if x.other, err = s.Remember(syntheticWrite(101)); err != nil {
		t.Fatal(err)
	}
	st := recordHeads(t, s, x.other.RecordID)
	w, err := s.ChangeVisibility(context.Background(), "withdraw", VisibilityWrite{RecordID: x.other.RecordID, ContentHeads: st.ContentHeads, VisibilityHeads: st.VisibilityHeads, Reason: "Synthetic withdrawal"})
	if err != nil {
		t.Fatal(err)
	}
	x.otherEvent = w.EventID
	st = recordHeads(t, s, x.other.RecordID)
	if _, err := s.ChangeVisibility(context.Background(), "restore", VisibilityWrite{RecordID: x.other.RecordID, ContentHeads: st.ContentHeads, VisibilityHeads: st.VisibilityHeads, Reason: "Synthetic restore"}); err != nil {
		t.Fatal(err)
	}
	if x.moved, err = s.Remember(syntheticWrite(102)); err != nil {
		t.Fatal(err)
	}
	m, err := s.Move(MoveWrite{RecordID: x.moved.RecordID, Scope: Scope{Kind: "project", ID: "project-elsewhere"}, ContentHeads: []string{x.moved.ID}, MoveHeads: []string{}, Reason: "Synthetic move"})
	if err != nil {
		t.Fatal(err)
	}
	x.otherMove = m.ID
	return x
}

// currentHeads is a record's state from its own history, which a fault in
// another record doesn't stop.
func currentHeads(t *testing.T, s *Service, recordID string) VisibilityState {
	t.Helper()
	_, st, ok, err := s.store.recordState(recordID)
	if err != nil || !ok {
		t.Fatalf("record %s: %v", recordID, err)
	}
	return st
}

// stored counts the rows a save would add.
func (x rowSignet) stored(t *testing.T) int {
	t.Helper()
	var n int
	if err := x.s.store.db.db.Reader().QueryRowContext(bg, "SELECT (SELECT count(*) FROM revisions) + (SELECT count(*) FROM evidence_sources) + (SELECT count(*) FROM writes)").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// fresh is a valid new revision and its source, as a save prepares them.
func (x rowSignet) fresh(t *testing.T, w Write) (Revision, Source) {
	t.Helper()
	r, src, err := x.s.prepareRemember(w)
	if err != nil {
		t.Fatal(err)
	}
	return r, src
}

// correction is a valid correction of the target's head.
func (x rowSignet) correction(t *testing.T) (Revision, Source) {
	t.Helper()
	w := syntheticWrite(100)
	w.Body, w.RecordID, w.Supersedes = "Corrected again", x.target.RecordID, []string{x.head.ID}
	return x.fresh(t, w)
}

func (x rowSignet) refuses(t *testing.T, r Revision, src Source, want error) error {
	t.Helper()
	before := x.stored(t)
	err := x.s.store.PutSourced(r, src)
	if err == nil {
		t.Fatal("the save was accepted")
	}
	if want != nil && !errors.Is(err, want) {
		t.Fatalf("refused with %v, want %v", err, want)
	}
	if after := x.stored(t); after != before {
		t.Fatalf("a refused save stored %d rows", after-before)
	}
	return err
}

func TestRecordSaveRefusesWhatBreaksItsRecord(t *testing.T) {
	x := newRowSignet(t)
	for _, c := range []struct {
		name string
		make func() (Revision, Source)
		want error
		says string // the refusal names the row's check
	}{
		{"1 revision schema", func() (Revision, Source) {
			r, src := x.fresh(t, syntheticWrite(200))
			r.Sensitivity = "low"
			return r, src
		}, ErrInvalidInput, ""},
		{"3 revision ID of another record's visibility event", func() (Revision, Source) {
			r, src := x.fresh(t, syntheticWrite(201))
			r.ID = x.otherEvent
			return r, src
		}, nil, "reuses a stored ID"},
		{"3 revision ID of another record's move", func() (Revision, Source) {
			r, src := x.fresh(t, syntheticWrite(202))
			r.ID = x.otherMove
			return r, src
		}, nil, "reuses a stored ID"},
		{"3 source ID already stored", func() (Revision, Source) {
			r, src := x.fresh(t, syntheticWrite(203))
			src.ID = x.other.Evidence.SourceRefs[0]
			r.Evidence.SourceRefs = []string{src.ID}
			return r, src
		}, nil, "reuses a stored ID"},
		{"4 unknown device", func() (Revision, Source) {
			r, src := x.fresh(t, syntheticWrite(204))
			r.Authorship.DeviceID, src.DeviceID = "device-unknown", "device-unknown"
			return r, src
		}, nil, ""},
		{"5 signet-wide scope of another signet", func() (Revision, Source) {
			w := syntheticWrite(205)
			w.Scope = nil
			r, src := x.fresh(t, w)
			r.Scope.ID = "signet-other"
			return r, src
		}, nil, ""},
		{"6 invalid foundling citation", func() (Revision, Source) {
			r, src := x.fresh(t, syntheticWrite(206))
			src.ExternalOrigin = &ExternalOrigin{FoundlingID: "foundling-unknown", RegistrationRevisionID: "registration-unknown", RelativeLocator: "notes.md", ContentSHA256: strings.Repeat("c", 64)}
			return r, src
		}, nil, ""},
		{"7 second root in an existing record", func() (Revision, Source) {
			w := syntheticWrite(207)
			w.Scope = x.target.Scope.ptr()
			r, src := x.fresh(t, w)
			r.RecordID = x.target.RecordID
			return r, src
		}, nil, ""},
		{"8 parent in another record", func() (Revision, Source) {
			r, src := x.correction(t)
			r.Supersedes = []string{x.other.ID}
			return r, src
		}, nil, ""},
		{"8 a successor changes its record's kind", func() (Revision, Source) {
			r, src := x.correction(t)
			r.Kind = "decision"
			return r, src
		}, ErrInvalidInput, ""},
		{"9 successor effective before its predecessor", func() (Revision, Source) {
			r, src := x.correction(t)
			r.EffectiveFrom = "2001-01-01T00:00:00Z"
			return r, src
		}, ErrInvalidInput, ""},
		{"11 stale content heads", func() (Revision, Source) {
			r, src := x.correction(t)
			r.Supersedes = []string{x.target.ID}
			return r, src
		}, ErrStaleHeads, ""},
		{"12 visibility refs that aren't the record's heads", func() (Revision, Source) {
			w := syntheticWrite(101)
			w.RecordID, w.Supersedes = x.other.RecordID, []string{x.other.ID}
			r, src := x.fresh(t, w)
			refs := []string{x.otherEvent} // the withdrawal, since restored
			r.Version, r.VisibilityRefs = 2, &refs
			return r, src
		}, ErrStaleHeads, ""},
		{"14 correction outside its moved record's scope", func() (Revision, Source) {
			w := syntheticWrite(102)
			w.RecordID, w.Supersedes = x.moved.RecordID, []string{x.moved.ID}
			return x.fresh(t, w)
		}, ErrInvalidInput, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, src := c.make()
			if err := x.refuses(t, r, src, c.want); c.says != "" && !strings.Contains(err.Error(), c.says) {
				t.Fatalf("refused by another check: %v", err)
			}
		})
	}
	// The same signet still takes valid saves.
	r, src := x.correction(t)
	if err := x.s.store.PutSourced(r, src); err != nil {
		t.Fatal(err)
	}
}

func (s Scope) ptr() *Scope { return &s }

// corrupt writes rows into signet.db with SQL, past every write path, as a
// hand edit or a bad restore would.
func corrupt(t *testing.T, s *Service, statements ...string) {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+s.Root()+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	for _, q := range statements {
		if _, err := raw.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	// The next read must see the damage, as after another process's write.
	if c := s.store.reads; c != nil {
		c.drop()
	}
}

// copyRevision is SQL that stores a copy of a stored revision under a new
// ID, in the same record and write, citing the same source.
func copyRevision(from, id, summary string) []string {
	return []string{
		`INSERT INTO revisions (revision_id, record_id, summary, body, sensitivity, volatility, basis, confidence, effective_from, last_verified_at, change_reason, extensions, origin_schema, write_id)
			SELECT '` + id + `', record_id, ` + summary + `, body, sensitivity, volatility, basis, confidence, effective_from, last_verified_at, change_reason, extensions, origin_schema, write_id FROM revisions WHERE revision_id = '` + from + `'`,
		`INSERT INTO revision_sources (revision_id, source_ref) SELECT '` + id + `', source_ref FROM revision_sources WHERE revision_id = '` + from + `'`,
		`INSERT INTO revision_visibility_refs (revision_id, event_id) SELECT '` + id + `', event_id FROM revision_visibility_refs WHERE revision_id = '` + from + `'`,
	}
}

// A record whose stored history is already invalid refuses every save to
// it, and not as the caller's fault; a save to another record succeeds.
// Withdraw, restore and move do the same: refused on the faulty record,
// accepted on another (#320).
func TestRecordSaveRefusesARecordWithInvalidHistory(t *testing.T) {
	for _, c := range []struct {
		name string
		sql  func(x rowSignet) []string
	}{
		{"1 stored revision fails the schema", func(x rowSignet) []string {
			return append(copyRevision(x.head.ID, "revision-badschema", "''"),
				"INSERT INTO revision_parents (revision_id, parent_id) VALUES ('revision-badschema', '"+x.target.ID+"')")
		}},
		{"4 stored revision's device fails its metadata", func(x rowSignet) []string {
			return []string{
				"INSERT INTO devices (device_id, label) VALUES ('device-blanklabel', ' ')",
				`INSERT INTO writes (write_id, at, device_id, actor, harness, via) SELECT 'wr-blankdevice', at, 'device-blanklabel', actor, harness, via FROM writes WHERE write_id = (SELECT write_id FROM revisions WHERE revision_id = '` + x.head.ID + `')`,
				`INSERT INTO revisions (revision_id, record_id, summary, body, sensitivity, volatility, basis, confidence, effective_from, last_verified_at, change_reason, extensions, origin_schema, write_id)
					SELECT 'revision-blankdevice', record_id, summary, body, sensitivity, volatility, basis, confidence, effective_from, last_verified_at, change_reason, extensions, origin_schema, 'wr-blankdevice' FROM revisions WHERE revision_id = '` + x.head.ID + `'`,
				`INSERT INTO revision_sources (revision_id, source_ref) SELECT 'revision-blankdevice', source_ref FROM revision_sources WHERE revision_id = '` + x.head.ID + `'`,
				`INSERT INTO revision_visibility_refs (revision_id, event_id) SELECT 'revision-blankdevice', event_id FROM revision_visibility_refs WHERE revision_id = '` + x.head.ID + `'`,
				"INSERT INTO revision_parents (revision_id, parent_id) VALUES ('revision-blankdevice', '" + x.target.ID + "')",
			}
		}},
		{"6 stored revision cites a source that fails its metadata", func(x rowSignet) []string {
			return []string{
				`INSERT INTO evidence_sources (source_ref, kind, summary, write_id) SELECT 'source-blanksummary', 'observation', ' ', write_id FROM revisions WHERE revision_id = '` + x.head.ID + `'`,
				`INSERT INTO revisions (revision_id, record_id, summary, body, sensitivity, volatility, basis, confidence, effective_from, last_verified_at, change_reason, extensions, origin_schema, write_id)
					SELECT 'revision-blanksource', record_id, summary, body, sensitivity, volatility, basis, confidence, effective_from, last_verified_at, change_reason, extensions, origin_schema, write_id FROM revisions WHERE revision_id = '` + x.head.ID + `'`,
				"INSERT INTO revision_sources (revision_id, source_ref) VALUES ('revision-blanksource', 'source-blanksummary')",
				`INSERT INTO revision_visibility_refs (revision_id, event_id) SELECT 'revision-blanksource', event_id FROM revision_visibility_refs WHERE revision_id = '` + x.head.ID + `'`,
				"INSERT INTO revision_parents (revision_id, parent_id) VALUES ('revision-blanksource', '" + x.target.ID + "')",
			}
		}},
		{"7 second root", func(x rowSignet) []string { return copyRevision(x.target.ID, "revision-secondroot", "summary") }},
		{"10 supersession cycle", func(x rowSignet) []string {
			return append(append(copyRevision(x.head.ID, "revision-cyclea", "summary"), copyRevision(x.head.ID, "revision-cycleb", "summary")...),
				"INSERT INTO revision_parents (revision_id, parent_id) VALUES ('revision-cyclea', 'revision-cycleb'), ('revision-cycleb', 'revision-cyclea')")
		}},
		{"12 visibility event cycle", func(x rowSignet) []string {
			return []string{
				`INSERT INTO visibility_events (event_id, record_id, action, reason, write_id) SELECT 'visibility-cyclea', record_id, 'withdraw', 'x', write_id FROM revisions WHERE revision_id = '` + x.head.ID + `'`,
				`INSERT INTO visibility_events (event_id, record_id, action, reason, write_id) SELECT 'visibility-cycleb', record_id, 'withdraw', 'x', write_id FROM revisions WHERE revision_id = '` + x.head.ID + `'`,
				`INSERT INTO visibility_event_parents (event_id, parent_id) VALUES ('visibility-cyclea', 'visibility-cycleb'), ('visibility-cycleb', 'visibility-cyclea')`,
				`INSERT INTO visibility_event_observed (event_id, revision_id) VALUES ('visibility-cyclea', '` + x.head.ID + `'), ('visibility-cycleb', '` + x.head.ID + `')`,
			}
		}},
		{"13 move cycle", func(x rowSignet) []string { return moveCycle(x.head.ID) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := newRowSignet(t)
			// Withdrawn first, so a restore of it can be tried.
			if _, err := x.s.ChangeVisibility(context.Background(), "withdraw", VisibilityWrite{RecordID: x.target.RecordID, ContentHeads: []string{x.head.ID}, VisibilityHeads: []string{}, Reason: "Synthetic withdrawal"}); err != nil {
				t.Fatal(err)
			}
			targetHeads := currentHeads(t, x.s, x.target.RecordID)
			corrupt(t, x.s, c.sql(x)...)
			r, src := x.correction(t)
			before := x.stored(t)
			err := x.s.store.PutSourced(r, src)
			if err == nil || errors.Is(err, ErrInvalidInput) || errors.Is(err, ErrStaleHeads) {
				t.Fatalf("a save into a record with invalid history: %v", err)
			}
			if x.stored(t) != before {
				t.Fatal("a refused save stored rows")
			}
			if _, err := x.s.Remember(syntheticWrite(300)); err != nil {
				t.Fatalf("a save into another record: %v", err)
			}
			// Withdraw, restore and move of the faulty record refuse, with
			// nothing written, and not as stale heads or bad input.
			for name, write := range map[string]func() error{
				"withdraw": func() error {
					_, err := x.s.ChangeVisibility(context.Background(), "withdraw", VisibilityWrite{RecordID: x.target.RecordID, ContentHeads: targetHeads.ContentHeads, VisibilityHeads: targetHeads.VisibilityHeads, Reason: "x"})
					return err
				},
				"restore": func() error {
					_, err := x.s.ChangeVisibility(context.Background(), "restore", VisibilityWrite{RecordID: x.target.RecordID, ContentHeads: targetHeads.ContentHeads, VisibilityHeads: targetHeads.VisibilityHeads, Reason: "x"})
					return err
				},
				"move": func() error {
					_, err := x.s.Move(MoveWrite{RecordID: x.target.RecordID, Scope: Scope{Kind: "project", ID: "project-third"}, ContentHeads: targetHeads.ContentHeads, MoveHeads: []string{}, Reason: "x"})
					return err
				},
			} {
				before := x.stored(t)
				if err := write(); err == nil || errors.Is(err, ErrInvalidInput) || errors.Is(err, ErrStaleHeads) {
					t.Fatalf("a %s of a record with invalid history: %v", name, err)
				}
				if x.stored(t) != before {
					t.Fatalf("a refused %s stored rows", name)
				}
			}
			// The same writes on valid records of this signet succeed.
			st := currentHeads(t, x.s, x.other.RecordID)
			if _, err := x.s.ChangeVisibility(context.Background(), "withdraw", VisibilityWrite{RecordID: x.other.RecordID, ContentHeads: st.ContentHeads, VisibilityHeads: st.VisibilityHeads, Reason: "x"}); err != nil {
				t.Fatalf("a withdrawal of another record: %v", err)
			}
			st = currentHeads(t, x.s, x.other.RecordID)
			if _, err := x.s.ChangeVisibility(context.Background(), "restore", VisibilityWrite{RecordID: x.other.RecordID, ContentHeads: st.ContentHeads, VisibilityHeads: st.VisibilityHeads, Reason: "x"}); err != nil {
				t.Fatalf("a restore of another record: %v", err)
			}
			st = currentHeads(t, x.s, x.moved.RecordID)
			if _, err := x.s.Move(MoveWrite{RecordID: x.moved.RecordID, Scope: Scope{Kind: "project", ID: "project-third"}, ContentHeads: st.ContentHeads, MoveHeads: st.Placement.MoveHeads, Reason: "x"}); err != nil {
				t.Fatalf("a move of another record: %v", err)
			}
			check, err := CheckDB(x.s.Root())
			if err != nil || check.Validation == "" {
				t.Fatalf("signet check missed the invalid history: %+v %v", check, err)
			}
		})
	}
}

// The database itself refuses the rows rows 2, 8 (existence) and 15 of the
// table rely on it for.
func TestDatabaseRefusesWhatItHolds(t *testing.T) {
	x := newRowSignet(t)
	raw, err := sql.Open("sqlite", "file:"+x.s.Root()+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	for name, statements := range map[string][]string{
		"2 duplicate revision ID":    copyRevision(x.head.ID, x.head.ID, "summary"),
		"8 missing parent":           {"INSERT INTO revision_parents (revision_id, parent_id) VALUES ('" + x.head.ID + "', 'revision-missing')"},
		"8 move to an unknown scope": {`INSERT INTO record_moves (move_id, record_id, to_scope, reason, write_id) SELECT 'move-noscope', record_id, 'project:project-missing', 'x', write_id FROM revisions WHERE revision_id = '` + x.head.ID + `'`},
		"15 unknown scope":           {`INSERT INTO records (record_id, kind, saved_scope, created_write) SELECT 'record-noscope', 'fact', 'project:project-missing', write_id FROM revisions WHERE revision_id = '` + x.head.ID + `'`},
	} {
		t.Run(name, func(t *testing.T) {
			tx, err := raw.Begin()
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			var failed error
			for _, q := range statements {
				if _, failed = tx.Exec(q); failed != nil {
					break
				}
			}
			if failed == nil {
				failed = tx.Commit()
			}
			if failed == nil {
				t.Fatal("the database accepted the row")
			}
		})
	}
}
