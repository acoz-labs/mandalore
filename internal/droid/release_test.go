package droid

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/memory"
)

// lease reads a job's state, lease holder, lease count and lease end.
func (f *fixture) lease(jobID string) (state, by string, count int, until int64) {
	f.t.Helper()
	store, _ := f.m.Store()
	var holder *string
	var end *int64
	if err := store.DB().Reader().QueryRow("SELECT state, leased_by, lease_count, lease_until FROM droid_jobs WHERE job_id = ?", jobID).Scan(&state, &holder, &count, &end); err != nil {
		f.t.Fatal(err)
	}
	if holder != nil {
		by = *holder
	}
	if end != nil {
		until = *end
	}
	return state, by, count, until
}

func (f *fixture) outcome(jobID string) (inputs, outcome string) {
	f.t.Helper()
	store, _ := f.m.Store()
	if err := store.DB().Reader().QueryRow("SELECT inputs, coalesce(outcome, '') FROM droid_jobs WHERE job_id = ?", jobID).Scan(&inputs, &outcome); err != nil {
		f.t.Fatal(err)
	}
	return inputs, outcome
}

func (f *fixture) claimed(droid string, types ...string) *Job {
	f.t.Helper()
	job, err := Claim(f.m, droid, types, DefaultLimits, f.now)
	if err != nil {
		f.t.Fatal(err)
	}
	return job
}

func (f *fixture) release(droid, jobID string) Released {
	f.t.Helper()
	r, err := Release(f.m, droid, jobID, f.now)
	if err != nil {
		f.t.Fatalf("release %s: %v", jobID, err)
	}
	return r
}

// Acceptance 1 (#413): a droid holding an organisation-audit lease that
// claims link jobs gets a link job, never the audit; the audit's lease is
// untouched. A claim naming the audit's type, or no type, gets it back.
func TestClaimKeepsToItsTypes(t *testing.T) {
	f := newFixture(t)
	if f.queueLinks() != 1 {
		t.Fatal("no link job built")
	}
	if ok, err := Enqueue(f.m, TypeOrganisationAudit, "", nil, f.now); !ok || err != nil {
		t.Fatal(ok, err)
	}
	audit := f.claimed("droid-a", TypeOrganisationAudit)
	if audit == nil {
		t.Fatal("no audit job")
	}
	_, _, count, until := f.lease(audit.ID)
	if j := f.claimed("droid-a", TypeTidy); j != nil {
		t.Fatalf("no tidy job queued, and the claim returned %s (%s)", j.ID, j.Type)
	}
	f.now = f.now.Add(time.Minute)
	link := f.claimed("droid-a", TypeLink)
	if link == nil || link.Type != TypeLink {
		t.Fatalf("the link claim: %v", link)
	}
	if again := f.claimed("droid-a", TypeLink); again == nil || again.ID != link.ID || !again.LeaseUntil.Equal(link.LeaseUntil) {
		t.Fatalf("the held link job back: %+v", again)
	}
	if state, by, c, u := f.lease(audit.ID); state != "leased" || by != "droid-a" || c != count || u != until {
		t.Fatalf("the audit's lease changed: %s %s %d %d", state, by, c, u)
	}
	if j := f.claimed("droid-a", TypeOrganisationAudit); j == nil || j.ID != audit.ID {
		t.Fatalf("the audit claim: %+v", j)
	}
	// Several held: no types (every type) returns the lease ending first.
	if j := f.claimed("droid-a"); j == nil || j.ID != audit.ID {
		t.Fatalf("a claim naming no types: %+v", j)
	}
	if j := f.claimed("droid-a", TypeLink, TypeOrganisationAudit); j == nil || j.ID != audit.ID {
		t.Fatalf("a claim naming both: %+v", j)
	}
	if _, err := Claim(f.m, "droid-a", []string{"no-such-type"}, DefaultLimits, f.now); !errors.Is(err, ErrInvalid) {
		t.Fatalf("an unknown type while a lease is held: %v", err)
	}
	if state, _, c, u := f.lease(audit.ID); state != "leased" || c != count || u != until {
		t.Fatalf("the audit's lease changed by the claims: %s %d %d", state, c, u)
	}
}

