package droid

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// Cost measurements for #415, through the real save, claim, report,
// revert and listing code; run with MANDALORE_DROID_TIMING=1. Not part of
// bin/ci: they print figures and assert only that the work happened.

func timingOnly(t *testing.T) {
	t.Helper()
	if os.Getenv("MANDALORE_DROID_TIMING") != "1" {
		t.Skip("set MANDALORE_DROID_TIMING=1 to measure")
	}
}

func p50p90(d []time.Duration) (time.Duration, time.Duration) {
	slices.Sort(d)
	return d[len(d)/2], d[len(d)*9/10]
}

// TestDirectApplicationCost: 2,400 records in a bounty, then 200 tidy
// jobs of 10 revisions each, the first 20 jobs revising user-direction
// records with evidence (rule 2, refusal reads included); then the
// listing of all 2,000 changes, and reverting 10 jobs.
func TestDirectApplicationCost(t *testing.T) {
	timingOnly(t)
	f := newFixture(t)
	f.nameGarden()
	save := func(n int, basis, what string) []memory.Revision {
		var out []memory.Revision
		for i := range n {
			r, err := f.m.Remember(memory.Write{Kind: "fact", Scope: &garden, Summary: fmt.Sprintf("%s %d", what, i), Body: "Synthetic.", Basis: basis, Reason: "Synthetic"})
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, r)
		}
		return out
	}
	built := time.Now()
	protected := save(200, "user-direction", "The user waters bed")
	evidence := save(200, "observation", "Bed watering changed for bed")
	plain := save(2000, "observation", "Bed is pine")
	t.Logf("saved 2,400 records in %v", time.Since(built).Round(time.Millisecond))
	since := f.now.Add(-time.Second)
	var ruleTwo, other []time.Duration
	jobs := 200
	fmt.Sscan(os.Getenv("MANDALORE_DROID_TIMING_JOBS"), &jobs)
	jobIDs := []string{}
	for j := range jobs {
		f.now = f.now.Add(TidyEvery)
		job := f.claimType(TypeTidy, "project:garden", map[string]any{})
		var actions []Action
		for i := range 10 {
			n := j*10 + i
			if j < 20 {
				actions = append(actions, Action{Kind: KindRevise, RecordID: protected[n].RecordID, ContentHeads: []string{protected[n].ID},
					Summary: protected[n].Summary + ", changed", Body: "Changed.", Reason: "newer record", Evidence: []string{evidence[n].RecordID}})
			} else {
				r := plain[n-200]
				actions = append(actions, revise(r, r.Summary+", replaced"))
			}
		}
		start := time.Now()
		out, err := Report(f.as(job.ID), "droid-a", job.ID, actions, DefaultLimits, f.now)
		took := time.Since(start)
		if err != nil || len(out.Applied) != 10 {
			t.Fatalf("job %d: %+v %v", j, out, err)
		}
		if j < 20 {
			ruleTwo = append(ruleTwo, took)
		} else {
			other = append(other, took)
		}
		jobIDs = append(jobIDs, job.ID)
	}
	a, b := p50p90(ruleTwo)
	c, d := p50p90(other)
	t.Logf("report of 10 revisions: with evidence p50 %v p90 %v; without p50 %v p90 %v", a, b, c, d)

	start := time.Now()
	first, err := Changes(f.m, since, "")
	firstTook := time.Since(start)
	if err != nil || len(first.Changes) < ChangesPage {
		t.Fatal(len(first.Changes), err)
	}
	start = time.Now()
	total, pages := 0, 0
	for cursor := ""; ; {
		page, err := Changes(f.m, since, cursor)
		if err != nil {
			t.Fatal(err)
		}
		total, pages = total+len(page.Changes), pages+1
		if page.Cursor == "" {
			break
		}
		cursor = page.Cursor
	}
	if total != jobs*10 {
		t.Fatalf("listed %d changes", total)
	}
	t.Logf("upkeep_changes: first page (%d changes) %v; all %d changes in %d pages %v", len(first.Changes), firstTook.Round(time.Microsecond), total, pages, time.Since(start).Round(time.Millisecond))

	var reverts []time.Duration
	for _, j := range jobIDs[len(jobIDs)-10:] {
		start := time.Now()
		r, err := Revert(f.owner(), j)
		reverts = append(reverts, time.Since(start))
		if err != nil || len(r) != 10 {
			t.Fatalf("revert %s: %d %v", j, len(r), err)
		}
	}
	a, b = p50p90(reverts)
	t.Logf("revert of a 10-revision job: p50 %v p90 %v", a, b)
}

// TestOneTimeStepCost applies MANDALORE_PROPOSALS_SIGNET's open proposals
// (bin/droid-proposals-fixture --many 200 DIR writes one from 3.3.2's own
// reports), then times an hourly pass with none open.
func TestOneTimeStepCost(t *testing.T) {
	timingOnly(t)
	dir := os.Getenv("MANDALORE_PROPOSALS_SIGNET")
	if dir == "" {
		t.Skip("set MANDALORE_PROPOSALS_SIGNET to a directory bin/droid-proposals-fixture --many wrote")
	}
	var ids struct {
		When   time.Time `json:"when"`
		Device string    `json:"device"`
	}
	raw, err := os.ReadFile(filepath.Join(dir, "ids.json"))
	if err != nil || json.Unmarshal(raw, &ids) != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "signet.db")
	in, err := os.Open(filepath.Join(dir, "signet.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, in); err != nil || out.Close() != nil {
		t.Fatal(err)
	}
	m, err := memory.OpenServiceDB(path, memory.Authorship{DeviceID: ids.Device, Actor: "Synthetic Owner", Harness: "test"},
		memory.DBOptions{Via: signetdb.ViaMCP, LocalDir: filepath.Join(t.TempDir(), "local")})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	start := time.Now()
	applied, lapsed, err := ApplyOpen(m, ids.When)
	took := time.Since(start)
	if err != nil || applied == 0 {
		t.Fatalf("applied %d lapsed %d: %v", applied, lapsed, err)
	}
	t.Logf("one-time step: %d applied, %d lapsed in %v (%v each)", applied, lapsed, took.Round(time.Millisecond), (took / time.Duration(applied+lapsed)).Round(time.Microsecond))
	var passes []time.Duration
	for range 50 {
		start := time.Now()
		if a, l, err := ApplyOpen(m, ids.When); err != nil || a+l != 0 {
			t.Fatal(a, l, err)
		}
		passes = append(passes, time.Since(start))
	}
	a, b := p50p90(passes)
	t.Logf("an hourly pass with none open: p50 %v p90 %v", a, b)
}
