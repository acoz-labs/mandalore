package droid

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

var garden = memory.Scope{Kind: "project", ID: "garden"}

// fixture's clock starts at the wall clock, since writes record it.
type fixture struct {
	t       *testing.T
	m       *memory.Service
	device  string
	now     time.Time
	records map[string]memory.Revision
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	sig := testfixture.NewServerSignet(t, "droid")
	m, err := memory.OpenServiceDB(sig.Database, memory.Authorship{DeviceID: sig.DeviceID, Actor: "Synthetic Owner", Harness: "test"},
		memory.DBOptions{Via: signetdb.ViaMCP, LocalDir: filepath.Join(t.TempDir(), "local")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	f := &fixture{t: t, m: m, device: sig.DeviceID, now: time.Now().UTC(), records: map[string]memory.Revision{}}
	for name, w := range map[string]memory.Write{
		"fact":     {Kind: "fact", Summary: "Beds are pine", Body: "The beds are pine.", Basis: "observation"},
		"newer":    {Kind: "fact", Summary: "Beds are cedar", Body: "The beds were rebuilt in cedar.", Basis: "observation"},
		"decision": {Kind: "decision", Summary: "Water on dry evenings", Body: "Water the beds on dry evenings.", Basis: "observation"},
		"user":     {Kind: "fact", Summary: "Compost on Sundays", Body: "The user turns compost on Sundays.", Basis: "user-direction"},
		"dup":      {Kind: "fact", Summary: "Beds are cedar too", Body: "Cedar beds.", Basis: "observation"},
		"howto":    {Kind: "procedure", Summary: "Oil the beds", Body: "Oil the beds each spring.", Basis: "observation"},
	} {
		w.Scope, w.Reason = &garden, "Synthetic fixture"
		r, err := m.Remember(w)
		if err != nil {
			t.Fatal(err)
		}
		f.records[name] = r
	}
	return f
}

// nameGarden names the garden bounty, for a test whose fixes or accepted
// proposals write into it (#389: an unnamed bounty refuses them).
func (f *fixture) nameGarden() {
	f.t.Helper()
	if _, err := f.m.NameScope(memory.ScopeLabelWrite{Scope: garden, Name: "Garden", Description: "The vegetable garden.", Reason: "Synthetic fixture"}); err != nil {
		f.t.Fatal(err)
	}
}

// as is the droid's service for a job: its writes carry the job's ID.
func (f *fixture) as(job string) *memory.Service {
	f.t.Helper()
	m, err := f.m.As(memory.Authorship{DeviceID: f.device, Actor: "Synthetic droid", Harness: "droid", JobID: job})
	if err != nil {
		f.t.Fatal(err)
	}
	return m
}

// owner is the owner's service at the command line: `upkeep revert`
// writes through it.
func (f *fixture) owner() *memory.Service {
	f.t.Helper()
	m, err := f.m.As(memory.Authorship{DeviceID: f.device, Actor: "Synthetic Owner", Harness: "cli", Via: signetdb.ViaCLI})
	if err != nil {
		f.t.Fatal(err)
	}
	return m
}

func (f *fixture) claim(droid string) *Job {
	f.t.Helper()
	if _, err := Enqueue(f.m, TypeTidy, memory.ScopeKey(garden), map[string]any{}, f.now); err != nil {
		f.t.Fatal(err)
	}
	job, err := Claim(f.m, droid, []string{TypeTidy}, DefaultLimits, f.now)
	if err != nil || job == nil {
		f.t.Fatalf("claim: %v %v", job, err)
	}
	return job
}

func revise(r memory.Revision, summary string) Action {
	return Action{Kind: KindRevise, RecordID: r.RecordID, ContentHeads: []string{r.ID}, Summary: summary, Body: summary + ".", Reason: "replaced by a newer record"}
}

func (f *fixture) visibilityHeads(r memory.Revision) []string {
	f.t.Helper()
	h, err := f.m.VisibilityHistory(r.RecordID, 0, 1)
	if err != nil {
		f.t.Fatal(err)
	}
	return h.State.VisibilityHeads
}

// The queue: one queued job per type and bounty, one job per droid, a
// 20-minute lease, back in the queue when it lapses, failed after three.
func TestQueueAndLeases(t *testing.T) {
	f := newFixture(t)
	scope := memory.ScopeKey(garden)
	if ok, _ := Enqueue(f.m, TypeTidy, scope, nil, f.now); !ok {
		t.Fatal("first enqueue")
	}
	if ok, _ := Enqueue(f.m, TypeTidy, scope, nil, f.now); ok {
		t.Error("a second tidy queued for the same bounty")
	}
	if _, err := Claim(f.m, "droid-a", []string{"attachment-findability"}, DefaultLimits, f.now); !errors.Is(err, ErrInvalid) {
		t.Errorf("an unknown type: %v", err)
	}
	job, err := Claim(f.m, "droid-a", []string{TypeTidy}, DefaultLimits, f.now)
	if err != nil || job == nil || job.Type != TypeTidy || job.Scope != scope || !job.LeaseUntil.Equal(f.now.Add(Lease)) || job.Limits.Revisions != 10 {
		t.Fatalf("claim: %+v %v", job, err)
	}
	if again, _ := Claim(f.m, "droid-a", []string{TypeTidy}, DefaultLimits, f.now.Add(time.Minute)); again == nil || again.ID != job.ID || !again.LeaseUntil.Equal(job.LeaseUntil) {
		t.Errorf("the droid's own job back: %+v", again)
	}
	if other, _ := Claim(f.m, "droid-b", []string{TypeTidy}, DefaultLimits, f.now); other != nil {
		t.Errorf("another droid took a leased job: %+v", other)
	}
	// Three leases without a report fail the job.
	at := f.now
	for lease := 2; lease <= MaxLeases; lease++ {
		at = at.Add(Lease)
		j, err := Claim(f.m, "droid-b", []string{TypeTidy}, DefaultLimits, at)
		if err != nil || j == nil || j.ID != job.ID {
			t.Fatalf("lease %d: %+v %v", lease, j, err)
		}
	}
	if j, _ := Claim(f.m, "droid-b", []string{TypeTidy}, DefaultLimits, at.Add(Lease)); j != nil {
		t.Errorf("a job leased three times was leased again: %+v", j)
	}
	store, _ := f.m.Store()
	var state string
	store.DB().Reader().QueryRow("SELECT state FROM droid_jobs WHERE job_id = ?", job.ID).Scan(&state)
	if state != "failed" {
		t.Errorf("state %s, want failed", state)
	}
	if _, err := Report(f.as(job.ID), "droid-b", job.ID, nil, DefaultLimits, at); !errors.Is(err, ErrNotLeased) {
		t.Errorf("a report on a failed job: %v", err)
	}
}

// A report applies every change directly (#415): a fact's and a
// procedure's revisions and a withdrawal, each labelled with the job and
// reason; a wrapped change to the user's own without evidence is skipped
// with its reason; stale heads are dropped. Nothing is proposed.
func TestReportAppliesEveryChangeDirectly(t *testing.T) {
	f := newFixture(t)
	job := f.claim("droid-a")
	fact, dec, user, dup := f.records["fact"], f.records["decision"], f.records["user"], f.records["dup"]
	stale := revise(f.records["newer"], "Beds are cedar now")
	stale.ContentHeads = []string{"revision-gone"}
	withdraw := Action{Kind: KindWithdraw, RecordID: dup.RecordID, ContentHeads: []string{dup.ID}, VisibilityHeads: f.visibilityHeads(dup), Reason: "duplicate of the newer record"}
	wrapped := revise(dec, "Water on dry mornings")
	out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{
		revise(fact, "Beds were pine; replaced"),
		{Kind: KindPropose, Proposal: &Proposed{Kind: KindRevise, RecordID: dec.RecordID, ContentHeads: wrapped.ContentHeads, Summary: wrapped.Summary, Body: wrapped.Body, Reason: wrapped.Reason}, Rationale: "the user waters in the morning"},
		revise(f.records["howto"], "Oil the beds each autumn"),
		withdraw,
		stale,
	}, DefaultLimits, f.now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Applied) != 3 || len(out.Proposals) != 0 || out.Converted != 0 || out.Stale != 1 || len(out.Skipped) != 1 ||
		out.Skipped[0].RecordID != dec.RecordID || !strings.Contains(out.Skipped[0].Reason, "needs evidence") {
		t.Fatalf("outcome %+v", out)
	}
	store, _ := f.m.Store()
	var reason, jobID string
	if err := store.DB().Reader().QueryRow("SELECT r.change_reason, w.job_id FROM revisions r JOIN writes w ON w.write_id = r.write_id WHERE r.revision_id = ?", out.Applied[0]).Scan(&reason, &jobID); err != nil {
		t.Fatal(err)
	}
	if jobID != job.ID || reason != "upkeep: tidy: replaced by a newer record" {
		t.Errorf("provenance %q %q", jobID, reason)
	}
	if v, _ := f.m.VisibilityHistory(dup.RecordID, 0, 1); v.State.State != "withdrawn" {
		t.Errorf("dup is %s", v.State.State)
	}
	for _, r := range []memory.Revision{dec, user} {
		v, _ := f.m.VisibilityHistory(r.RecordID, 0, 1)
		if len(v.State.ContentHeads) != 1 || v.State.ContentHeads[0] != r.ID || v.State.State != "visible" {
			t.Errorf("%s was changed: %+v", r.RecordID, v.State)
		}
	}
	if open, err := Open(f.m, memory.ScopeKey(garden), true); err != nil || len(open) != 0 {
		t.Errorf("proposals: %+v %v", open, err)
	}
	if _, err := Report(f.as(job.ID), "droid-a", job.ID, nil, DefaultLimits, f.now.Add(2*time.Minute)); !errors.Is(err, ErrNotLeased) {
		t.Errorf("a second report on a done job: %v", err)
	}
	// A direct change to the user's own without evidence refuses the
	// whole report.
	job = f.claimType(TypeTidy, memory.ScopeKey(garden), map[string]any{})
	if _, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{revise(f.records["newer"], "Cedar"), revise(user, "Compost on Saturdays")}, DefaultLimits, f.now); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "needs evidence") {
		t.Errorf("a direct change to the user's own: %v", err)
	}
	if v, _ := f.m.VisibilityHistory(f.records["newer"].RecordID, 0, 1); v.State.ContentHeads[0] != f.records["newer"].ID {
		t.Error("a refused report applied its other action")
	}
}