// With several leases held, a claim naming their types gets the one
// whose lease ends first, whichever ID or row comes first: the job leased
// first is the one with the larger ID.
func TestHeldLeaseEndingFirstComesBack(t *testing.T) {
	f := newFixture(t)
	for _, typ := range []string{TypeProbeQuestions, TypeFindability} {
		if ok, err := Enqueue(f.m, typ, "", map[string]any{"items": []string{}}, f.now); !ok || err != nil {
			t.Fatal(ok, err)
		}
	}
	store, _ := f.m.Store()
	var first, firstType string
	if err := store.DB().Reader().QueryRow("SELECT job_id, type FROM droid_jobs ORDER BY job_id DESC LIMIT 1").Scan(&first, &firstType); err != nil {
		t.Fatal(err)
	}
	if j := f.claimed("droid-a", firstType); j == nil || j.ID != first {
		t.Fatalf("claim %s: %v", firstType, j)
	}
	f.now = f.now.Add(time.Minute)
	if j := f.claimed("droid-a", TypeProbeQuestions, TypeFindability); j == nil || j.ID != first {
		t.Fatalf("a claim naming both types before the second lease: %v", j)
	}
	other := map[string]string{TypeProbeQuestions: TypeFindability, TypeFindability: TypeProbeQuestions}[firstType]
	if j := f.claimed("droid-a", other); j == nil || j.ID == first {
		t.Fatalf("claim %s: %v", other, j)
	}
	if j := f.claimed("droid-a", TypeProbeQuestions, TypeFindability); j == nil || j.ID != first {
		t.Fatalf("the lease ending first: got %v, want %s", j, first)
	}
}

// Acceptance 2 (#413): a released job is queued at once, claimable by
// the same droid or another, and fails on its third lease, released or
// lapsed; nothing is applied.
func TestReleaseReturnsTheJobAndFailsTheThird(t *testing.T) {
	f := newFixture(t)
	job := f.claim("droid-a")
	if r := f.release("droid-a", job.ID); r.State != "queued" || !r.Released {
		t.Fatalf("first release: %+v", r)
	}
	if state, by, count, until := f.lease(job.ID); state != "queued" || by != "" || count != 1 || until != 0 {
		t.Fatalf("after one release: %s %q %d %d", state, by, count, until)
	}
	if j := f.claimed("droid-b", TypeTidy); j == nil || j.ID != job.ID {
		t.Fatalf("another droid's claim at once: %+v", j)
	}
	f.release("droid-b", job.ID)
	if j := f.claimed("droid-a", TypeTidy); j == nil || j.ID != job.ID {
		t.Fatalf("the same droid's claim at once: %+v", j)
	}
	if r := f.release("droid-a", job.ID); r.State != "failed" {
		t.Fatalf("third release: %+v", r)
	}
	if _, outcome := f.outcome(job.ID); outcome != `{"failed":"released on its third lease"}` {
		t.Fatalf("outcome %s", outcome)
	}
	if j := f.claimed("droid-a", TypeTidy); j != nil {
		t.Fatalf("a failed job was claimed: %+v", j)
	}
	if b, err := Queue(f.m, f.now); err != nil || b.Failed != 1 {
		t.Fatalf("backlog: %+v %v", b, err)
	}
	// Two lapses and a release fail a job the same way.
	f.now = f.now.Add(TidyEvery)
	if _, err := Enqueue(f.m, TypeTidy, memory.ScopeKey(garden), nil, f.now); err != nil {
		t.Fatal(err)
	}
	second := f.claimed("droid-a", TypeTidy)
	for range 2 {
		f.now = f.now.Add(Lease + time.Minute)
		f.claimed("droid-a", TypeTidy)
	}
	if _, _, count, _ := f.lease(second.ID); count != MaxLeases {
		t.Fatalf("lease count %d", count)
	}
	if r := f.release("droid-a", second.ID); r.State != "failed" {
		t.Fatalf("release after two lapses: %+v", r)
	}
	if check, err := memory.CheckDB(f.m.Root()); err != nil || !check.OK() {
		t.Fatalf("database check: %+v %v", check, err)
	}
}

