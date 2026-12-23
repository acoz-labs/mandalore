package backup

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"testing"

	"github.com/acoz-labs/mandalore/internal/sqlstore"
	"github.com/acoz-labs/mandalore/internal/sqlstore/locktest"
)

// armedRig is a rig whose shipper checks the signet's files, as the
// server's does once it has armed detection (#451).
func armedRig(t *testing.T) *rig {
	t.Helper()
	r := newRig(t, false)
	if err := r.signet.Files().Arm(ctx); err != nil {
		t.Fatal(err)
	}
	r.guard = true
	r.startShipper()
	return r
}

// hasForeign reports whether a database holds the table another process
// wrote into its own WAL.
func hasForeign(t *testing.T, path string) bool {
	t.Helper()
	db, err := readOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name = 'locktest_foreign'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n > 0
}

// After the shipper's own complete checkpoint the stream is marked, and a
// WAL with new salts is taken as a restart. Another process's WAL put at
// the path then (an SQLite that found the WAL and shared-memory file gone
// and made its own) holds commits the server's database doesn't: the
// shipper must not seal them.
func TestTheShipperKeepsAnotherProcesssWALOut(t *testing.T) {
	for _, guarded := range []bool{true, false} {
		t.Run(fmt.Sprintf("guarded=%v", guarded), func(t *testing.T) {
			var r *rig
			if guarded {
				r = armedRig(t)
			} else {
				r = newRig(t, false) // main's shipper, the control
			}
			for i := range 3 {
				write(t, r.signet, fmt.Sprintf("before %d", i))
			}
			r.poll()
			if ok, err := r.ship.Checkpoint(ctx); err != nil || !ok {
				t.Fatalf("checkpoint: %v %v", ok, err)
			}
			os.Remove(r.path + "-wal")
			os.Remove(r.path + "-shm")
			locktest.Open(t, r.path, "write")
			if _, err := os.Lstat(r.path + "-wal"); err != nil {
				t.Fatalf("the other process left no WAL: %v", err)
			}
			_, err := r.ship.Poll(ctx)
			if !guarded {
				if err != nil {
					t.Fatalf("the control's poll failed: %v", err)
				}
				r.upload()
				out, _, err := restoreLatest(t, r)
				if err != nil {
					t.Fatalf("the control's restore: %v", err)
				}
				if !hasForeign(t, out) {
					t.Fatal("the control didn't seal the other process's commits; the test can't show the guard working")
				}
				return
			}
			if !errors.Is(err, errFilesChanged) {
				t.Fatalf("Poll = %v, want a refusal", err)
			}
			if _, err := r.ship.Checkpoint(ctx); !errors.Is(err, errFilesChanged) {
				t.Fatalf("Checkpoint = %v, want a refusal", err)
			}
			if err := r.ship.Start(ctx); !errors.Is(err, errFilesChanged) {
				t.Fatalf("Start = %v, want a refusal", err)
			}
			if err := r.ship.MarkFailing(ctx, err); err != nil {
				t.Fatal(err)
			}
			if f, failing := r.ship.Failing("local"); !failing || f.Failure.Summary() != "local (database files changed)" {
				t.Fatalf("failing = %v %+v", failing, f)
			}
			r.ship.Upload(ctx)
			out, _, err := restoreLatest(t, r)
			if err != nil {
				t.Fatal(err)
			}
			if hasForeign(t, out) {
				t.Fatal("the restored stream holds the other process's commits")
			}
		})
	}
}

// No refusal across what the shipper and the drill do in normal running.
func TestTheShipperPassesItsOwnFiles(t *testing.T) {
	r := armedRig(t)
	files := r.signet.Files()
	check := func(what string) {
		t.Helper()
		if fs := files.CheckFiles(ctx); len(fs) != 0 {
			t.Fatalf("after %s: %v", what, fs)
		}
	}
	check("Start")
	for round := range 3 {
		for i := range 4 {
			write(t, r.signet, fmt.Sprintf("round %d write %d", round, i))
		}
		r.poll()
		check("Poll")
		if _, err := r.ship.Checkpoint(ctx); err != nil {
			t.Fatal(err)
		}
		check("Checkpoint")
	}
	// A new generation, as the daily snapshot starts one.
	if err := r.ship.Start(ctx); err != nil {
		t.Fatal(err)
	}
	check("a new generation")
	write(t, r.signet, "after the new generation")
	r.poll()
	r.upload()
	if res := Drill(ctx, r.cfg, r.keys, r.state, r.cfg.Destinations[0], "primary", r.path, true, 0); !res.OK {
		t.Fatalf("drill: %+v", res)
	}
	check("a drill")
	if _, _, err := restoreLatest(t, r); err != nil {
		t.Fatal(err)
	}
	check("a restore to a new place")
	write(t, r.signet, "after the restore")
	r.poll()
	check("a poll after it all")
}