// A report the contract refuses applies nothing.
func TestReportRefusals(t *testing.T) {
	f := newFixture(t)
	job := f.claim("droid-a")
	fact := f.records["fact"]
	small := DefaultLimits
	small.Revisions = 1
	for name, c := range map[string]struct {
		droid   string
		actions []Action
		limits  Limits
		want    error
	}{
		"another droid":        {"droid-b", []Action{revise(fact, "x")}, DefaultLimits, ErrNotLeased},
		"a label in a tidy":    {"droid-a", []Action{{Kind: "label", RecordID: fact.RecordID, ContentHeads: []string{fact.ID}, Reason: "r"}}, DefaultLimits, ErrNotAllowed},
		"a record twice":       {"droid-a", []Action{revise(fact, "x"), revise(fact, "y")}, DefaultLimits, ErrInvalid},
		"over the job's limit": {"droid-a", []Action{revise(fact, "x"), revise(f.records["newer"], "y")}, small, ErrOverLimit},
		"a reasonless action":  {"droid-a", []Action{{Kind: KindRevise, RecordID: fact.RecordID, ContentHeads: []string{fact.ID}, Summary: "x", Body: "x"}}, DefaultLimits, ErrInvalid},
		"an empty proposal":    {"droid-a", []Action{{Kind: KindPropose, Rationale: "r"}}, DefaultLimits, ErrInvalid},
	} {
		if _, err := Report(f.as(job.ID), c.droid, job.ID, c.actions, c.limits, f.now.Add(time.Minute)); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	if _, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{revise(fact, "x")}, DefaultLimits, f.now.Add(Lease)); !errors.Is(err, ErrNotLeased) {
		t.Errorf("after the lease: %v", err)
	}
	v, _ := f.m.VisibilityHistory(fact.RecordID, 0, 1)
	if len(v.State.ContentHeads) != 1 || v.State.ContentHeads[0] != fact.ID {
		t.Error("a refused report changed the record")
	}
}

// The bounty's daily limit counts every job's fixes that day.
func TestBountyDailyLimit(t *testing.T) {
	f := newFixture(t)
	// Noon, so an hour later is the same UTC day.
	y, mo, d := f.now.Date()
	f.now = time.Date(y, mo, d, 12, 0, 0, 0, time.UTC)
	limits := DefaultLimits
	limits.BountyDaily = 1
	job := f.claim("droid-a")
	if _, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{revise(f.records["fact"], "x")}, limits, f.now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(time.Hour)
	job = f.claim("droid-a")
	if _, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{revise(f.records["newer"], "y")}, limits, f.now.Add(time.Minute)); !errors.Is(err, ErrOverLimit) {
		t.Errorf("a second fix the same day: %v", err)
	}
}

// proposal_decide still decides a proposal left open from before 3.4, as
// the agent that asks: a withdrawal accepted withdraws with the proposal
// in its reason, a removal accepted hides, a decline closes, and a second
// decision the same way returns it.
func TestDecidingAProposalFromBefore34(t *testing.T) {
	o := openOldSignet(t)
	ctx := context.Background()
	d, err := Decide(ctx, o.m, o.ids["proposal:withdraw"], true, o.when)
	if err != nil || d.State != "accepted" || d.ID == "" {
		t.Fatalf("accept: %+v %v", d, err)
	}
	if v, _ := o.m.VisibilityHistory(o.ids["record:dup"], 0, 5); len(v.Events.Items) != 1 || v.Events.Items[0].Action != "withdraw" ||
		v.Events.Items[0].Reason != "proposal "+o.ids["proposal:withdraw"]+": duplicate of the cedar record" {
		t.Errorf("withdrawal: %+v", v.Events.Items)
	}
	if again, err := Decide(ctx, o.m, o.ids["proposal:withdraw"], true, o.when); err != nil || again.State != "accepted" {
		t.Errorf("deciding again the same way: %+v %v", again, err)
	}
	if _, err := Decide(ctx, o.m, o.ids["proposal:withdraw"], false, o.when); !errors.Is(err, ErrDecided) {
		t.Errorf("deciding again the other way: %v", err)
	}
	if d, err := Decide(ctx, o.m, o.ids["proposal:remove-fresh"], true, o.when); err != nil || d.State != "accepted" {
		t.Fatalf("accepting a removal: %+v %v", d, err)
	}
	st, _ := o.m.RemovalState(o.ids["chaincode:fresh"])
	if !st.Hidden || st.Removed {
		t.Errorf("an accepted removal: %+v", st)
	}
	if d, err := Decide(ctx, o.m, o.ids["proposal:protected"], false, o.when); err != nil || d.State != "declined" {
		t.Errorf("decline: %+v %v", d, err)
	}
	if d, err := Decide(ctx, o.m, o.ids["proposal:stale"], true, o.when); err != nil || d.State != "lapsed" {
		t.Errorf("a changed target: %+v %v", d, err)
	}
}

// Revert undoes a job's fixes with the content they replaced, and leaves
// a record changed since.
func TestRevert(t *testing.T) {
	f := newFixture(t)
	job := f.claim("droid-a")
	fact, newer := f.records["fact"], f.records["newer"]
	out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{revise(fact, "Pine, replaced"), revise(newer, "Cedar, rebuilt")}, DefaultLimits, f.now)
	if err != nil || len(out.Applied) != 2 {
		t.Fatalf("report: %+v %v", out, err)
	}
	// The user corrects one of them after the job.
	v, _ := f.m.VisibilityHistory(newer.RecordID, 0, 1)
	scope := garden
	if _, err := f.m.Remember(memory.Write{RecordID: newer.RecordID, Supersedes: v.State.ContentHeads, Kind: "fact", Scope: &scope, Summary: "Cedar, by the user", Body: "Cedar.", Basis: "user-direction", Reason: "Corrected"}); err != nil {
		t.Fatal(err)
	}
	reverted, err := Revert(f.owner(), job.ID)
	if err != nil || len(reverted) != 2 {
		t.Fatalf("revert: %+v %v", reverted, err)
	}
	defer func() {
		again, err := Revert(f.owner(), job.ID)
		if err != nil || len(again) != 2 {
			t.Fatalf("revert again: %+v %v", again, err)
		}
		for _, r := range again {
			if r.RecordID == fact.RecordID && !r.Already {
				t.Errorf("a second revert didn't see the first: %+v", r)
			}
		}
		if _, err := Revert(f.owner(), "job-unknown"); !errors.Is(err, ErrNoJob) {
			t.Errorf("an unknown job: %v", err)
		}
	}()
	for _, r := range reverted {
		h, _ := f.m.History(r.RecordID)
		v, _ := f.m.VisibilityHistory(r.RecordID, 0, 1)
		var head memory.Revision
		for _, x := range h {
			if x.ID == v.State.ContentHeads[0] {
				head = x
			}
		}
		switch r.RecordID {
		case fact.RecordID:
			if r.By == "" || head.ID != r.By || head.Summary != fact.Summary || head.Body != fact.Body {
				t.Errorf("fact not restored: %+v head %+v", r, head)
			}
		case newer.RecordID:
			if r.By != "" || head.Summary != "Cedar, by the user" {
				t.Errorf("a record changed since was reverted: %+v", r)
			}
		}
	}
}

// An action's text is checked when it's reported, wrapped or not, so a
// change can always be written.
func TestActionText(t *testing.T) {
	f := newFixture(t)
	job := f.claim("droid-a")
	empty := revise(f.records["fact"], "")
	long := revise(f.records["fact"], "x")
	long.Reason = strings.Repeat("r", memory.MaxReasonBytes)
	for name, a := range map[string]Action{"an empty summary": empty, "a reason with no room for its prefix": long,
		"a wrapped revision without text": {Kind: KindPropose, Proposal: &Proposed{Kind: KindRevise, RecordID: f.records["fact"].RecordID, ContentHeads: []string{f.records["fact"].ID}, Reason: "r"}, Rationale: "why"}} {
		if _, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{a}, DefaultLimits, f.now); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A report that fails partway applies nothing: its revision rolls back
// with the failed withdrawal, and the job stays leased for a retry.
func TestFailedReportRollsBack(t *testing.T) {
	f := newFixture(t)
	job := f.claim("droid-a")
	store, _ := f.m.Store()
	db := store.DB().Writer()
	if _, err := db.Exec("CREATE TRIGGER fail_withdrawals BEFORE INSERT ON visibility_events BEGIN SELECT RAISE(ABORT, 'synthetic late failure'); END"); err != nil {
		t.Fatal(err)
	}
	fact, dup := f.records["fact"], f.records["dup"]
	actions := []Action{revise(fact, "Pine, replaced"), {Kind: KindWithdraw, RecordID: dup.RecordID, ContentHeads: []string{dup.ID}, VisibilityHeads: f.visibilityHeads(dup), Reason: "duplicate"}}
	if _, err := Report(f.as(job.ID), "droid-a", job.ID, actions, DefaultLimits, f.now); err == nil || !strings.Contains(err.Error(), "synthetic late failure") {
		t.Fatalf("the forced failure: %v", err)
	}
	if v, _ := f.m.VisibilityHistory(fact.RecordID, 0, 1); len(v.State.ContentHeads) != 1 || v.State.ContentHeads[0] != fact.ID {
		t.Error("the revision survived the failed report")
	}
	if _, err := db.Exec("DROP TRIGGER fail_withdrawals"); err != nil {
		t.Fatal(err)
	}
	if out, err := Report(f.as(job.ID), "droid-a", job.ID, actions, DefaultLimits, f.now); err != nil || len(out.Applied) != 2 {
		t.Errorf("the retry: %+v %v", out, err)
	}
}

// The tidy trigger: a bounty with new records gets one job, not again
// within a day, again after a day with newer records; a droid job's own
// revisions and signet-wide records don't count.
func TestTidier(t *testing.T) {
	f := newFixture(t)
	// Queue after the fixture's writes, as upkeep does: a done job spends
	// the writes made before it was created (#413).
	f.now = time.Now().UTC()
	var triggers Triggers
	queue := func() int {
		t.Helper()
		if err := triggers.Scan(f.m); err != nil {
			t.Fatal(err)
		}
		n, err := triggers.Queue(f.m, DefaultLimits, f.now)
		if err != nil {
			t.Fatal(err)
		}
		return n[TypeTidy]
	}
	if n := queue(); n != 1 {
		t.Fatalf("first scan queued %d", n)
	}
	job, err := Claim(f.m, "droid-a", []string{TypeTidy}, DefaultLimits, f.now)
	if err != nil || job == nil {
		t.Fatal(job, err)
	}
	if _, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{revise(f.records["fact"], "Pine, replaced")}, DefaultLimits, f.now); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(TidyEvery + time.Minute)
	if n := queue(); n != 0 {
		t.Errorf("the job's own revision queued %d", n)
	}
	if _, err := f.m.Remember(memory.Write{Kind: "fact", Summary: "Signet-wide", Body: "x", Basis: "observation", Reason: "r"}); err != nil {
		t.Fatal(err)
	}
	if n := queue(); n != 0 {
		t.Errorf("a signet-wide record queued %d", n)
	}
	scope := garden
	if _, err := f.m.Remember(memory.Write{Kind: "fact", Summary: "New", Body: "x", Basis: "observation", Reason: "r", Scope: &scope}); err != nil {
		t.Fatal(err)
	}
	if n := queue(); n != 1 {
		t.Errorf("a new record a day later queued %d", n)
	}
}

