package backup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/sqlstore/locktest"
)

func TestLockChild(t *testing.T) { locktest.Child(t) }

// stream is one database the rig can back up: the signet, or server.db.
type stream struct {
	src   Source
	write func(t *testing.T, label string)
}

func rigStreams(r *rig) map[string]stream {
	n := 0
	return map[string]stream{
		"signet": {r.source(), func(t *testing.T, label string) { write(t, r.signet, label) }},
		"server": {Source{Stream: "server", Path: filepath.Join(filepath.Dir(r.path), "server.db"), Writer: r.state.DB.Writer},
			func(t *testing.T, label string) {
				t.Helper()
				n++
				if _, err := r.state.DB.Writer.Exec("INSERT INTO jobs_schedule (task, signet_slug, next_run_at) VALUES (?, '', ?)", label, n); err != nil {
					t.Fatal(err)
				}
			}},
	}
}

// Every kind of snapshot leaves the server's shared lock on the database
// in place, as another process sees it (#450): the start snapshot, the
// daily one (a second Start), the new generation a break in continuity
// begins, a snapshot that fails after its read, and the seals, checkpoints
// and uploads between them. Main read the file with os.ReadFile, which
// dropped the lock at the first snapshot. The control at the end drops it
// the same way, in this process, so the probe can't pass by seeing nothing.
func TestSnapshotsKeepTheLock(t *testing.T) {
	for name := range rigStreams(newRig(t, false)) {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, false)
			st := rigStreams(r)[name]
			r.ship.Close() // the rig's own shipper pins the signet
			ship, err := NewShipper(r.cfg, r.keys, r.state, st.src, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { ship.Close() })
			held := func(after string) {
				t.Helper()
				if !locktest.Held(t, st.src.Path) {
					t.Fatalf("the lock is gone after %s", after)
				}
			}
			held("the database was opened (for the signet, after the rig's own start snapshot)")
			if err := ship.Start(ctx); err != nil {
				t.Fatal(err)
			}
			held("the start snapshot")
			st.write(t, "after the start")
			if _, err := ship.Poll(ctx); err != nil {
				t.Fatal(err)
			}
			if ok, err := ship.Checkpoint(ctx); err != nil || !ok {
				t.Fatalf("checkpoint: %v %v", ok, err)
			}
			if err := ship.Upload(ctx); err != nil {
				t.Fatal(err)
			}
			held("a seal, a checkpoint and an upload")
			first := ship.Generation()
			if err := ship.Start(ctx); err != nil || ship.Generation() == first {
				t.Fatalf("the daily snapshot: %v", err)
			}
			held("the daily snapshot")

			// A break: the pin lost, then another connection truncates
			// the WAL under unsealed frames. The next poll starts a new
			// generation.
			st.write(t, "unsealed")
			ship.releasePin()
			raw, err := sql.Open("sqlite", "file:"+st.src.Path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := raw.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
				t.Fatal(err)
			}
			raw.Close()
			st.write(t, "after the break")
			second := ship.Generation()
			if _, err := ship.Poll(ctx); err != nil || ship.Generation() == second {
				t.Fatalf("no new generation after a break: %v", err)
			}
			held("the new generation's snapshot")

			// A read cancelled partway (a shutdown) fails the snapshot,
			// spools nothing and keeps the generation.
			spooled := func() int {
				t.Helper()
				n := 0
				err := filepath.WalkDir(r.cfg.SpoolDir, func(_ string, d os.DirEntry, err error) error {
					if err == nil && !d.IsDir() {
						n++
					}
					return err
				})
				if err != nil {
					t.Fatal(err)
				}
				return n
			}
			before, objects := ship.Generation(), spooled()
			cancelled, cancel := context.WithCancel(ctx)
			afterSnapshotLock = cancel
			err = ship.Start(cancelled)
			afterSnapshotLock = nil
			if err == nil || ship.Generation() != before || spooled() != objects {
				t.Fatalf("a cancelled read: %v, generation kept %v, %d objects spooled", err, ship.Generation() == before, spooled()-objects)
			}
			held("a snapshot cancelled during its read")

			spoolWrite = func(string, []byte, os.FileMode) error { return errors.New("disk full") }
			err = ship.Start(ctx)
			spoolWrite = writeSynced
			if err == nil {
				t.Fatal("a failing spool didn't fail the snapshot")
			}
			held("a snapshot that failed after its read")

			if _, err := os.ReadFile(st.src.Path); err != nil {
				t.Fatal(err)
			}
			if locktest.Held(t, st.src.Path) {
				t.Fatal("the control: the probe still sees a lock this process dropped")
			}
		})
	}
}

