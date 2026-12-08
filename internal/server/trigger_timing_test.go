package server

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/droid"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// buildBountyHistory gives each of 20 bounties a record, five journal
// entries and ten days of tidy and bounty-upkeep jobs through the real
// queue, claim, release and report code, one in three failed by release.
func buildBountyHistory(t *testing.T, sig testfixture.ServerSignet) {
	t.Helper()
	var ids []string
	for i := range 20 {
		ids = append(ids, fmt.Sprintf("bed-%02d", i))
	}
	nameBounties(t, sig, ids...)
	m, err := memory.OpenServiceDB(sig.Database, memory.Authorship{DeviceID: sig.DeviceID, Actor: "Example", Harness: "test"}, memory.DBOptions{Via: signetdb.ViaCLI})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	m = m.Typed()
	now := time.Now().Add(-11 * 25 * time.Hour)
	for i, id := range ids {
		scope := memory.Scope{Kind: "project", ID: id}
		if _, err := m.Remember(memory.Write{Kind: "fact", Summary: "Bed " + id + " is cedar", Body: "Cedar.", Basis: "observation", Reason: "Synthetic", Scope: &scope}); err != nil {
			t.Fatal(err)
		}
		for e := range droid.UpkeepEntries {
			if _, err := m.AppendJournal("outcome", fmt.Sprintf("Synthetic outcome %d", e), &scope); err != nil {
				t.Fatal(err)
			}
		}
		for day := range 10 {
			at := now.Add(time.Duration(day) * 25 * time.Hour)
			for _, jobType := range []string{droid.TypeTidy, droid.TypeBountyUpkeep} {
				if _, err := droid.Enqueue(m, jobType, memory.ScopeKey(scope), map[string]any{}, at); err != nil {
					t.Fatal(err)
				}
				job, err := droid.Claim(m, "droid-a", []string{jobType}, droid.DefaultLimits, at)
				if err != nil || job == nil {
					t.Fatal(job, err)
				}
				if (i+day)%3 == 0 {
					for lease := 1; ; lease++ {
						if _, err := droid.Release(m, "droid-a", job.ID, at); err != nil {
							t.Fatal(err)
						}
						if lease == droid.MaxLeases {
							break
						}
						if _, err := droid.Claim(m, "droid-a", []string{jobType}, droid.DefaultLimits, at); err != nil {
							t.Fatal(err)
						}
					}
					continue
				}
				as, err := m.As(memory.Authorship{DeviceID: sig.DeviceID, Actor: "Synthetic droid", Harness: "droid", JobID: job.ID})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := droid.Report(as, "droid-a", job.ID, nil, droid.DefaultLimits, at); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}

// passTimes is an upkeep pass's trigger work (Scan, then Queue) at its
// p50 and p95 over 20 passes after the first, which queues what is due.
func passTimes(t *testing.T, g *signet) (time.Duration, time.Duration) {
	t.Helper()
	var tr droid.Triggers
	pass := func() {
		if err := tr.Scan(g.memory); err != nil {
			t.Fatal(err)
		}
		if _, err := tr.Queue(g.memory, droid.DefaultLimits, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	pass()
	var times []time.Duration
	for range 20 {
		began := time.Now()
		pass()
		times = append(times, time.Since(began))
	}
	slices.Sort(times)
	return times[len(times)/2], times[len(times)*95/100]
}

// queryTimes is one read's p50 over 20 runs.
func queryTimes(t *testing.T, read func() error) time.Duration {
	t.Helper()
	var times []time.Duration
	for range 20 {
		began := time.Now()
		if err := read(); err != nil {
			t.Fatal(err)
		}
		times = append(times, time.Since(began))
	}
	slices.Sort(times)
	return times[len(times)/2]
}

// TestTriggerPassTimes prints, for the PR (#413 plan confirmation C3),
// an upkeep pass's trigger work beside 20 bounties' tidy and
// bounty-upkeep history and 0, 2,000 and 8,000 link jobs, all made by
// the real code. It runs only when MANDALORE_LINK_TIMING=1.
func TestTriggerPassTimes(t *testing.T) {
	if os.Getenv("MANDALORE_LINK_TIMING") != "1" {
		t.Skip("set MANDALORE_LINK_TIMING=1 to measure")
	}
	if raceEnabled {
		t.Skip("timed: a plain build only")
	}
	t.Log("| Link jobs | Bounty jobs | Pass p50 | p95 | Grouped query p50 | 3.3.1's 40 lookups p50 |")
	t.Log("| ---: | ---: | ---: | ---: | ---: | ---: |")
	for _, n := range []int{2000, 8000} {
		sig := testfixture.NewServerSignet(t, fmt.Sprintf("triggerpass%d", n))
		began := time.Now()
		if n > 0 {
			buildLinkHistory(t, sig, n)
		}
		buildBountyHistory(t, sig)
		t.Logf("built %d link jobs and the bounty history in %v", n, time.Since(began))
		s, _ := servedUnstarted(t, droidConfig(t, sig))
		g := s.signets["/mcp"]
		var bounty int
		store, _ := g.memory.Store()
		if err := store.DB().Reader().QueryRow("SELECT count(*) FROM droid_jobs WHERE type IN (?, ?)", droid.TypeTidy, droid.TypeBountyUpkeep).Scan(&bounty); err != nil {
			t.Fatal(err)
		}
		p50, p95 := passTimes(t, g)
		db := store.DB().Reader()
		query, args := droid.BountyJobsQuery()
		grouped := queryTimes(t, func() error {
			rows, err := db.Query(query, args...)
			if err != nil {
				return err
			}
			for rows.Next() {
			}
			return errors.Join(rows.Err(), rows.Close())
		})
		// 3.3.1 read each armed bounty's newest job of a type on its own.
		lookups := queryTimes(t, func() error {
			for i := range 20 {
				for _, typ := range []string{droid.TypeTidy, droid.TypeBountyUpkeep} {
					var at *int64
					if err := db.QueryRow("SELECT max(created_at) FROM droid_jobs WHERE type = ? AND scope IS ?", typ, fmt.Sprintf("project:bed-%02d", i)).Scan(&at); err != nil {
						return err
					}
				}
			}
			return nil
		})
		t.Logf("| %d | %d | %v | %v | %v | %v |", n, bounty, p50, p95, grouped, lookups)
	}
	t.Logf("load %s", loadAverage())
}