// claimType queues and claims one job of a type for a scope ("" for a
// signet-wide one).
func (f *fixture) claimType(jobType, scope string, inputs any) *Job {
	f.t.Helper()
	if _, err := Enqueue(f.m, jobType, scope, inputs, f.now); err != nil {
		f.t.Fatal(err)
	}
	job, err := Claim(f.m, "droid-a", []string{jobType}, DefaultLimits, f.now)
	if err != nil || job == nil {
		f.t.Fatalf("claim %s: %v %v", jobType, job, err)
	}
	return job
}

func (f *fixture) loose(summary string) memory.Revision {
	f.t.Helper()
	r, err := f.m.Remember(memory.Write{Kind: "fact", Summary: summary, Body: summary + ".", Basis: "observation", Reason: "Synthetic fixture"})
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

// placement is where a record is now (a revision keeps the scope it was
// saved in).
func (f *fixture) placement(record string) memory.Scope {
	f.t.Helper()
	all, err := f.m.RecallableRecordsAll()
	if err != nil {
		f.t.Fatal(err)
	}
	return all[record].Scope
}

func (f *fixture) head(record string) (memory.Revision, []string) {
	f.t.Helper()
	v, err := f.m.VisibilityHistory(record, 0, 1)
	if err != nil {
		f.t.Fatal(err)
	}
	h, _ := f.m.History(record)
	for _, r := range h {
		if r.ID == v.State.ContentHeads[0] {
			return r, v.State.ContentHeads
		}
	}
	f.t.Fatalf("no head for %s", record)
	return memory.Revision{}, nil
}

// bounty-upkeep: writes the bounty's state record, corrects it later,
// files a loose record into the bounty, names an unnamed bounty; a
// user-directed state record's correction and a filing where several
// bounties fit are proposals; a stale filing is dropped.
func TestBountyUpkeep(t *testing.T) {
	f := newFixture(t)
	key := memory.ScopeKey(garden)
	loose, other := f.loose("Cedar oil supplier"), f.loose("Hose fittings")
	job := f.claimType(TypeBountyUpkeep, key, nil)
	out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{
		{Kind: KindState, Summary: "Garden: beds rebuilt", Body: "The beds were rebuilt in cedar; oiling is next.", Reason: "from five journal entries"},
		{Kind: KindFile, RecordID: loose.RecordID, ContentHeads: []string{loose.ID}, MoveHeads: []string{}, Reason: "about the garden beds"},
		{Kind: KindDescribe, Name: "Garden", Description: "The vegetable garden and its beds.", Reason: "it had no name"},
		{Kind: KindPropose, Proposal: &Proposed{Kind: KindFile, RecordID: other.RecordID, ContentHeads: []string{other.ID}, MoveHeads: []string{},
			Scope: &memory.Scope{Kind: "project", ID: "allotment"}}, Rationale: "the garden or the allotment could hold it"},
	}, DefaultLimits, f.now)
	if err != nil || len(out.Applied) != 3 || len(out.Skipped) != 1 || out.Skipped[0].RecordID != other.RecordID {
		t.Fatalf("report: %+v %v", out, err)
	}
	if p := f.placement(loose.RecordID); p != garden {
		t.Errorf("filed record in %+v", p)
	}
	if ok, _ := hasLabel(f.m, garden); !ok {
		t.Error("the bounty wasn't named")
	}
	// A second job corrects the state record; describing a named bounty
	// and filing on stale move heads are dropped.
	f.now = f.now.Add(UpkeepEvery)
	job = f.claimType(TypeBountyUpkeep, key, nil)
	var stateRecord string
	store, _ := f.m.Store()
	// The describe applied first, wherever the report listed it (#389).
	store.DB().Reader().QueryRow("SELECT record_id FROM revisions WHERE revision_id = ?", out.Applied[1]).Scan(&stateRecord)
	state, heads := f.head(stateRecord)
	another := f.loose("Bean poles")
	out, err = Report(f.as(job.ID), "droid-a", job.ID, []Action{
		{Kind: KindState, RecordID: state.RecordID, ContentHeads: heads, Summary: "Garden: beds oiled", Body: "The cedar beds are oiled.", Reason: "newer entries"},
		{Kind: KindDescribe, Name: "Garden", Description: "Again.", Reason: "r"},
		{Kind: KindFile, RecordID: another.RecordID, ContentHeads: []string{another.ID}, MoveHeads: []string{"move-gone"}, Reason: "r"},
	}, DefaultLimits, f.now)
	if err != nil || len(out.Applied) != 1 || out.Stale != 2 {
		t.Fatalf("second report: %+v %v", out, err)
	}
	// The user directs the state; the droid's next correction needs
	// evidence, and keeps the user's basis.
	scope := garden
	user, err := f.m.Remember(memory.Write{RecordID: state.RecordID, Supersedes: []string{out.Applied[0]}, Kind: "project-state", Scope: &scope,
		Summary: "Garden: as the user says", Body: "Paused for winter.", Basis: "user-direction", Reason: "the user"})
	if err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(UpkeepEvery)
	job = f.claimType(TypeBountyUpkeep, key, nil)
	correct := Action{Kind: KindState, RecordID: state.RecordID, ContentHeads: []string{user.ID}, Summary: "Garden: active", Body: "Active.", Reason: "entries"}
	if _, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{correct}, DefaultLimits, f.now); !errors.Is(err, ErrInvalid) {
		t.Errorf("a user-directed state without evidence: %v", err)
	}
	resumed, err := f.m.Remember(memory.Write{Kind: "fact", Scope: &scope, Summary: "Garden work resumed", Body: "Work on the garden resumed in spring.", Basis: "user-direction", Reason: "the user"})
	if err != nil {
		t.Fatal(err)
	}
	correct.Evidence = []string{resumed.RecordID}
	out, err = Report(f.as(job.ID), "droid-a", job.ID, []Action{correct}, DefaultLimits, f.now)
	if err != nil || len(out.Applied) != 1 || !slices.Equal(out.Evidence[out.Applied[0]], correct.Evidence) {
		t.Fatalf("with evidence: %+v %v", out, err)
	}
	if head, _ := f.head(state.RecordID); head.Summary != "Garden: active" || head.Evidence.Basis != "user-direction" ||
		head.ChangeReason != "upkeep: bounty-upkeep: entries (evidence: "+resumed.RecordID+")" {
		t.Errorf("the corrected state: %+v", head)
	}
}

// organisation-audit applies withdrawals, filings and notes directly; it
// can't revise. A note is a droid-note journal entry: signet-wide without
// a record, in the record's bounty with one.
func TestOrganisationAudit(t *testing.T) {
	f := newFixture(t)
	f.nameGarden()
	loose := f.loose("Ladder rental")
	job := f.claimType(TypeOrganisationAudit, "", nil)
	fact, dup := f.records["fact"], f.records["dup"]
	if _, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{revise(fact, "x")}, DefaultLimits, f.now); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("a revision in an audit: %v", err)
	}
	out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{
		{Kind: KindNote, Reason: "project:garden and project:allotment look like one bounty"},
		{Kind: KindNote, RecordID: fact.RecordID, ContentHeads: []string{fact.ID}, Reason: "pine and cedar disagree"},
		{Kind: KindFile, RecordID: loose.RecordID, ContentHeads: []string{loose.ID}, MoveHeads: []string{}, Scope: &garden, Reason: "a record with no bounty"},
		{Kind: KindPropose, Proposal: &Proposed{Kind: KindWithdraw, RecordID: dup.RecordID, ContentHeads: []string{dup.ID}, VisibilityHeads: []string{}}, Rationale: "a duplicate"},
	}, DefaultLimits, f.now)
	if err != nil || len(out.Applied) != 4 || len(out.Proposals) != 0 {
		t.Fatalf("audit: %+v %v", out, err)
	}
	if p := f.placement(loose.RecordID); p != garden {
		t.Errorf("filed into %+v", p)
	}
	if v, _ := f.m.VisibilityHistory(dup.RecordID, 0, 1); v.State.State != "withdrawn" {
		t.Errorf("dup is %s", v.State.State)
	}
	// Search's journal listing leaves droid notes out (#415): read them by
	// ID, as get does.
	store, _ := f.m.Store()
	rows, err := store.DB().Reader().Query("SELECT entry_id FROM journal_entries WHERE kind = 'droid-note'")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for rows.Next() {
		var id string
		rows.Scan(&id)
		ids = append(ids, id)
	}
	rows.Close()
	var got []string
	for _, id := range ids {
		e, err := f.m.JournalEntry(id)
		if err != nil {
			t.Fatal(err)
		}
		where := ""
		if e.Scope != nil {
			where = memory.ScopeKey(*e.Scope)
		}
		got = append(got, where+"|"+e.Kind+"|"+e.Summary)
	}
	slices.Sort(got)
	want := []string{"project:garden|droid-note|pine and cedar disagree (record " + fact.RecordID + ")",
		"|droid-note|project:garden and project:allotment look like one bounty"}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("notes %q", got)
	}
}

// probe-questions: a record's questions, replaced by the next job's (the
// earlier ones retired); no-answer probes; a withdrawn or unknown record is
// stale; too many questions is refused.
func TestProbeQuestions(t *testing.T) {
	f := newFixture(t)
	fact := f.records["fact"]
	store, _ := f.m.Store()
	db := store.DB().Reader()
	active := func(record string) int {
		var n int
		db.QueryRow("SELECT count(*) FROM probe_questions WHERE record_id IS ? AND retired_write IS NULL", nullable(record)).Scan(&n)
		return n
	}
	// An input whose record doesn't exist (or no longer shows) is stale.
	job := f.claimType(TypeProbeQuestions, "", map[string]any{"items": []string{fact.RecordID, "record-unknown"}})
	six := []string{"a?", "b?", "c?", "d?", "e?", "f?"}
	if _, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{{Kind: KindProbe, RecordID: fact.RecordID, Questions: six}}, DefaultLimits, f.now); !errors.Is(err, ErrInvalid) {
		t.Errorf("six questions: %v", err)
	}
	out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{
		{Kind: KindProbe, RecordID: fact.RecordID, Questions: []string{"What were the beds made of first?", "Which wood came before cedar?"}},
		{Kind: KindProbe, Questions: []string{"What colour is the shed door?"}},
		{Kind: KindProbe, RecordID: "record-unknown", Questions: []string{"x?"}},
	}, DefaultLimits, f.now)
	if err != nil || len(out.Probes) != 3 || out.Stale != 1 || len(out.Applied) != 0 {
		t.Fatalf("probes: %+v %v", out, err)
	}
	if active(fact.RecordID) != 2 || active("") != 1 {
		t.Errorf("active probes %d and %d", active(fact.RecordID), active(""))
	}
	f.now = f.now.Add(ProbesEvery)
	job = f.claimType(TypeProbeQuestions, "", map[string]any{"items": []string{fact.RecordID}})
	if _, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{{Kind: KindProbe, RecordID: fact.RecordID, Questions: []string{"What did the beds start as?"}}}, DefaultLimits, f.now); err != nil {
		t.Fatal(err)
	}
	if active(fact.RecordID) != 1 {
		t.Errorf("the earlier probes weren't retired: %d active", active(fact.RecordID))
	}
}

