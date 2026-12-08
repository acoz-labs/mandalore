package droid

import (
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// The requeue tests (#410) date the droid's work by f.now and the
// requeue by the write's wall clock, as the server does with one clock.
// f.now runs behind the wall clock before a requeue and after it once
// the test moves it on, so both dates come from the real paths.

// behind sets the droid's clock hours before the wall clock.
func (f *fixture) behind(hours int) { f.now = time.Now().UTC().Add(-time.Duration(hours) * time.Hour) }

// ahead sets the droid's clock a minute after the wall clock.
func (f *fixture) ahead() { f.now = time.Now().UTC().Add(time.Minute) }

// reopen closes the service and opens the same signet again, so the
// state a queue run reads comes from the database alone.
func (f *fixture) reopen() {
	f.t.Helper()
	path := f.m.Root()
	f.m.Close()
	m, err := memory.OpenServiceDB(path, memory.Authorship{DeviceID: f.device, Actor: "Synthetic Owner", Harness: "test"},
		memory.DBOptions{Via: signetdb.ViaMCP, LocalDir: filepath.Join(f.t.TempDir(), "local")})
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { m.Close() })
	f.m = m
}

// save stores a fact in the garden.
func (f *fixture) save(summary, body string) string {
	f.t.Helper()
	r, err := f.m.Remember(memory.Write{Kind: "fact", Summary: summary, Body: body, Basis: "observation", Reason: "Synthetic", Scope: &garden})
	if err != nil {
		f.t.Fatal(err)
	}
	return r.RecordID
}

// requeued reads a job's inputs.requeued, or 0.
func (f *fixture) requeued(jobID string) int64 {
	f.t.Helper()
	store, _ := f.m.Store()
	var at *int64
	if err := store.DB().Reader().QueryRow("SELECT inputs ->> '$.requeued' FROM droid_jobs WHERE job_id = ?", jobID).Scan(&at); err != nil {
		f.t.Fatal(err)
	}
	if at == nil {
		return 0
	}
	return *at
}