// The snapshot is the database file, byte for byte, as it stood under the
// write lock, for both kinds of stream. (TestSnapshotCopyIsSafeOutsideTheLock
// adds writes and checkpoints during the read, for a signet.)
func TestSnapshotIsTheFile(t *testing.T) {
	for name := range rigStreams(newRig(t, false)) {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, false)
			st := rigStreams(r)[name]
			if name == "signet" {
				putRandomBlobs(t, r.signet, 2)
			}
			for i := range 20 {
				st.write(t, fmt.Sprintf("before %d %s", i, strings.Repeat("x", 2000)))
			}
			r.ship.Close() // the rig's own shipper pins the signet
			ship, err := NewShipper(r.cfg, r.keys, r.state, st.src, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { ship.Close() })
			snapshotIsTheFile(t, r, ship, st.src)
		})
	}
}

func snapshotIsTheFile(t *testing.T, r *rig, ship *Shipper, src Source) {
	t.Helper()
	var underLock [32]byte
	var size int
	afterCheckpoint = func() {
		data, err := os.ReadFile(src.Path)
		if err != nil {
			t.Error(err)
		}
		underLock, size = sha256.Sum256(data), len(data)
	}
	t.Cleanup(func() { afterCheckpoint = nil })
	if err := ship.Start(ctx); err != nil {
		t.Fatal(err)
	}
	afterCheckpoint = nil
	name := ObjectName(src.Stream, ship.Generation(), 0)
	raw, err := os.ReadFile(filepath.Join(r.cfg.SpoolDir, filepath.FromSlash(name)))
	if err != nil {
		t.Fatal(err)
	}
	_, payload, _, err := open(name, raw, r.keys.Identities, r.keys.Verify)
	if err != nil {
		t.Fatal(err)
	}
	if size == 0 || len(payload) != size || sha256.Sum256(payload) != underLock {
		t.Fatalf("the snapshot (%d bytes) differs from the file under the lock (%d bytes)", len(payload), size)
	}
	t.Logf("%s: %d bytes, identical", src.Stream, size)
}

// A run past 1 GiB, where SQLite reserves the page holding its lock bytes:
// the page table returns zeros for it without reading the file. It also
// times the page read against main's file read, for the PR (#450). Set
// MANDALORE_SNAPSHOT_LARGE=1 to run it; it writes about 1.1 GiB.
func TestSnapshotPastOneGiBIsTheFile(t *testing.T) {
	if os.Getenv("MANDALORE_SNAPSHOT_LARGE") == "" {
		t.Skip("set MANDALORE_SNAPSHOT_LARGE=1 to run")
	}
	r := newRig(t, false)
	putRandomBlobs(t, r.signet, 1100)
	snapshotIsTheFile(t, r, r.ship, r.source())

	var pages, file []time.Duration
	var size int
	var peak uint64
	for range 3 {
		runtime.GC()
		var base runtime.MemStats
		runtime.ReadMemStats(&base)
		stop, sampled := make(chan struct{}), make(chan uint64)
		go func() {
			var m runtime.MemStats
			var most uint64
			for {
				runtime.ReadMemStats(&m)
				most = max(most, m.HeapInuse-min(m.HeapInuse, base.HeapInuse))
				select {
				case <-stop:
					sampled <- most
					return
				case <-time.After(5 * time.Millisecond):
				}
			}
		}()
		began := time.Now()
		data, err := snapshotPages(ctx, r.ship.pin, 0)
		pages = append(pages, time.Since(began))
		close(stop)
		peak = max(peak, <-sampled)
		if err != nil {
			t.Fatal(err)
		}
		size = len(data)
	}
	for range 3 { // main's read, last: it drops this process's locks
		began := time.Now()
		if _, err := os.ReadFile(r.path); err != nil {
			t.Fatal(err)
		}
		file = append(file, time.Since(began))
	}
	gib := float64(size) / (1 << 30)
	perGiB := func(ds []time.Duration) string {
		s := slices.Clone(ds)
		slices.Sort(s)
		return fmt.Sprintf("%.2f s/GiB (median of 3; max %.2f)", s[1].Seconds()/gib, s[2].Seconds()/gib)
	}
	t.Logf("%.2f GiB: page read %s, file read %s; the page read's heap peaked %.2f GiB above its base", gib, perGiB(pages), perGiB(file), float64(peak)/(1<<30))
}