// The triggers: bounty-upkeep after five journal entries in a bounty since
// its state record changed; the audit weekly; probe-questions for new
// records, in batches.
func TestTriggers(t *testing.T) {
	f := newFixture(t)
	var tr Triggers
	queue := func() Queued {
		t.Helper()
		if err := tr.Scan(f.m); err != nil {
			t.Fatal(err)
		}
		q, err := tr.Queue(f.m, DefaultLimits, f.now)
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	q := queue()
	if q[TypeTidy] != 1 || q[TypeOrganisationAudit] != 1 || q[TypeProbeQuestions] != 1 || q[TypeBountyUpkeep] != 0 {
		t.Fatalf("first queue: %v", q)
	}
	scope := garden
	for i := 0; i < UpkeepEntries; i++ {
		if _, err := f.m.AppendJournal("outcome", fmt.Sprintf("Synthetic outcome %d", i), &scope); err != nil {
			t.Fatal(err)
		}
	}
	if q := queue(); q[TypeBountyUpkeep] != 1 || q[TypeOrganisationAudit] != 0 {
		t.Errorf("after five entries: %v", q)
	}
	f.now = f.now.Add(AuditEvery)
	if q := queue(); q[TypeOrganisationAudit] != 0 {
		// The first audit is still queued: one at a time.
		t.Errorf("a second audit while one is queued: %v", q)
	}
}

// A revert sticks (#415 decision 2a): after the owner reverts a job's
// revision, neither a revision nor a withdrawal of that record is applied
// again (L5) until a person or an agent writes to the record; a revert of
// another job's move of the record doesn't count as that write (L6),
// nor does newer evidence elsewhere, nor a droid job's write.
func TestARevertSticks(t *testing.T) {
	f := newFixture(t)
	f.nameGarden()
	fact := f.records["fact"]
	tidy := func(actions ...Action) (Outcome, error) {
		t.Helper()
		f.now = f.now.Add(TidyEvery)
		job := f.claimType(TypeTidy, memory.ScopeKey(garden), map[string]any{})
		return Report(f.as(job.ID), "droid-a", job.ID, actions, DefaultLimits, f.now)
	}
	withdrawOf := func(record string) Action {
		head, heads := f.head(record)
		v, _ := f.m.VisibilityHistory(record, 0, 1)
		return Action{Kind: KindWithdraw, RecordID: record, ContentHeads: heads, VisibilityHeads: append([]string{}, v.State.VisibilityHeads...), Reason: "dup of " + head.Summary}
	}
	reviseOf := func(record, summary string) Action {
		head, _ := f.head(record)
		return revise(head, summary)
	}
	skipped := func(out Outcome, err error, why string) {
		t.Helper()
		if err != nil || len(out.Applied) != 0 || len(out.Skipped) != 1 || !strings.Contains(out.Skipped[0].Reason, why) {
			t.Fatalf("want skipped (%s): %+v %v", why, out, err)
		}
	}
	// Job A revises the fact; the owner reverts it.
	out, err := tidy(reviseOf(fact.RecordID, "Beds were pine"))
	if err != nil || len(out.Applied) != 1 {
		t.Fatal(out, err)
	}
	jobA := out.JobID
	if _, err := Revert(f.owner(), jobA); err != nil {
		t.Fatal(err)
	}
	out, err = tidy(reviseOf(fact.RecordID, "Beds were pine, again"))
	skipped(out, err, "reverted by the owner")
	out, err = tidy(withdrawOf(fact.RecordID))
	skipped(out, err, "reverted by the owner")
	// A system write to the record doesn't lift it.
	system, err := f.m.As(memory.Authorship{DeviceID: f.device, Actor: "Synthetic system", Harness: "system", Via: signetdb.ViaSystem})
	if err != nil {
		t.Fatal(err)
	}
	head, heads := f.head(fact.RecordID)
	if _, err := system.Remember(memory.Write{RecordID: fact.RecordID, Supersedes: heads, Kind: "fact", Scope: &garden, Summary: head.Summary, Body: "Pine, by the system.", Basis: "observation", Reason: "system"}); err != nil {
		t.Fatal(err)
	}
	out, err = tidy(reviseOf(fact.RecordID, "Beds were pine, again"))
	skipped(out, err, "reverted by the owner")
	// The user's own write to the record lifts it.
	head, heads = f.head(fact.RecordID)
	if _, err := f.m.Remember(memory.Write{RecordID: fact.RecordID, Supersedes: heads, Kind: "fact", Scope: &garden, Summary: head.Summary, Body: "Pine, rechecked.", Basis: "observation", Reason: "rechecked"}); err != nil {
		t.Fatal(err)
	}
	if out, err := tidy(reviseOf(fact.RecordID, "Beds were pine; replaced")); err != nil || len(out.Applied) != 1 {
		t.Errorf("after the user's write: %+v %v", out, err)
	}
	// L6, on a signet-wide record: job A (an audit) withdraws it and the
	// owner reverts that; job B (bounty-upkeep) files it into the garden
	// and the owner reverts that too. B's revert is a write to the record,
	// but a revert's: A's withdrawal stays refused, and so does B's
	// filing. Newer evidence elsewhere doesn't lift either.
	loose := f.loose("Ladder rental")
	audit := func(a Action) (Outcome, error) {
		t.Helper()
		f.now = f.now.Add(AuditEvery)
		job := f.claimType(TypeOrganisationAudit, "", nil)
		return Report(f.as(job.ID), "droid-a", job.ID, []Action{a}, DefaultLimits, f.now)
	}
	out, err = audit(withdrawOf(loose.RecordID))
	if err != nil || len(out.Applied) != 1 {
		t.Fatal(out, err)
	}
	if _, err := Revert(f.owner(), out.JobID); err != nil {
		t.Fatal(err)
	}
	upkeep := f.claimType(TypeBountyUpkeep, memory.ScopeKey(garden), nil)
	file := Action{Kind: KindFile, RecordID: loose.RecordID, ContentHeads: []string{loose.ID}, MoveHeads: []string{}, Reason: "the garden's"}
	if out, err := Report(f.as(upkeep.ID), "droid-a", upkeep.ID, []Action{file}, DefaultLimits, f.now); err != nil || len(out.Applied) != 1 {
		t.Fatal(out, err)
	}
	if r, err := Revert(f.owner(), upkeep.ID); err != nil || len(r) != 1 || r[0].By == "" || f.placement(loose.RecordID) == garden {
		t.Fatalf("revert of the filing: %+v %v", r, err)
	}
	if _, err := f.m.Remember(memory.Write{Kind: "fact", Summary: "Ladders are rented weekly", Body: "Weekly.", Basis: "user-direction", Reason: "the user"}); err != nil {
		t.Fatal(err)
	}
	out, err = audit(withdrawOf(loose.RecordID))
	skipped(out, err, "reverted by the owner")
	f.now = f.now.Add(UpkeepEvery)
	upkeep = f.claimType(TypeBountyUpkeep, memory.ScopeKey(garden), nil)
	page, _ := f.m.HistoryPage(loose.RecordID, 0, 1)
	file.MoveHeads = page.MoveHeads
	out, err = Report(f.as(upkeep.ID), "droid-a", upkeep.ID, []Action{file}, DefaultLimits, f.now)
	skipped(out, err, "reverted by the owner")

	// An agent's move of the record lifts both.
	page, _ = f.m.HistoryPage(loose.RecordID, 0, 1)
	if _, err := f.m.Move(memory.MoveWrite{RecordID: loose.RecordID, Scope: garden, ContentHeads: []string{loose.ID}, MoveHeads: page.MoveHeads, Reason: "the garden's"}); err != nil {
		t.Fatal(err)
	}
	if out, err := audit(withdrawOf(loose.RecordID)); err != nil || len(out.Applied) != 1 {
		t.Errorf("after an agent's move: %+v %v", out, err)
	}
}

// Review fixes for bounty-upkeep and the audit: filing the user's own
// record needs no evidence; a new state record where one exists is stale, and
// two in one report are refused; a note naming a record names its heads; a
// probe's record must be one of the job's inputs.
func TestJobGuards(t *testing.T) {
	f := newFixture(t)
	f.nameGarden()
	key := memory.ScopeKey(garden)
	pref, err := f.m.Remember(memory.Write{Kind: "preference", Summary: "Prefers cedar", Body: "The user prefers cedar.", Basis: "user-direction", Reason: "r"})
	if err != nil {
		t.Fatal(err)
	}
	job := f.claimType(TypeBountyUpkeep, key, nil)
	newState := Action{Kind: KindState, Summary: "Garden: new", Body: "New.", Reason: "entries"}
	if _, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{newState, newState}, DefaultLimits, f.now); !errors.Is(err, ErrInvalid) {
		t.Errorf("two new state records: %v", err)
	}
	out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{
		newState,
		{Kind: KindFile, RecordID: pref.RecordID, ContentHeads: []string{pref.ID}, MoveHeads: []string{}, Reason: "belongs to the garden"},
	}, DefaultLimits, f.now)
	if err != nil || len(out.Applied) != 2 {
		t.Fatalf("report: %+v %v", out, err)
	}
	// Filing moves a record and changes nothing of it: no evidence needed.
	if f.placement(pref.RecordID) != garden {
		t.Error("the user's preference wasn't filed")
	}
	f.now = f.now.Add(UpkeepEvery)
	job = f.claimType(TypeBountyUpkeep, key, nil)
	if out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{newState}, DefaultLimits, f.now); err != nil || out.Stale != 1 || len(out.Applied) != 0 {
		t.Errorf("a second state record: %+v %v", out, err)
	}
	audit := f.claimType(TypeOrganisationAudit, "", nil)
	fact := f.records["fact"]
	noHeads := Action{Kind: KindNote, RecordID: fact.RecordID, Reason: "odd"}
	if _, err := Report(f.as(audit.ID), "droid-a", audit.ID, []Action{noHeads}, DefaultLimits, f.now); !errors.Is(err, ErrInvalid) {
		t.Errorf("a note without heads: %v", err)
	}
	withHeads := noHeads
	withHeads.ContentHeads = []string{fact.ID}
	if out, err := Report(f.as(audit.ID), "droid-a", audit.ID, []Action{withHeads}, DefaultLimits, f.now); err != nil || len(out.Applied) != 1 {
		t.Fatalf("a note with heads: %+v %v", out, err)
	}
	probes := f.claimType(TypeProbeQuestions, "", map[string]any{"items": []string{fact.RecordID}})
	other := f.records["newer"]
	if _, err := Report(f.as(probes.ID), "droid-a", probes.ID, []Action{{Kind: KindProbe, RecordID: other.RecordID, Questions: []string{"q?"}}}, DefaultLimits, f.now); !errors.Is(err, ErrInvalid) {
		t.Errorf("a probe outside the inputs: %v", err)
	}
}