func (f *fixture) count(query string, args ...any) int {
	f.t.Helper()
	store, _ := f.m.Store()
	var n int
	if err := store.DB().Reader().QueryRow(query, args...).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// conflict marks a record in a content conflict. Conflicts arise only in
// migrated 2.x history, so record_state is set as memory's link tests do.
func (f *fixture) conflict(recordID string) {
	f.t.Helper()
	store, _ := f.m.Store()
	if _, err := store.DB().Writer().Exec("UPDATE record_state SET content_conflict = 1 WHERE record_id = ?", recordID); err != nil {
		f.t.Fatal(err)
	}
}

// Acceptance 2 and 3 (#410), rulings 1–3: requeue frees the job's served
// records and both ends of its links from every earlier rest and
// failure, a different job's included, and from nothing later; unlinked
// candidates, records linked or withdrawn since and a conflicted record
// stay out; the state comes back after a restart.
func TestRequeueFreesTheJobsRecordsAtOnce(t *testing.T) {
	f := newFixture(t)
	f.behind(3)
	// Every fixture record fails twice: all six are held back.
	f.queueLinks()
	f.failLinkJob()
	f.queueLinks()
	f.failLinkJob()
	if n, err := LinkHeldBack(f.m, f.now); err != nil || n != 6 {
		t.Fatalf("held back: %d, %v", n, err)
	}
	// A new record, alone in the next job, matching every fixture record.
	rec := f.save("Cedar and pine beds", "The pine beds were rebuilt in cedar; oil them each spring, water on dry evenings, compost on Sundays.")
	if n := f.queueLinks(); n != 1 {
		t.Fatalf("%d jobs for the new record", n)
	}
	job, in := f.claimLink("droid-a")
	if len(in.Records) != 1 || in.Records[0].RecordID != rec || len(in.Records[0].Candidates) < 5 {
		t.Fatalf("job: %+v", in.Records)
	}
	cands := in.Records[0].Candidates
	ends := cands[:4] // linked; the rest are unlinked candidates
	var actions []Action
	for _, to := range ends {
		actions = append(actions, Action{Kind: KindLink, From: rec, To: to, Type: "see-also", Note: "synthetic"})
	}
	out, err := Report(f.as(job.ID), "droid-a", job.ID, actions, DefaultLimits, f.now)
	if err != nil || len(out.Links) != 4 {
		t.Fatalf("report: %+v, %v", out, err)
	}
	beforeWrites := f.count("SELECT count(*) FROM writes")
	r, err := f.m.WithdrawJobLinks(job.ID, "a bad run", true)
	if err != nil || !slices.Equal(r.Withdrawn, sorted(out.Links)) || !r.Requeued {
		t.Fatalf("requeue: %+v, %v", r, err)
	}
	if n := f.count("SELECT count(*) FROM writes"); n != beforeWrites+1 {
		t.Fatalf("%d writes rows for one requeue", n-beforeWrites)
	}
	// Requeue writes no withdrawal rest.
	if n := f.count("SELECT count(*) FROM droid_jobs WHERE job_id = ? AND inputs -> '$.withdrawn' IS NOT NULL", job.ID); n != 0 {
		t.Fatal("requeue wrote a withdrawal rest")
	}
	at := f.requeued(job.ID)
	if at == 0 {
		t.Fatal("no requeue marker")
	}

	// After the requeue: one freed end gets an owner's link (to a new
	// record, so linked too), one is withdrawn, one is in a conflict.
	linked, withdrawn, conflicted, free := ends[0], ends[1], ends[2], ends[3]
	other := f.save("Gate hinges", "Oil the gate hinges.")
	f.link(linked, other, "see-also")
	f.withdraw(withdrawn)
	f.conflict(conflicted)
	f.reopen()
	f.ahead()
	if n, err := LinkHeldBack(f.m, f.now); err != nil || n != 6-4 {
		t.Fatalf("held back after the requeue: %d, %v", n, err)
	}
	f.queueLinks()
	open := f.openRecords()
	want := map[string]bool{rec: true, free: true}
	if !maps.Equal(open, want) {
		t.Fatalf("open %v, want %v (unlinked candidates %v stay held back; linked %s, withdrawn %s, conflicted %s, other %s)", open, want, cands[4:], linked, withdrawn, conflicted, other)
	}

	// A rest dated after the requeue holds again: the droid checks both.
	next, _ := f.claimLink("droid-b")
	if _, err := Report(f.as(next.ID), "droid-b", next.ID, nil, DefaultLimits, f.now); err != nil {
		t.Fatal(err)
	}
	// A second requeue of the same job writes nothing: its cutoff stays.
	again, err := f.m.WithdrawJobLinks(job.ID, "again", true)
	if err != nil || len(again.Withdrawn) != 0 || len(again.AlreadyWithdrawn) != 4 || !again.Requeued || f.requeued(job.ID) != at {
		t.Fatalf("second requeue: %+v, %v (marker %d, was %d)", again, err, f.requeued(job.ID), at)
	}
	f.now = f.now.Add(time.Minute)
	if n := f.queueLinks(); n != 0 {
		t.Fatalf("records checked after the requeue were queued: %d jobs", n)
	}
	// The planted conflict is not one the database check would accept.
	store, _ := f.m.Store()
	if _, err := store.DB().Writer().Exec("UPDATE record_state SET content_conflict = 0 WHERE record_id = ?", conflicted); err != nil {
		t.Fatal(err)
	}
	if check, err := memory.CheckDB(f.m.Root()); err != nil || !check.OK() {
		t.Fatalf("database check: %+v, %v", check, err)
	}
}

// Rulings 1 and 2 (#410): a requeue of a job already reverted under
// 3.3.0's rule frees its records, the ends of the links withdrawn then,
// and records checked by a different, non-requeued job; it writes the
// marker without a writes row, and records outside it keep their rests.
func TestRequeueAfterARevert(t *testing.T) {
	f := newFixture(t)
	f.behind(1)
	// Job K: one link, the other five checked.
	f.queueLinks()
	k, in := f.claimLink("droid-a")
	r0 := in.Records[0]
	out, err := Report(f.as(k.ID), "droid-a", k.ID, []Action{{Kind: KindLink, From: r0.RecordID, To: r0.Candidates[0], Type: "see-also", Note: "synthetic"}}, DefaultLimits, f.now)
	if err != nil || len(out.Links) != 1 || len(out.Checked) != 5 {
		t.Fatalf("K: %+v, %v", out, err)
	}
	// Job J: a new record links to two of K's checked records.
	rec := f.save("Cedar and pine beds", "The pine beds were rebuilt in cedar; oil them each spring, water on dry evenings, compost on Sundays.")
	f.queueLinks()
	j, jin := f.claimLink("droid-b")
	if len(jin.Records) != 1 {
		t.Fatalf("J: %+v", jin.Records)
	}
	var ends []string
	for _, c := range jin.Records[0].Candidates {
		if c != r0.RecordID && c != r0.Candidates[0] && len(ends) < 2 {
			ends = append(ends, c)
		}
	}
	var actions []Action
	for _, to := range ends {
		actions = append(actions, Action{Kind: KindLink, From: rec, To: to, Type: "refines", Note: "synthetic"})
	}
	if out, err := Report(f.as(j.ID), "droid-b", j.ID, actions, DefaultLimits, f.now); err != nil || len(out.Links) != 2 {
		t.Fatalf("J: %+v, %v", out, err)
	}
	// 3.3.0's revert of both, then a requeue of J alone.
	for _, id := range []string{k.ID, j.ID} {
		if _, err := Revert(f.owner(), id); err != nil {
			t.Fatal(err)
		}
	}
	// A link of K's, planted in J's outcome: its write doesn't name J, so
	// the requeue doesn't free its ends, which K's revert rested.
	if err := f.m.Batch(func(b *memory.Batch) error {
		_, err := b.Exec("UPDATE droid_jobs SET outcome = json_insert(outcome, '$.links[#]', ?) WHERE job_id = ?", out.Links[0], j.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	writes := f.count("SELECT count(*) FROM writes")
	r, err := f.m.WithdrawJobLinks(j.ID, "", true)
	if err != nil || len(r.Withdrawn) != 0 || len(r.AlreadyWithdrawn) != 2 || f.requeued(j.ID) == 0 {
		t.Fatalf("requeue: %+v, %v", r, err)
	}
	if n := f.count("SELECT count(*) FROM writes"); n != writes {
		t.Fatalf("a requeue with nothing to withdraw added %d writes rows", n-writes)
	}
	f.ahead()
	f.queueLinks()
	want := map[string]bool{rec: true}
	for _, id := range ends {
		want[id] = true
	}
	if open := f.openRecords(); !maps.Equal(open, want) {
		t.Fatalf("open %v, want %v: K's link ends and other checked records keep their rests", open, want)
	}
	if check, err := memory.CheckDB(f.m.Root()); err != nil || !check.OK() {
		t.Fatalf("database check: %+v, %v", check, err)
	}
}

// Ruling 2 (#410): a requeue of a failed job frees its records from the
// earlier failure of a different, non-requeued job too; failures after
// the requeue count again, one alone holding nothing back and two
// holding the records back.
func TestRequeueOfAFailedJob(t *testing.T) {
	f := newFixture(t)
	f.behind(3)
	f.queueLinks()
	f.failLinkJob()
	f.queueLinks()
	f.failLinkJob()
	store, _ := f.m.Store()
	var second string
	if err := store.DB().Reader().QueryRow("SELECT job_id FROM droid_jobs WHERE state = 'failed' ORDER BY finished_at DESC LIMIT 1").Scan(&second); err != nil {
		t.Fatal(err)
	}
	if r, err := f.m.WithdrawJobLinks(second, "", true); err != nil || !r.Requeued || f.requeued(second) == 0 {
		t.Fatalf("requeue of a failed job: %+v, %v", r, err)
	}
	f.ahead()
	if n, err := LinkHeldBack(f.m, f.now); err != nil || n != 0 {
		t.Fatalf("held back: %d, %v", n, err)
	}
	f.queueLinks()
	if open := f.openRecords(); len(open) != 6 {
		t.Fatalf("%d records open", len(open))
	}
	// One failure after the requeue: the two before it don't count.
	f.failLinkJob()
	if n, err := LinkHeldBack(f.m, f.now); err != nil || n != 0 {
		t.Fatalf("held back after one later failure: %d, %v", n, err)
	}
	f.queueLinks()
	f.failLinkJob()
	if n, err := LinkHeldBack(f.m, f.now); err != nil || n != 6 {
		t.Fatalf("held back after two later failures: %d, %v", n, err)
	}
	if n := f.queueLinks(); n != 0 {
		t.Fatalf("records failed twice after the requeue were queued: %d jobs", n)
	}
}

// Acceptance 4 (#410): several jobs in one call, each ID once, in order;
// a bad ID anywhere writes nothing; a failing job stops the run with the
// jobs before it done and the rest untouched, each job atomic.
func TestRevertRequeueSeveralJobs(t *testing.T) {
	f := newFixture(t)
	f.behind(1)
	var jobs []string
	for i := range 3 {
		f.save("Cedar beds "+string(rune('a'+i)), "The cedar beds by the shed.")
		f.queueLinks()
		job, in := f.claimLink("droid-a")
		var actions []Action
		for _, r := range in.Records {
			if len(r.Candidates) > 0 {
				actions = append(actions, Action{Kind: KindLink, From: r.RecordID, To: r.Candidates[0], Type: "see-also", Note: "synthetic"})
				break
			}
		}
		if out, err := Report(f.as(job.ID), "droid-a", job.ID, actions, DefaultLimits, f.now); err != nil || len(out.Links) != 1 {
			t.Fatalf("job %d: %+v, %v", i, out, err)
		}
		jobs = append(jobs, job.ID)
	}
	markers := func() int {
		return f.count("SELECT count(*) FROM droid_jobs WHERE inputs ->> '$.requeued' IS NOT NULL")
	}
	currentLinks := func() int {
		return f.count(`SELECT count(*) FROM record_links l WHERE NOT EXISTS (SELECT 1 FROM link_events e WHERE e.link_id = l.link_id AND e.action = 'withdraw')`)
	}
	links := currentLinks()
	f.nameGarden()
	tidy := f.claimType(TypeTidy, memory.ScopeKey(garden), nil)
	if _, err := Report(f.as(tidy.ID), "droid-a", tidy.ID, nil, DefaultLimits, f.now); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]string{
		{jobs[0], "job-00000000000000000000000000", jobs[1]},
		{jobs[0], tidy.ID},
	} {
		if _, err := RevertRequeue(f.m, bad); err == nil || !strings.Contains(err.Error(), "nothing was reverted") {
			t.Fatalf("%v: %v", bad, err)
		}
		if markers() != 0 || currentLinks() != links {
			t.Fatalf("%v wrote: %d markers, %d links", bad, markers(), currentLinks())
		}
	}
	// The second job's marker update fails, so its link withdrawal in the
	// same transaction rolls back with it.
	store, _ := f.m.Store()
	trigger := `CREATE TRIGGER requeue_fails BEFORE UPDATE OF inputs ON droid_jobs WHEN NEW.job_id = '` + jobs[1] + `' BEGIN SELECT RAISE(ABORT, 'synthetic failure'); END`
	if _, err := store.DB().Writer().Exec(trigger); err != nil {
		t.Fatal(err)
	}
	done, err := RevertRequeue(f.m, []string{jobs[0], jobs[0], jobs[1], jobs[2]})
	var stopped *RequeueError
	if !errors.As(err, &stopped) || stopped.Failed != jobs[1] || !slices.Equal(stopped.NotStarted, jobs[2:]) || len(done) != 1 || done[0].JobID != jobs[0] {
		t.Fatalf("stopped: %+v, %v, %+v", done, err, stopped)
	}
	if markers() != 1 || f.requeued(jobs[0]) == 0 || currentLinks() != links-1 {
		t.Fatalf("after the stop: %d markers, %d of %d links", markers(), currentLinks(), links)
	}
	if _, err := store.DB().Writer().Exec("DROP TRIGGER requeue_fails"); err != nil {
		t.Fatal(err)
	}
	first := f.requeued(jobs[0])
	done, err = RevertRequeue(f.m, jobs)
	if err != nil || len(done) != 3 || markers() != 3 || currentLinks() != links-3 || f.requeued(jobs[0]) != first {
		t.Fatalf("rerun: %+v, %v (%d markers, %d links)", done, err, markers(), currentLinks())
	}
	if len(done[0].Fixes) != 1 || !done[0].Fixes[0].Already || done[1].Fixes[0].Already {
		t.Fatalf("rerun fixes: %+v", done)
	}
}

// Acceptance 1 (#410): without requeue, withdraw_job stores what 3.3.0
// stored: a withdrawal entry and no marker.
func TestWithdrawJobWithoutRequeueWritesNoMarker(t *testing.T) {
	f := newFixture(t)
	f.queueLinks()
	job, in := f.claimLink("droid-a")
	r0 := in.Records[0]
	if _, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{{Kind: KindLink, From: r0.RecordID, To: r0.Candidates[0], Type: "see-also", Note: "synthetic"}}, DefaultLimits, f.now); err != nil {
		t.Fatal(err)
	}
	r, err := f.m.WithdrawJobLinks(job.ID, "", false)
	if err != nil || r.Requeued || len(r.Withdrawn) != 1 {
		t.Fatalf("%+v, %v", r, err)
	}
	store, _ := f.m.Store()
	var inputs string
	if err := store.DB().Reader().QueryRow("SELECT inputs FROM droid_jobs WHERE job_id = ?", job.ID).Scan(&inputs); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(inputs, `{"withdrawn":[{"at":`) || strings.Contains(inputs, "requeue") {
		t.Fatalf("inputs: %s", inputs)
	}
}
