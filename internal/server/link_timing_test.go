package server

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/droid"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// TestLinkBackfillTimes prints, for the PR (#407), how long the link
// queue takes to build the jobs for 448 unlinked records of a 5,000-record
// signet, and signet_status's p50 and p95 there. Every record carries the
// word "garden", so each candidate query matches all 5,000 records: the
// worst case, with 2 KiB bodies, all of which the query reads. It runs only when MANDALORE_LINK_TIMING=1, on a plain build.
func TestLinkBackfillTimes(t *testing.T) {
	if os.Getenv("MANDALORE_LINK_TIMING") != "1" {
		t.Skip("set MANDALORE_LINK_TIMING=1 to measure")
	}
	if raceEnabled {
		t.Skip("timed: a plain build only")
	}
	const records, unlinked = 5000, 448
	sig := testfixture.NewServerSignet(t, "linktiming")
	nameBounties(t, sig, "garden")
	seedTimingSignet(t, sig, records, unlinked)
	s, h := servedUnstarted(t, droidConfig(t, sig))
	g := s.signets["/mcp"]
	agent := connect(t, h, "/mcp", writeToken)
	status := func() map[string]any { return okResult(t, agent, "signet_status", map[string]any{}) }
	links := status()["links"].(map[string]any)
	if links["unlinked"] != float64(unlinked) {
		t.Fatalf("links: %v", links)
	}
	began := time.Now()
	n, err := g.queueLinks(context.Background(), false)
	took := time.Since(began)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("load %s; the backfill queued %d jobs for %d records in %v (%v a record); each candidate query matched all %d records", loadAverage(), n, unlinked, took, took/unlinked, records)
	var times []time.Duration
	for range 40 {
		began := time.Now()
		status()
		times = append(times, time.Since(began))
	}
	slices.Sort(times)
	t.Logf("load %s; signet_status on %d records and %d link jobs: p50 %v, p95 %v", loadAverage(), records, n, times[len(times)/2], times[len(times)*95/100])
}

