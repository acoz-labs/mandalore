package server

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/testfixture"
	"github.com/acoz-labs/mandalore/internal/upkeep"
)

// upkeepWALBound is the most upkeep.db's WAL may hold: SQLite checkpoints
// at 1,000 frames (4.1 MB), with room for the write that passes it.
const upkeepWALBound = 5 << 20

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}

// upkeep.db has no backup shipper to checkpoint it, so its WAL grew for as
// long as the server ran (#445). Here the scheduler runs the server's own
// every-minute tasks for 1,000 minutes, 4,000 commits: 16 MB of WAL when
// nothing checkpoints.
func TestUpkeepWALStaysBounded(t *testing.T) {
	c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
	s, err := newServer(c, &syncBuffer{}, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var tasks []upkeep.Task
	for _, task := range s.tasks() {
		if task.Every == time.Minute {
			tasks = append(tasks, task)
		}
	}
	if len(tasks) != 2 {
		t.Fatalf("%d every-minute tasks, want 2: the count of commits below is off", len(tasks))
	}
	now := time.Now()
	sched := &upkeep.Scheduler{State: s.upkeep, Tasks: tasks, Now: func() time.Time { return now }}
	var largest int64
	for range 1000 {
		sched.Due(context.Background())
		sched.Wait()
		now = now.Add(time.Minute)
		largest = max(largest, fileSize(t, c.UpkeepDB()+"-wal"))
	}
	// Each task's row holds the last minute, so every round really wrote.
	for _, task := range tasks {
		var next int64
		if err := s.upkeep.DB.Reader.QueryRow("SELECT next_run_at FROM jobs_schedule WHERE task = ? AND signet_slug = ?", task.Name, task.Scope).Scan(&next); err != nil || next != now.UnixNano() {
			t.Fatalf("%s is next due at %d (%v), want %d", task.Name, next, err, now.UnixNano())
		}
	}
	if largest < 1<<20 || largest > upkeepWALBound {
		t.Fatalf("the WAL reached %d bytes over 4,000 commits; want 1 MiB to %d", largest, upkeepWALBound)
	}
}

// dumpTables reads every row of every table, in key order.
func dumpTables(t *testing.T, db *sql.DB) map[string][]string {
	t.Helper()
	names := []string{}
	rows, err := db.Query("SELECT name FROM sqlite_schema WHERE type = 'table' ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	out := map[string][]string{}
	for _, name := range names {
		rows, err := db.Query("SELECT * FROM " + name + " ORDER BY 1, 2")
		if err != nil {
			t.Fatal(err)
		}
		cols, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			vals, ptrs := make([]any, len(cols)), make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			out[name] = append(out[name], fmt.Sprintf("%v", vals))
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

// leftoverWAL is more than upkeepWALBound, so a shrink shows.
const leftoverWAL = 8 << 20

// leftoverUpkeep is the upkeep.db a server from before #445 leaves when it
// is killed: every row it wrote is in a WAL of over leftoverWAL bytes that
// nothing checkpointed. serverdb's own open and create still leave a
// database as those servers did. It returns every row, and a function that
// puts the files in a state_dir.
func leftoverUpkeep(t *testing.T) (map[string][]string, func(*testing.T, Config)) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "upkeep.db")
	old, err := serverdb.Create(bg, path)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	for _, q := range []string{
		"INSERT INTO backup_streams VALUES ('a', 'g00000000000000000001-0000000000000000', 7, 'synthetic', 1, 2, 3, 4, 5, 4096, 1, 6)",
		"INSERT INTO backup_progress VALUES ('a', 'local', 'g00000000000000000001-0000000000000000', 6)",
		"INSERT INTO backup_state (stream, destination, last_segment, last_snapshot_at, last_drill_at, state) VALUES ('a', 'local', 6, 11, 12, 'shipped')",
		"INSERT INTO jobs_schedule VALUES ('request keys', 'a', 9000000000000000000)",
	} {
		if _, err := old.DB.Writer.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; fileSize(t, path+"-wal") <= leftoverWAL; i++ {
		if i == 10000 {
			t.Fatal("the WAL never outgrew leftoverWAL: something checkpoints this database")
		}
		if err := old.SetHealth(bg, "a", fmt.Sprintf("synthetic check %d", i%20), serverdb.HealthOK, fmt.Sprintf("run %d", i), int64(i)); err != nil {
			t.Fatal(err)
		}
	}
	want := dumpTables(t, old.DB.Reader)
	if len(want["health"]) != 20 || len(want["backup_streams"]) != 1 {
		t.Fatalf("the old state is incomplete: %v", want)
	}
	// Copied while still open, as a kill leaves them: closing would
	// checkpoint. The shared-memory file is only an index of the WAL.
	files := map[string][]byte{}
	for _, suffix := range []string{"", "-wal"} {
		if files[suffix], err = os.ReadFile(path + suffix); err != nil {
			t.Fatal(err)
		}
	}
	return want, func(t *testing.T, c Config) {
		t.Helper()
		for suffix, b := range files {
			if err := os.WriteFile(c.UpkeepDB()+suffix, b, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// A server started on a WAL an earlier version left oversized gives the
// space back through SQLite's own checkpoint, and reads every row that was
// committed only in that WAL. When it shrinks depends on who else has the
// file open: with no one, at open, before the server starts; with another
// process connected, on the second write; and while another process is
// reading, in the running server's own writes after that read ends.
func TestLeftoverUpkeepWALIsReclaimed(t *testing.T) {
	want, leave := leftoverUpkeep(t)
	setup := func(t *testing.T) (Config, func() *Server, func() int64) {
		c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
		leave(t, c)
		open := func() *Server {
			s, err := newServer(c, &syncBuffer{}, fastTiming)
			if err != nil {
				t.Fatal(err)
			}
			if got := dumpTables(t, s.upkeep.DB.Reader); !reflect.DeepEqual(got, want) {
				t.Errorf("state read back differs:\n%v\nwant\n%v", got, want)
			}
			return s
		}
		return c, open, func() int64 { return fileSize(t, c.UpkeepDB()+"-wal") }
	}
	other := func(t *testing.T, c Config) *sql.Conn {
		db, err := serverdb.OpenReadOnly(bg, c.UpkeepDB())
		if err != nil {
			t.Fatal(err)
		}
		conn, err := db.DB.Reader.Conn(bg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close(); db.Close() })
		var n int
		if err := conn.QueryRowContext(bg, "SELECT count(*) FROM health").Scan(&n); err != nil || n != 20 {
			t.Fatalf("the other connection reads %d checks, %v", n, err)
		}
		return conn
	}
	// after checks the database once its WAL has been reclaimed.
	after := func(t *testing.T, s *Server) {
		if n, err := integrityErrors(bg, s.upkeep.DB.Reader); err != nil || n != 0 {
			t.Errorf("upkeep.db's check after the reclaim: %d problems, %v", n, err)
		}
		var next int64
		if err := s.upkeep.DB.Reader.QueryRow("SELECT next_run_at FROM jobs_schedule WHERE task = 'request keys' AND signet_slug = 'a'").Scan(&next); err != nil || next != 9000000000000000000 {
			t.Errorf("a schedule row after the reclaim: %d, %v", next, err)
		}
	}
	t.Run("at open", func(t *testing.T) {
		_, open, wal := setup(t)
		s := open()
		defer s.Close()
		if size := wal(); size > upkeepWALBound {
			t.Fatalf("the WAL is still %d bytes once the server has opened it", size)
		}
		after(t, s)
	})
	t.Run("on the second write beside another connection", func(t *testing.T) {
		c, open, wal := setup(t)
		other(t, c)
		s := open()
		defer s.Close()
		var sizes []int64
		for i := range 3 {
			sizes = append(sizes, wal())
			if err := s.upkeep.SetHealth(bg, "a", "synthetic check 0", serverdb.HealthOK, "after the change", int64(i)); err != nil {
				t.Fatal(err)
			}
		}
		if sizes[0] <= leftoverWAL || sizes[1] <= leftoverWAL || sizes[2] > upkeepWALBound {
			t.Fatalf("the WAL held %v bytes after 0, 1 and 2 writes; want it cut by the second", sizes)
		}
		after(t, s)
	})
	t.Run("in a running server once a read ends", func(t *testing.T) {
		c, open, wal := setup(t)
		conn := other(t, c)
		tx, err := conn.BeginTx(bg, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		var n int
		if err := tx.QueryRow("SELECT count(*) FROM health").Scan(&n); err != nil {
			t.Fatal(err)
		}
		s := open()
		startUntilCleanup(t, context.Background(), s)
		eventually(t, 10*time.Second, "the running server records its upkeep", func() bool {
			return s.upkeep.DB.Reader.QueryRow("SELECT count(*) FROM health WHERE check_name = 'embedder'").Scan(&n) == nil && n == 1
		})
		if size := wal(); size <= leftoverWAL {
			t.Fatalf("the WAL is %d bytes under an open read, which should hold it", size)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		// The every-minute tasks are due once a minute whatever the tick,
		// so make them due again rather than wait. Two commits reclaim the
		// WAL, and this update can be one of them.
		if _, err := s.upkeep.DB.Writer.Exec("UPDATE jobs_schedule SET next_run_at = 0 WHERE task IN ('embedder', 'adoption sources')"); err != nil {
			t.Fatal(err)
		}
		eventually(t, 10*time.Second, "the WAL shrinks", func() bool { return wal() <= upkeepWALBound })
		after(t, s)
	})
}

// Only upkeep.db checkpoints itself. The shipper owns server.db's and
// signet.db's checkpoints, so SQLite must run none on their connections.
func TestOnlyUpkeepCheckpointsItself(t *testing.T) {
	c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
	s, err := newServer(c, &syncBuffer{}, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	store, err := s.signets["/mcp"].memory.Store()
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range []struct {
		name string
		db   *sql.DB
		want int
	}{
		{"upkeep.db writer", s.upkeep.DB.Writer, 1000},
		{"server.db writer", s.state.DB.Writer, 0},
		{"server.db reader", s.state.DB.Reader, 0},
		{"signet.db writer", store.DB().Writer(), 0},
	} {
		var got int
		if err := x.db.QueryRow("PRAGMA wal_autocheckpoint").Scan(&got); err != nil || got != x.want {
			t.Errorf("%s: wal_autocheckpoint %d, %v; want %d", x.name, got, err, x.want)
		}
	}
}
