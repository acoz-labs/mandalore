package memory

import (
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

// seededRegistrations is the number of foundling registrations every
// seeded signet has, at every size: a promotion reads them all, which grows
// with registrations, not records (#301, #320).
const seededRegistrations = 5

// guardOrigin is the external origin two seeded records cite (one visible,
// one withdrawn and restored), so promoting it has the same two candidates
// at every size (#320).
func guardOrigin(reg FoundlingRegistration) *ExternalOrigin {
	return seededOrigin(reg, "notes/guard.md", 0xfeed)
}

func seededOrigin(reg FoundlingRegistration, locator string, hash int) *ExternalOrigin {
	return &ExternalOrigin{FoundlingID: reg.FoundlingID, RegistrationRevisionID: reg.ID, SourceIdentity: reg.Source, SourcePin: reg.Pin,
		RelativeLocator: locator, ContentSHA256: fmt.Sprintf("%064x", hash)}
}

// seededRegistration is the seeded registration origins cite.
func seededRegistration(t testing.TB, s *Service) FoundlingRegistration {
	t.Helper()
	regs, err := s.store.FoundlingRegistrations()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range regs {
		if r.Source.Locator == "synthetic-source-0" {
			return r
		}
	}
	t.Fatal("no seeded registration")
	return FoundlingRegistration{}
}

// seedRecords stores n synthetic records in one write, through the store's
// own inserts, without validating each save against the graph: seeding
// through Remember would take time quadratic in n. The write's derived
// state is refreshed as every write's is. It returns each record's first
// revision.
//
// The signet has every row kind withdraw, restore, move and promotion read
// (#320), and syntheticWrite's fifty scopes are named bounties (#389):
//   - every tenth record is withdrawn, restored and moved;
//   - every tenth record from the fifth is left withdrawn;
//   - every tenth record from the seventh has a second revision;
//   - record 3 is left in a visibility conflict;
//   - every tenth record from the first links to the next, see-also, and
//     record 1 also to records 2 and 3, because (#392);
//   - seededRegistrations foundling registrations, and a fixed six records
//     (1, 2, 4, 6, 8, 9) citing their origins: 1 and 2 cite guardOrigin, 2
//     is withdrawn and restored, 4 and 8 are withdrawn.
func seedRecords(t testing.TB, s *Service, n int) []Revision {
	t.Helper()
	for i := 0; i < 50; i++ {
		nameBounty(t, s, Scope{Kind: "project", ID: fmt.Sprintf("project-%02d", i)})
	}
	for i := 0; i < seededRegistrations; i++ {
		if _, err := s.WriteFoundling(FoundlingWrite{Name: fmt.Sprintf("Synthetic notes %d", i), Description: "Synthetic notes.", Source: FoundlingSource{Kind: "local", Locator: fmt.Sprintf("synthetic-source-%d", i)},
			Pin: SourcePin{Algorithm: "sha256", Value: strings.Repeat("a", 64)}, State: "active", Reason: "Synthetic"}); err != nil {
			t.Fatal(err)
		}
	}
	reg := seededRegistration(t, s)
	origins := map[int]*ExternalOrigin{1: guardOrigin(reg), 2: guardOrigin(reg)}
	for _, i := range []int{4, 6, 8, 9} {
		origins[i] = seededOrigin(reg, fmt.Sprintf("notes/seeded-%d.md", i), i)
	}
	var seeded []Revision
	// One write records one time, as a Batch's writes share one.
	c := *s
	c.at = time.Now().UTC().Format(time.RFC3339Nano)
	err := s.store.withLock(func() error {
		event := func(r Revision, action string, parents ...string) (VisibilityEvent, error) {
			e := VisibilityEvent{Version: 1, ID: NewID("visibility"), RecordID: r.RecordID, Action: action, Observed: []string{r.ID}, Parents: append([]string{}, parents...), Reason: "Synthetic " + action, RecordedAt: c.at, Authorship: s.author}
			return e, s.store.db.putVisibility(e)
		}
		for i := 0; i < n; i++ {
			w := syntheticWrite(i)
			if o := origins[i]; o != nil {
				w.Basis, w.ExternalOrigin = "import", o
			}
			r, src, err := c.prepareRemember(w)
			if err != nil {
				return err
			}
			refs := []string{}
			r.Version, r.VisibilityRefs = 2, &refs
			if err := s.store.db.putSourced(r, src); err != nil {
				return err
			}
			seeded = append(seeded, r)
			head := r
			if i%10 == 7 || i == 8 {
				fix := syntheticWrite(i)
				fix.Body, fix.RecordID, fix.Supersedes = "Synthetic correction", r.RecordID, []string{r.ID}
				next, src, err := c.prepareRemember(fix)
				if err != nil {
					return err
				}
				next.Version, next.VisibilityRefs = 2, &refs
				if err := s.store.db.putSourced(next, src); err != nil {
					return err
				}
				head = next
			}
			switch {
			case i%10 == 0 || i == 2:
				withdraw, err := event(head, "withdraw")
				if err != nil {
					return err
				}
				if _, err := event(head, "restore", withdraw.ID); err != nil {
					return err
				}
				if i == 2 {
					break
				}
				move := RecordMove{Version: 1, ID: NewID("move"), RecordID: r.RecordID, Scope: Scope{Kind: "project", ID: "project-moved"}, Observed: []string{head.ID}, Parents: []string{}, Reason: "Synthetic move", RecordedAt: c.at, Authorship: s.author}
				if err := s.store.db.putMove(move); err != nil {
					return err
				}
			case i%10 == 5 || i == 4 || i == 8:
				if _, err := event(head, "withdraw"); err != nil {
					return err
				}
			case i == 3:
				for k := 0; k < 2; k++ {
					if _, err := event(head, "withdraw"); err != nil {
						return err
					}
				}
			}
		}
		tx, err := s.store.db.writing()
		if err != nil {
			return err
		}
		for i := 1; i+1 < n; i += 10 {
			links := []LinkWrite{{To: seeded[i+1].RecordID, Type: "see-also"}}
			if i == 1 {
				links = append(links, LinkWrite{To: seeded[2].RecordID, Type: "because"}, LinkWrite{To: seeded[3].RecordID, Type: "because"})
			}
			if _, err := putLinks(tx, seeded[i].RecordID, links); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	seedItems(t, s, n/10)
	return seeded
}

// seedItems names ten bounties and stores n attachments (with text) across
// them, so every row kind a write might read is present (#330 PR 2) and
// the named-scope check (#389) reads a label table at both sizes.
func seedItems(t testing.TB, s *Service, n int) {
	t.Helper()
	typed := s.Typed()
	for i := 0; i < min(n, 10); i++ {
		nameBounty(t, s, Scope{Kind: "project", ID: fmt.Sprintf("project-seed-%d", i)})
	}
	for i := 0; i < n; i++ {
		scope := Scope{Kind: "project", ID: fmt.Sprintf("project-seed-%d", i%10)}
		name, mt := fmt.Sprintf("notes/seed-%d.md", i), "text/markdown"
		text := fmt.Sprintf("# Seed %d\nSeeded attachment text %d", i, i)
		if _, err := typed.SaveAttachmentIdempotent(fmt.Sprintf("seed-att-%06d", i), AttachmentWrite{Scope: &scope, Name: &name, MediaType: &mt,
			Content: []byte(text)}, Extracted{Text: &text}); err != nil {
			t.Fatal(err)
		}
	}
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

// TestHistoryWriteTimes prints, at each size MANDALORE_WRITE_SCALING_FULL
// names (for example "1000,5000,10000"), the median of five of each of
// withdraw, restore, move and foundling promotion, the whole-graph check,
// and a save into a record with 200 revisions (#301, #320). Promotion runs
// with 50 records already citing its content hash.
func TestHistoryWriteTimes(t *testing.T) {
	sizes := os.Getenv("MANDALORE_WRITE_SCALING_FULL")
	if sizes == "" {
		t.Skip("set MANDALORE_WRITE_SCALING_FULL to the sizes to measure")
	}
	t.Log("| Write | Records | Median |")
	t.Log("| --- | ---: | ---: |")
	for _, field := range strings.Split(sizes, ",") {
		n, err := strconv.Atoi(field)
		if err != nil {
			t.Fatal(err)
		}
		historyWriteTimes(t, n)
	}
}

func historyWriteTimes(t *testing.T, n int) {
	s := scalingService(t)
	seedRecords(t, s, n)
	timeWrites(t, s, n, 2)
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
		t.Logf("| %s | %d | %.1f ms |", name, n, ms(d[2]))
	}
	long, err := s.Remember(syntheticWrite(n + 11))
	if err != nil {
		t.Fatal(err)
	}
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
	targets := guardTargets(t, s, 5, n+1000, false) // made before the clock starts
	shared := targets[0].origin.ContentSHA256
	for i := range targets {
		targets[i].origin.ContentSHA256 = shared
	}
	for i := 0; i < 50; i++ {
		x := guardTarget{origin: seededOrigin(seededRegistration(t, s), fmt.Sprintf("notes/shared-%d.md", i), 0)}
		x.origin.ContentSHA256 = shared
		if err := historyWrite(s, "promotion", &x); err != nil {
			t.Fatal(err)
		}
	}
	for _, write := range historyWrites {
		timed(write, func(i int) error { return historyWrite(s, write, &targets[i]) })
	}
	timed("whole-graph check (CheckDB)", func(int) error {
		c, err := CheckDB(s.Root())
		if err == nil && !c.OK() {
			err = fmt.Errorf("%+v", c)
		}
		return err
	})
}