// Revert covers what bounty-upkeep applies: a filed record moves back; a
// new state record is withdrawn; a bounty's name is listed with a note.
func TestRevertBountyUpkeep(t *testing.T) {
	f := newFixture(t)
	loose := f.loose("Ladder rental")
	job := f.claimType(TypeBountyUpkeep, memory.ScopeKey(garden), nil)
	out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{
		{Kind: KindState, Summary: "Garden: state", Body: "State.", Reason: "entries"},
		{Kind: KindFile, RecordID: loose.RecordID, ContentHeads: []string{loose.ID}, MoveHeads: []string{}, Reason: "garden"},
		{Kind: KindDescribe, Name: "Garden", Description: "The garden.", Reason: "unnamed"},
	}, DefaultLimits, f.now)
	if err != nil || len(out.Applied) != 3 {
		t.Fatalf("report: %+v %v", out, err)
	}
	reverted, err := Revert(f.owner(), job.ID)
	if err != nil || len(reverted) != 3 {
		t.Fatalf("revert: %+v %v", reverted, err)
	}
	kinds := map[string]Reverted{}
	for _, r := range reverted {
		kinds[r.Kind] = r
	}
	if r := kinds["move"]; r.By == "" || f.placement(loose.RecordID) == garden {
		t.Errorf("the filing wasn't reverted: %+v", r)
	}
	if r := kinds["new-record"]; r.By == "" {
		t.Errorf("the new state record: %+v", r)
	}
	if v, _ := f.m.VisibilityHistory(kinds["new-record"].RecordID, 0, 1); v.State.State != "withdrawn" {
		t.Errorf("the new state record is %s", v.State.State)
	}
	if r := kinds["label"]; r.By != "" || r.Note == "" {
		t.Errorf("the name: %+v", r)
	}
	again, _ := Revert(f.owner(), job.ID)
	for _, r := range again {
		if (r.Kind == "move" || r.Kind == "new-record") && !r.Already {
			t.Errorf("a second revert didn't see the first: %+v", r)
		}
	}
	// The next bounty-upkeep doesn't write the reverted state record
	// again (code review round 1).
	next := f.claimType(TypeBountyUpkeep, memory.ScopeKey(garden), nil)
	out, err = Report(f.as(next.ID), "droid-a", next.ID, []Action{{Kind: KindState, Summary: "Garden: state", Body: "State.", Reason: "entries"}}, DefaultLimits, f.now)
	if err != nil || len(out.Applied) != 0 || out.Stale != 1 {
		t.Errorf("a state record after the revert: %+v %v", out, err)
	}
}

// The probe trigger: a restart's rescan doesn't queue records that have
// probes; more than a batch waits, newest first; an open proposal holds
// nothing back.
func TestTriggerReviewFixes(t *testing.T) {
	f := newFixture(t)
	var tr Triggers
	queue := func(tr *Triggers, limits Limits) Queued {
		t.Helper()
		if err := tr.Scan(f.m); err != nil {
			t.Fatal(err)
		}
		q, err := tr.Queue(f.m, limits, f.now)
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	// No open-proposal gate since 3.4 (#415): a proposal left open from
	// before doesn't hold the jobs back, even at a limit of one.
	store, _ := f.m.Store()
	if _, err := store.DB().Writer().Exec(`INSERT INTO proposals (proposal_id, action, rationale, state, created_write)
		SELECT 'proposal-synthetic', '{"kind":"note","reason":"x"}', 'r', 'open', write_id FROM writes LIMIT 1`); err != nil {
		t.Fatal(err)
	}
	closed := DefaultLimits
	closed.OpenProposals = 1
	if q := queue(&tr, closed); q[TypeTidy] != 1 || q[TypeOrganisationAudit] != 1 || q[TypeProbeQuestions] != 1 {
		t.Errorf("with a proposal open: %v", q)
	}
	// Probe the batch's records, then rescan as after a restart.
	var items []string
	pj, err := Claim(f.m, "droid-b", []string{TypeProbeQuestions}, DefaultLimits, f.now)
	if err != nil || pj == nil {
		t.Fatal(pj, err)
	}
	items = inputItems(pj)
	var acts []Action
	for _, id := range items {
		acts = append(acts, Action{Kind: KindProbe, RecordID: id, Questions: []string{"q?"}})
	}
	if _, err := Report(f.as(pj.ID), "droid-b", pj.ID, acts, DefaultLimits, f.now); err != nil {
		t.Fatal(err)
	}
	var restarted Triggers
	f.now = f.now.Add(ProbesEvery)
	if q := queue(&restarted, DefaultLimits); q[TypeProbeQuestions] != 0 {
		t.Errorf("a restart re-queued probed records: %v", q)
	}
	// More than a batch: the newest first, the rest waiting.
	for i := 0; i < ProbeBatch+3; i++ {
		f.loose(fmt.Sprintf("Record %02d", i))
	}
	newest := f.loose("The newest record")
	f.now = f.now.Add(ProbesEvery)
	if q := queue(&restarted, DefaultLimits); q[TypeProbeQuestions] != 1 {
		t.Fatalf("a batch: %v", q)
	}
	nj, _ := Claim(f.m, "droid-c", []string{TypeProbeQuestions}, DefaultLimits, f.now)
	got := inputItems(nj)
	if len(got) != ProbeBatch || got[0] != newest.RecordID {
		t.Errorf("batch %d, first %v", len(got), got[:1])
	}
	// The batch's records are spent when its job is done, not when it is
	// queued (#413); the rest come in the next job.
	if _, err := Report(f.as(nj.ID), "droid-c", nj.ID, nil, DefaultLimits, f.now); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(ProbesEvery)
	if q := queue(&restarted, DefaultLimits); q[TypeProbeQuestions] != 1 || len(restarted.probes) != 4 {
		t.Errorf("%v, %d records left waiting, want 4", q, len(restarted.probes))
	}
	rest, _ := Claim(f.m, "droid-c", []string{TypeProbeQuestions}, DefaultLimits, f.now)
	if left := inputItems(rest); len(left) != 4 || slices.ContainsFunc(left, func(id string) bool { return slices.Contains(got, id) }) {
		t.Errorf("the next job holds %v", left)
	}
}

// Round 1 of #311, since 3.4: a note states its finding, and two findings
// are two journal entries; a filing names a real bounty.
func TestNotesAndFilingScopes(t *testing.T) {
	f := newFixture(t)
	job := f.claimType(TypeOrganisationAudit, "", nil)
	if _, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{{Kind: KindNote}}, DefaultLimits, f.now); !errors.Is(err, ErrInvalid) {
		t.Errorf("a note without its finding: %v", err)
	}
	loose := f.loose("Hose fittings")
	for name, scope := range map[string]memory.Scope{"signet-wide": {Kind: "signet", ID: f.m.ID()}, "a bogus bounty": {Kind: "project", ID: "X!"}} {
		file := Action{Kind: KindFile, RecordID: loose.RecordID, ContentHeads: []string{loose.ID}, MoveHeads: []string{}, Scope: &scope, Reason: "r"}
		if _, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{file}, DefaultLimits, f.now); !errors.Is(err, ErrInvalid) {
			t.Errorf("a filing to %s: %v", name, err)
		}
	}
	note := func(finding string) Action { return Action{Kind: KindNote, Reason: finding} }
	out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{note("garden is a catch-all"), note("allotment and garden look like one bounty")}, DefaultLimits, f.now)
	if err != nil || len(out.Applied) != 2 {
		t.Fatalf("two notes: %+v %v", out, err)
	}
}

// Round 1 of #311: revert leaves a filed record the user corrected since.
func TestRevertLeavesACorrectedFiling(t *testing.T) {
	f := newFixture(t)
	f.nameGarden()
	loose := f.loose("Ladder rental")
	job := f.claimType(TypeBountyUpkeep, memory.ScopeKey(garden), nil)
	if _, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{{Kind: KindFile, RecordID: loose.RecordID, ContentHeads: []string{loose.ID}, MoveHeads: []string{}, Reason: "garden"}}, DefaultLimits, f.now); err != nil {
		t.Fatal(err)
	}
	scope := garden
	if _, err := f.m.Remember(memory.Write{RecordID: loose.RecordID, Supersedes: []string{loose.ID}, Kind: "fact", Scope: &scope, Summary: "Ladder rental, by the user", Body: "x", Basis: "user-direction", Reason: "the user"}); err != nil {
		t.Fatal(err)
	}
	reverted, err := Revert(f.owner(), job.ID)
	if err != nil || len(reverted) != 1 || reverted[0].By != "" || !strings.Contains(reverted[0].Note, "changed since") {
		t.Fatalf("revert: %+v %v", reverted, err)
	}
	if f.placement(loose.RecordID) != garden {
		t.Error("a corrected record was moved back")
	}
}

// Round 1 of #311: a bounty whose state record is in conflict has one, so
// the droid doesn't add a competing record beside it.
func TestConflictedStateRecordCounts(t *testing.T) {
	f := newFixture(t)
	scope := garden
	state, err := f.m.Remember(memory.Write{Kind: "project-state", Scope: &scope, Summary: "Garden: state", Body: "State.", Basis: "observation", Reason: "r"})
	if err != nil {
		t.Fatal(err)
	}
	next, err := f.m.Remember(memory.Write{RecordID: state.RecordID, Supersedes: []string{state.ID}, Kind: "project-state", Scope: &scope, Summary: "Garden: newer", Body: "Newer.", Basis: "observation", Reason: "r"})
	if err != nil {
		t.Fatal(err)
	}
	// A second child of the same parent, as a migrated 2.x fork arrives:
	// signet.db's own writes refuse to make one.
	store, _ := f.m.Store()
	db := store.DB().Writer()
	for _, q := range []string{
		`INSERT INTO revisions SELECT 'revision-fork00000000000000000000000000', record_id, 'Garden: forked', 'Forked.', sensitivity, volatility, basis, confidence,
			effective_from, last_verified_at, change_reason, extensions, origin_schema, write_id FROM revisions WHERE revision_id = ?`,
		`INSERT INTO revision_parents SELECT 'revision-fork00000000000000000000000000', parent_id FROM revision_parents WHERE revision_id = ?`,
		`INSERT INTO revision_sources SELECT 'revision-fork00000000000000000000000000', source_ref FROM revision_sources WHERE revision_id = ?`,
	} {
		if _, err := db.Exec(q, next.ID); err != nil {
			t.Fatal(err)
		}
	}
	if all, _ := f.m.RecallableRecords(&scope); func() bool { _, ok := all[state.RecordID]; return ok }() {
		t.Fatal("the fork didn't make a conflict")
	}
	job := f.claimType(TypeBountyUpkeep, memory.ScopeKey(garden), nil)
	out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{{Kind: KindState, Summary: "Garden: competing", Body: "x", Reason: "entries"}}, DefaultLimits, f.now)
	if err != nil || len(out.Applied) != 0 || out.Stale != 1 {
		t.Errorf("a new state record beside a conflicted one: %+v %v", out, err)
	}
}

