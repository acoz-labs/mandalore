package server

import (
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// linkBacklog is the unlinked records the queue runs over in these tests.
const linkBacklog = 100

// The tests' thresholds, low enough that a short run passes them many
// times. Without a backup it must be above the 1,000 frames at which a
// save's own checkpoint runs, so that checkpoint can make room. With one,
// the backup loop checkpoints at every save once the file passes 4 MiB,
// which it never shrinks back from, so a lower one works.
const (
	testLinkWALFrames       = 1200
	testLinkWALFramesBackup = 300
)

// walSalt reads the WAL header's salts, which change at every restart.
func walSalt(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path + "-wal")
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b := make([]byte, 8)
	if _, err := f.ReadAt(b, 16); err != nil {
		return ""
	}
	return string(b)
}

// saveVaried saves a record whose words vary, so the queue's candidate
// searches find some records and not others, as on a real signet.
func saveVaried(t *testing.T, g *signet, r *rand.Rand, i int) {
	t.Helper()
	words := []string{"garden", "harbour", "lantern", "meadow", "orchard", "quarry", "river", "summit", "thicket", "valley", "willow", "beacon", "canyon", "delta", "estuary", "fjord", "glacier", "heath"}
	var body []string
	for range 40 + r.Intn(200) {
		body = append(body, fmt.Sprintf("%s%d", words[r.Intn(len(words))], r.Intn(400)))
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, err := g.memory.Remember(memory.Write{Kind: "fact", Summary: fmt.Sprintf("Synthetic note %d about %s", i, body[0]), Body: strings.Join(body, " "), Basis: "user-direction", Reason: "Synthetic"}); err != nil {
		t.Fatal(err)
	}
}

// queueRun is what one start-time link queue run under saves did.
type queueRun struct {
	saves, restarts int
	peak            int64 // most frames in use seen after a save
	ends            [3]int64
	shipComplete    int64 // complete checkpoints the backup loop ran
}

func (r queueRun) waits() int64 { return r.ends[walRestarted] + r.ends[walIdle] + r.ends[walCapped] }

// queueUnderSaves starts a server on a signet with linkBacklog unlinked
// records and saves as fast as it can until the start-time droid upkeep,
// which runs the link queue over them, has finished. With wait false the
// queue's threshold is out of reach, as if the wait weren't there.
func queueUnderSaves(t *testing.T, withBackup, wait bool) queueRun {
	t.Helper()
	c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
	if withBackup {
		c.Backup = backupConfig(t, filepath.Join(t.TempDir(), "backup"))
		if err := os.Mkdir(c.Backup.Destinations[0].Path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	s, err := newServer(c, &syncBuffer{}, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	g := s.signets["/mcp"]
	r := rand.New(rand.NewSource(446))
	for i := range linkBacklog {
		saveVaried(t, g, r, i)
	}
	db := c.Signets[0].Database
	var run queueRun
	var ends [3]atomic.Int64
	var complete atomic.Int64
	// Set before the server starts and restored after it stops (cleanups
	// run last in, first out), so its goroutines never race them.
	linkWALFrames = testLinkWALFrames
	if withBackup {
		linkWALFrames = testLinkWALFramesBackup
	}
	if !wait {
		linkWALFrames = math.MaxInt64
	}
	afterWALWait = func(e walWaitEnd) { ends[e].Add(1) }
	afterShipCheckpoint = func(path string, ok bool) {
		if ok && path == db {
			complete.Add(1)
		}
	}
	t.Cleanup(func() { linkWALFrames, afterWALWait, afterShipCheckpoint = 2048, nil, nil })
	startUntilCleanup(t, bg, s)
	salt := walSalt(t, db)
	done := func() bool {
		var n int
		return s.upkeep.DB.Reader.QueryRow("SELECT count(*) FROM health WHERE check_name = 'droid'").Scan(&n) == nil && n > 0
	}
	deadline := time.Now().Add(2 * time.Minute)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatal("the start-time link queue run didn't finish in 2 minutes")
		}
		saveRecord(t, g, 100000+run.saves)
		run.saves++
		run.peak = max(run.peak, sqlstore.FramesInUse(db))
		if now := walSalt(t, db); now != salt {
			run.restarts, salt = run.restarts+1, now
		}
	}
	for i := range ends {
		run.ends[i] = ends[i].Load()
	}
	run.shipComplete = complete.Load()
	return run
}

// The link queue waits between records for a checkpoint to make room in
// the WAL. Without a backup that is a save's own checkpoint. The design
// guarantees the waits end with a restart while saves go on, and that the
// WAL stays near the threshold; so the test asserts the waits mostly end
// that way and, against the same run with the wait removed, a peak several
// times lower, not an absolute size a loaded machine could pass.
func TestLinkQueueWaitsForACheckpoint(t *testing.T) {
	plainBuildOnly(t)
	without := queueUnderSaves(t, false, false)
	with := queueUnderSaves(t, false, true)
	t.Logf("without the wait: %d saves, most frames in use %d, %d restarts; with it: %d saves, most %d, %d restarts, waits %v (restarted, idle, capped)",
		without.saves, without.peak, without.restarts, with.saves, with.peak, with.restarts, with.ends)
	if without.peak < 4*testLinkWALFrames {
		t.Fatalf("without the wait the WAL reached only %d frames in use: the run doesn't test the wait", without.peak)
	}
	if with.waits() == 0 || with.ends[walRestarted]*2 <= with.waits() {
		t.Errorf("waits ended %v (restarted, idle, capped); want most ended by a restart", with.ends)
	}
	if with.peak*3 > without.peak {
		t.Errorf("most frames in use %d with the wait, %d without; want under a third", with.peak, without.peak)
	}
}

// With a backup only the shipper checkpoints, and the queue's wait is
// what lets the shipper's checkpoints restart the WAL while the queue
// runs. The writer never checkpoints itself (wal_autocheckpoint 0) and the
// queue has no checkpoint of its own, so every restart must follow a
// complete checkpoint by the backup loop, counted here by source. A wait
// that read the file's size, which never falls with a backup, would never
// end with a restart and fails the waits' check.
func TestLinkQueueWaitsForTheShipper(t *testing.T) {
	plainBuildOnly(t)
	run := queueUnderSaves(t, true, true)
	t.Logf("%d saves, most frames in use %d, %d restarts, %d complete shipper checkpoints, waits %v (restarted, idle, capped)",
		run.saves, run.peak, run.restarts, run.shipComplete, run.ends)
	if run.waits() == 0 || run.ends[walRestarted]*2 <= run.waits() {
		t.Errorf("waits ended %v (restarted, idle, capped); want most ended by a restart", run.ends)
	}
	if run.restarts == 0 || int64(run.restarts) > run.shipComplete {
		t.Errorf("%d restarts and %d complete shipper checkpoints; every restart must follow one", run.restarts, run.shipComplete)
	}
}

// With the WAL over the threshold and nothing committing, a queue run
// waits once, until nothing has grown for linkWALIdle, and then reads the
// rest of its records without waiting again: a complete checkpoint
// restarts the WAL only at the next write, so another wait would only pay
// linkWALIdle per record. A claim's run, which builds one job, never waits.
func TestLinkQueueWaitsOnlyWhileSomethingCommits(t *testing.T) {
	c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
	s, err := newServer(c, &syncBuffer{}, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	g := s.signets["/mcp"]
	r := rand.New(rand.NewSource(446))
	for i := range 30 {
		saveVaried(t, g, r, i)
	}
	if sqlstore.FramesInUse(c.Signets[0].Database) < 2 {
		t.Fatal("the WAL holds no frames: the test needs it over the threshold")
	}
	var waits atomic.Int64
	linkWALFrames, afterWALWait = 1, func(walWaitEnd) { waits.Add(1) }
	t.Cleanup(func() { linkWALFrames, afterWALWait = 2048, nil })
	if _, err := g.queueLinks(bg, true); err != nil {
		t.Fatal(err)
	}
	if n := waits.Load(); n != 0 {
		t.Fatalf("a claim's run waited %d times", n)
	}
	began := time.Now()
	if _, err := g.queueLinks(bg, false); err != nil {
		t.Fatal(err)
	}
	if n := waits.Load(); n != 1 {
		t.Fatalf("a run with nothing committing waited %d times in %s; want once", n, time.Since(began))
	}
}
