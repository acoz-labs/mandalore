package memory

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// syntheticWrite is the i-th synthetic one-line fact, spread over 50
// synthetic project scopes (#301).
func syntheticWrite(i int) Write {
	return Write{Kind: "fact", Summary: fmt.Sprintf("Synthetic fact %d", i), Body: fmt.Sprintf("Synthetic body %d about topic %d", i, i%97),
		Basis: "observation", Reason: "Synthetic scaling probe", Scope: &Scope{Kind: "project", ID: fmt.Sprintf("project-%02d", i%50)}}
}

// seedRecords stores n synthetic records in one write, through the store's
// own inserts, without validating each save against the graph: seeding
// through Remember would take time quadratic in n. Every tenth record is
// withdrawn, restored and moved, so the signet has visibility events and
// moves throughout. The write's derived state is refreshed as every
// write's is. It returns the seeded revisions.
func seedRecords(t testing.TB, s *Service, n int) []Revision {
	t.Helper()
	var seeded []Revision
	// One write records one time, as a Batch's writes share one.
	c := *s
	c.at = time.Now().UTC().Format(time.RFC3339Nano)
	err := s.store.withLock(func() error {
		for i := 0; i < n; i++ {
			r, src, err := c.prepareRemember(syntheticWrite(i))
			if err != nil {
				return err
			}
			refs := []string{}
			r.Version, r.VisibilityRefs = 2, &refs
			if err := s.store.db.putSourced(r, src); err != nil {
				return err
			}
			seeded = append(seeded, r)
			if i%10 != 0 {
				continue
			}
			withdraw := VisibilityEvent{Version: 1, ID: NewID("visibility"), RecordID: r.RecordID, Action: "withdraw", Observed: []string{r.ID}, Parents: []string{}, Reason: "Synthetic withdrawal", RecordedAt: c.at, Authorship: s.author}
			restore := VisibilityEvent{Version: 1, ID: NewID("visibility"), RecordID: r.RecordID, Action: "restore", Observed: []string{r.ID}, Parents: []string{withdraw.ID}, Reason: "Synthetic restore", RecordedAt: c.at, Authorship: s.author}
			move := RecordMove{Version: 1, ID: NewID("move"), RecordID: r.RecordID, Scope: Scope{Kind: "project", ID: "project-moved"}, Observed: []string{r.ID}, Parents: []string{}, Reason: "Synthetic move", RecordedAt: c.at, Authorship: s.author}
			for _, put := range []func() error{
				func() error { return s.store.db.putVisibility(withdraw) },
				func() error { return s.store.db.putVisibility(restore) },
				func() error { return s.store.db.putMove(move) },
			} {
				if err := put(); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return seeded
}

// scalingService is a SQLite signet opened as the server opens it: MCP
// writes and a sole writer's read cache.
func scalingService(t testing.TB) *Service {
	t.Helper()
	path := filepath.Join(t.TempDir(), "signet.db")
	created, err := CreateDB(path, CreateDBInput{Name: "Example", DeviceID: "device-laptop", DeviceLabel: "Laptop"})
	if err != nil {
		t.Fatal(err)
	}
	created.Close()
	s, err := OpenServiceDB(path, Authorship{DeviceID: "device-laptop", Actor: "Example", Harness: "test"}, DBOptions{Via: signetdb.ViaMCP})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	s.CacheReads()
	return s
}

type writeTimes struct{ mean, p95, read time.Duration }

// timeWrites saves k new records as the server does, each with a fresh
// request key, and times each save and the first recall after it.
func timeWrites(t testing.TB, s *Service, from, k int) writeTimes {
	t.Helper()
	var saves, reads []time.Duration
	scope := Scope{Kind: "project", ID: "project-07"}
	for i := 0; i < k; i++ {
		start := time.Now()
		if _, err := s.RememberIdempotent(NewID("request"), syntheticWrite(from+i)); err != nil {
			t.Fatal(err)
		}
		saves = append(saves, time.Since(start))
		start = time.Now()
		if _, err := s.Recall("synthetic topic", &scope, 10, 8192); err != nil {
			t.Fatal(err)
		}
		reads = append(reads, time.Since(start))
	}
	return writeTimes{mean: mean(saves), p95: p95(saves), read: mean(reads)}
}

func mean(d []time.Duration) time.Duration {
	var sum time.Duration
	for _, v := range d {
		sum += v
	}
	return sum / time.Duration(len(d))
}

func p95(d []time.Duration) time.Duration {
	s := append([]time.Duration{}, d...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return s[(len(s)*95+99)/100-1]
}

// TestWriteScalingTable prints the per-write cost at several signet sizes
// for the PR (#301). It runs only when MANDALORE_WRITE_SCALING names the
// sizes, for example "0,1000,2500,5000,10000".
func TestWriteScalingTable(t *testing.T) {
	sizes := os.Getenv("MANDALORE_WRITE_SCALING")
	if sizes == "" {
		t.Skip("set MANDALORE_WRITE_SCALING to the sizes to measure")
	}
	const k = 20
	t.Log("| Records | Save mean | Save p95 | First recall after a save |")
	t.Log("| ---: | ---: | ---: | ---: |")
	for _, field := range strings.Split(sizes, ",") {
		n, err := strconv.Atoi(field)
		if err != nil {
			t.Fatal(err)
		}
		s := scalingService(t)
		seedRecords(t, s, n)
		timeWrites(t, s, n, 2) // warm the cache and the connections
		w := timeWrites(t, s, n+2, k)
		t.Logf("| %d | %.1f ms | %.1f ms | %.1f ms |", n, ms(w.mean), ms(w.p95), ms(w.read))
	}
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

// TestWholeGraphWriteTimes prints, at the size MANDALORE_WRITE_SCALING_FULL
// names (for example 10000), the median of five of each write that still
// validates the whole graph, the whole-graph check, and a save into a record
// with 200 revisions (#301).
func TestWholeGraphWriteTimes(t *testing.T) {
	n, err := strconv.Atoi(os.Getenv("MANDALORE_WRITE_SCALING_FULL"))
	if err != nil {
		t.Skip("set MANDALORE_WRITE_SCALING_FULL to the size to measure")
	}
	s := scalingService(t)
	seedRecords(t, s, n)
	timeWrites(t, s, n, 2)
	next := n + 10
	fresh := func() Revision {
		t.Helper()
		next++
		r, err := s.Remember(syntheticWrite(next))
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	timed := func(name string, fn func(i int) error) {
		t.Helper()
		var d []time.Duration
		for i := 0; i < 5; i++ {
			start := time.Now()
			if err := fn(i); err != nil {
				t.Fatal(name, err)
			}
			d = append(d, time.Since(start))
		}
		sort.Slice(d, func(a, b int) bool { return d[a] < d[b] })
		t.Logf("| %s | %.1f ms |", name, ms(d[2]))
	}
	long := fresh()
	for i := 0; i < 199; i++ {
		w := syntheticWrite(n + 11)
		w.Body, w.RecordID, w.Supersedes = fmt.Sprintf("Synthetic correction %d", i), long.RecordID, []string{long.ID}
		if long, err = s.Remember(w); err != nil {
			t.Fatal(err)
		}
	}
	timed("save into a record with 200+ revisions", func(i int) error {
		w := syntheticWrite(n + 11)
		w.Body, w.RecordID, w.Supersedes = fmt.Sprintf("Synthetic correction %d", 200+i), long.RecordID, []string{long.ID}
		var err error
		long, err = s.RememberIdempotent(NewID("request"), w)
		return err
	})
	var targets []Revision // made before the clock starts
	for i := 0; i < 10; i++ {
		targets = append(targets, fresh())
	}
	timed("withdraw", func(i int) error {
		r := targets[i]
		_, err := s.ChangeVisibility(context.Background(), "withdraw", VisibilityWrite{RecordID: r.RecordID, ContentHeads: []string{r.ID}, VisibilityHeads: []string{}, Reason: "Synthetic"})
		return err
	})
	timed("move", func(i int) error {
		r := targets[5+i]
		_, err := s.Move(MoveWrite{RecordID: r.RecordID, Scope: Scope{Kind: "project", ID: "project-elsewhere"}, ContentHeads: []string{r.ID}, MoveHeads: []string{}, Reason: "Synthetic"})
		return err
	})
	reg, err := s.WriteFoundling(FoundlingWrite{Name: "Notes", Description: "Synthetic notes.", Source: FoundlingSource{Kind: "local", Locator: "notes-folder"}, Pin: SourcePin{Algorithm: "sha256", Value: strings.Repeat("a", 64)}, State: "active", Reason: "Synthetic"})
	if err != nil {
		t.Fatal(err)
	}
	timed("foundling promotion", func(i int) error {
		origin := &ExternalOrigin{FoundlingID: reg.FoundlingID, RegistrationRevisionID: reg.ID, SourceIdentity: reg.Source, SourcePin: reg.Pin, RelativeLocator: fmt.Sprintf("notes/%d.md", i), ContentSHA256: strings.Repeat("b", 64)}
		_, err := s.RememberFromFoundling(Write{Kind: "fact", Summary: "Synthetic promoted fact", Body: "Synthetic.", Basis: "import", Reason: "Synthetic", ExternalOrigin: origin}, func() error { return nil })
		return err
	})
	timed("whole-graph check (CheckDB)", func(int) error {
		c, err := CheckDB(s.Root())
		if err == nil && !c.OK() {
			err = fmt.Errorf("%+v", c)
		}
		return err
	})
}