// Round 1 of #311: no-answer probes are capped; the oldest retire.
func TestNoAnswerProbesAreCapped(t *testing.T) {
	f := newFixture(t)
	store, _ := f.m.Store()
	active := func() int {
		var n int
		store.DB().Reader().QueryRow("SELECT count(*) FROM probe_questions WHERE record_id IS NULL AND retired_write IS NULL").Scan(&n)
		return n
	}
	for day := 0; active() < MaxNoAnswerProbes || day < 2; day++ {
		job := f.claimType(TypeProbeQuestions, "", map[string]any{"items": []string{}})
		var acts []Action
		for i := 0; i < MaxProbeActions; i++ {
			acts = append(acts, Action{Kind: KindProbe, Questions: []string{fmt.Sprintf("Day %d, question %d?", day, i)}})
		}
		if _, err := Report(f.as(job.ID), "droid-a", job.ID, acts, DefaultLimits, f.now); err != nil {
			t.Fatal(err)
		}
		f.now = f.now.Add(ProbesEvery)
		if day > 10 {
			t.Fatal("never reached the cap")
		}
	}
	if n := active(); n != MaxNoAnswerProbes {
		t.Errorf("%d active no-answer probes, want %d", n, MaxNoAnswerProbes)
	}
}

// puck saves a puck in a bounty of its own (one canvas a bounty, #419)
// whose board holds text, one text element per paragraph ("<p>…</p>"
// in the fixtures' text marks them), with its search pieces built, and
// returns its puck and board block IDs.
func (f *fixture) puck(key, title, text string) (string, string) {
	f.t.Helper()
	scope := memory.Scope{Kind: "project", ID: "board-" + strings.ToLower(key)}
	if _, err := f.m.NameScope(memory.ScopeLabelWrite{Scope: scope, Name: key, Description: "A synthetic bounty.", Reason: "Synthetic fixture"}); err != nil {
		f.t.Fatal(err)
	}
	raws, checked := textElements(text)
	r, err := f.m.Typed().SavePuckIdempotent(key, memory.PuckWrite{Scope: &scope, Title: &title, Blocks: []memory.BlockWrite{{Type: "board", Elements: raws, Board: checked}}})
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.m.FlushAllBoardText(); err != nil {
		f.t.Fatal(err)
	}
	return r.PuckID, r.Blocks[0].BlockID
}

// textElements are a board's text elements for text, one per paragraph:
// what an agent sends, and the checked forms the server passes with it.
func textElements(text string) ([]map[string]any, []memory.BoardElement) {
	var raws []map[string]any
	var checked []memory.BoardElement
	paras := strings.Split(strings.NewReplacer("</p><p>", "\n").Replace(text), "\n")
	for i, para := range paras {
		para = strings.TrimSuffix(strings.TrimPrefix(para, "<p>"), "</p>")
		id := fmt.Sprintf("text-%02d", i)
		raw := map[string]any{"id": id, "type": "text", "x": 0, "y": 40 * i, "text": para, "originalText": para, "version": 1, "versionNonce": 1, "isDeleted": false}
		js, _ := json.Marshal(raw)
		raws = append(raws, raw)
		checked = append(checked, memory.BoardElement{ID: id, Version: 1, Nonce: 1, JSON: string(js)})
	}
	return raws, checked
}

// editText changes a fixture board's text, as an agent's partial save
// would, and rebuilds its pieces.
func (f *fixture) editText(block, text string) {
	f.t.Helper()
	read, err := f.m.ReadBoard(block)
	if err != nil {
		f.t.Fatal(err)
	}
	raws, checked := textElements(text)
	seq := read.Seq
	if _, err := f.m.Typed().SavePuckIdempotent("edit-"+block+"-"+fmt.Sprint(seq), memory.PuckWrite{PuckID: read.PuckID, Blocks: []memory.BlockWrite{{BlockID: block, BaseSeq: &seq, Elements: raws, Board: checked}}}); err != nil {
		f.t.Fatal(err)
	}
	if err := f.m.FlushAllBoardText(); err != nil {
		f.t.Fatal(err)
	}
}

