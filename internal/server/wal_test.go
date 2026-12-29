package server

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/backup"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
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
// every-minute tasks (adoption sources, since #451 the database files
// check per signet and for the server, and since #502 the last write check)
// for 1,000 minutes, 10,000 commits: over 32 MB of WAL when nothing checkpoints.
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
	if len(tasks) != 5 {
		t.Fatalf("%d every-minute tasks, want 5: the count of commits below is off", len(tasks))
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
		t.Fatalf("the WAL reached %d bytes over 10,000 commits; want 1 MiB to %d", largest, upkeepWALBound)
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

// One checkpointer per database: without a backup SQLite checkpoints
// server.db and signet.db itself, as it does upkeep.db; with one, only the
// shipper does, so SQLite must run none on their connections (#446).
func TestOneCheckpointerPerDatabase(t *testing.T) {
	for _, withBackup := range []bool{false, true} {
		t.Run(fmt.Sprintf("backup %v", withBackup), func(t *testing.T) {
			c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
			own := 1000
			if withBackup {
				c.Backup = backupConfig(t, filepath.Join(t.TempDir(), "backup"))
				own = 0
			}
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
				{"server.db writer", s.state.DB.Writer, own},
				{"server.db reader", s.state.DB.Reader, 0},
				{"signet.db writer", store.DB().Writer(), own},
				{"signet.db reader", store.DB().Reader(), 0},
			} {
				var got int
				if err := x.db.QueryRow("PRAGMA wal_autocheckpoint").Scan(&got); err != nil || got != x.want {
					t.Errorf("%s: wal_autocheckpoint %d, %v; want %d", x.name, got, err, x.want)
				}
			}
		})
	}
}

// walBound is the most server.db's or a signet.db's WAL may hold with no
// read in progress and commits of at most a few hundred KB: SQLite
// checkpoints at 1,000 frames (4.1 MB), with room for the commit that
// passes it.
const walBound = 5 << 20

// saveRecord saves one record through the tool's own path. A save commits
// about 150 KB of WAL, mostly search-index pages.
func saveRecord(t *testing.T, g *signet, i int) {
	t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, err := g.memory.Remember(memory.Write{Kind: "fact", Summary: fmt.Sprintf("Synthetic convention %d", i), Body: "Synthetic body", Basis: "user-direction", Reason: "Synthetic"}); err != nil {
		t.Fatal(err)
	}
	g.wrote()
}

