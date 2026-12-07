package server

import (
	"encoding/json"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/droid"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// buildLinkHistory makes about n finished link jobs through the droid's
// real queue, claim, report, lease expiry and withdraw code (#407's
// lesson: seeded rows understate), on 200 records, 10 jobs a round, a
// round every 31 days so checked and withdrawn records come back: of
// each 10 jobs one fails (three lapsed leases), one applies two links
// that 3.3.0's revert then withdraws, and the rest check every record.
// The history starts far enough back to end before now. It returns the
// jobs, oldest first.
func buildLinkHistory(t *testing.T, sig testfixture.ServerSignet, n int) []string {
	t.Helper()
	seedLinkRecords(t, sig, 200, func(i int) string { return "The cedar beds by the shed." })
	m, err := memory.OpenServiceDB(sig.Database, memory.Authorship{DeviceID: sig.DeviceID, Actor: "Example", Harness: "test"}, memory.DBOptions{Via: signetdb.ViaCLI})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	m = m.Typed()
	step := 31 * 24 * time.Hour
	now := time.Now().Add(-time.Duration(n/10+2) * step)
	var jobs []string
	for len(jobs) < n {
		if _, err := droid.QueueLinks(m, droid.LinkQueue{ClaimBytes: claimBytes}, now); err != nil {
			t.Fatal(err)
		}
		for len(jobs) < n {
			job, err := droid.Claim(m, "droid-a", []string{droid.TypeLink}, droid.DefaultLimits, now)
			if err != nil {
				t.Fatal(err)
			}
			if job == nil {
				break
			}
			jobs = append(jobs, job.ID)
			switch len(jobs) % 10 {
			case 0:
				for i := range droid.MaxLeases {
					if i > 0 {
						if job, err = droid.Claim(m, "droid-a", []string{droid.TypeLink}, droid.DefaultLimits, now); err != nil || job == nil {
							t.Fatalf("lease %d: %v, %v", i, job, err)
						}
					}
					now = now.Add(droid.Lease + time.Minute)
					if err := droid.Expire(m, now); err != nil {
						t.Fatal(err)
					}
				}
			default:
				var in droid.LinkInput
				if err := json.Unmarshal(job.Inputs, &in); err != nil {
					t.Fatal(err)
				}
				var actions []droid.Action
				if len(jobs)%10 == 5 {
					for _, r := range in.Records[:min(2, len(in.Records))] {
						if len(r.Candidates) == 0 {
							continue
						}
						actions = append(actions, droid.Action{Kind: droid.KindLink, From: r.RecordID, To: r.Candidates[0], Type: "see-also", Note: "synthetic"})
					}
				}
				as, err := m.As(memory.Authorship{DeviceID: sig.DeviceID, Actor: "Synthetic droid", Harness: "droid", JobID: job.ID})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := droid.Report(as, "droid-a", job.ID, actions, droid.DefaultLimits, now); err != nil {
					t.Fatal(err)
				}
				if len(actions) > 0 {
					if _, err := droid.Revert(m, job.ID); err != nil {
						t.Fatal(err)
					}
				}
			}
		}
		now = now.Add(step)
	}
	return jobs
}

// requeueJobs requeues every k-th job until want are requeued, through
// RevertRequeue, and returns how many are.
func requeueJobs(t *testing.T, g *signet, jobs []string, want int) int {
	t.Helper()
	store, err := g.memory.Store()
	if err != nil {
		t.Fatal(err)
	}
	var have int
	if err := store.DB().Reader().QueryRow("SELECT count(*) FROM droid_jobs WHERE inputs ->> '$.requeued' IS NOT NULL").Scan(&have); err != nil {
		t.Fatal(err)
	}
	// Spread over the history, skipping jobs requeued already.
	k := max(len(jobs)/want, 1)
	var ids []string
	for start := 0; start < k && len(ids) < want-have; start++ {
		for i := start; i < len(jobs) && len(ids) < want-have; i += k {
			var marked bool
			if err := store.DB().Reader().QueryRow("SELECT inputs ->> '$.requeued' IS NOT NULL FROM droid_jobs WHERE job_id = ?", jobs[i]).Scan(&marked); err != nil {
				t.Fatal(err)
			}
			if !marked {
				ids = append(ids, jobs[i])
			}
		}
	}
	if _, err := droid.RevertRequeue(g.memory, ids); err != nil {
		t.Fatal(err)
	}
	if err := store.DB().Reader().QueryRow("SELECT count(*) FROM droid_jobs WHERE inputs ->> '$.requeued' IS NOT NULL").Scan(&have); err != nil {
		t.Fatal(err)
	}
	if have != want {
		t.Fatalf("%d jobs requeued, want %d", have, want)
	}
	return have
}

// stateTimes is the link rule's read (readLinkState, through
// LinkHeldBack) at its p50 over 20 calls.
func stateTimes(t *testing.T, g *signet) time.Duration {
	t.Helper()
	var times []time.Duration
	for range 20 {
		began := time.Now()
		if _, err := droid.LinkHeldBack(g.memory, time.Now()); err != nil {
			t.Fatal(err)
		}
		times = append(times, time.Since(began))
	}
	slices.Sort(times)
	return times[len(times)/2]
}

// TestRequeueHistoryTimes prints, for the PR (#410), the link rule's read
// and signet_status's median beside 8,000 link jobs made by the real
// code, with 0, 100 and 1,000 of them requeued. It runs only when
// MANDALORE_LINK_TIMING=1.
func TestRequeueHistoryTimes(t *testing.T) {
	if os.Getenv("MANDALORE_LINK_TIMING") != "1" {
		t.Skip("set MANDALORE_LINK_TIMING=1 to measure")
	}
	if raceEnabled {
		t.Skip("timed: a plain build only")
	}
	sig := testfixture.NewServerSignet(t, "requeuehistory")
	nameBounties(t, sig, "garden")
	began := time.Now()
	jobs := buildLinkHistory(t, sig, 8000)
	t.Logf("built %d jobs in %v", len(jobs), time.Since(began))
	s, h := servedUnstarted(t, droidConfig(t, sig))
	g := s.signets["/mcp"]
	agent := connect(t, h, "/mcp", writeToken)
	t.Log("| Requeued jobs | Link rule read p50 | signet_status p50 | p95 |")
	t.Log("| ---: | ---: | ---: | ---: |")
	for _, n := range []int{0, 100, 1000} {
		if n > 0 {
			requeueJobs(t, g, jobs, n)
		}
		p50, p95 := statusTimes(t, func() { okResult(t, agent, "signet_status", map[string]any{}) })
		t.Logf("| %d | %v | %v | %v |", n, stateTimes(t, g), p50, p95)
	}
	t.Logf("load %s", loadAverage())
}

// #410 plan review L3: requeue markers never expire, so the link rule's
// read grows with the requeued jobs. Beside 400 link jobs made by the
// real code, requeueing 50 of them at most doubles the read, and
// requeueing 50 more costs at most twice what the first 50 did, with an
// allowance for noise: growth per requeued job, not per job of history.
// Timed ratios, so a plain build only. Building the history takes most
// of the test's time: every claim, report and expiry commits.
func TestRequeueCostGrowsOnlyWithRequeuedJobs(t *testing.T) {
	plainBuildOnly(t)
	sig := testfixture.NewServerSignet(t, "requeuecost")
	nameBounties(t, sig, "garden")
	jobs := buildLinkHistory(t, sig, 400)
	s, _ := servedUnstarted(t, droidConfig(t, sig))
	g := s.signets["/mcp"]
	none := stateTimes(t, g)
	requeueJobs(t, g, jobs, 50)
	first := stateTimes(t, g)
	requeueJobs(t, g, jobs, 100)
	second := stateTimes(t, g)
	t.Logf("load %s; the link rule's read beside 400 jobs: %v, %v with 50 requeued, %v with 100", loadAverage(), none, first, second)
	if first > 2*none || second-first > 2*max(first-none, 0)+none/2 {
		t.Fatalf("%v, %v, %v: at most double for 50 requeued, and the next 50 at most twice the first's cost", none, first, second)
	}
}