// The page table hands its pages over in order: the snapshot's ORDER BY
// needs no sort of the whole database in a temporary table.
func TestSnapshotPagesNeedNoSort(t *testing.T) {
	r := newRig(t, false)
	rows, err := r.ship.pin.QueryContext(ctx, "EXPLAIN QUERY PLAN SELECT pgno, data FROM sqlite_dbpage('main') ORDER BY pgno")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if len(plan) == 0 || strings.Contains(strings.Join(plan, "\n"), "TEMP B-TREE") {
		t.Fatalf("the page read sorts: %q", plan)
	}
}

// The read refuses a database whose page size isn't the WAL's, rather than
// ship a snapshot the segments can't replay onto.
func TestSnapshotRefusesAnotherPageSize(t *testing.T) {
	r := newRig(t, false)
	if _, err := snapshotPages(ctx, r.ship.pin, 8192); err == nil || !strings.Contains(err.Error(), "the WAL's 8192") {
		t.Fatalf("a page size other than the WAL's: %v", err)
	}
	data, err := snapshotPages(ctx, r.ship.pin, 0)
	if err != nil || len(data) == 0 || len(data)%4096 != 0 {
		t.Fatalf("the same read with no WAL to match: %d bytes, %v", len(data), err)
	}
}

// fakePages is a page table that returns the given pages in order.
type fakePages struct {
	pgnos []int64
	pages [][]byte
	i     int
}

func (f *fakePages) Next() bool { f.i++; return f.i <= len(f.pgnos) }
func (f *fakePages) Err() error { return nil }
func (f *fakePages) Scan(dest ...any) error {
	*dest[0].(*int64) = f.pgnos[f.i-1]
	*dest[1].(*sql.RawBytes) = f.pages[f.i-1]
	return nil
}

// Every shape other than pages 1 to page_count, each page_size long, is
// refused rather than shipped as a short or misplaced snapshot.
func TestReadPagesRefusesAnythingButEveryPageInOrder(t *testing.T) {
	page := make([]byte, 512)
	cases := map[string]struct {
		pgnos []int64
		pages [][]byte
		want  string
	}{
		"a gap":          {[]int64{1, 3}, [][]byte{page, page}, "page 3 of 512 bytes where page 2"},
		"out of order":   {[]int64{2, 1}, [][]byte{page, page}, "page 2 of 512 bytes where page 1"},
		"a short page":   {[]int64{1, 2}, [][]byte{page, page[:100]}, "page 2 of 100 bytes"},
		"too few pages":  {[]int64{1}, [][]byte{page}, "1 pages read of 2"},
		"too many pages": {[]int64{1, 2, 3}, [][]byte{page, page, page}, "3 pages read of 2"},
	}
	for name, c := range cases {
		if _, err := readPages(&fakePages{pgnos: c.pgnos, pages: c.pages}, 2, 512); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	data, err := readPages(&fakePages{pgnos: []int64{1, 2}, pages: [][]byte{page, page}}, 2, 512)
	if err != nil || len(data) != 1024 {
		t.Fatalf("two whole pages: %d bytes, %v", len(data), err)
	}
}
