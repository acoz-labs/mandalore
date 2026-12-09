package droid

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// oldSignet is a copy of the signet 3.3.2's own reports and decisions
// made (bin/droid-proposals-fixture), opened by this tree, which upgrades
// it; ids names what the generator made.
type oldSignet struct {
	m    *memory.Service
	ids  map[string]string
	when time.Time
	path string
}

func openOldSignet(t *testing.T) *oldSignet {
	t.Helper()
	dir := "testdata/v3.3.2-proposals"
	raw, err := os.ReadFile(filepath.Join(dir, "ids.json"))
	if err != nil {
		t.Fatal(err)
	}
	o := &oldSignet{ids: map[string]string{}}
	if err := json.Unmarshal(raw, &o.ids); err != nil {
		t.Fatal(err)
	}
	if o.when, err = time.Parse(time.RFC3339Nano, o.ids["when"]); err != nil {
		t.Fatal(err)
	}
	gz, err := os.Open(filepath.Join(dir, "signet.db.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	zr, err := gzip.NewReader(gz)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "signet.db")
	o.path = path
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, zr); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	o.m, err = memory.OpenServiceDB(path, memory.Authorship{DeviceID: o.ids["device"], Actor: "Synthetic Owner", Harness: "test"},
		memory.DBOptions{Via: signetdb.ViaMCP, LocalDir: filepath.Join(t.TempDir(), "local")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { o.m.Close() })
	return o
}

func (o *oldSignet) state(t *testing.T, proposal string) (state, decided string) {
	t.Helper()
	store, _ := o.m.Store()
	var d *string
	if err := store.DB().Reader().QueryRow("SELECT state, decided_write FROM proposals WHERE proposal_id = ?", o.ids["proposal:"+proposal]).Scan(&state, &d); err != nil {
		t.Fatal(err)
	}
	if d != nil {
		decided = *d
	}
	return state, decided
}

// The step's outcome for each kind 3.3.2 proposed: applied where the job
// could make it now, lapsed where its target changed, it touches the
// user's own, or a chain code was cited or captured since; declined ones
// stay declined. Each write carries the proposal's job and its creating
// write's author, via system; a second pass does nothing.
func TestOneTimeStepAppliesOrLapsesEveryProposal(t *testing.T) {
	o := openOldSignet(t)
	// Opening upgraded it to the latest schema, leaving the snapshot
	// rollback restores (named for the schema it goes to).
	if snaps, _ := filepath.Glob(fmt.Sprintf("%s.pre-v%d-*", o.path, len(signetdb.Kind.Steps))); len(snaps) != 1 {
		t.Errorf("upgrade snapshots: %v", snaps)
	}
	guideBefore := readRecordState(t, o.m, o.ids["record:guide"])
	looseBefore := readRecordState(t, o.m, o.ids["record:loose"])
	applied, lapsed, err := ApplyOpen(o.m, o.when)
	if err != nil || applied != 6 || lapsed != 6 {
		t.Fatalf("step: %d applied, %d lapsed, %v", applied, lapsed, err)
	}
	want := map[string]string{
		"withdraw": "accepted", "revise": "accepted", "file": "accepted", "note": "accepted", "note-record": "accepted", "remove-fresh": "accepted",
		"protected": "lapsed", "stale": "lapsed", "second": "lapsed", "upkeep-file": "lapsed", "remove-cited": "lapsed", "remove-captured": "lapsed",
		"declined": "declined", "remove-declined": "declined",
	}
	store, _ := o.m.Store()
	db := store.DB().Reader()
	for name, w := range want {
		state, decided := o.state(t, name)
		if state != w {
			t.Errorf("%s: %s, want %s", name, state, w)
			continue
		}
		if w != "accepted" {
			continue
		}
		// The write that applied it: the job's, the droid's author, via
		// system, no sessions.
		var job, actor, harness, via string
		var session *string
		if err := db.QueryRow("SELECT COALESCE(job_id, ''), actor, harness, via, agent_session FROM writes WHERE write_id = ?", decided).
			Scan(&job, &actor, &harness, &via, &session); err != nil {
			t.Fatal(err)
		}
		var wantJob string
		switch name {
		case "withdraw", "revise":
			wantJob = o.ids["job:tidy"]
		default:
			wantJob = o.ids["job:audit"]
		}
		if job != wantJob || actor != "Synthetic droid" || harness != "droid" || via != "system" || session != nil {
			t.Errorf("%s: written by job %q, %s/%s via %s, session %v", name, job, actor, harness, via, session)
		}
	}
	// What each applied: a withdrawal, a revision keeping the citations
	// and puck reference, a move, two notes, a hide.
	if s := readRecordState(t, o.m, o.ids["record:dup"]); s.Visibility != "withdrawn" {
		t.Errorf("dup: %+v", s)
	}
	guide := readRecordState(t, o.m, o.ids["record:guide"])
	if guide.Summary != "Oil the cedar beds each autumn" || guide.Basis != "inference" || guide.Puck != guideBefore.Puck ||
		strings.Join(guide.Citations, "|") != strings.Join(guideBefore.Citations, "|") || len(guide.Citations) != 1 {
		t.Errorf("revised guide: %+v, before %+v", guide, guideBefore)
	}
	var reason string
	if err := db.QueryRow(`SELECT v.change_reason FROM revisions v JOIN writes w ON w.write_id = v.write_id WHERE v.record_id = ? AND w.job_id IS NOT NULL`,
		o.ids["record:guide"]).Scan(&reason); err != nil || reason != "upkeep: tidy: proposal "+o.ids["proposal:revise"]+" applied at upgrade: replaced by a newer record" {
		t.Errorf("reason %q %v", reason, err)
	}
	if s := readRecordState(t, o.m, o.ids["record:loose"]); s.Placement != garden {
		t.Errorf("filed record in %+v", s.Placement)
	}
	rows, err := db.Query(`SELECT COALESCE(j.scope, ''), j.kind, j.summary FROM journal_entries j JOIN writes w ON w.write_id = j.write_id WHERE w.job_id = ? ORDER BY j.rowid`, o.ids["job:audit"])
	if err != nil {
		t.Fatal(err)
	}
	var notes []string
	for rows.Next() {
		var scope, kind, summary string
		rows.Scan(&scope, &kind, &summary)
		notes = append(notes, scope+"|"+kind+"|"+summary)
	}
	rows.Close()
	wantNotes := []string{
		"|droid-note|project:garden and project:allotment look like one bounty",
		"project:garden|droid-note|pine and cedar records disagree (record " + o.ids["record:fact"] + ")",
	}
	if strings.Join(notes, "\n") != strings.Join(wantNotes, "\n") {
		t.Errorf("notes:\n%s", strings.Join(notes, "\n"))
	}
	for name, hidden := range map[string]bool{"fresh": true, "cited": false, "captured": false, "declined": false} {
		if st, _ := o.m.RemovalState(o.ids["chaincode:"+name]); st.Hidden != hidden || st.Removed {
			t.Errorf("chain code %s: %+v", name, st)
		}
	}
	// Lapsed and declined proposals changed nothing.
	for _, name := range []string{"decision", "fact", "pref"} {
		if s := readRecordState(t, o.m, o.ids["record:"+name]); s.Visibility != "visible" || s.Placement.Kind == "" {
			t.Errorf("%s: %+v", name, s)
		}
	}
	if s := readRecordState(t, o.m, o.ids["record:pref"]); s.Placement == garden {
		t.Error("the user's preference was filed")
	}
	// Nothing left: one count query, no write.
	var writes int
	db.QueryRow("SELECT count(*) FROM writes").Scan(&writes)
	if a, l, err := ApplyOpen(o.m, o.when); a != 0 || l != 0 || err != nil {
		t.Errorf("second pass: %d %d %v", a, l, err)
	}
	var after int
	db.QueryRow("SELECT count(*) FROM writes").Scan(&after)
	if after != writes {
		t.Errorf("a pass with nothing open wrote %d writes", after-writes)
	}
	// proposal_decide on a proposal the step decided returns its state.
	if d, err := Decide(context.Background(), o.m, o.ids["proposal:withdraw"], true, o.when); err != nil || d.State != "accepted" {
		t.Errorf("deciding after the step: %+v %v", d, err)
	}
	if d, err := Decide(context.Background(), o.m, o.ids["proposal:protected"], true, o.when); err != nil || d.State != "lapsed" {
		t.Errorf("accepting a lapsed proposal: %+v %v", d, err)
	}

	// Revert by the original job's ID finds the step's writes and puts
	// each record back exactly.
	if _, err := Revert(o.m, o.ids["job:tidy"]); err != nil {
		t.Fatal(err)
	}
	sameState(t, "the revised guide", guideBefore, readRecordState(t, o.m, o.ids["record:guide"]))
	if s := readRecordState(t, o.m, o.ids["record:dup"]); s.Visibility != "visible" {
		t.Errorf("dup after revert: %+v", s)
	}
	reverted, err := Revert(o.m, o.ids["job:audit"])
	if err != nil {
		t.Fatal(err)
	}
	sameState(t, "the filed record", looseBefore, readRecordState(t, o.m, o.ids["record:loose"]))
	if st, _ := o.m.RemovalState(o.ids["chaincode:fresh"]); st.Hidden {
		t.Error("the hide wasn't reverted")
	}
	kinds := map[string]int{}
	for _, r := range reverted {
		kinds[r.Kind]++
	}
	if kinds["move"] != 1 || kinds["hide"] != 1 || kinds["note"] != 2 {
		t.Errorf("audit revert: %+v", reverted)
	}
}

// A failed proposal leaves it open and the others done (code review
// round 1, M2: the run carries on past it); the next pass applies it,
// once, and nothing twice.
func TestOneTimeStepResumesAfterACrash(t *testing.T) {
	o := openOldSignet(t)
	store, _ := o.m.Store()
	w := store.DB().Writer()
	// The fresh removal's hide fails; the proposals around it go on.
	if _, err := w.Exec("CREATE TRIGGER fail_hides BEFORE INSERT ON chaincode_hides BEGIN SELECT RAISE(ABORT, 'synthetic crash'); END"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ApplyOpen(o.m, o.when); err == nil || !strings.Contains(err.Error(), "synthetic crash") {
		t.Fatalf("the forced failure: %v", err)
	}
	if s, _ := o.state(t, "remove-fresh"); s != "open" {
		t.Errorf("the failed proposal is %s", s)
	}
	if s, _ := o.state(t, "file"); s != "accepted" {
		t.Errorf("a proposal before the failure is %s", s)
	}
	if s, _ := o.state(t, "remove-captured"); s != "lapsed" {
		t.Errorf("a proposal after the failure is %s", s)
	}
	if st, _ := o.m.RemovalState(o.ids["chaincode:fresh"]); st.Hidden {
		t.Error("the failed hide stayed")
	}
	if _, err := w.Exec("DROP TRIGGER fail_hides"); err != nil {
		t.Fatal(err)
	}
	applied, lapsed, err := ApplyOpen(o.m, o.when)
	if err != nil || applied != 1 || lapsed != 0 {
		t.Fatalf("the rerun: %d applied, %d lapsed, %v", applied, lapsed, err)
	}
	db := store.DB().Reader()
	var withdrawals, journal int
	db.QueryRow(`SELECT count(*) FROM visibility_events e JOIN writes w ON w.write_id = e.write_id WHERE w.job_id = ?`, o.ids["job:tidy"]).Scan(&withdrawals)
	db.QueryRow(`SELECT count(*) FROM journal_entries j JOIN writes w ON w.write_id = j.write_id WHERE w.job_id = ?`, o.ids["job:audit"]).Scan(&journal)
	if withdrawals != 1 || journal != 2 {
		t.Errorf("applied twice: %d withdrawals, %d notes", withdrawals, journal)
	}
	if st, _ := o.m.RemovalState(o.ids["chaincode:fresh"]); !st.Hidden {
		t.Error("the rerun didn't hide it")
	}
}

// After the step, the user's decline stands for the droid's direct
// actions: a tidy can't withdraw the declined record, and the audit's scan
// never offers the declined chain code again.
func TestDeclinesFromBeforeTheStepStand(t *testing.T) {
	o := openOldSignet(t)
	if _, _, err := ApplyOpen(o.m, o.when); err != nil {
		t.Fatal(err)
	}
	now := o.when.Add(AuditEvery)
	report := func(a Action) Outcome {
		t.Helper()
		if _, err := Enqueue(o.m, TypeTidy, memory.ScopeKey(garden), map[string]any{}, now); err != nil {
			t.Fatal(err)
		}
		job, err := Claim(o.m, "droid-a", []string{TypeTidy}, DefaultLimits, now)
		if err != nil || job == nil {
			t.Fatal(job, err)
		}
		m, _ := o.m.As(memory.Authorship{DeviceID: o.ids["device"], Actor: "Synthetic droid", Harness: "droid", JobID: job.ID})
		out, err := Report(m, "droid-a", job.ID, []Action{a}, DefaultLimits, now)
		if err != nil {
			t.Fatal(err)
		}
		now = now.Add(TidyEvery)
		return out
	}
	fact, _ := headOf(t, o.m, o.ids["record:fact"])
	v, _ := o.m.VisibilityHistory(fact.RecordID, 0, 1)
	out := report(Action{Kind: KindWithdraw, RecordID: fact.RecordID, ContentHeads: []string{fact.ID}, VisibilityHeads: append([]string{}, v.State.VisibilityHeads...), Reason: "cedar now"})
	if len(out.Applied) != 0 || len(out.Skipped) != 1 || !strings.Contains(out.Skipped[0].Reason, "declined by the user") {
		t.Fatalf("the declined withdrawal: %+v", out)
	}
	// A decline holds its own group only: a revision of the record applies.
	if out := report(revise(fact, "Beds were pine; rebuilt in cedar")); len(out.Applied) != 1 {
		t.Fatalf("a revision of the record: %+v", out)
	}
	store, _ := o.m.Store()
	cands, err := auditCandidates(o.m, store.DB().Reader(), now)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cands {
		if c.ChaincodeID == o.ids["chaincode:declined"] || c.ChaincodeID == o.ids["chaincode:fresh"] {
			t.Errorf("offered again: %s", c.ChaincodeID)
		}
	}
}

// headOf is a record's single current head.
func headOf(t *testing.T, m *memory.Service, record string) (memory.Revision, []string) {
	t.Helper()
	v, err := m.VisibilityHistory(record, 0, 1)
	if err != nil || len(v.State.ContentHeads) != 1 {
		t.Fatalf("%s: %+v %v", record, v.State, err)
	}
	h, _ := m.History(record)
	for _, r := range h {
		if r.ID == v.State.ContentHeads[0] {
			return r, v.State.ContentHeads
		}
	}
	t.Fatalf("no head for %s", record)
	return memory.Revision{}, nil
}

// countingLock counts Lock calls and fails a nested one.
type countingLock struct {
	t      *testing.T
	held   bool
	locked int
}

func (l *countingLock) Lock() {
	if l.held {
		l.t.Fatal("locked twice")
	}
	l.held, l.locked = true, l.locked+1
}

func (l *countingLock) Unlock() { l.held = false }

// The step holds the server's lock for one proposal at a time and
// releases it between them, so tool writes wait for one proposal, not the
// whole step (#415's measurement: 17 s for 200 open proposals).
func TestOneTimeStepTakesTheLockPerProposal(t *testing.T) {
	o := openOldSignet(t)
	l := &countingLock{t: t}
	r, err := ApplyOpenUnder(o.m, o.when, l, map[string]int{})
	applied, lapsed := r.Applied, r.Lapsed
	if err != nil || l.held || l.locked != applied+lapsed || l.locked < 2 {
		t.Fatalf("%d locks for %d applied and %d lapsed (held at the end: %v): %v", l.locked, applied, lapsed, l.held, err)
	}
}

// A removal the user declined, proposed again on 3.3 once the chain
// code's citations changed, lapses at the step: the no stands (#415
// self-review). The open proposal is written as 3.3.2's audit wrote one.
func TestOneTimeStepKeepsADeclinedRemoval(t *testing.T) {
	o := openOldSignet(t)
	chc := o.ids["chaincode:declined"]
	st, err := o.m.RemovalState(chc)
	if err != nil || st.Hidden || st.Cited {
		t.Fatalf("%+v %v", st, err)
	}
	action, _ := json.Marshal(Action{Kind: KindRemoveChaincode, ChaincodeID: chc, NewestCitation: st.NewestCitation, LatestCapture: st.LatestCapture})
	as, err := o.m.As(memory.Authorship{DeviceID: o.ids["device"], Actor: "Synthetic droid", Harness: "droid", JobID: o.ids["job:audit"]})
	if err != nil {
		t.Fatal(err)
	}
	again := memory.NewID("proposal")
	if err := as.Batch(func(b *memory.Batch) error {
		write, err := b.WriteID()
		if err != nil {
			return err
		}
		_, err = b.Exec("INSERT INTO proposals (proposal_id, job_id, scope, action, rationale, state, created_write) VALUES (?, ?, NULL, ?, 'nothing cites it', 'open', ?)",
			again, o.ids["job:audit"], string(action), write)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ApplyOpen(o.m, o.when); err != nil {
		t.Fatal(err)
	}
	store, _ := o.m.Store()
	var state string
	store.DB().Reader().QueryRow("SELECT state FROM proposals WHERE proposal_id = ?", again).Scan(&state)
	if st, _ := o.m.RemovalState(chc); state != "lapsed" || st.Hidden {
		t.Errorf("the declined chain code's new proposal is %s, hidden %v", state, st.Hidden)
	}
}

// Code review round 1, M2: a proposal that fails every time doesn't stop
// the step for the proposals after it. It stays open and is tried again
// on each run, and lapses on its third failure.
func TestOneTimeStepGetsPastAFailingProposal(t *testing.T) {
	o := openOldSignet(t)
	stuck := o.ids["proposal:withdraw"]
	store, _ := o.m.Store()
	if _, err := store.DB().Writer().Exec(`CREATE TRIGGER stuck_proposal BEFORE UPDATE OF state ON proposals
		WHEN NEW.proposal_id = '` + stuck + `' AND NEW.state = 'accepted' BEGIN SELECT RAISE(ABORT, 'synthetic failure'); END`); err != nil {
		t.Fatal(err)
	}
	state := func(id string) string {
		var s string
		store.DB().Reader().QueryRow("SELECT state FROM proposals WHERE proposal_id = ?", id).Scan(&s)
		return s
	}
	attempts := map[string]int{}
	r, err := ApplyOpenUnder(o.m, o.when, nil, attempts)
	if err == nil || !strings.Contains(err.Error(), stuck) || r.Failed != 1 || r.Applied != 5 || r.Lapsed != 6 || state(stuck) != "open" {
		t.Fatalf("first run: %+v %v, the stuck one %s", r, err, state(stuck))
	}
	if state(o.ids["proposal:revise"]) != "accepted" || state(o.ids["proposal:remove-fresh"]) != "accepted" {
		t.Error("proposals after the stuck one weren't applied")
	}
	if r, err = ApplyOpenUnder(o.m, o.when, nil, attempts); err == nil || r.Failed != 1 || r.GaveUp != 0 || state(stuck) != "open" {
		t.Fatalf("second run: %+v %v", r, err)
	}
	r, err = ApplyOpenUnder(o.m, o.when, nil, attempts)
	if err == nil || !strings.Contains(err.Error(), "lapsed after 3 failed attempts") || r.GaveUp != 1 || r.Lapsed != 1 || r.Failed != 0 || state(stuck) != "lapsed" || len(attempts) != 0 {
		t.Fatalf("third run: %+v %v, %s", r, err, state(stuck))
	}
	if r, err = ApplyOpenUnder(o.m, o.when, nil, attempts); err != nil || r != (StepResult{}) {
		t.Errorf("after: %+v %v", r, err)
	}
}