// Without a backup, server.db's and signet.db's WALs stay bounded under
// steady writes. The server isn't started, so none of its own reads hold a
// WAL. On main, nothing checkpoints them: 200 saves leave about 30 MB of
// signet WAL, and 2,500 writes 10.3 MB of server.db WAL.
func TestWALsStayBoundedWithoutABackup(t *testing.T) {
	c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
	s, err := newServer(c, &syncBuffer{}, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	g := s.signets["/mcp"]
	var signetWAL, serverWAL int64
	for i := range 200 {
		saveRecord(t, g, i)
		signetWAL = max(signetWAL, fileSize(t, c.Signets[0].Database+"-wal"))
	}
	for i := range 2500 {
		if err := s.state.SetHealth(bg, "a", fmt.Sprintf("synthetic check %d", i%20), serverdb.HealthOK, fmt.Sprintf("run %d", i), int64(i)); err != nil {
			t.Fatal(err)
		}
		serverWAL = max(serverWAL, fileSize(t, c.ServerDB()+"-wal"))
	}
	for name, size := range map[string]int64{"signet.db": signetWAL, "server.db": serverWAL} {
		if size < 1<<20 || size > walBound {
			t.Errorf("%s's WAL reached %d bytes; want 1 MiB to %d", name, size, walBound)
		}
	}
}

// dumpFile reads every row of the database at path through a read-only
// connection of its own.
func dumpFile(t *testing.T, path string) string {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	return testfixture.Dump(t, db)
}

// copyFiles copies a database and its WAL, leaving out the shared-memory
// index, as a kill leaves them for the next open.
func copyFiles(t *testing.T, from, to string) {
	t.Helper()
	for _, suffix := range []string{"", "-wal"} {
		b, err := os.ReadFile(from + suffix)
		if os.IsNotExist(err) {
			os.Remove(to + suffix)
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(to+suffix, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	os.Remove(to + "-shm")
}

// leftoverWALs writes server.db and a signet.db as a server from before
// #446 without a backup did, where nothing checkpointed them, and copies
// them while still open, as a kill leaves them: both WALs over leftoverWAL
// bytes, holding rows found nowhere else. It returns their rows and a
// function that makes a config holding copies of the files.
func leftoverWALs(t *testing.T) (want map[string]string, leftover func(*testing.T) Config) {
	t.Helper()
	sig := testfixture.NewServerSignet(t, "alpha")
	c := testConfig(t, sig)
	m, err := memory.OpenServiceDB(c.Signets[0].Database, memory.Authorship{DeviceID: "device-server", Actor: "Synthetic Owner", Harness: "test"}, memory.DBOptions{Via: signetdb.ViaMCP})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	st, err := openServerDB(c)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	paths := map[string]string{"signet.db": c.Signets[0].Database, "server.db": c.ServerDB()}
	for i := 0; fileSize(t, paths["signet.db"]+"-wal") <= leftoverWAL; i++ {
		if i == 500 {
			t.Fatal("the signet's WAL never outgrew leftoverWAL")
		}
		if _, err := m.Remember(memory.Write{Kind: "fact", Summary: fmt.Sprintf("Synthetic leftover %d", i), Body: "Synthetic body", Basis: "user-direction", Reason: "Synthetic"}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; fileSize(t, paths["server.db"]+"-wal") <= leftoverWAL; i++ {
		if i == 10000 {
			t.Fatal("server.db's WAL never outgrew leftoverWAL")
		}
		if err := st.SetHealth(bg, "a", fmt.Sprintf("synthetic check %d", i%20), serverdb.HealthOK, fmt.Sprintf("run %d", i), int64(i)); err != nil {
			t.Fatal(err)
		}
	}
	want = map[string]string{}
	dir := t.TempDir()
	for name, path := range paths {
		want[name] = dumpFile(t, path)
		copyFiles(t, path, filepath.Join(dir, name))
	}
	return want, func(t *testing.T) Config {
		t.Helper()
		sig := sig
		sig.Database = filepath.Join(t.TempDir(), "signet.db")
		c := testConfig(t, sig)
		copyFiles(t, filepath.Join(dir, "signet.db"), c.Signets[0].Database)
		copyFiles(t, filepath.Join(dir, "server.db"), c.ServerDB())
		return c
	}
}

// openReads opens a read-only connection to each database and, when begin
// is set, starts a read transaction on it, as another process might hold.
func openReads(t *testing.T, begin bool, paths ...string) []*sql.Tx {
	t.Helper()
	var txs []*sql.Tx
	for _, path := range paths {
		db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		t.Cleanup(func() { db.Close() })
		var n int
		if !begin {
			if err := db.QueryRow("SELECT count(*) FROM sqlite_schema").Scan(&n); err != nil {
				t.Fatal(err)
			}
			continue
		}
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.QueryRow("SELECT count(*) FROM sqlite_schema").Scan(&n); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { tx.Rollback() })
		txs = append(txs, tx)
	}
	return txs
}

// A server without a backup, started on WALs an earlier version left
// oversized, gives the space back through SQLite's own checkpoint and
// keeps every row. With nobody else connected the WALs go at open (main
// does this too). Beside another connection they are cut within two
// writes. Under reads in progress they stay until the last read ends, then
// are cut within two writes. The server isn't started, so its own reads
// can't hold them.
func TestLeftoverWALsAreReclaimed(t *testing.T) {
	want, leftover := leftoverWALs(t)
	open := func(t *testing.T, c Config) *Server {
		t.Helper()
		s, err := newServer(c, &syncBuffer{}, fastTiming)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		for name, path := range map[string]string{"signet.db": c.Signets[0].Database, "server.db": c.ServerDB()} {
			if got := dumpFile(t, path); got != want[name] {
				t.Errorf("%s's rows differ once the server has opened it", name)
			}
		}
		return s
	}
	paths := func(c Config) []string { return []string{c.Signets[0].Database, c.ServerDB()} }
	write := func(t *testing.T, s *Server, i int) {
		t.Helper()
		saveRecord(t, s.signets["/mcp"], 1000+i)
		if err := s.state.SetHealth(bg, "a", "synthetic check 0", serverdb.HealthOK, "after the change", int64(i)); err != nil {
			t.Fatal(err)
		}
	}
	wals := func(t *testing.T, c Config) []int64 {
		return []int64{fileSize(t, c.Signets[0].Database+"-wal"), fileSize(t, c.ServerDB()+"-wal")}
	}
	// kept checks that every row the leftover WALs held was read.
	kept := func(t *testing.T, s *Server, c Config) {
		t.Helper()
		store, err := s.signets["/mcp"].memory.Store()
		if err != nil {
			t.Fatal(err)
		}
		for name, db := range map[string]*sql.DB{"signet.db": store.DB().Reader(), "server.db": s.state.DB.Reader} {
			if n, err := integrityErrors(bg, db); err != nil || n != 0 {
				t.Errorf("%s's check: %d problems, %v", name, n, err)
			}
		}
		if check, err := memory.CheckDB(c.Signets[0].Database); err != nil || !check.OK() {
			t.Errorf("the signet's database check: %+v, %v", check, err)
		}
	}
	for _, withBackup := range []bool{false, true} {
		t.Run(fmt.Sprintf("nobody else connected, backup %v", withBackup), func(t *testing.T) {
			c := leftover(t)
			if withBackup {
				c.Backup = backupConfig(t, filepath.Join(t.TempDir(), "backup"))
			}
			s := open(t, c)
			for i, size := range wals(t, c) {
				if size > walBound {
					t.Errorf("%s's WAL is still %d bytes once the server has opened it", paths(c)[i], size)
				}
			}
			kept(t, s, c)
		})
	}
	t.Run("beside another connection", func(t *testing.T) {
		c := leftover(t)
		openReads(t, false, paths(c)...)
		s := open(t, c)
		var sizes [][]int64
		for i := range 3 {
			sizes = append(sizes, wals(t, c))
			write(t, s, i)
		}
		sizes = append(sizes, wals(t, c))
		for k := range 2 {
			if sizes[0][k] <= leftoverWAL || sizes[2][k] > walBound {
				t.Errorf("%s's WAL held %d, %d, %d and %d bytes after 0 to 3 writes; want it cut within two", paths(c)[k], sizes[0][k], sizes[1][k], sizes[2][k], sizes[3][k])
			}
		}
		kept(t, s, c)
	})
	t.Run("under two overlapping reads", func(t *testing.T) {
		c := leftover(t)
		first := openReads(t, true, paths(c)...)
		s := open(t, c)
		write(t, s, 0)
		second := openReads(t, true, paths(c)...)
		write(t, s, 1)
		for _, tx := range first {
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
		}
		for i := range 2 {
			write(t, s, 2+i)
		}
		for k, size := range wals(t, c) {
			if size <= leftoverWAL {
				t.Errorf("%s's WAL is %d bytes while a read is still in progress, which should hold it", paths(c)[k], size)
			}
		}
		for _, tx := range second {
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
		}
		for i := range 2 {
			write(t, s, 4+i)
		}
		for k, size := range wals(t, c) {
			if size > walBound {
				t.Errorf("%s's WAL is %d bytes two writes after the last read ended", paths(c)[k], size)
			}
		}
		kept(t, s, c)
	})
}

// restoredRows restores a stream's newest point to a new file and returns its
// rows.
func restoredRows(t *testing.T, c Config, s *Server, stream string) string {
	t.Helper()
	out, _ := restoredFile(t, c, s, stream)
	return dumpFile(t, out)
}

// Adding a backup, failing its destination, removing it and adding it
// again, each across a restart, by clean stops and with the files a kill
// leaves. Every backed-up run's restores equal the live databases and its
// drill passes; every stop keeps every row; adding the backup again clears
// the spool the failed run left. A regression guard: main does all this,
// and a Start that kept the old generation instead of taking a new
// snapshot breaks it.
func TestBackupAddedAndRemovedAcrossRestarts(t *testing.T) {
	for _, killed := range []bool{false, true} {
		t.Run(fmt.Sprintf("killed %v", killed), func(t *testing.T) {
			c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
			b := backupConfig(t, filepath.Join(t.TempDir(), "backup"))
			dest := b.Destinations[0].Path
			if err := os.Mkdir(dest, 0700); err != nil {
				t.Fatal(err)
			}
			// The server clears the key variables once it has read them.
			id, sign := os.Getenv(b.IdentityEnv), os.Getenv(b.SigningKeyEnv)
			n := 0
			run := func(withBackup, failing bool) {
				t.Helper()
				c.Backup = nil
				if withBackup {
					c.Backup = b
					t.Setenv(b.IdentityEnv, id)
					t.Setenv(b.SigningKeyEnv, sign)
				}
				if failing {
					// A file where the destination's folder was fails every
					// upload, for any user.
					if err := os.Rename(dest, dest+".away"); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(dest, nil, 0600); err != nil {
						t.Fatal(err)
					}
				}
				s, err := newServer(c, &syncBuffer{}, fastTiming)
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(bg)
				s.Start(ctx)
				g := s.signets["/mcp"]
				for range 20 {
					n++
					saveRecord(t, g, n)
					if err := s.state.SetHealth(bg, "a", "synthetic", serverdb.HealthOK, fmt.Sprint(n), int64(n)); err != nil {
						t.Fatal(err)
					}
				}
				live := map[string]string{"a": dumpFile(t, c.Signets[0].Database), "server": dumpFile(t, c.ServerDB())}
				if withBackup && !failing {
					for stream, rows := range live {
						eventually(t, time.Minute, fmt.Sprintf("the %s stream restores its %d saves", stream, n), func() bool {
							return streamState(t, c, stream) == "shipped" && restoredRows(t, c, s, stream) == rows
						})
					}
					if r := backup.Drill(bg, *c.Backup, s.keys, s.upkeep, b.Destinations[0], "a", c.Signets[0].Database, true, 0); !r.OK {
						t.Errorf("after %d saves the drill failed: %+v", n, r)
					}
				}
				cancel()
				s.wait()
				// A kill leaves the files as they are with the connections
				// open: copied once the loops have stopped, so nothing writes
				// during the copy, and before closing, which would checkpoint.
				var held string
				if killed {
					held = t.TempDir()
					for _, p := range []string{c.Signets[0].Database, c.ServerDB(), c.UpkeepDB()} {
						copyFiles(t, p, filepath.Join(held, filepath.Base(p)))
					}
				}
				s.Close()
				if killed {
					for _, p := range []string{c.Signets[0].Database, c.ServerDB(), c.UpkeepDB()} {
						copyFiles(t, filepath.Join(held, filepath.Base(p)), p)
					}
				}
				if failing {
					if err := os.Remove(dest); err != nil {
						t.Fatal(err)
					}
					if err := os.Rename(dest+".away", dest); err != nil {
						t.Fatal(err)
					}
				}
				for stream, path := range map[string]string{"a": c.Signets[0].Database, "server": c.ServerDB()} {
					if dumpFile(t, path) != live[stream] {
						t.Errorf("after %d saves the %s database lost rows across the stop", n, stream)
					}
				}
			}
			run(false, false) // no backup
			run(true, false)  // added
			run(true, true)   // the destination fails: the spool keeps the run's objects
			left := objects(t, b.SpoolDir, "a")
			if left == 0 {
				t.Fatal("the failing run left nothing in the spool; the re-add below proves nothing")
			}
			run(false, false) // removed: the spool stays
			if got := objects(t, b.SpoolDir, "a"); got != left {
				t.Fatalf("removing the backup changed the spool: %d objects, was %d", got, left)
			}
			run(true, false) // added again: a new generation, the old spool cleared
			if got := objects(t, b.SpoolDir, "a"); got >= left {
				t.Fatalf("the spool holds %d objects after the backup came back, %d before", got, left)
			}
		})
	}
}

// fileChanged reports whether a database file's size or time changed: a
// checkpoint copying pages into it.
func fileChanged(t *testing.T, path string, last *os.FileInfo) bool {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	changed := *last != nil && (info.Size() != (*last).Size() || !info.ModTime().Equal((*last).ModTime()))
	*last = info
	return changed
}

// A server without a backup and one with a backup on the same files, as
// when an owner runs a second server by mistake. Nothing locks this out,
// here or on main. The backed-up server's shipper is driven by the test and
// never asked to checkpoint, so every change to the database file is the
// other server's own checkpoint; the test requires some. The backup must
// still restore every save. A regression guard: the shipper's pin and
// continuity checks protect it, and disabling both breaks it.
func TestServersWithAndWithoutABackupOverlap(t *testing.T) {
	plain := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
	other, err := newServer(plain, &syncBuffer{}, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	c := plain
	c.Backup = backupConfig(t, filepath.Join(t.TempDir(), "backup"))
	if err := os.Mkdir(c.Backup.Destinations[0].Path, 0700); err != nil {
		t.Fatal(err)
	}
	s, err := newServer(c, &syncBuffer{}, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	g, og := s.signets["/mcp"], other.signets["/mcp"]
	if err := g.ship.Start(bg); err != nil {
		t.Fatal(err)
	}
	var last os.FileInfo
	fileChanged(t, c.Signets[0].Database, &last)
	checkpoints := 0
	for i := range 60 {
		saveRecord(t, og, 2*i)
		if fileChanged(t, c.Signets[0].Database, &last) {
			checkpoints++
		}
		saveRecord(t, g, 2*i+1)
		if _, err := g.ship.Poll(bg); err != nil {
			t.Fatal(err)
		}
		if fileChanged(t, c.Signets[0].Database, &last) {
			checkpoints++
		}
	}
	if checkpoints == 0 {
		t.Fatal("the server without a backup never checkpointed: the overlap wasn't tested")
	}
	if err := g.ship.Upload(bg); err != nil {
		t.Fatal(err)
	}
	if got := restoredRows(t, c, s, "a"); got != dumpFile(t, c.Signets[0].Database) {
		t.Errorf("after 120 saves and %d checkpoints by the other server, the restore differs", checkpoints)
	}
}

// leftoverWALGrowth is how much a reused leftover WAL may grow. Its one
// known cause is a reader that outlasts a checkpoint, as under the race
// detector at a high load: the checkpoint then can't restart the WAL, and the
// next save or two append past its end. That was 280 to 350 KB, about two
// saves (#449). 1 MiB is about three times that, room for six or so saves,
// and fixed: it doesn't grow with the writes, so a WAL that keeps growing
// fails however many saves the test makes.
const leftoverWALGrowth = 1 << 20

// Acceptance 5's exception: with a backup, and another connection open
// when the server starts, an oversized WAL a previous version left isn't
// cut, as only the shipper checkpoints it. The WAL must be reused: it
// restarts, and grows by at most leftoverWALGrowth (a WAL never reused grows
// by everything written, about 13 MB here). And the backup must restore
// every row. A regression guard: main does this; stopping the shipper's
// checkpoints breaks it.
func TestLeftoverWALWithABackupIsReusedNotGrown(t *testing.T) {
	want, leftover := leftoverWALs(t)
	c := leftover(t)
	c.Backup = backupConfig(t, filepath.Join(t.TempDir(), "backup"))
	if err := os.Mkdir(c.Backup.Destinations[0].Path, 0700); err != nil {
		t.Fatal(err)
	}
	paths := []string{c.Signets[0].Database, c.ServerDB()}
	openReads(t, false, paths...)
	var left []int64
	for _, p := range paths {
		left = append(left, fileSize(t, p+"-wal"))
	}
	s, err := newServer(c, &syncBuffer{}, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{"signet.db": c.Signets[0].Database, "server.db": c.ServerDB()} {
		if got := dumpFile(t, path); got != want[name] {
			t.Fatalf("%s's rows differ once the server has opened it", name)
		}
	}
	// The saves keep pace with the backup's checkpoints, as a server's do in
	// normal running, so a slow machine can't make the WAL outgrow its room
	// (about 55 saves) before the shipper checkpoints: every 10 saves wait
	// for a complete checkpoint of both databases.
	var complete [2]atomic.Int64
	afterShipCheckpoint = func(path string, ok bool) {
		for k, p := range paths {
			if ok && path == p {
				complete[k].Add(1)
			}
		}
	}
	t.Cleanup(func() { afterShipCheckpoint = nil })
	startUntilCleanup(t, bg, s)
	// The start-time database check holds the WAL while it reads, so saves
	// meanwhile grow it: the check's stated extra, seconds under the race
	// detector. Reuse is what's under test, so the saves start once the
	// start-time upkeep that reads the signet (the check and the link queue)
	// has run.
	eventually(t, 2*time.Minute, "the start-time database check and link queue run", func() bool {
		var n int
		return s.upkeep.DB.Reader.QueryRow("SELECT count(*) FROM health WHERE check_name IN (?, 'droid')", taskDatabaseCheck).Scan(&n) == nil && n == 2
	})
	g := s.signets["/mcp"]
	var written, restarts [2]int64
	for i := range 100 {
		if i%10 == 0 {
			before := [2]int64{complete[0].Load(), complete[1].Load()}
			eventually(t, 30*time.Second, "a complete backup checkpoint of each database", func() bool {
				return complete[0].Load() > before[0] && complete[1].Load() > before[1]
			})
		}
		var before [2]int64
		var salts [2]string
		for k, p := range paths {
			before[k], salts[k] = sqlstore.FramesInUse(p), walSalt(t, p)
		}
		saveRecord(t, g, 5000+i)
		for k := range 5 {
			if err := s.state.SetHealth(bg, "a", "synthetic", serverdb.HealthOK, "x", int64(i*5+k)); err != nil {
				t.Fatal(err)
			}
		}
		for k, p := range paths {
			after := sqlstore.FramesInUse(p)
			if walSalt(t, p) != salts[k] {
				restarts[k]++
				before[k] = 0
			}
			written[k] += max(after-before[k], 0) * (24 + 4096)
		}
	}
	for k, p := range paths {
		size := fileSize(t, p+"-wal")
		t.Logf("%s's WAL: %d bytes left, %d after 100 saves and 500 server.db writes, which wrote %d bytes to it; %d restarts", filepath.Base(p), left[k], size, written[k], restarts[k])
		if left[k] <= leftoverWAL || restarts[k] < 2 || size-left[k] > leftoverWALGrowth {
			t.Errorf("%s's WAL: %d bytes left, %d after writes of %d bytes (grown by %d), %d restarts; want it over %d to begin with, restarted at least twice, and grown by at most %d bytes", p, left[k], size, written[k], size-left[k], restarts[k], leftoverWAL, leftoverWALGrowth)
		}
	}
	// The backup must catch up with the signet. Upkeep still writes it
	// after the saves (about 3 s later the link queue adds jobs for them),
	// so the restore is compared with the signet as it stands at each
	// poll, not as it stood after the saves: a restore can pass that point
	// and never equal it again, as under load (#460). A write landing
	// between the two reads only means another poll. The wait follows the
	// backup and fails once the restored point has stopped moving for
	// restoreStall while the restore differs; restoreLimit only keeps a
	// backup that keeps moving without catching up inside the race step's
	// time.
	live := storedRecordIDs(t, c.Signets[0].Database)
	var last backup.Point
	began, moved := time.Now(), time.Now()
	for {
		current := dumpFile(t, c.Signets[0].Database)
		got, point := restoredFile(t, c, s, "a")
		if dumpFile(t, got) == current {
			// The dumps' match implies this unless the signet itself lost
			// records since the saves; this names any such record.
			restored := storedRecordIDs(t, got)
			for id := range live {
				if !restored[id] {
					t.Fatalf("the restore lacks record %s, which the signet held after the saves", id)
				}
			}
			break
		}
		if point.Generation != last.Generation || point.Seq != last.Seq {
			last, moved = point, time.Now()
		} else if time.Since(moved) > restoreStall {
			t.Fatalf("the signet's restore still differs from it, and the backup hasn't moved for %s (at %s seq %d)", restoreStall, point.Generation, point.Seq)
		}
		if time.Since(began) > restoreLimit {
			t.Fatalf("the signet's restore still differs from it after %s, though the backup moved (at %s seq %d)", restoreLimit, point.Generation, point.Seq)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// restoreStall is how long a restore that differs from the live signet
// may stay at one point before a test fails. Under load the backup's next
// object can take seconds; at load averages of 68 to 100 a restore matched
// 3.1 to 4.2 s after the saves (#460).
const restoreStall = 30 * time.Second

// restoreLimit is the longest a test waits for a restore that keeps moving
// and still differs: a backstop, far past any wait seen, not the measure.
const restoreLimit = 3 * time.Minute

// restoredFile restores stream's newest point to a new file and returns
// its path and the point.
func restoredFile(t *testing.T, c Config, s *Server, stream string) (string, backup.Point) {
	t.Helper()
	store, err := c.Backup.Destinations[0].OpenWith(s.keys.Lookup)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	out := filepath.Join(t.TempDir(), "restored.db")
	point, err := backup.Restore(bg, store, stream, s.keys, backup.Target{}, out)
	if err != nil {
		t.Fatal(err)
	}
	return out, point
}

// storedRecordIDs is the set of record IDs in the signet database at path.
func storedRecordIDs(t *testing.T, path string) map[string]bool {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query("SELECT record_id FROM records")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	ids := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids[id] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}