// Who may release (#413 decision 4): only the droid holding the job's
// current lease; every refusal changes nothing.
func TestReleaseRefusals(t *testing.T) {
	f := newFixture(t)
	job := f.claim("droid-a")
	state, by, count, until := f.lease(job.ID)
	refused := func(droid, jobID string, at time.Time, why string) {
		t.Helper()
		if _, err := Release(f.m, droid, jobID, at); !errors.Is(err, ErrNotLeased) {
			t.Fatalf("%s: %v", why, err)
		}
	}
	refused("droid-b", job.ID, f.now, "another droid's lease")
	refused("droid-a", "job-unknown", f.now, "an unknown job")
	if s, b, c, u := f.lease(job.ID); s != state || b != by || c != count || u != until {
		t.Fatalf("a refusal changed the lease: %s %s %d %d", s, b, c, u)
	}
	// Past lease_until, not yet swept: refused with nothing changed; the
	// next claim sweeps it as a lapse.
	refused("droid-a", job.ID, f.now.Add(Lease), "a lapsed lease")
	if s, b, c, u := f.lease(job.ID); s != state || b != by || c != count || u != until {
		t.Fatalf("the lapsed release changed the lease: %s %s %d %d", s, b, c, u)
	}
	f.now = f.now.Add(Lease + time.Minute)
	if err := Expire(f.m, f.now); err != nil {
		t.Fatal(err)
	}
	refused("droid-a", job.ID, f.now, "a queued job")
	j := f.claimed("droid-a", TypeTidy)
	if j == nil || j.ID != job.ID {
		t.Fatalf("the lapsed job claimed again: %+v", j)
	}
	if _, err := Report(f.as(j.ID), "droid-a", j.ID, nil, DefaultLimits, f.now); err != nil {
		t.Fatal(err)
	}
	refused("droid-a", j.ID, f.now, "a done job")
}

// releaseLinkJob claims the next link job and releases it three times.
func (f *fixture) releaseLinkJob() (string, LinkInput) {
	f.t.Helper()
	var job *Job
	var in LinkInput
	for i := range MaxLeases {
		job, in = f.claimLink(fmt.Sprintf("droid-%d", i))
		f.release(fmt.Sprintf("droid-%d", i), job.ID)
	}
	return job.ID, in
}

// A link job failed by release is finished as a lapsed one is: compacted,
// counted in the 2-failure hold-back, and freed by a requeue (#413
// ruling 3). One released once and then reported leaves its records
// checked.
func TestLinkJobReleasedToFailure(t *testing.T) {
	f := newFixture(t)
	f.behind(3)
	f.queueLinks()
	first, in := f.releaseLinkJob()
	inputs, outcome := f.outcome(first)
	if inputs != "{}" || len(in.Records) != 6 {
		t.Fatalf("inputs %s, %d records", inputs, len(in.Records))
	}
	for _, r := range in.Records {
		if !strings.Contains(outcome, r.RecordID) {
			t.Fatalf("outcome %s lacks served record %s", outcome, r.RecordID)
		}
	}
	if !strings.Contains(outcome, `"failed":"released on its third lease"`) {
		t.Fatalf("outcome %s", outcome)
	}
	if n := f.queueLinks(); n != 1 {
		t.Fatalf("after one failure: %d jobs", n)
	}
	second, _ := f.releaseLinkJob()
	if n := f.queueLinks(); n != 0 {
		t.Fatalf("records in two released-to-failure jobs were queued: %d", n)
	}
	if b, err := Queue(f.m, f.now); err != nil || b.LinkHeldBack != 6 {
		t.Fatalf("held back: %+v %v", b, err)
	}
	if check, err := memory.CheckDB(f.m.Root()); err != nil || !check.OK() {
		t.Fatalf("database check: %+v %v", check, err)
	}
	if r, err := f.m.WithdrawJobLinks(second, "", true); err != nil || !r.Requeued {
		t.Fatalf("requeue: %+v %v", r, err)
	}
	f.ahead()
	if n, err := LinkHeldBack(f.m, f.now); err != nil || n != 0 {
		t.Fatalf("held back after the requeue: %d %v", n, err)
	}
	f.queueLinks()
	job, in := f.claimLink("droid-a")
	if len(in.Records) != 6 {
		t.Fatalf("requeued records offered: %d", len(in.Records))
	}
	// Released once, then reported with nothing: every record is checked.
	f.release("droid-a", job.ID)
	job, _ = f.claimLink("droid-a")
	if _, err := Report(f.as(job.ID), "droid-a", job.ID, nil, DefaultLimits, f.now); err != nil {
		t.Fatal(err)
	}
	if n := f.queueLinks(); n != 0 {
		t.Fatalf("checked records were queued again: %d", n)
	}
}

// trigger is one job type that a write triggers, for the re-arm tests.
type trigger struct {
	jobType string
	// arm makes the writes that trigger a job.
	arm func(f *fixture)
	// part is what a job of the type covers: its bounty, or its records.
	part func(j *Job) string
}

