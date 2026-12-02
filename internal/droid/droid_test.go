package droid

import (
	"context"
	"errors"
	"path/filepath"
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

// as is the droid's service for a job: its writes carry the job's ID.
func (f *fixture) as(job string) *memory.Service {
	f.t.Helper()
	m, err := f.m.As(memory.Authorship{DeviceID: f.device, Actor: "Synthetic droid", Harness: "droid", JobID: job})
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
	if _, err := Claim(f.m, "droid-a", []string{"findability"}, DefaultLimits, f.now); !errors.Is(err, ErrInvalid) {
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

// A report: a fact's revision is applied, labelled with the job and
// reason; a decision's and a user-direction record's revisions and a
// withdrawal are proposals; stale heads are dropped.
func TestReportAppliesFixesAndProposesTheRest(t *testing.T) {
	f := newFixture(t)
	job := f.claim("droid-a")
	fact, dec, user, dup := f.records["fact"], f.records["decision"], f.records["user"], f.records["dup"]
	stale := revise(f.records["newer"], "Beds are cedar now")
	stale.ContentHeads = []string{"revision-gone"}
	withdraw := Action{Kind: KindWithdraw, RecordID: dup.RecordID, ContentHeads: []string{dup.ID}, VisibilityHeads: f.visibilityHeads(dup), Reason: "duplicate of the newer record"}
	out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{
		revise(fact, "Beds were pine; replaced"),
		revise(dec, "Water on dry mornings"),
		revise(user, "Compost on Saturdays"),
		revise(f.records["howto"], "Oil the beds each autumn"),
		withdraw,
		stale,
	}, DefaultLimits, f.now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	// tidy applies only to an older fact or project-state record: the
	// procedure's revision is proposed too.
	if len(out.Applied) != 1 || len(out.Proposals) != 4 || out.Converted != 4 || out.Stale != 1 {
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
	// Nothing proposed was applied.
	for _, r := range []memory.Revision{dec, user, dup} {
		if h := f.visibilityHeads(r); len(h) != 0 {
			t.Errorf("%s has visibility decisions %v", r.RecordID, h)
		}
		v, _ := f.m.VisibilityHistory(r.RecordID, 0, 1)
		if len(v.State.ContentHeads) != 1 || v.State.ContentHeads[0] != r.ID {
			t.Errorf("%s was changed: %v", r.RecordID, v.State.ContentHeads)
		}
	}
	open, err := Open(f.m, memory.ScopeKey(garden), false)
	if err != nil || len(open) != 4 {
		t.Fatalf("open proposals: %+v %v", open, err)
	}
	if _, err := Report(f.as(job.ID), "droid-a", job.ID, nil, DefaultLimits, f.now.Add(2*time.Minute)); !errors.Is(err, ErrNotLeased) {
		t.Errorf("a second report on a done job: %v", err)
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

// Deciding: accepting a withdrawal withdraws, as the agent, with the
// proposal in the reason; declining closes and the same action on the same
// heads isn't proposed again; a changed target lapses; the open limit
// drops the excess.
func TestProposalDecisions(t *testing.T) {
	f := newFixture(t)
	job := f.claim("droid-a")
	dup, dec, user := f.records["dup"], f.records["decision"], f.records["user"]
	withdraw := Action{Kind: KindWithdraw, RecordID: dup.RecordID, ContentHeads: []string{dup.ID}, VisibilityHeads: f.visibilityHeads(dup), Reason: "duplicate"}
	out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{withdraw, revise(dec, "Water on dry mornings"), revise(user, "Compost on Saturdays")}, DefaultLimits, f.now)
	if err != nil || len(out.Proposals) != 3 {
		t.Fatalf("report: %+v %v", out, err)
	}
	ctx := context.Background()
	d, err := Decide(ctx, f.m, out.Proposals[0], true, f.now)
	if err != nil || d.State != "accepted" || d.ID == "" {
		t.Fatalf("accept: %+v %v", d, err)
	}
	if v, _ := f.m.VisibilityHistory(dup.RecordID, 0, 5); len(v.Events.Items) != 1 || v.Events.Items[0].Action != "withdraw" || v.Events.Items[0].Reason != "proposal "+out.Proposals[0]+": duplicate" {
		t.Errorf("withdrawal: %+v", v.Events.Items)
	}
	if again, err := Decide(ctx, f.m, out.Proposals[0], true, f.now); err != nil || again.State != "accepted" {
		t.Errorf("deciding again the same way: %+v %v", again, err)
	}
	if _, err := Decide(ctx, f.m, out.Proposals[0], false, f.now); !errors.Is(err, ErrDecided) {
		t.Errorf("deciding again the other way: %v", err)
	}
	if d, err := Decide(ctx, f.m, out.Proposals[1], false, f.now); err != nil || d.State != "declined" {
		t.Fatalf("decline: %+v %v", d, err)
	}
	// The user corrects the third record: its proposal lapses.
	scope := garden
	if _, err := f.m.Remember(memory.Write{RecordID: user.RecordID, Supersedes: []string{user.ID}, Kind: "fact", Scope: &scope, Summary: "Compost on Mondays", Body: "Mondays.", Basis: "user-direction", Reason: "Changed"}); err != nil {
		t.Fatal(err)
	}
	if open, _ := Open(f.m, memory.ScopeKey(garden), false); len(open) != 0 {
		t.Errorf("a changed target still listed: %+v", open)
	}
	if d, err := Decide(ctx, f.m, out.Proposals[2], true, f.now); err != nil || d.State != "lapsed" {
		t.Errorf("a changed target: %+v %v", d, err)
	}
	v, _ := f.m.VisibilityHistory(user.RecordID, 0, 1)
	if len(v.State.ContentHeads) != 1 || v.State.ContentHeads[0] == user.ID {
		t.Error("a lapsed proposal was applied")
	}
	// The declined action isn't proposed again; the open limit holds.
	job = f.claim("droid-a")
	limits := DefaultLimits
	limits.OpenProposals = 0 + 1
	fact := f.records["fact"]
	factWithdraw := Action{Kind: KindWithdraw, RecordID: fact.RecordID, ContentHeads: []string{fact.ID}, VisibilityHeads: f.visibilityHeads(fact), Reason: "replaced"}
	newer := f.records["newer"]
	newerWithdraw := Action{Kind: KindWithdraw, RecordID: newer.RecordID, ContentHeads: []string{newer.ID}, VisibilityHeads: f.visibilityHeads(newer), Reason: "replaced"}
	// The declined action, reworded by the droid, is still a repeat.
	reworded := revise(dec, "Water on dry mornings")
	reworded.Reason = "the user waters in the morning now"
	out, err = Report(f.as(job.ID), "droid-a", job.ID, []Action{reworded, factWithdraw, newerWithdraw}, limits, f.now)
	if err != nil || out.Repeated != 1 || len(out.Proposals) != 1 || out.OverOpen != 1 {
		t.Errorf("repeat and open limit: %+v %v", out, err)
	}
	// The sweep lapses an open proposal whose target changed.
	if n, err := LapseStale(f.m); err != nil || n != 0 {
		t.Errorf("lapse sweep with nothing changed: %d %v", n, err)
	}
	if _, err := f.m.Remember(memory.Write{RecordID: fact.RecordID, Supersedes: []string{fact.ID}, Kind: "fact", Scope: &scope, Summary: "Beds are pine, still", Body: "Pine.", Basis: "observation", Reason: "Rechecked"}); err != nil {
		t.Fatal(err)
	}
	if n, err := LapseStale(f.m); err != nil || n != 1 {
		t.Errorf("lapse sweep: %d %v", n, err)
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
	reverted, err := Revert(f.m, job.ID)
	if err != nil || len(reverted) != 2 {
		t.Fatalf("revert: %+v %v", reverted, err)
	}
	defer func() {
		again, err := Revert(f.m, job.ID)
		if err != nil || len(again) != 2 {
			t.Fatalf("revert again: %+v %v", again, err)
		}
		for _, r := range again {
			if r.RecordID == fact.RecordID && !r.Already {
				t.Errorf("a second revert didn't see the first: %+v", r)
			}
		}
		if _, err := Revert(f.m, "job-unknown"); !errors.Is(err, ErrNoJob) {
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

// An action already open is not proposed again either, and a proposed
// revision's text is checked when it's reported, so an accepted one can
// always be applied.
func TestOpenRepeatsAndProposalText(t *testing.T) {
	f := newFixture(t)
	dup := f.records["dup"]
	withdraw := Action{Kind: KindWithdraw, RecordID: dup.RecordID, ContentHeads: []string{dup.ID}, VisibilityHeads: f.visibilityHeads(dup), Reason: "duplicate"}
	job := f.claim("droid-a")
	if out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{withdraw}, DefaultLimits, f.now); err != nil || len(out.Proposals) != 1 {
		t.Fatalf("first: %+v %v", out, err)
	}
	f.now = f.now.Add(TidyEvery)
	job = f.claim("droid-a")
	withdraw.Reason = "a duplicate, said differently"
	if out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{withdraw}, DefaultLimits, f.now); err != nil || out.Repeated != 1 || len(out.Proposals) != 0 {
		t.Errorf("an open action again: %+v %v", out, err)
	}
	f.now = f.now.Add(TidyEvery)
	job = f.claim("droid-a")
	empty := revise(f.records["decision"], "")
	long := revise(f.records["decision"], "x")
	long.Reason = strings.Repeat("r", memory.MaxReasonBytes)
	for name, a := range map[string]Action{"an empty summary": empty, "a reason with no room for its prefix": long,
		"a proposed revision without text": {Kind: KindPropose, Proposal: &Proposed{Kind: KindRevise, RecordID: f.records["fact"].RecordID, ContentHeads: []string{f.records["fact"].ID}, Reason: "r"}, Rationale: "why"}} {
		if _, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{a}, DefaultLimits, f.now); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A report that fails partway applies nothing: its revision rolls back
// with the failed proposal, and the job stays leased for a retry.
func TestFailedReportRollsBack(t *testing.T) {
	f := newFixture(t)
	job := f.claim("droid-a")
	store, _ := f.m.Store()
	db := store.DB().Writer()
	if _, err := db.Exec("CREATE TRIGGER fail_proposals BEFORE INSERT ON proposals BEGIN SELECT RAISE(ABORT, 'synthetic late failure'); END"); err != nil {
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
	if _, err := db.Exec("DROP TRIGGER fail_proposals"); err != nil {
		t.Fatal(err)
	}
	if out, err := Report(f.as(job.ID), "droid-a", job.ID, actions, DefaultLimits, f.now); err != nil || len(out.Applied) != 1 || len(out.Proposals) != 1 {
		t.Errorf("the retry: %+v %v", out, err)
	}
}

// The tidy trigger: a bounty with new records gets one job, not again
// within a day, again after a day with newer records; a droid job's own
// revisions and signet-wide records don't count.
func TestTidier(t *testing.T) {
	f := newFixture(t)
	var tidier Tidier
	queue := func() int {
		t.Helper()
		if err := tidier.Scan(f.m); err != nil {
			t.Fatal(err)
		}
		n, err := tidier.Queue(f.m, DefaultLimits, f.now)
		if err != nil {
			t.Fatal(err)
		}
		return n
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

// A declined withdrawal isn't proposed again with text a withdrawal
// doesn't use; a reworded revision is a new proposal (the note's "same
// record, heads and text").
func TestDeclinedWithdrawalStaysDeclined(t *testing.T) {
	f := newFixture(t)
	dup := f.records["dup"]
	withdraw := Action{Kind: KindWithdraw, RecordID: dup.RecordID, ContentHeads: []string{dup.ID}, VisibilityHeads: f.visibilityHeads(dup), Reason: "duplicate"}
	job := f.claim("droid-a")
	out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{withdraw}, DefaultLimits, f.now)
	if err != nil || len(out.Proposals) != 1 {
		t.Fatalf("first: %+v %v", out, err)
	}
	if _, err := Decide(context.Background(), f.m, out.Proposals[0], false, f.now); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(TidyEvery)
	job = f.claim("droid-a")
	padded := withdraw
	padded.Summary, padded.Body = "filler", "more filler"
	if out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{padded}, DefaultLimits, f.now); err != nil || out.Repeated != 1 || len(out.Proposals) != 0 {
		t.Errorf("the declined withdrawal with filler text: %+v %v", out, err)
	}
	f.now = f.now.Add(TidyEvery)
	job = f.claim("droid-a")
	dec := f.records["decision"]
	first := revise(dec, "Water on dry mornings")
	if out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{first}, DefaultLimits, f.now); err != nil || len(out.Proposals) != 1 {
		t.Fatalf("a revision: %+v %v", out, err)
	}
	f.now = f.now.Add(TidyEvery)
	job = f.claim("droid-a")
	if out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{revise(dec, "Water at dawn")}, DefaultLimits, f.now); err != nil || len(out.Proposals) != 1 || out.Repeated != 0 {
		t.Errorf("a reworded revision: %+v %v", out, err)
	}
}

// A proposal lapses when the user withdraws or moves its record, whatever
// its kind: accepting a revision of a withdrawn record would otherwise put
// a new head on it.
func TestProposalsLapseOnWithdrawalAndMove(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	dec, user := f.records["decision"], f.records["user"]
	job := f.claim("droid-a")
	out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{revise(dec, "Water on dry mornings"), revise(user, "Compost on Saturdays")}, DefaultLimits, f.now)
	if err != nil || len(out.Proposals) != 2 {
		t.Fatalf("report: %+v %v", out, err)
	}
	if _, err := f.m.ChangeVisibility(ctx, "withdraw", memory.VisibilityWrite{RecordID: dec.RecordID, ContentHeads: []string{dec.ID}, VisibilityHeads: []string{}, Reason: "the user"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Move(memory.MoveWrite{RecordID: user.RecordID, Scope: memory.Scope{Kind: "project", ID: "allotment"}, ContentHeads: []string{user.ID}, MoveHeads: []string{}, Reason: "the user"}); err != nil {
		t.Fatal(err)
	}
	if open, _ := Open(f.m, memory.ScopeKey(garden), false); len(open) != 0 {
		t.Errorf("still listed: %+v", open)
	}
	for _, id := range out.Proposals {
		if d, err := Decide(ctx, f.m, id, true, f.now); err != nil || d.State != "lapsed" {
			t.Errorf("%s: %+v %v", id, d, err)
		}
	}
	if v, _ := f.m.VisibilityHistory(dec.RecordID, 0, 1); len(v.State.ContentHeads) != 1 || v.State.ContentHeads[0] != dec.ID {
		t.Error("the withdrawn record gained a head")
	}
}
