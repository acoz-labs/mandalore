package backup

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// stepSixTodos turns the rig's latest signet into one at schema step 6
// holding a to-do: step 7 drops the to-do tables (#366), so they come
// back as step 1 made them, with step 3's indexes, and step 8's board
// index (#357), step 9's link tables (#392) and step 10's hides and
// write indexes (#415) go.
func stepSixTodos(t *testing.T, raw *sql.DB) {
	t.Helper()
	tx, err := raw.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`
CREATE TABLE todos (
  todo_id       TEXT PRIMARY KEY,
  scope         TEXT NOT NULL REFERENCES scopes,
  created_write TEXT NOT NULL REFERENCES writes
) STRICT;
CREATE TABLE todo_versions (
  version_id TEXT PRIMARY KEY,
  todo_id    TEXT NOT NULL REFERENCES todos,
  parent_id  TEXT UNIQUE REFERENCES todo_versions,
  title      TEXT NOT NULL,
  notes      TEXT,
  state      TEXT NOT NULL CHECK (state IN ('open','done','dropped')),
  position   TEXT NOT NULL,
  write_id   TEXT NOT NULL REFERENCES writes
) STRICT;
CREATE INDEX todos_by_scope ON todos(scope);
CREATE INDEX todo_versions_by_todo ON todo_versions(todo_id);
DROP INDEX board_changes_by_element;
DROP INDEX writes_by_job;
DROP INDEX writes_by_droid_time;
DROP INDEX bounty_labels_by_write;
DROP INDEX context_labels_by_write;
DROP INDEX probe_questions_by_write;
DROP INDEX journal_entries_by_write;
DROP TABLE board_text_dirty;
DROP TABLE puck_ref_elements;
DROP TABLE chaincode_hides;
DROP TABLE link_events;
DROP TABLE record_links;`); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"todos", "todo_versions"} {
		if _, err := tx.Exec(fmt.Sprintf(`CREATE TRIGGER %[1]s_no_update BEFORE UPDATE ON %[1]s BEGIN SELECT RAISE(ABORT, '%[1]s is append-only'); END;
CREATE TRIGGER %[1]s_no_delete BEFORE DELETE ON %[1]s BEGIN SELECT RAISE(ABORT, '%[1]s is append-only'); END;`, table)); err != nil {
			t.Fatal(err)
		}
		if err := signetdb.AddKeyGuard(ctx, tx, table); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Exec("PRAGMA user_version = 6"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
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
	raw, err := sql.Open("sqlite", "file:"+r.path+"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	stepSixTodos(t, raw)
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