var triggered = []trigger{
	{TypeTidy, func(*fixture) {}, func(j *Job) string { return j.Scope }},
	{TypeBountyUpkeep, func(f *fixture) {
		scope := garden
		for i := range UpkeepEntries {
			if _, err := f.m.AppendJournal("outcome", fmt.Sprintf("Synthetic outcome %d", i), &scope); err != nil {
				f.t.Fatal(err)
			}
		}
	}, func(j *Job) string { return j.Scope }},
	{TypeProbeQuestions, func(*fixture) {}, func(j *Job) string { return fmt.Sprint(sorted(inputItems(j))) }},
}

// pass scans and queues as one upkeep pass does, returning how many jobs
// of the type it queued.
func (f *fixture) pass(tr *Triggers, jobType string) int {
	f.t.Helper()
	if err := tr.Scan(f.m); err != nil {
		f.t.Fatal(err)
	}
	q, err := tr.Queue(f.m, DefaultLimits, f.now)
	if err != nil {
		f.t.Fatal(err)
	}
	return q[jobType]
}

// failJob ends a claimed job's three leases, released or lapsed, with an
// upkeep pass while it is leased.
func (f *fixture) failJob(tr *Triggers, job *Job, released bool) {
	f.t.Helper()
	for lease := 1; ; lease++ {
		if n := f.pass(tr, job.Type); n != 0 {
			f.t.Fatalf("lease %d: a pass while leased queued %d", lease, n)
		}
		if released {
			f.release("droid-a", job.ID)
		} else {
			f.now = f.now.Add(Lease + time.Minute)
			if err := Expire(f.m, f.now); err != nil {
				f.t.Fatal(err)
			}
		}
		if lease == MaxLeases {
			break
		}
		if j := f.claimed("droid-a", job.Type); j == nil || j.ID != job.ID {
			f.t.Fatalf("lease %d: %+v", lease+1, j)
		}
	}
	if state, _, _, _ := f.lease(job.ID); state != "failed" {
		f.t.Fatalf("state %s", state)
	}
}

// The requester's ruling 4 (#413): a failed tidy, bounty-upkeep or
// probe-questions job, released or lapsed, gives its trigger back 24
// hours after it failed, not sooner, even across a restart and with
// upkeep passes while the job was queued and leased.
func TestFailedJobRearmsItsTrigger(t *testing.T) {
	for _, tc := range triggered {
		for _, released := range []bool{true, false} {
			for _, restart := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/released=%v/restart=%v", tc.jobType, released, restart), func(t *testing.T) {
					f := newFixture(t)
					tc.arm(f)
					// Upkeep queues after the writes it scans.
					f.now = time.Now().UTC()
					var tr Triggers
					if n := f.pass(&tr, tc.jobType); n != 1 {
						t.Fatalf("first pass queued %d", n)
					}
					f.now = f.now.Add(time.Hour)
					if n := f.pass(&tr, tc.jobType); n != 0 {
						t.Fatalf("a pass while queued queued %d", n)
					}
					job := f.claimed("droid-a", tc.jobType)
					f.failJob(&tr, job, released)
					failed := f.now
					if restart {
						tr = Triggers{}
						f.now = failed.Add(time.Hour)
						if n := f.pass(&tr, tc.jobType); n != 0 {
							t.Fatalf("a restart an hour after the failure queued %d", n)
						}
					}
					f.now = failed.Add(RetryAfter - time.Minute)
					if n := f.pass(&tr, tc.jobType); n != 0 {
						t.Fatalf("23 h 59 min after the failure: %d queued", n)
					}
					f.now = failed.Add(RetryAfter)
					if n := f.pass(&tr, tc.jobType); n != 1 {
						t.Fatalf("24 h after the failure: %d queued", n)
					}
					again := f.claimed("droid-b", tc.jobType)
					if again == nil || again.ID == job.ID || tc.part(again) != tc.part(job) {
						t.Fatalf("the job queued again: %+v, want the part of %+v", again, job)
					}
				})
			}
		}
	}
}

