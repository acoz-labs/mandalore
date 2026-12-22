package backup

import (
	"compress/gzip"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/signetdb/signettest"
)

// stepSixTodos turns the rig's latest signet at path into one at schema
// step 6, which still holds to-dos: step 7 drops them (#366).
func stepSixTodos(t *testing.T, path string) {
	t.Helper()
	signettest.RollBack(t, path, 6)
}

// rawWrite saves a journal entry and, given a title, a to-do, as a build
// at schema 6 would, through raw.
func rawWrite(t *testing.T, raw *sql.DB, n int, todo string) {
	t.Helper()
	wid, id := fmt.Sprintf("wr-old-%d", n), fmt.Sprintf("old-%d", n)
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{"INSERT INTO writes (write_id, at, device_id, actor, harness, via) VALUES (?, ?, 'device-server', 'Owner', 'test', 'cli')", []any{wid, time.Now().UnixNano()}},
		{"INSERT INTO journal_entries (entry_id, kind, summary, write_id) VALUES (?, 'note', 'before the upgrade', ?)", []any{id, wid}},
		{"INSERT INTO item_ids (id, type) VALUES (?, 'journal')", []any{id}},
	} {
		if _, err := raw.Exec(q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	if todo == "" {
		return
	}
	if _, err := raw.Exec("INSERT INTO scopes (scope, kind, id, created_write) SELECT 'project:orchard', 'project', 'orchard', ? WHERE NOT EXISTS (SELECT 1 FROM scopes WHERE scope = 'project:orchard')", wid); err != nil {
		t.Fatal(err)
	}
	tid := "todo-" + id
	if _, err := raw.Exec("INSERT INTO todos (todo_id, scope, created_write) VALUES (?, 'project:orchard', ?)", tid, wid); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("INSERT INTO todo_versions (version_id, todo_id, title, state, position, write_id) VALUES (?, ?, ?, 'open', 'i', ?)", "tv-"+id, tid, todo, wid); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("INSERT INTO item_ids (id, type) VALUES (?, 'todo')", tid); err != nil {
		t.Fatal(err)
	}
}

// A backup shipped at schema 6 with to-dos, then the live signet upgraded
// through step 7 by a server's writable open (#366 plan, Proof 6): until
// the server ships again, the drill restores the step 6 point and fails,
// because its database check opens the copy read-only and a read-only open
// refuses an older schema. The shipper the server then starts begins a
// new generation from a snapshot at step 7; after its first poll and
// upload, with no new write, the drill passes, and it keeps passing.
func TestDrillAcrossTheTodoDrop(t *testing.T) {
	r := newRig(t, false)
	write(t, r.signet, "at the latest schema")
	r.poll()
	r.upload()
	r.ship.Close()
	r.signet.Close()
	stepSixTodos(t, r.path)
	raw, err := sql.Open("sqlite", "file:"+r.path+"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=wal_autocheckpoint(0)")
	if err != nil {
		t.Fatal(err)
	}
	// A build at schema 6 keeps writing and shipping.
	if r.ship, err = NewShipper(r.cfg, r.keys, r.state, Source{Stream: "primary", Path: r.path, Writer: raw, Newest: newest}, nil); err != nil {
		t.Fatal(err)
	}
	if err := r.ship.Start(ctx); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		rawWrite(t, raw, i, []string{"Net the cherries", "", "Oil the beds"}[i])
	}
	r.poll()
	if ok, err := r.ship.Checkpoint(ctx); err != nil || !ok {
		t.Fatalf("checkpoint: %v %v", ok, err)
	}
	r.poll()
	r.upload()
	r.ship.Close()
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	// The new build opens the signet: steps 7 and 8 run.
	if r.signet, err = signetdb.Open(ctx, r.path, signetdb.Options{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.signet.Close() })
	var tables int
	if err := r.signet.Reader().QueryRow("SELECT count(*) FROM sqlite_schema WHERE name IN ('todos', 'todo_versions')").Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("the to-do tables after the upgrade: %d %v", tables, err)
	}
	res := Drill(ctx, r.cfg, r.keys, r.state, r.cfg.Destinations[0], "primary", r.path, true, 0)
	if res.OK || !strings.Contains(res.Error, "signet schema 6") || res.Point.WriteID != "wr-old-2" {
		t.Fatalf("drill before the first upload after the upgrade: %+v", res)
	}
	old := res.Point.Generation

	r.startShipper()
	r.poll()
	r.upload()
	res = Drill(ctx, r.cfg, r.keys, r.state, r.cfg.Destinations[0], "primary", r.path, true, 0)
	if !res.OK || res.Error != "" || res.Point.Generation == old {
		t.Fatalf("drill after the first upload: %+v", res)
	}
	write(t, r.signet, "after the upgrade")
	r.poll()
	r.upload()
	if res = Drill(ctx, r.cfg, r.keys, r.state, r.cfg.Destinations[0], "primary", r.path, true, 0); !res.OK {
		t.Fatalf("drill after a later write: %+v", res)
	}
}