// seedLinkHistory inserts n finished link jobs as 3.3.0 leaves them
// (TestFinishedLinkJobInputIsCompacted pins the shape): inputs {}, and an
// outcome with links, checked records, rejections and the served records,
// 20 with their heads and 10 candidates' IDs each. They
// finished 31 to 395 days ago, outside every window.
func seedLinkHistory(t *testing.T, g *signet, from, n int, records []string, now time.Time) {
	t.Helper()
	pick := func(i int) string { return records[i%len(records)] }
	err := g.memory.Batch(func(b *memory.Batch) error {
		for j := from; j < from+n; j++ {
			type rec struct {
				RecordID   string   `json:"record_id"`
				Heads      []string `json:"heads"`
				Candidates []string `json:"candidates"`
			}
			type checked struct {
				RecordID string   `json:"record_id"`
				Heads    []string `json:"heads"`
			}
			var in struct {
				Records []rec `json:"records"`
			}
			out := map[string]any{"job_id": fmt.Sprintf("job-%032x", j), "applied": []string{}, "proposals": []string{}, "probes": []string{}, "labels": []string{}}
			var links []string
			var done []checked
			var rejected []map[string]any
			for i := range 20 {
				r := rec{RecordID: pick(j*20 + i), Heads: []string{fmt.Sprintf("rev-%032x", j*20+i)}}
				for c := range 10 {
					r.Candidates = append(r.Candidates, pick(j*7+i*3+c+1))
				}
				in.Records = append(in.Records, r)
				switch {
				case i < 5:
					links = append(links, fmt.Sprintf("lnk-%026x", j*20+i))
				case i < 8:
					rejected = append(rejected, map[string]any{"index": i, "reason": "the link is already a current link from this record to that one with the same type"})
				default:
					done = append(done, checked{r.RecordID, r.Heads})
				}
			}
			out["links"], out["checked"], out["rejected"], out["served"] = links, done, rejected, in.Records
			inputs := []byte("{}")
			outcome, _ := json.Marshal(out)
			finished := now.Add(-time.Duration(31+j%365) * 24 * time.Hour).UnixNano()
			if _, err := b.Exec(`INSERT INTO droid_jobs (job_id, type, scope, inputs, state, leased_by, lease_count, lease_until, created_at, finished_at, outcome)
				VALUES (?, 'link', NULL, ?, 'done', NULL, 1, NULL, ?, ?, ?)`, fmt.Sprintf("job-%032x", j), string(inputs), finished-int64(time.Hour), finished, string(outcome)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// timedQueue runs the link queue as the server does (queueLinks), timing
// how long its insert holds the signet's lock. maxJobs, when above 0,
// stops the build after that many jobs, as a claim's run does.
func timedQueue(t *testing.T, s *Server, g *signet, maxJobs int) (int, time.Duration) {
	t.Helper()
	var held time.Duration
	q := droid.LinkQueue{ClaimBytes: claimBytes, MaxJobs: maxJobs, Locked: func(fn func() error) error {
		g.mu.Lock()
		defer g.mu.Unlock()
		began := time.Now()
		defer func() { held = time.Since(began) }()
		return fn()
	}}
	n, err := droid.QueueLinks(g.memory, q, s.now())
	if err != nil {
		t.Fatal(err)
	}
	return n, held
}

// statusTimes is signet_status's p50 and p95 over 20 calls.
func statusTimes(t *testing.T, call func()) (time.Duration, time.Duration) {
	t.Helper()
	var times []time.Duration
	for range 20 {
		began := time.Now()
		call()
		times = append(times, time.Since(began))
	}
	slices.Sort(times)
	return times[len(times)/2], times[len(times)*95/100]
}

// TestLinkHistoryTimes prints, for code review M1 (#407), the queue
// insert's hold on the signet lock and signet_status's time on a
// 5,000-record signet with 448 unlinked records, beside 0, 2,000 and 8,000
// earlier link jobs. It runs only when MANDALORE_LINK_TIMING=1.
func TestLinkHistoryTimes(t *testing.T) {
	if os.Getenv("MANDALORE_LINK_TIMING") != "1" {
		t.Skip("set MANDALORE_LINK_TIMING=1 to measure")
	}
	if raceEnabled {
		t.Skip("timed: a plain build only")
	}
	sig := testfixture.NewServerSignet(t, "linkhistory")
	nameBounties(t, sig, "garden")
	ids := seedTimingSignet(t, sig, 5000, 448)
	s, h := servedUnstarted(t, droidConfig(t, sig))
	g := s.signets["/mcp"]
	agent := connect(t, h, "/mcp", writeToken)
	have := 0
	t.Log("| Earlier link jobs | Insert's hold on s.mu (jobs) | signet_status p50 | p95 |")
	t.Log("| ---: | ---: | ---: | ---: |")
	for _, n := range []int{0, 2000, 8000} {
		seedLinkHistory(t, g, have, n-have, ids, s.now())
		have = n
		// No open link job, so the run queues all 448 again.
		if err := g.memory.Batch(func(b *memory.Batch) error {
			_, err := b.Exec("DELETE FROM droid_jobs WHERE type = 'link' AND state = 'queued'")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		jobs, held := timedQueue(t, s, g, 0)
		p50, p95 := statusTimes(t, func() { okResult(t, agent, "signet_status", map[string]any{}) })
		t.Logf("| %d | %v (%d) | %v | %v | load %s", n, held.Round(100*time.Microsecond), jobs, p50.Round(100*time.Microsecond), p95.Round(100*time.Microsecond), loadAverage())
	}
}

// seedTimingSignet saves n records sharing a vocabulary, every one
// carrying "garden", with 2 KiB bodies; all but the first unlinked link
// to the one before. It returns the record IDs.
func seedTimingSignet(t *testing.T, sig testfixture.ServerSignet, records, unlinked int) []string {
	t.Helper()
	m, err := memory.OpenServiceDB(sig.Database, memory.Authorship{DeviceID: sig.DeviceID, Actor: "Example", Harness: "test"}, memory.DBOptions{Via: signetdb.ViaCLI})
	if err != nil {
		t.Fatal(err)
	}
	words := strings.Fields("cedar beds oil spring shed door compost water frost gate pond soil apple pear plum hedge path bench rake hoe seed bulb lawn moss fern ivy rose mint sage thyme basil leek bean pea kale chard onion garlic squash")
	garden := memory.Scope{Kind: "project", ID: "garden"}
	began := time.Now()
	var prev string
	var ids []string
	for i := range records {
		pick := func(k int) string { return words[(i*k+k)%len(words)] }
		w := memory.Write{Kind: "fact", Summary: fmt.Sprintf("Garden note %d: %s %s %s", i, pick(3), pick(7), pick(11)),
			Body:  strings.Repeat(fmt.Sprintf("The garden's %s by the %s, with %s and %s. ", pick(5), pick(13), pick(17), pick(19)), 80)[:2048],
			Basis: "observation", Reason: "Synthetic", Scope: &garden}
		// Records after the first 448 each link to the one before, so
		// exactly 448 have no link either way.
		if i > unlinked {
			w.Links = []memory.LinkWrite{{To: prev, Type: "see-also"}}
		}
		r, err := m.Typed().Remember(w)
		if err != nil {
			t.Fatal(err)
		}
		prev = r.RecordID
		ids = append(ids, prev)
	}
	m.Close()
	t.Logf("seeded %d records in %v", records, time.Since(began))
	return ids

}

// Code review M1 (#407): the link queue builds its jobs with no lock and
// takes the signet's lock only for its insert, and 2,000 finished link
// jobs, about four years of a signet with the live one's backlog, add
// little to that insert or to signet_status, which prompt lookups wait
// behind; on 5,000 records with 100 unlinked. Wall-clock bounds (40 ms
// and 100 ms) failed under machine load (#460), so nothing here is timed
// against a fixed limit: a writer takes the lock while the server's own
// queue run is mid-build, and, measured in turns so that load falls on
// all of them, the insert beside the history holds the lock for less
// than one signet_status call takes with no history, and signet_status
// beside it takes at most twice that, a loose bound. At load 40 they were
// 9 to 10 ms against 42 to 43 ms, and 55 to 62 ms; reading every finished
// job's checked records under the lock made them 96 to 121 ms and 150 to
// 165 ms. The history is seeded in the shape the
// code leaves, which TestFinishedLinkJobInputIsCompacted pins. Timed, so
// a plain build only.
func TestLinkHistoryKeepsTheLockShort(t *testing.T) {
	plainBuildOnly(t)
	const history = 2000
	sig := testfixture.NewServerSignet(t, "linkhistorybound")
	nameBounties(t, sig, "garden")
	ids := seedTimingSignet(t, sig, 5000, 100)
	s, h := servedUnstarted(t, droidConfig(t, sig))
	g := s.signets["/mcp"]
	agent := connect(t, h, "/mcp", writeToken)
	exec := func(query string) {
		t.Helper()
		if err := g.memory.Batch(func(b *memory.Batch) error {
			_, err := b.Exec(query)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	seedLinkHistory(t, g, 0, history, ids, s.now())

	// A prompt lookup in flight holds the server's queue run before its
	// first candidate search; meanwhile the lock must be free for writers.
	var waited, free bool
	s.lookups.Add(1)
	s.yielded = func() {
		if !waited {
			waited = true
			if free = g.mu.TryLock(); free {
				g.mu.Unlock()
			}
			s.lookups.Add(-1)
		}
	}
	jobs, err := g.queueLinks(context.Background(), false)
	s.yielded = nil
	if !waited {
		s.lookups.Add(-1)
	}
	if err != nil || jobs == 0 || !waited || !free {
		t.Fatalf("the queue run: %d jobs, %v; waited for the lookup %v, lock free meanwhile %v", jobs, err, waited, free)
	}

	// In turns, beside the history and with none: the insert's hold for
	// one job (the build stops there; the insert rereads every link job's
	// state as always), and signet_status's median. Each side's best round
	// is compared: load only adds time.
	status := func() { okResult(t, agent, "signet_status", map[string]any{}) }
	statusTimes(t, status)
	var held, p50 [2][]time.Duration
	for round := range 8 {
		k := round % 2 // 0: the history, 1: none
		exec("DELETE FROM droid_jobs WHERE type = 'link' AND state = 'queued'")
		if k == 0 && round > 0 {
			seedLinkHistory(t, g, 0, history, ids, s.now())
		}
		if k == 1 {
			exec("DELETE FROM droid_jobs WHERE type = 'link'")
		}
		n, d := timedQueue(t, s, g, 1)
		if n != 1 {
			t.Fatalf("round %d queued %d jobs, want 1", round, n)
		}
		m, _ := statusTimes(t, status)
		held[k], p50[k] = append(held[k], d), append(p50[k], m)
	}
	hold, busy, idle := slices.Min(held[0]), slices.Min(p50[0]), slices.Min(p50[1])
	t.Logf("load %s; beside %d link jobs the insert held the lock %v (rounds %v; %v beside none); signet_status p50 %v beside them, %v beside none (rounds %v, %v)",
		loadAverage(), history, hold, held[0], slices.Min(held[1]), busy, idle, p50[0], p50[1])
	if hold > idle || busy > 2*idle {
		t.Fatalf("beside %d link jobs the insert held the lock %v and signet_status p50 took %v; want at most %v and %v, one and two signet_status calls with none", history, hold, busy, idle, 2*idle)
	}
}