// A done job still spends its trigger (#413): with no new writes, nothing
// is queued again a day or two later, with passes while it was open.
func TestDoneJobSpendsItsTrigger(t *testing.T) {
	for _, tc := range triggered {
		t.Run(tc.jobType, func(t *testing.T) {
			f := newFixture(t)
			tc.arm(f)
			f.now = time.Now().UTC()
			var tr Triggers
			if n := f.pass(&tr, tc.jobType); n != 1 {
				t.Fatalf("first pass queued %d", n)
			}
			f.now = f.now.Add(time.Hour)
			f.pass(&tr, tc.jobType)
			job := f.claimed("droid-a", tc.jobType)
			f.pass(&tr, tc.jobType)
			if _, err := Report(f.as(job.ID), "droid-a", job.ID, nil, DefaultLimits, f.now); err != nil {
				t.Fatal(err)
			}
			for _, after := range []time.Duration{25 * time.Hour, 49 * time.Hour} {
				f.now = job.LeaseUntil.Add(after)
				if n := f.pass(&tr, tc.jobType); n != 0 {
					t.Fatalf("%v after a done job: %d queued", after, n)
				}
			}
		})
	}
}

// Plan confirmation C2 (#413): only the failed job's part waits 24 hours
// from the failure; writes made after that job was created follow the
// type's normal cadence. The job sat queued 20 hours before it failed.
func TestNewWritesAfterAFailureKeepTheirCadence(t *testing.T) {
	for _, tc := range triggered {
		t.Run(tc.jobType, func(t *testing.T) {
			f := newFixture(t)
			tc.arm(f)
			f.now = time.Now().UTC()
			created := f.now
			var tr Triggers
			if n := f.pass(&tr, tc.jobType); n != 1 {
				t.Fatalf("first pass queued %d", n)
			}
			f.now = created.Add(20 * time.Hour)
			job := f.claimed("droid-a", tc.jobType)
			f.failJob(&tr, job, true)
			// New writes, after the failed job was created.
			scope := garden
			if _, err := f.m.Remember(memory.Write{Kind: "fact", Summary: "The rain barrel overflows in March", Body: "In March.", Basis: "observation", Reason: "Synthetic", Scope: &scope}); err != nil {
				t.Fatal(err)
			}
			tc.arm(f)
			f.now = created.Add(24 * time.Hour)
			if n := f.pass(&tr, tc.jobType); n != 1 {
				t.Fatalf("new writes at the cadence: %d queued", n)
			}
			if tc.jobType == TypeProbeQuestions {
				// Only the new records; the failed job's wait.
				j := f.claimed("droid-b", tc.jobType)
				if items := inputItems(j); slices.ContainsFunc(items, func(id string) bool { return slices.Contains(inputItems(job), id) }) {
					t.Fatalf("the failed job's records came back early: %v", items)
				}
			}
		})
	}
}

// Work given back after a failure passes the existing checks again: a
// bounty-upkeep job's journal entries drop out once a project-state
// record is written after them (#413 plan, Proof).
func TestGivenBackEntriesDropAfterAStateRecord(t *testing.T) {
	f := newFixture(t)
	triggered[1].arm(f)
	f.now = time.Now().UTC()
	var tr Triggers
	if n := f.pass(&tr, TypeBountyUpkeep); n != 1 {
		t.Fatalf("first pass queued %d", n)
	}
	job := f.claimed("droid-a", TypeBountyUpkeep)
	f.failJob(&tr, job, true)
	failed := f.now
	scope := garden
	if _, err := f.m.Remember(memory.Write{Kind: "project-state", Summary: "Garden: beds oiled", Body: "All beds oiled.", Basis: "observation", Reason: "Synthetic", Scope: &scope}); err != nil {
		t.Fatal(err)
	}
	f.now = failed.Add(RetryAfter)
	if n := f.pass(&tr, TypeBountyUpkeep); n != 0 {
		t.Fatalf("entries older than the state record were queued: %d", n)
	}
}

// The requester's condition on ruling 2 (#413): an organisation-audit job
// failed by release is followed by the next audit on the weekly cadence
// from the failed job's creation, not sooner.
func TestAuditFailedByReleaseKeepsItsCadence(t *testing.T) {
	f := newFixture(t)
	f.now = time.Now().UTC()
	created := f.now
	var tr Triggers
	if n := f.pass(&tr, TypeOrganisationAudit); n != 1 {
		t.Fatalf("first pass queued %d", n)
	}
	job := f.claimed("droid-a", TypeOrganisationAudit)
	f.failJob(&tr, job, true)
	f.now = created.Add(AuditEvery - time.Minute)
	if n := f.pass(&tr, TypeOrganisationAudit); n != 0 {
		t.Fatalf("an audit before the week: %d", n)
	}
	f.now = created.Add(AuditEvery)
	if n := f.pass(&tr, TypeOrganisationAudit); n != 1 {
		t.Fatalf("no audit at the week: %d", n)
	}
}