// A backup a 3.8 build shipped of a signet with pucks (the 3.8.0 canvas
// fixture, schema 12) restores with 4.0's restore, and the restored signet
// upgrades at its first open, converting every puck, and checks clean
// (#441, ruling round 2).
func TestA3xBackupRestoresAndConverts(t *testing.T) {
	r := newRig(t, false)
	r.ship.Close()
	r.signet.Close()
	gz, err := os.Open("../signetdb/testdata/v3.8.0-pucks/signet.db.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	zr, err := gzip.NewReader(gz)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Remove(r.path + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(r.path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	// A 3.8 build serves and ships it: its own stream state.
	raw, err := sql.Open("sqlite", "file:"+r.path+"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=wal_autocheckpoint(0)")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var pucks int
	if err := raw.QueryRow("SELECT count(*) FROM pucks").Scan(&pucks); err != nil || pucks == 0 {
		t.Fatalf("the fixture holds %d pucks (%v)", pucks, err)
	}
	state, err := serverdb.Create(ctx, filepath.Join(t.TempDir(), "server.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	if r.ship, err = NewShipper(r.cfg, r.keys, state, Source{Stream: "primary", Path: r.path, Writer: raw, Newest: newest}, nil); err != nil {
		t.Fatal(err)
	}
	if err := r.ship.Start(ctx); err != nil {
		t.Fatal(err)
	}
	r.poll()
	r.upload()
	r.ship.Close()

	out, _, err := restoreLatest(t, r)
	if err != nil {
		t.Fatalf("restoring the 3.8 backup: %v", err)
	}
	var version int
	check, err := sql.Open("sqlite", "file:"+out+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	err = check.QueryRow("PRAGMA user_version").Scan(&version)
	check.Close()
	if err != nil || version != signetdb.RemoveCanvasStep-1 {
		t.Fatalf("the restored signet is at schema %d (%v)", version, err)
	}
	s, err := signetdb.Open(ctx, out, signetdb.Options{})
	if err != nil {
		t.Fatalf("opening the restored 3.8 signet: %v", err)
	}
	defer s.Close()
	var entries, tables int
	if err := s.Reader().QueryRow("SELECT count(*) FROM journal_entries WHERE kind = 'canvas_removed'").Scan(&entries); err != nil || entries != pucks {
		t.Fatalf("%d journal entries for %d pucks (%v)", entries, pucks, err)
	}
	if err := s.Reader().QueryRow("SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name IN ('pucks', 'board_elements')").Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("%d canvas tables remain (%v)", tables, err)
	}
	s.Close()
	if c, err := memory.CheckDB(out); err != nil || !c.OK() {
		t.Fatalf("the restored, converted signet doesn't check clean: %+v %v", c, err)
	}
}
