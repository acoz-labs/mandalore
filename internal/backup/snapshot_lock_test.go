package backup

import (
	"context"
	crand "crypto/rand"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// TestMeasureSnapshotLock measures how long a snapshot (Start) holds the
// write lock, the complete checkpoint's share of that hold, and the longest
// a writer looping small commits waits while Start runs. Run with
// MANDALORE_MEASURE_SNAPSHOT=1; it prints a table for the PR and the
// history note (#312 PR 1, acceptance 5).
//
// Blobs are random, so nothing compresses. "checkpointed" is the daily
// snapshot's case: the blobs already sit in the main file when Start runs.
// "in WAL" leaves them in the WAL, so Start's own checkpoint copies them.
func TestMeasureSnapshotLock(t *testing.T) {
	if os.Getenv("MANDALORE_MEASURE_SNAPSHOT") == "" {
		t.Skip("set MANDALORE_MEASURE_SNAPSHOT=1 to measure")
	}
	const runs = 5
	var lines []string
	for _, mib := range []int{64, 256} {
		for _, inWAL := range []bool{false, true} {
			var hold, ckpt, wait, start []time.Duration
			var size, wal int64
			var r *rig
			for range runs {
				// "in WAL" needs fresh blobs in the WAL each run; the
				// checkpointed case reuses one signet.
				if r == nil || inWAL {
					r = newRig(t, false)
					putRandomBlobs(t, r.signet, mib)
				}
				if !inWAL {
					// As the server's minutely checkpoint leaves it: the
					// blobs, and the previous run's loop writes, are in the
					// main file.
					for {
						complete, err := r.ship.Checkpoint(ctx)
						if err != nil {
							t.Fatal(err)
						}
						if complete {
							break
						}
					}
				}
				m := measureStart(t, r)
				hold, ckpt, wait, start = append(hold, m.hold), append(ckpt, m.ckpt), append(wait, m.wait), append(start, m.start)
				wal = max(wal, m.wal)
				if info, err := os.Stat(r.path); err == nil {
					size = info.Size()
				}
			}
			where := "checkpointed"
			if inWAL {
				where = "in WAL"
			}
			lines = append(lines, fmt.Sprintf("| %d MiB | %s | %d MiB | %d MiB | %s | %s | %s | %s |", mib, where, size>>20, wal>>20,
				medMax(hold), medMax(ckpt), medMax(wait), medMax(start)))
		}
	}
	t.Logf("\n| Blobs | Blobs were | File | WAL at Start (max) | Lock held | Checkpoint share | Longest writer wait | Start took |\n| --- | --- | --- | --- | --- | --- | --- | --- |\n%s\n(median / max of %d runs)",
		strings.Join(lines, "\n"), runs)
}

type startMeasure struct {
	hold, ckpt, wait, start time.Duration
	wal                     int64 // the WAL's size when Start began
}

// measureStart runs one Start with a writer looping small commits from
// before it until after it, and reports the lock's total hold during
// Start, the checkpoint's share, the writer's longest commit, and Start's
// own duration.
func measureStart(t *testing.T, r *rig) startMeasure {
	t.Helper()
	var mu sync.Mutex
	var m startMeasure
	var ckptAt time.Time
	lockHeld = func(d time.Duration) { mu.Lock(); m.hold += d; mu.Unlock() }
	beforeCheckpoint = func(context.Context) { mu.Lock(); ckptAt = time.Now(); mu.Unlock() }
	afterCheckpoint = func() { mu.Lock(); m.ckpt += time.Since(ckptAt); mu.Unlock() }
	defer func() { lockHeld, beforeCheckpoint, afterCheckpoint = nil, nil, nil }()

	stop := make(chan struct{})
	first := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		actor := "Owner"
		p := signetdb.Provenance{DeviceID: "device-server", Actor: &actor, Harness: "test", Via: signetdb.ViaCLI}
		n := 0
		for {
			began := time.Now()
			_, err := r.signet.Write(ctx, p, func(w *signetdb.Tx) error {
				n++
				id := fmt.Sprintf("loop-%d-%d", time.Now().UnixNano(), n)
				_, err := w.ExecContext(ctx, "INSERT INTO journal_entries (entry_id, kind, summary, write_id) VALUES (?, 'note', 'loop', ?)", id, w.WriteID)
				return err
			})
			if err != nil {
				done <- err
				return
			}
			d := time.Since(began)
			mu.Lock()
			m.wait = max(m.wait, d)
			mu.Unlock()
			if n == 1 {
				close(first)
			}
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
		}
	}()
	<-first
	if info, err := os.Stat(r.path + "-wal"); err == nil {
		m.wal = info.Size()
	}
	began := time.Now()
	if err := r.ship.Start(ctx); err != nil {
		t.Fatal(err)
	}
	m.start = time.Since(began)
	// One more commit after Start, so the loop spans it.
	time.Sleep(5 * time.Millisecond)
	close(stop)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	return m
}

func putRandomBlobs(t *testing.T, s *signetdb.Store, mib int) {
	t.Helper()
	actor := "Owner"
	p := signetdb.Provenance{DeviceID: "device-server", Actor: &actor, Harness: "test", Via: signetdb.ViaCLI}
	for range mib {
		chunk := make([]byte, 1<<20)
		if _, err := crand.Read(chunk); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Write(ctx, p, func(w *signetdb.Tx) error { _, err := w.PutBlob(chunk); return err }); err != nil {
			t.Fatal(err)
		}
	}
}

func medMax(ds []time.Duration) string {
	s := slices.Clone(ds)
	slices.Sort(s)
	return fmt.Sprintf("%s / %s", s[len(s)/2].Round(100*time.Microsecond), s[len(s)-1].Round(100*time.Microsecond))
}