// journalSummaries lists a database's journal entries' summaries.
func journalSummaries(t *testing.T, path string) []string {
	t.Helper()
	db, err := readOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query("SELECT summary FROM journal_entries ORDER BY entry_id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

// A database file deleted or moved away under the server leaves the server
// writing to a file a restart can't read at the path: the backup is then the
// only other copy of the saves made since, so it keeps shipping, across a
// checkpoint and the WAL restart after it, with the finding latched (#451
// code review H1).
func TestTheShipperKeepsShippingWhenTheDatabaseFileGoes(t *testing.T) {
	for _, change := range []string{sqlstore.ChangeDeleted, sqlstore.ChangeMoved} {
		t.Run(change, func(t *testing.T) {
			r := armedRig(t)
			var want []string
			save := func(what string) {
				write(t, r.signet, what)
				want = append(want, what)
			}
			for i := range 3 {
				save(fmt.Sprintf("before %d", i))
			}
			r.poll()
			var err error
			if change == sqlstore.ChangeDeleted {
				err = os.Remove(r.path)
			} else {
				err = os.Rename(r.path, r.path+".moved")
			}
			if err != nil {
				t.Fatal(err)
			}
			for i := range 3 {
				save(fmt.Sprintf("after %d", i))
			}
			r.poll()
			gen := r.ship.Generation()
			if ok, err := r.ship.Checkpoint(ctx); err != nil || !ok {
				t.Fatalf("checkpoint after the change: %v %v", ok, err)
			}
			// The next commit restarts the WAL under new salts; the shipper
			// continues the generation only if the database file it holds
			// is as its checkpoint left it.
			for i := range 3 {
				save(fmt.Sprintf("after the checkpoint %d", i))
			}
			if fs := r.signet.Files().CheckFiles(ctx); !slices.Equal(fs, []sqlstore.Finding{{File: sqlstore.FileDatabase, Change: change}}) {
				t.Fatalf("findings = %v", fs)
			}
			save("after the finding latched")
			r.poll()
			// The restart continued the generation: the stamp read the
			// server's own file, as its checkpoint left it.
			if got := r.ship.Generation(); got != gen {
				t.Fatalf("a new generation after the checkpoint: %s, was %s", got, gen)
			}
			r.upload()
			out, _, err := restoreLatest(t, r)
			if err != nil {
				t.Fatal(err)
			}
			if got := journalSummaries(t, out); !slices.Equal(got, want) {
				t.Fatalf("the restore holds %d of %d saves: %q", len(got), len(want), got)
			}
		})
	}
}

// A file put at the database's path: another program that opens it pairs it
// with the server's WAL and shared-memory file, so its commits go into the
// server's WAL. The shipper refuses from the moment it sees the file, and
// goes on refusing once the file is gone again, since frames may have come
// in meanwhile. The control, a shipper that doesn't check the database's
// path, seals the other program's commits (#451 code review round 1's
// self-review).
func TestTheShipperRefusesAnotherFileAtTheDatabasesPath(t *testing.T) {
	for _, guarded := range []bool{true, false} {
		t.Run(fmt.Sprintf("guarded=%v", guarded), func(t *testing.T) {
			var r *rig
			if guarded {
				r = armedRig(t)
			} else {
				r = newRig(t, false) // main's shipper, the control
			}
			for i := range 3 {
				write(t, r.signet, fmt.Sprintf("before %d", i))
			}
			r.poll()
			// An older copy renamed over the path, as a restore by hand might
			// put one, then another program writing it.
			// The copy is the backup's own restore, page for page the
			// database as shipped, so the other program's frames fit the
			// server's database and the control can seal them.
			r.upload()
			older, _, err := restoreLatest(t, r)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(older, r.path); err != nil {
				t.Fatal(err)
			}
			locktest.Open(t, r.path, "write")
			_, err = r.ship.Poll(ctx)
			if !guarded {
				if err != nil {
					t.Fatalf("the control's poll failed: %v", err)
				}
				r.upload()
				out, _, err := restoreLatest(t, r)
				if err != nil {
					t.Fatalf("the control's restore: %v", err)
				}
				if !hasForeign(t, out) {
					t.Fatal("the control didn't seal the other program's commits; the test can't show the guard working")
				}
				return
			}
			if !errors.Is(err, errFilesChanged) {
				t.Fatalf("Poll = %v, want a refusal", err)
			}
			if err := os.Remove(r.path); err != nil {
				t.Fatal(err)
			}
			if _, err := r.ship.Poll(ctx); !errors.Is(err, errFilesChanged) {
				t.Fatalf("Poll once the file is gone again = %v, want a refusal", err)
			}
			r.ship.Upload(ctx)
			out, _, err := restoreLatest(t, r)
			if err != nil {
				t.Fatal(err)
			}
			if hasForeign(t, out) {
				t.Fatal("the restored stream holds the other program's commits")
			}
		})
	}
}