// findability (#312 PR 8): the trigger queues the newest unlabelled puck
// pieces with their text; the droid's labels reach search; a label for
// text that changed since is stale; a changed block's labels stop
// counting and its pieces are queued again; revert withdraws them.
func TestFindability(t *testing.T) {
	f := newFixture(t)
	f.nameGarden()
	long := "<p>" + strings.Repeat("Cedar planks for the raised beds. ", 200) + "</p><p>Irrigation drip lines along the north side.</p>"
	_, block := f.puck("findability-puck-0001", "Bed plan", long)
	_, other := f.puck("findability-puck-0002", "Shed", "<p>The shed door sticks in wet weather.</p>")
	var tr Triggers
	queue := func() Queued {
		t.Helper()
		if err := tr.Scan(f.m); err != nil {
			t.Fatal(err)
		}
		q, err := tr.Queue(f.m, DefaultLimits, f.now)
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	if q := queue(); q[TypeFindability] != 1 {
		t.Fatalf("queue: %v", q)
	}
	job, err := Claim(f.m, "droid-a", []string{TypeFindability}, DefaultLimits, f.now)
	if err != nil || job == nil || job.Type != TypeFindability || !slices.Equal(job.Allowed, []string{KindLabel}) {
		t.Fatalf("claim: %+v %v", job, err)
	}
	in := pieces(job)
	if len(in) != 3 || in[block+"#0"].Text == "" || in[block+"#0"].Title != "Bed plan" || in[other+"#0"].VersionID == "" || len(job.Inputs) > FindabilityBytes+1024 {
		t.Fatalf("inputs: %d pieces, %d bytes: %s", len(in), len(job.Inputs), job.Inputs[:min(400, len(job.Inputs))])
	}
	m := f.as(job.ID)
	// Refusals, each refusing the whole report.
	for name, actions := range map[string][]Action{
		"two lines":       {{Kind: KindLabel, ItemID: block + "#0", Label: "Raised beds\nand more"}},
		"too long":        {{Kind: KindLabel, ItemID: block + "#0", Label: strings.Repeat("x", memory.MaxLabelBytes+1)}},
		"empty":           {{Kind: KindLabel, ItemID: block + "#0", Label: "  "}},
		"not an input":    {{Kind: KindLabel, ItemID: "blk-unknown#0", Label: "Shed"}},
		"named twice":     {{Kind: KindLabel, ItemID: block + "#0", Label: "a"}, {Kind: KindLabel, ItemID: block + "#0", Label: "b"}},
		"another kind":    {revise(f.records["fact"], "Beds are pine, then cedar")},
		"label elsewhere": {{Kind: KindProbe, Questions: []string{"x?"}, ItemID: block + "#0", Label: "x"}},
	} {
		if _, err := Report(m, "droid-a", job.ID, actions, DefaultLimits, f.now); !errors.Is(err, ErrInvalid) && !errors.Is(err, ErrNotAllowed) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// The shed's block changes before the report: its label is stale.
	f.editText(other, "<p>The shed door was planed and closes now.</p>")
	out, err := Report(m, "droid-a", job.ID, []Action{
		{Kind: KindLabel, ItemID: block + "#0", Label: "Raised bed timber: cedar planks"},
		{Kind: KindLabel, ItemID: block + "#1", Label: "Watering: drip irrigation"},
		{Kind: KindLabel, ItemID: other + "#0", Label: "Shed door sticking"},
	}, DefaultLimits, f.now)
	if err != nil || !slices.Equal(out.Labels, []string{block + "#0", block + "#1"}) || out.Stale != 1 || len(out.Applied) != 0 {
		t.Fatalf("report: %+v %v", out, err)
	}
	// The label reaches search: a word only the label has finds the piece.
	hits, err := f.m.SearchPucks("timber", nil, 10)
	if err != nil || len(hits) != 1 || hits[0].BlockID != block {
		t.Fatalf("search by label: %+v %v", hits, err)
	}
	if n, _ := f.m.UnlabelledPieceCounts(); n["puck"] != 1 {
		t.Errorf("unlabelled pieces: %v, want the shed's", n)
	}
	// Only the shed's piece is queued next time.
	f.now = f.now.Add(FindabilityEvery)
	if q := queue(); q[TypeFindability] != 1 {
		t.Fatalf("second queue: %v", q)
	}
	job2, _ := Claim(f.m, "droid-b", []string{TypeFindability}, DefaultLimits, f.now)
	if in := pieces(job2); len(in) != 1 || in[other+"#0"].Text == "" || !strings.Contains(in[other+"#0"].Text, "planed") {
		t.Fatalf("second job's inputs: %+v", in)
	}
	// Revert withdraws the first job's labels: the pieces wait again.
	reverted, err := Revert(f.owner(), job.ID)
	if err != nil || len(reverted) != 2 || reverted[0].By != "withdrawn" {
		t.Fatalf("revert: %+v %v", reverted, err)
	}
	if hits, _ := f.m.SearchPucks("timber", nil, 10); len(hits) != 0 {
		t.Errorf("a reverted label still finds the piece: %+v", hits)
	}
	if again, _ := Revert(f.owner(), job.ID); len(again) != 2 || !again[0].Already {
		t.Errorf("revert again: %+v", again)
	}
	// Editing a block drops its labels: label it again, then change it.
	if _, err := Report(f.as(job2.ID), "droid-b", job2.ID, []Action{{Kind: KindLabel, ItemID: other + "#0", Label: "Shed door, fixed"}}, DefaultLimits, f.now); err != nil {
		t.Fatal(err)
	}
	if hits, _ := f.m.SearchPucks("fixed", nil, 10); len(hits) != 1 {
		t.Fatalf("the shed's label: %+v", hits)
	}
	f.editText(other, "<p>The shed has a new roof.</p>")
	if hits, _ := f.m.SearchPucks("fixed", nil, 10); len(hits) != 0 {
		t.Errorf("a changed block keeps its old label: %+v", hits)
	}
	if n, _ := f.m.UnlabelledPieceCounts(); n["puck"] != 3 {
		t.Errorf("unlabelled pieces after the revert and the edit: %v", n)
	}
}

// A findability report's labels don't count against the job's revision
// limit (a batch is 20 pieces), and more label actions than a batch are
// refused.
func TestFindabilityLimits(t *testing.T) {
	f := newFixture(t)
	f.nameGarden()
	var items []memory.Piece
	var actions []Action
	for i := range FindabilityBatch {
		_, block := f.puck(fmt.Sprintf("findability-limit-%04d", i), fmt.Sprintf("Page %d", i), fmt.Sprintf("<p>Synthetic page %d.</p>", i))
		pp, err := f.m.UnlabelledPieces(1, FindabilityBytes, nil)
		if err != nil || len(pp) != 1 || pp[0].OwnerID != block {
			t.Fatalf("pieces: %+v %v", pp, err)
		}
		items = append(items, pp[0])
		actions = append(actions, Action{Kind: KindLabel, ItemID: pp[0].ItemID, Label: fmt.Sprintf("Page %d", i)})
		// Labelled pieces drop out of the next read.
		if err := f.m.Batch(func(b *memory.Batch) error { return b.LabelPiece(pp[0], "temporary") }); err != nil {
			t.Fatal(err)
		}
	}
	job := f.claimType(TypeFindability, "", map[string]any{"items": items})
	over := append(append([]Action{}, actions...), Action{Kind: KindLabel, ItemID: "x#0", Label: "x"})
	if _, err := Report(f.as(job.ID), "droid-a", job.ID, over, DefaultLimits, f.now); !errors.Is(err, ErrInvalid) && !errors.Is(err, ErrOverLimit) {
		t.Errorf("over a batch: %v", err)
	}
	out, err := Report(f.as(job.ID), "droid-a", job.ID, actions, Limits{Revisions: 1, Proposals: 1, BountyDaily: 1, OpenProposals: 1}, f.now)
	if err != nil || len(out.Labels) != FindabilityBatch {
		t.Fatalf("20 labels under a 1-revision limit: %+v %v", out, err)
	}
}

// #312 PR 8 attacker review: revert withdraws a label even while its puck
// is archived (it doesn't come back on unarchive); a label an edit
// already retired is reported so, not "withdrawn"; a piece the droid
// left unlabelled rests a day while the others go first.
func TestFindabilityRevertAndRest(t *testing.T) {
	f := newFixture(t)
	f.nameGarden()
	puck, block := f.puck("findability-rev-0001", "Frogs", "<p>Amphibians in the pond.</p>")
	label := func(jobID, droid, text string) {
		t.Helper()
		if _, err := Report(f.as(jobID), droid, jobID, []Action{{Kind: KindLabel, ItemID: block + "#0", Label: text}}, DefaultLimits, f.now); err != nil {
			t.Fatal(err)
		}
	}
	pp, _ := f.m.UnlabelledPieces(1, FindabilityBytes, nil)
	job := f.claimType(TypeFindability, "", map[string]any{"items": pp})
	label(job.ID, "droid-a", "Zebrawords about pond life")
	archive := func(v bool) {
		t.Helper()
		if _, err := f.m.Typed().SavePuckIdempotent(fmt.Sprintf("findability-rev-arch-%v", v), memory.PuckWrite{PuckID: puck, Archived: &v}); err != nil {
			t.Fatal(err)
		}
	}
	archive(true)
	if r, err := Revert(f.owner(), job.ID); err != nil || len(r) != 1 || r[0].By != "withdrawn" {
		t.Fatalf("revert while archived: %+v %v", r, err)
	}
	archive(false)
	if hits, _ := f.m.SearchPucks("zebrawords", nil, 5); len(hits) != 0 {
		t.Fatalf("the reverted label came back on unarchive: %+v", hits)
	}
	if r, _ := Revert(f.owner(), job.ID); len(r) != 1 || !r[0].Already {
		t.Errorf("revert again: %+v", r)
	}
	// Label it again, then edit the block: the label is retired by the edit.
	f.now = f.now.Add(FindabilityEvery)
	pp, _ = f.m.UnlabelledPieces(1, FindabilityBytes, nil)
	job2, _ := Claim(f.m, "droid-b", []string{TypeFindability}, DefaultLimits, f.now)
	if job2 == nil {
		if _, err := Enqueue(f.m, TypeFindability, "", map[string]any{"items": pp}, f.now); err != nil {
			t.Fatal(err)
		}
		job2, _ = Claim(f.m, "droid-b", []string{TypeFindability}, DefaultLimits, f.now)
	}
	label(job2.ID, "droid-b", "Pond life")
	f.editText(block, "<p>Newts too.</p>")
	if r, err := Revert(f.owner(), job2.ID); err != nil || len(r) != 1 || r[0].By != "" || !strings.Contains(r[0].Note, "changed since") {
		t.Fatalf("revert after an edit: %+v %v", r, err)
	}
	// Rest: the triggers offer the edited piece; left unlabelled, it rests
	// and a newer piece is offered instead.
	var tr Triggers
	queue := func() map[string]memory.Piece {
		t.Helper()
		if err := tr.Scan(f.m); err != nil {
			t.Fatal(err)
		}
		if _, err := tr.Queue(f.m, DefaultLimits, f.now); err != nil {
			t.Fatal(err)
		}
		j, err := Claim(f.m, "droid-c", []string{TypeFindability}, DefaultLimits, f.now)
		if err != nil || j == nil {
			return nil
		}
		if _, err := Report(f.as(j.ID), "droid-c", j.ID, nil, DefaultLimits, f.now); err != nil {
			t.Fatal(err)
		}
		return pieces(j)
	}
	f.now = f.now.Add(FindabilityEvery)
	if in := queue(); len(in) != 1 || in[block+"#0"].ItemID == "" {
		t.Fatalf("first offer: %+v", in)
	}
	_, newer := f.puck("findability-rev-0002", "Toads", "<p>Toads under the shed.</p>")
	f.now = f.now.Add(FindabilityEvery)
	if in := queue(); len(in) != 1 || in[newer+"#0"].ItemID == "" {
		t.Fatalf("second offer, the declined piece resting: %+v", in)
	}
	f.now = f.now.Add(FindabilityRest)
	if in := queue(); len(in) != 2 {
		t.Fatalf("after a day both are offered again: %+v", in)
	}
}

// fixtureChaincode captures a synthetic page as a chain code.
func fixtureChaincode(t *testing.T, f *fixture, key, text string) string {
	t.Helper()
	u, status := "https://example.com/"+key, 200
	r, err := f.m.Typed().SaveChaincodeIdempotent(key, memory.ChaincodeWrite{Request: key, Kind: "page", Title: "Page " + key, Origin: "fetched",
		URL: &u, FinalURL: &u, Status: &status, MediaType: "text/html", Content: []byte("<p>" + key + "</p>"), Text: &text})
	if err != nil {
		t.Fatal(err)
	}
	return r.ChaincodeID
}

// Findability offers attachment and chain-code pieces after puck pieces;
// their labels reach search, an attachment's new version retires its
// labels, health counts each class, and revert withdraws them.
func TestFindabilityAttachmentsAndChaincodes(t *testing.T) {
	f := newFixture(t)
	f.nameGarden()
	_, block := f.puck("findability-class-01", "Beds", "<p>Cedar planks for the raised beds.</p>")
	garden := memory.Scope{Kind: "project", ID: "garden"}
	text, name, media := "Compost turns in six weeks.", "compost.txt", "text/plain"
	att, err := f.m.Typed().SaveAttachmentIdempotent("findability-att-0001", memory.AttachmentWrite{Scope: &garden, Name: &name, MediaType: &media, Content: []byte(text)},
		memory.Extracted{Text: &text})
	if err != nil {
		t.Fatal(err)
	}
	chain := fixtureChaincode(t, f, "findability-chc-01", "Mulch keeps moisture in.")
	b, err := Queue(f.m, f.now)
	if err != nil || b.UnlabelledByClass["puck"] != 1 || b.UnlabelledByClass["attachment"] != 1 || b.UnlabelledByClass["chaincode"] != 1 || b.Unlabelled != 1 {
		t.Fatalf("backlog %+v %v", b, err)
	}
	var tr Triggers
	if err := tr.Scan(f.m); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.Queue(f.m, DefaultLimits, f.now); err != nil {
		t.Fatal(err)
	}
	job, err := Claim(f.m, "droid-a", []string{TypeFindability}, DefaultLimits, f.now)
	if err != nil || job == nil {
		t.Fatalf("claim: %+v %v", job, err)
	}
	var in struct {
		Items []memory.Piece `json:"items"`
	}
	if err := json.Unmarshal(job.Inputs, &in); err != nil || len(in.Items) != 3 {
		t.Fatalf("inputs %s %v", job.Inputs, err)
	}
	if in.Items[0].OwnerID != block || in.Items[1].Class != "attachment" || in.Items[1].OwnerID != att.AttachmentID || in.Items[1].VersionID != att.VersionID ||
		in.Items[2].Class != "chaincode" || in.Items[2].OwnerID != chain || in.Items[2].Text == "" {
		t.Fatalf("order and shape %+v", in.Items)
	}
	attItem, chainItem := in.Items[1].ItemID, in.Items[2].ItemID
	out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{
		{Kind: KindLabel, ItemID: attItem, Label: "Compost timing"},
		{Kind: KindLabel, ItemID: chainItem, Label: "Mulch and moisture"},
	}, DefaultLimits, f.now)
	if err != nil || len(out.Labels) != 2 {
		t.Fatalf("report %+v %v", out, err)
	}
	store, _ := f.m.Store()
	label := func(item string) string {
		var l sql.NullString
		if err := store.DB().Reader().QueryRow("SELECT label FROM search_items WHERE item_id = ?", item).Scan(&l); err != nil {
			t.Fatal(err)
		}
		return l.String
	}
	if label(attItem) != "Compost timing" || label(chainItem) != "Mulch and moisture" {
		t.Fatalf("labels in search: %q %q", label(attItem), label(chainItem))
	}
	if b, _ := Queue(f.m, f.now); b.UnlabelledByClass["attachment"] != 0 || b.UnlabelledByClass["chaincode"] != 0 {
		t.Fatalf("after labelling %+v", b)
	}
	// A new attachment version is new text: its pieces wait for a label.
	text2 := "Compost turns in five weeks in summer."
	if _, err := f.m.Typed().SaveAttachmentIdempotent("findability-att-0002", memory.AttachmentWrite{AttachmentID: att.AttachmentID, BaseVersion: att.VersionID, Content: []byte(text2)},
		memory.Extracted{Text: &text2}); err != nil {
		t.Fatal(err)
	}
	if label(attItem) != "" {
		t.Fatalf("the new version kept the old label %q", label(attItem))
	}
	reverted, err := Revert(f.owner(), job.ID)
	if err != nil {
		t.Fatal(err)
	}
	notes := map[string]Reverted{}
	for _, r := range reverted {
		notes[r.Item] = r
	}
	if notes[chainItem].By != "withdrawn" || !strings.Contains(notes[attItem].Note, "attachment changed") {
		t.Fatalf("revert %+v", reverted)
	}
	if label(chainItem) != "" {
		t.Fatalf("revert left %q", label(chainItem))
	}
}

// Chain-code hides (#415): the audit lists uncited chain codes past the
// removal age; only a listed one can be hidden, directly or wrapped; a
// hide keeps text, snapshot and metadata but stops search and serving; a
// citation unhides in its own write; revert unhides the rest; a chain
// code once hidden is never offered again.
func TestChaincodeHides(t *testing.T) {
	f := newFixture(t)
	uncited := fixtureChaincode(t, f, "removal-chc-uncited", "Old advice on hedges.")
	cited := fixtureChaincode(t, f, "removal-chc-cited", "Current advice on hedges.")
	later := fixtureChaincode(t, f, "removal-chc-later", "Advice cited after the hide.")
	stale := fixtureChaincode(t, f, "removal-chc-stale", "Advice cited before the report.")
	cite := func(key, id string) memory.Revision {
		t.Helper()
		cites := []memory.CiteWrite{{ChaincodeID: id}}
		r, err := f.m.Typed().RememberIdempotent("removal-save-"+key, memory.Write{Kind: "fact", Summary: "Hedges " + key, Body: "Synthetic.", Basis: "observation", Reason: "Synthetic", Cites: &cites})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	cite("cited", cited)
	when := f.now.Add(memory.RemovalAge + time.Hour)
	var tr Triggers
	audit := func(now time.Time) *Job {
		t.Helper()
		if err := tr.Scan(f.m); err != nil {
			t.Fatal(err)
		}
		if _, err := tr.Queue(f.m, DefaultLimits, now); err != nil {
			t.Fatal(err)
		}
		job, err := Claim(f.m, "droid-a", []string{TypeOrganisationAudit}, DefaultLimits, now)
		if err != nil || job == nil {
			t.Fatalf("claim %+v %v", job, err)
		}
		return job
	}
	job := audit(when)
	listed := removalCandidates(job)
	if !listed[uncited] || !listed[later] || !listed[stale] || listed[cited] || len(listed) != 3 {
		t.Fatalf("candidates %s", job.Inputs)
	}
	hide := func(id string) Action {
		return Action{Kind: KindRemoveChaincode, ChaincodeID: id, Reason: "Nothing cites it."}
	}
	m := f.as(job.ID)
	for name, a := range map[string]Action{
		"not listed":    hide(cited),
		"with a record": {Kind: KindRemoveChaincode, ChaincodeID: uncited, RecordID: f.records["fact"].RecordID, Reason: "x"},
		"with evidence": {Kind: KindRemoveChaincode, ChaincodeID: uncited, Evidence: []string{f.records["fact"].RecordID}, Reason: "x"},
		"no reason":     {Kind: KindRemoveChaincode, ChaincodeID: uncited},
	} {
		if _, err := Report(m, "droid-a", job.ID, []Action{a}, DefaultLimits, when); !errors.Is(err, ErrInvalid) && !errors.Is(err, ErrNotAllowed) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Cited between the listing and the report: stale.
	cite("stale", stale)
	viewBefore, err := f.m.Typed().GetChaincode(uncited, 5, 0, 4096)
	if err != nil {
		t.Fatal(err)
	}
	out, err := Report(m, "droid-a", job.ID, []Action{hide(uncited), hide(stale),
		{Kind: KindPropose, Proposal: &Proposed{Kind: KindRemoveChaincode, ChaincodeID: later}, Rationale: "Nothing cites it."}}, DefaultLimits, when)
	if err != nil || len(out.Applied) != 2 || out.Stale != 1 {
		t.Fatalf("report %+v %v", out, err)
	}
	st, _ := f.m.RemovalState(uncited)
	view, err := f.m.Typed().GetChaincode(uncited, 5, 0, 4096)
	if !st.Hidden || st.Removed || err != nil || !view.Hidden || view.Text != nil || view.SHA256 == nil || view.Title != viewBefore.Title || len(view.Captures) != 1 {
		t.Fatalf("after hiding: %+v %+v %v", st, view, err)
	}
	if view.HiddenBy != job.ID {
		t.Errorf("get names the hiding job %q, want %q", view.HiddenBy, job.ID)
	}
	ctx, sha := context.Background(), *view.SHA256
	if _, err := f.m.Blob(sha); !errors.Is(err, signetdb.ErrSnapshotRemoved) {
		t.Fatalf("served while hidden: %v", err)
	}
	store, _ := f.m.Store()
	var text int
	store.DB().Reader().QueryRow("SELECT count(*) FROM chaincode_text WHERE chaincode_id = ?", uncited).Scan(&text)
	if data, err := store.DB().Blob(ctx, sha); err != nil || len(data) == 0 || text != 1 {
		t.Fatalf("bytes or text gone: %v, %d text rows", err, text)
	}
	// A citation unhides in its own write.
	cite("later", later)
	if st, _ := f.m.RemovalState(later); st.Hidden {
		t.Fatal("a cited chain code stayed hidden")
	}
	// Revert unhides the rest, exactly as it was.
	reverted, err := Revert(f.owner(), job.ID)
	if err != nil || len(reverted) != 2 {
		t.Fatalf("revert %+v %v", reverted, err)
	}
	for _, r := range reverted {
		if r.ChaincodeID == later && (!r.Already || r.By == "") || r.ChaincodeID == uncited && (r.Already || r.By == "") {
			t.Errorf("reverted %+v", r)
		}
	}
	after, err := f.m.Typed().GetChaincode(uncited, 5, 0, 4096)
	if err != nil || after.Hidden || after.Text == nil || *after.Text != *viewBefore.Text {
		t.Fatalf("after the revert: %+v %v", after, err)
	}
	if data, err := f.m.Blob(sha); err != nil || len(data) == 0 {
		t.Fatalf("not served after the revert: %v", err)
	}
	// Never offered again.
	when = when.Add(AuditEvery + time.Hour)
	if job := audit(when); removalCandidates(job)[uncited] || removalCandidates(job)[later] {
		t.Fatalf("a hidden candidate came back: %s", job.Inputs)
	}
}

// Capturing a chain code's page again since the listing makes its hide
// stale: its age starts again, and an agent is about to cite it.
func TestRecaptureMakesAHideStale(t *testing.T) {
	f := newFixture(t)
	id := fixtureChaincode(t, f, "recapture-chc", "Advice on pruning.")
	when := f.now.Add(memory.RemovalAge + time.Hour)
	var tr Triggers
	if err := tr.Scan(f.m); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.Queue(f.m, DefaultLimits, when); err != nil {
		t.Fatal(err)
	}
	job, err := Claim(f.m, "droid-a", []string{TypeOrganisationAudit}, DefaultLimits, when)
	if err != nil || job == nil || !removalCandidates(job)[id] {
		t.Fatalf("claim %+v %v", job, err)
	}
	u, status, text := "https://example.org/mirror", 200, "Advice on pruning."
	if _, err := f.m.Typed().SaveChaincodeIdempotent("recapture-chc-2", memory.ChaincodeWrite{Request: "again", Kind: "page", Title: "Again", Origin: "fetched",
		URL: &u, FinalURL: &u, Status: &status, MediaType: "text/html", Content: []byte("<p>recapture-chc</p>"), Text: &text}); err != nil {
		t.Fatal(err)
	}
	out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{{Kind: KindRemoveChaincode, ChaincodeID: id, Reason: "Uncited."}}, DefaultLimits, f.now.Add(time.Minute))
	if err != nil || len(out.Applied) != 0 || out.Stale != 1 {
		t.Fatalf("report %+v %v", out, err)
	}
	if st, _ := f.m.RemovalState(id); st.Hidden || st.Removed {
		t.Fatal("hidden")
	}
}

// A droid can't name a chain code outside a removal, nor dress a removal
// with anything but its chain code and reason (#330 PR 8 attacker pass).
func TestChaincodeIDsStayInRemovals(t *testing.T) {
	f := newFixture(t)
	id := fixtureChaincode(t, f, "stray-chc", "Text.")
	job := &Job{Type: TypeOrganisationAudit, Inputs: json.RawMessage(`{"removal_candidates":[{"chaincode_id":"` + id + `"}]}`)}
	rec := f.records["fact"]
	for name, a := range map[string]Action{
		"on a withdraw proposal": {Kind: KindPropose, Proposal: &Proposed{Kind: KindWithdraw, RecordID: rec.RecordID, ContentHeads: []string{rec.ID}, ChaincodeID: id}, Rationale: "x"},
		"with heads":             {Kind: KindPropose, Proposal: &Proposed{Kind: KindRemoveChaincode, ChaincodeID: id, ContentHeads: []string{rec.ID}}, Rationale: "x"},
		"with evidence":          {Kind: KindPropose, Proposal: &Proposed{Kind: KindRemoveChaincode, ChaincodeID: id}, Rationale: "x", Evidence: []string{rec.RecordID}},
		"a server field":         {Kind: KindPropose, Proposal: &Proposed{Kind: KindRemoveChaincode, ChaincodeID: id}, Rationale: "x", NewestCitation: "cit-x"},
	} {
		if err := validate(job, a); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := validate(job, Action{Kind: KindPropose, Proposal: &Proposed{Kind: KindRemoveChaincode, ChaincodeID: id}, Rationale: "x"}); err != nil {
		t.Fatalf("a plain removal: %v", err)
	}
}

// A findability job queued before 3.5 names html pieces by block and
// version, with no class (#419). Its label reports as stale, not an
// error, so the job finishes and the board's own pieces queue anew.
func TestOldFindabilityJobReportsStale(t *testing.T) {
	f := newFixture(t)
	f.nameGarden()
	_, block := f.puck("old-job-puck-0001", "Shed", "<p>The shed door sticks in wet weather.</p>")
	var tr Triggers
	if err := tr.Scan(f.m); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.Queue(f.m, DefaultLimits, f.now); err != nil {
		t.Fatal(err)
	}
	job, err := Claim(f.m, "droid-a", []string{TypeFindability}, DefaultLimits, f.now)
	if err != nil || job == nil {
		t.Fatalf("claim: %+v %v", job, err)
	}
	// The job's input as 3.4 wrote it: one html piece.
	old := `{"items":[{"item_id":"` + block + `#0","block_id":"` + block + `","chunk":0,"version_id":"bv-01jdq5x8k2m4n6p8r0s2t4v6w8","title":"Shed","text":"The shed door sticks in wet weather."}]}`
	store, _ := f.m.Store()
	if _, err := store.DB().Writer().Exec("UPDATE droid_jobs SET inputs = ? WHERE job_id = ?", old, job.ID); err != nil {
		t.Fatal(err)
	}
	out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{{Kind: KindLabel, ItemID: block + "#0", Label: "Shed door sticking"}}, DefaultLimits, f.now)
	if err != nil || out.Stale != 1 || len(out.Labels) != 0 {
		t.Fatalf("report: %+v %v", out, err)
	}
	if n, err := f.m.UnlabelledPieceCounts(); err != nil || n["puck"] != 1 {
		t.Fatalf("the board's piece is still unlabelled: %v %v", n, err)
	}
}
