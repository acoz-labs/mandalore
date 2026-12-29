package server

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/backup"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
	"github.com/acoz-labs/mandalore/internal/sqlstore/locktest"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// The refusals a start gives when a database's files change under it (#501),
// word for word.
const (
	startedOver = " while the server was starting, so it didn't start. "
	saysKept    = "The saves made before are kept, unless another program had the database open. Keep other programs off its files, then start again. See docs/server.md."
	saysDeleted = "Its records went with the file. Don't start again yet. If the file was only moved to another disk, put it back with its -wal, which may still be at the original path. Otherwise move any leftover -wal and -shm aside, then restore a backup if you have one. See docs/server.md."
	saysMoved   = "Before you start again, put it back with its -wal, which may still be at the original path. See docs/server.md."
	saysMayBe   = "The saves made before may be in the replaced file, if it still exists. "
	saysNotYet  = "Don't start again until that file is back with its -wal, or a backup is restored if you have one. See docs/server.md."
	saysNoWAL   = "Don't start again until that file is back, with its -wal if that moved with it, but not with one now at the original path, or a backup is restored if you have one. See docs/server.md."
	saysStop    = "Stop the server first. "
	saysUpkeep  = "It holds only the server's own bookkeeping, which a new one rebuilds, except the record of each signet's last write: the next start can't tell whether a signet.db is an older copy. Move what is left of it aside, with its -wal and -shm, then start again. See docs/server.md."
	unreadable  = "server.db: its client device registry can't be read, so the server didn't start. If the file was moved or deleted, stop the server, then put it back, or restore a backup if you have one, before you start again. See docs/server.md."
)

// walChanged is a deleted or moved database's advice when its write-ahead log
// changed too: a -wal at the path isn't its own then.
func walChanged(advice string) string {
	return strings.Replace(advice, "put it back with its -wal, which may still be at the original path.", "put it back, with its -wal if that moved with it, but not with one now at the original path.", 1)
}

// needsUpgrade gives a kind of database one more schema step for the rest of
// the test, so every database at the latest step is upgraded at its next
// open. change runs inside that step's transaction, after the pre-upgrade
// copy, with the number of times the step has run.
func needsUpgrade(t *testing.T, k *sqlstore.Kind, change func(run int)) {
	t.Helper()
	orig, runs := k.Steps, 0
	k.Steps = append(slices.Clone(orig), func(context.Context, *sql.Tx) error {
		runs++
		change(runs)
		return nil
	})
	t.Cleanup(func() { k.Steps = orig })
}

// once runs f at the step's first run only.
func once(f func()) func(int) {
	return func(run int) {
		if run == 1 {
			f()
		}
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Error(err)
	}
}

// refusedStart starts a server that must refuse, and returns the refusal. No
// refusal may name the databases' folders or carry SQLite's own words.
func refusedStart(t *testing.T, c Config) string {
	t.Helper()
	s, err := newServer(c, &syncBuffer{}, fastTiming)
	if err == nil {
		s.Close()
		t.Fatal("the server started")
	}
	for _, leak := range []string{c.StateDir, filepath.Dir(c.Signets[0].Database), "SQLITE", "disk I/O", "unable to open"} {
		if strings.Contains(err.Error(), leak) {
			t.Errorf("the refusal holds %q: %v", leak, err)
		}
	}
	return err.Error()
}

// startsAgain starts a server, which must succeed, and stops it.
func startsAgain(t *testing.T, c Config) {
	t.Helper()
	s, err := newServer(c, &syncBuffer{}, fastTiming)
	if err != nil {
		t.Fatalf("the next start: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

// crashLeftDevices makes a server.db holding client devices, the last two
// only in its WAL, as a killed server leaves them, and returns every key.
func crashLeftDevices(t *testing.T, c Config) []string {
	t.Helper()
	db := c.ServerDB()
	st, err := serverdb.Create(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	add := func(key string) {
		if _, err := st.DB.Writer.Exec("INSERT INTO client_devices (signet_slug, device_key, device_id) VALUES ('a', ?, 'device')", key); err != nil {
			t.Fatal(err)
		}
	}
	add("client-1")
	if _, err := st.DB.Writer.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
	add("client-2")
	add("client-3")
	leaveAsKilled(t, db, func() { st.Close() })
	if got := deviceKeys(t, db, false); !slices.Equal(got, []string{"client-1"}) {
		t.Fatalf("server.db alone holds %v: the last clients aren't only in its WAL", got)
	}
	return []string{"client-1", "client-2", "client-3"}
}

// leaveAsKilled closes what holds db, then puts back the database file and
// WAL as they were before the close.
func leaveAsKilled(t *testing.T, db string, stop func()) {
	t.Helper()
	copies := t.TempDir()
	locktest.Copy(t, copies, db, db+"-wal")
	stop()
	for _, suffix := range []string{"", "-wal"} {
		raw, err := os.ReadFile(filepath.Join(copies, filepath.Base(db)+suffix))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(db+suffix, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	os.Remove(db + "-shm")
}

// copied is a copy of a stopped database in a folder of its own, with its
// WAL if withWAL, so a look at it changes nothing.
func copied(t *testing.T, db, wal string) string {
	t.Helper()
	to := filepath.Join(t.TempDir(), "copy.db")
	for from, dest := range map[string]string{db: to, wal: to + "-wal"} {
		if from == "" {
			continue
		}
		raw, err := os.ReadFile(from)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dest, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return to
}

func deviceKeys(t *testing.T, path string, withWAL bool) []string {
	t.Helper()
	wal := ""
	if withWAL {
		wal = path + "-wal"
	}
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: copied(t, path, wal)}).EscapedPath())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query("SELECT device_key FROM client_devices ORDER BY device_key")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	keys := []string{}
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return keys
}

// sound runs SQLite's integrity check, and memory's on a signet.
func sound(t *testing.T, path string, signet bool) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+"?mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	var result string
	err = errors.Join(db.QueryRow("PRAGMA integrity_check").Scan(&result), db.Close())
	if err != nil || result != "ok" {
		t.Errorf("integrity check: %q %v", result, err)
	}
	if signet {
		if check, err := memory.CheckDB(path); err != nil || !check.OK() {
			t.Errorf("signet check: %+v %v", check, err)
		}
	}
}

// holdsSaves fails unless the signet's database at path holds every one of
// want, by content.
func holdsSaves(t *testing.T, path string, want map[string]string) {
	t.Helper()
	got := recordBodies(t, path)
	for id, body := range want {
		if got[id] != body {
			t.Errorf("record %s has body %q, want %q", id, got[id], body)
		}
	}
}

func gone(path string) bool {
	_, err := os.Lstat(path)
	return os.IsNotExist(err)
}

func copiesBeside(t *testing.T, db string) []string {
	t.Helper()
	found, err := filepath.Glob(db + ".pre-v*")
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// fileChange is one change to a database's files, and the refusal it gives.
type fileChange struct {
	name string
	do   func(t *testing.T, db string)
	// says follows the database's name for signet.db; server is the same
	// for server.db, where it differs.
	signet, server string
}

func fileChanges() []fileChange {
	remove := func(suffixes ...string) func(*testing.T, string) {
		return func(t *testing.T, db string) {
			for _, s := range suffixes {
				must(t, os.Remove(db+s))
			}
		}
	}
	const signet = "signet a's database"
	return []fileChange{
		{"WAL deleted", remove("-wal"),
			signet + ": its write-ahead log was deleted" + startedOver + saysKept,
			"server.db: its write-ahead log was deleted" + startedOver + saysKept},
		{"shared-memory file deleted", remove("-shm"),
			signet + ": its shared-memory file was deleted" + startedOver + saysKept,
			"server.db: its shared-memory file was deleted" + startedOver + saysKept},
		{"WAL and shared-memory file deleted", remove("-wal", "-shm"),
			signet + ": its write-ahead log was deleted, and its shared-memory file was deleted," + startedOver + saysKept,
			"server.db: its write-ahead log was deleted, and its shared-memory file was deleted," + startedOver + saysKept},
		{"deleted", remove(""),
			signet + " was deleted" + startedOver + saysDeleted,
			"server.db was deleted" + startedOver + strings.Replace(saysDeleted, "Don't start", saysStop+"Don't start", 1)},
		{"moved", func(t *testing.T, db string) { must(t, os.Rename(db, db+".old")) },
			signet + " was moved" + startedOver + saysMoved,
			"server.db was moved" + startedOver + saysStop + saysMoved},
		{"moved, WAL deleted", func(t *testing.T, db string) { must(t, os.Rename(db, db+".old")); must(t, os.Remove(db+"-wal")) },
			signet + " was moved, and its write-ahead log was deleted," + startedOver + walChanged(saysMoved),
			"server.db was moved, and its write-ahead log was deleted," + startedOver + saysStop + walChanged(saysMoved)},
		{"replaced", func(t *testing.T, db string) {
			must(t, os.Rename(db, db+".old"))
			must(t, os.WriteFile(db, []byte("another file"), 0600))
		},
			signet + " was replaced" + startedOver + saysStop + saysMayBe + saysNotYet,
			"server.db was replaced" + startedOver + saysStop + saysMayBe + saysNotYet},
		{"replaced, WAL deleted", func(t *testing.T, db string) {
			must(t, os.Rename(db, db+".old"))
			must(t, os.WriteFile(db, []byte("another file"), 0600))
			must(t, os.Remove(db+"-wal"))
		},
			signet + " was replaced, and its write-ahead log was deleted," + startedOver + saysStop + saysNoWAL,
			"server.db was replaced, and its write-ahead log was deleted," + startedOver + saysStop + saysNoWAL},
	}
}

// server.db's files changed during its own upgrade, after the pre-upgrade
// copy: the start is refused, and the refusal names server.db and what is
// true of its rows (#501). On 4.1.0 it said "signet a: client device registry
// unreadable". With only the WAL or shared-memory file gone, the upgrade
// stays, no row is lost, and the next start works and upgrades nothing again.
func TestRefusalNamesServerDBChangedDuringItsUpgrade(t *testing.T) {
	for _, change := range fileChanges() {
		t.Run(change.name, func(t *testing.T) {
			c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
			db := c.ServerDB()
			clients := crashLeftDevices(t, c)
			needsUpgrade(t, &serverdb.Kind, once(func() { change.do(t, db) }))
			signetUpgraded := false
			needsUpgrade(t, &signetdb.Kind, func(int) { signetUpgraded = true })
			if got := refusedStart(t, c); got != change.server {
				t.Errorf("the refusal:\n%s\nwant\n%s", got, change.server)
			}
			if signetUpgraded {
				t.Error("the refused start went on to upgrade the signet")
			}
			copies := copiesBeside(t, db)
			if len(copies) != 1 {
				t.Fatalf("pre-upgrade copies: %v, want one", copies)
			}
			if got := deviceKeys(t, copies[0], false); !slices.Equal(got, clients) {
				t.Errorf("the pre-upgrade copy holds %v, want %v", got, clients)
			}
			switch {
			case strings.HasPrefix(change.name, "deleted"), strings.HasPrefix(change.name, "moved"):
				if !gone(db) {
					t.Error("the refused start left a file at the path")
				}
			case strings.HasPrefix(change.name, "replaced"):
				if raw, err := os.ReadFile(db); err != nil || string(raw) != "another file" {
					t.Errorf("the refused start wrote to the new file: %q %v", raw, err)
				}
			default:
				startsAgain(t, c)
				if got := deviceKeys(t, db, false); !slices.Equal(got, clients) {
					t.Errorf("after the next start server.db holds %v, want %v", got, clients)
				}
				if now := copiesBeside(t, db); !slices.Equal(now, copies) {
					t.Errorf("the next start upgraded again: %v", now)
				}
				sound(t, db, false)
			}
		})
	}
}

// signet.db's files changed during its upgrade, with saves only in a WAL a
// crash left: the refusal says what is true of them.
func TestRefusalNamesASignetsDatabaseChangedDuringItsUpgrade(t *testing.T) {
	for _, change := range fileChanges() {
		t.Run(change.name, func(t *testing.T) {
			c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
			db := c.Signets[0].Database
			saved := savedThenStopped(t, c, 2)
			maps.Copy(saved, crashLeftSaves(t, c, 3))
			needsUpgrade(t, &signetdb.Kind, once(func() { change.do(t, db) }))
			if got := refusedStart(t, c); got != change.signet {
				t.Errorf("the refusal:\n%s\nwant\n%s", got, change.signet)
			}
			copies := copiesBeside(t, db)
			if len(copies) != 1 {
				t.Fatalf("pre-upgrade copies: %v, want one", copies)
			}
			holdsSaves(t, copies[0], saved)
			if change.signet[len("signet a's database")] == ':' { // the database file untouched
				startsAgain(t, c)
				holdsSaves(t, db, saved)
				sound(t, db, true)
				if now := copiesBeside(t, db); !slices.Equal(now, copies) {
					t.Errorf("the next start upgraded again: %v", now)
				}
			}
		})
	}
}

// inUpgrade reports whether a goroutine of this process is in a database's
// upgrade. While another process holds the write lock, that is the wait for
// the lock, before the pre-upgrade copy.
func inUpgrade() bool {
	buf := make([]byte, 1<<20)
	return strings.Contains(string(buf[:runtime.Stack(buf, true)]), "sqlstore.(*DB).upgrade(")
}

// A database's files changed just before the pre-upgrade copy opens: the copy
// fails, and the refusal still names the change (#501). On 4.1.0 it said
// "server state unavailable" or "cannot open its database". Another process
// holds the write lock, so the upgrade waits while the test makes the change.
// A database replaced there has its own test, below (#505).
func TestRefusalNamesAChangeJustBeforeThePreUpgradeCopy(t *testing.T) {
	for _, role := range []string{roleServer, roleSignet} {
		for _, change := range fileChanges() {
			if !slices.Contains([]string{"WAL deleted", "deleted", "moved"}, change.name) {
				continue
			}
			t.Run(role+" "+change.name, func(t *testing.T) {
				c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
				db, want, kind := c.ServerDB(), change.server, &serverdb.Kind
				var clients []string
				var saved map[string]string
				if role == roleServer {
					clients = crashLeftDevices(t, c)
				} else {
					db, want, kind = c.Signets[0].Database, change.signet, &signetdb.Kind
					saved = crashLeftSaves(t, c, 3)
				}
				needsUpgrade(t, kind, func(int) {})
				err := startChangedBeforeTheCopy(t, c, db, func() { change.do(t, db) })
				if err == nil || err.Error() != want {
					t.Errorf("the refusal:\n%v\nwant\n%s", err, want)
				}
				if left := copiesBeside(t, db); len(left) != 0 {
					t.Errorf("the failed copy was left: %v", left)
				}
				if change.name != "WAL deleted" {
					if !gone(db) {
						t.Error("the refused start left a file at the path")
					}
					return
				}
				startsAgain(t, c)
				if role == roleServer {
					if got := deviceKeys(t, db, false); !slices.Equal(got, clients) {
						t.Errorf("after the next start server.db holds %v, want %v", got, clients)
					}
				} else {
					holdsSaves(t, db, saved)
				}
			})
		}
	}
}

// startChangedBeforeTheCopy starts a server while another process holds db's
// write lock, makes the change while db's upgrade waits for that lock, just
// before the pre-upgrade copy, then releases it. It returns the start's
// error. An upgrade can be another database's (server.db's runs before
// upkeep.db's), so it waits for db's own first connection too, and fails
// rather than make the change before that.
func startChangedBeforeTheCopy(t *testing.T, c Config, db string, change func()) error {
	t.Helper()
	release := locktest.HoldWriteLock(t, db)
	var opened atomic.Bool
	t.Cleanup(sqlstore.SetBeforeConnect(func(path string) {
		if path == db {
			opened.Store(true)
		}
	}))
	started := make(chan error, 1)
	go func() {
		s, err := newServer(c, &syncBuffer{}, fastTiming)
		if err == nil {
			err = s.Close()
		}
		started <- err
	}()
	eventually(t, 5*time.Second, "the upgrade waits for the write lock", func() bool { return opened.Load() && inUpgrade() })
	if !opened.Load() {
		t.Error("the change came before the database was opened")
	}
	change()
	release()
	return <-started
}

// crashLeftKeys leaves five client devices in server.db or upkeep.db as a
// killed server does, only in the WAL, or, checkpointed, only in the file
// beside a WAL that holds nothing. It returns their keys.
func crashLeftKeys(t *testing.T, db string, checkpointed bool) []string {
	t.Helper()
	open := serverdb.Open
	if gone(db) {
		open = serverdb.Create
	}
	st, err := open(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	keys := []string{"left-1", "left-2", "left-3", "left-4", "left-5"}
	for _, key := range keys {
		if _, err := st.DB.Writer.Exec("INSERT INTO client_devices (signet_slug, device_key, device_id) VALUES ('a', ?, 'device')", key); err != nil {
			t.Fatal(err)
		}
	}
	alone := 0
	if checkpointed {
		alone = len(keys)
		if _, err := st.DB.Writer.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
			t.Fatal(err)
		}
	}
	leaveAsKilled(t, db, func() { st.Close() })
	if n := keysIn(t, db, "", keys); n != alone {
		t.Fatalf("the database file alone holds %d of the 5 keys, want %d", n, alone)
	}
	return keys
}

// keysIn counts which of keys the database holds, read from a copy with wal
// as its WAL ("": none).
func keysIn(t *testing.T, db, wal string, keys []string) int {
	t.Helper()
	got := deviceKeys(t, copied(t, db, wal), wal != "")
	n := 0
	for _, key := range keys {
		if slices.Contains(got, key) {
			n++
		}
	}
	return n
}

// A database replaced just before its pre-upgrade copy opens, with its newest
// saves only in the WAL a crash left (#505): the start is refused, the old
// file and that WAL still give every save, and the new file is untouched. On
// 4.1.0 the copy's own connection wrote the WAL into the new file and deleted
// it, so none was left anywhere.
func TestStartKeepsTheWALOfADatabaseReplacedBeforeItsCopy(t *testing.T) {
	const replaced = " was replaced" + startedOver
	for _, role := range []string{roleSignet, roleServer, roleUpkeep} {
		t.Run(role, func(t *testing.T) {
			c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
			var db, want, other string
			var count func(db, wal string) int
			if role == roleSignet {
				db, want = c.Signets[0].Database, "signet a's database"+replaced+saysStop+saysMayBe+saysNotYet
				saved := crashLeftSaves(t, c, 5)
				count = func(db, wal string) int {
					got, n := recordBodies(t, copied(t, db, wal)), 0
					for id, body := range saved {
						if got[id] == body {
							n++
						}
					}
					return n
				}
				other = testfixture.NewServerSignet(t, "beta").Database
				needsUpgrade(t, &signetdb.Kind, func(int) {})
			} else {
				db, want = c.ServerDB(), "server.db"+replaced+saysStop+saysMayBe+saysNotYet
				if role == roleUpkeep {
					db, want = c.UpkeepDB(), "upkeep.db"+replaced+saysUpkeep
					crashLeftKeys(t, c.ServerDB(), true) // upgraded first, as in a real start
				}
				keys := crashLeftKeys(t, db, false)
				count = func(db, wal string) int { return keysIn(t, db, wal, keys) }
				other = filepath.Join(t.TempDir(), "other.db")
				st, err := serverdb.Create(context.Background(), other)
				if err != nil {
					t.Fatal(err)
				}
				if err := st.Close(); err != nil {
					t.Fatal(err)
				}
				needsUpgrade(t, &serverdb.Kind, func(int) {})
			}
			if alone, both := count(db, ""), count(db, db+"-wal"); alone != 0 || both != 5 {
				t.Fatalf("before: %d saves in the file alone, %d with its WAL, want 0 and 5", alone, both)
			}
			newFile, err := os.ReadFile(other)
			if err != nil {
				t.Fatal(err)
			}
			old := db + ".old"
			err = startChangedBeforeTheCopy(t, c, db, func() {
				must(t, os.Rename(db, old))
				must(t, os.Rename(other, db))
			})
			if err == nil || err.Error() != want {
				t.Errorf("the refusal:\n%v\nwant\n%s", err, want)
			}
			wal := db + "-wal"
			if gone(wal) {
				t.Error("the start deleted the old WAL")
				wal = ""
			}
			if n := count(old, wal); n != 5 {
				t.Errorf("the old file with its WAL holds %d of 5 saves", n)
			}
			if now, err := os.ReadFile(db); err != nil || !bytes.Equal(now, newFile) {
				t.Errorf("the start changed the new file (%v)", err)
			}
			if left := copiesBeside(t, db); len(left) != 0 {
				t.Errorf("the refused start left a copy: %v", left)
			}
		})
	}
}

// upkeep.db's WAL or shared-memory file changed just before its pre-upgrade
// copy: refused since #505, and the next start works with nobody doing
// anything and loses no row, as the rulings on it require.
func TestStartRefusedOverUpkeepSidecarsWorksTheNextTime(t *testing.T) {
	replaceWAL := func(t *testing.T, db string, with []byte) {
		must(t, os.WriteFile(db+"-new", with, 0600))
		must(t, os.Rename(db+"-new", db+"-wal"))
	}
	for _, change := range []struct {
		name, says string
		inWAL      bool // the rows are only in the WAL
		do         func(t *testing.T, db string)
	}{
		{"WAL deleted", "its write-ahead log was deleted", false, func(t *testing.T, db string) { must(t, os.Remove(db+"-wal")) }},
		{"WAL replaced", "its write-ahead log was replaced", false, func(t *testing.T, db string) { replaceWAL(t, db, nil) }},
		{"WAL replaced by a copy of itself", "its write-ahead log was replaced", true, func(t *testing.T, db string) {
			wal, err := os.ReadFile(db + "-wal")
			must(t, err)
			replaceWAL(t, db, wal)
		}},
		{"shared-memory file deleted", "its shared-memory file was deleted", false, func(t *testing.T, db string) { must(t, os.Remove(db+"-shm")) }},
	} {
		t.Run(change.name, func(t *testing.T) {
			c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
			db := c.UpkeepDB()
			keys := crashLeftKeys(t, db, !change.inWAL)
			crashLeftKeys(t, c.ServerDB(), true) // upgraded first, as in a real start
			needsUpgrade(t, &serverdb.Kind, func(int) {})
			err := startChangedBeforeTheCopy(t, c, db, func() { change.do(t, db) })
			if want := "upkeep.db: " + change.says + startedOver + saysKept; err == nil || err.Error() != want {
				t.Errorf("the refusal:\n%v\nwant\n%s", err, want)
			}
			if left := copiesBeside(t, db); len(left) != 0 {
				t.Errorf("the refused start left a copy: %v", left)
			}
			startsAgain(t, c)
			if n := keysIn(t, db, "", keys); n != len(keys) {
				t.Errorf("after the next start upkeep.db holds %d of %d rows", n, len(keys))
			}
			if made := copiesBeside(t, db); len(made) != 1 {
				t.Errorf("pre-upgrade copies after the next start: %v, want one", made)
			}
			sound(t, db, false)
		})
	}
}

// An ordinary start after a crash, with every database's newest rows only in
// its WAL: it succeeds, and each database and its pre-upgrade copy hold them
// all (#505).
func TestStartAfterACrashKeepsEverySaveAsItUpgrades(t *testing.T) {
	c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
	signet := c.Signets[0].Database
	saved := crashLeftSaves(t, c, 5)
	keys := crashLeftKeys(t, c.ServerDB(), false)
	crashLeftKeys(t, c.UpkeepDB(), false)
	needsUpgrade(t, &serverdb.Kind, func(int) {})
	needsUpgrade(t, &signetdb.Kind, func(int) {})
	startsAgain(t, c)
	for _, db := range []string{signet, c.ServerDB(), c.UpkeepDB()} {
		copies := copiesBeside(t, db)
		if len(copies) != 1 {
			t.Fatalf("pre-upgrade copies of %s: %v, want one", filepath.Base(db), copies)
		}
		for _, file := range []string{db, copies[0]} {
			if db == signet {
				holdsSaves(t, file, saved)
			} else if n := keysIn(t, file, "", keys); n != len(keys) {
				t.Errorf("%s holds %d of %d rows", filepath.Base(file), n, len(keys))
			}
			sound(t, file, false)
		}
	}
}

// server.db moved or deleted while a signet opens, before the first device
// query: no connection to it is live, so nothing recorded a change. The
// refusal names server.db and claims no change.
func TestRefusalNamesServerDBGoneBeforeTheDeviceQuery(t *testing.T) {
	for _, change := range []string{"moved", "deleted"} {
		t.Run(change, func(t *testing.T) {
			c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
			db := c.ServerDB()
			clients := crashLeftDevices(t, c)
			needsUpgrade(t, &signetdb.Kind, once(func() {
				must(t, os.Rename(db, db+".old"))
				if change == "deleted" {
					must(t, os.Remove(db+".old"))
				}
			}))
			if got := refusedStart(t, c); got != unreadable {
				t.Errorf("the refusal:\n%s\nwant\n%s", got, unreadable)
			}
			if !gone(db) {
				t.Error("the refused start left a file at the path")
			}
			if change == "moved" {
				must(t, os.Rename(db+".old", db))
				startsAgain(t, c)
				if got := deviceKeys(t, db, false); !slices.Equal(got, clients) {
					t.Errorf("put back, server.db holds %v, want %v", got, clients)
				}
			}
		})
	}
}

// What starts today still does (the ruling on #501): upkeep.db changed in its
// own upgrade, where saves must work too; server.db replaced after its
// upgrade (declined in #480); and a crash-left WAL deleted before the first
// open.
func TestRefusalSparesStartsThatWork(t *testing.T) {
	for _, withBackup := range []bool{false, true} {
		for _, change := range fileChanges() {
			if !withBackup && change.name != "WAL deleted" || strings.Contains(change.name, ", ") || strings.Contains(change.name, " and ") {
				continue // every single change with a backup, one without
			}
			t.Run(fmt.Sprintf("upkeep.db %s, backup %v", change.name, withBackup), func(t *testing.T) {
				c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
				if withBackup {
					c.Backup = backupConfig(t, filepath.Join(t.TempDir(), "backup"))
					if err := os.Mkdir(c.Backup.Destinations[0].Path, 0700); err != nil {
						t.Fatal(err)
					}
				}
				for _, path := range []string{c.ServerDB(), c.UpkeepDB()} {
					st, err := serverdb.Create(context.Background(), path)
					if err != nil {
						t.Fatal(err)
					}
					st.Close()
				}
				changed := false
				needsUpgrade(t, &serverdb.Kind, func(run int) {
					if run == 2 { // server.db is the first
						changed = true
						change.do(t, c.UpkeepDB())
					}
				})
				_, h, _ := startServer(t, c)
				if !changed {
					t.Fatal("upkeep.db wasn't upgraded")
				}
				session := connect(t, h, "/mcp", writeToken)
				if !receipt(t, mustText(t, session, rememberArgs("upkeep-changed-save-1", "Saved"))).Durable {
					t.Error("a save wasn't durable")
				}
			})
		}
	}
	t.Run("server.db replaced after its upgrade", func(t *testing.T) {
		c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
		crashLeftDevices(t, c)
		other := filepath.Join(t.TempDir(), "server.db")
		st, err := serverdb.Create(context.Background(), other)
		if err != nil {
			t.Fatal(err)
		}
		st.Close()
		needsUpgrade(t, &signetdb.Kind, once(func() { must(t, os.Rename(other, c.ServerDB())) }))
		startsAgain(t, c)
	})
	t.Run("upkeep.db moved aside while stopped", func(t *testing.T) {
		c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
		db := c.UpkeepDB()
		keys := crashLeftKeys(t, db, false)
		for _, suffix := range []string{"", "-wal"} {
			must(t, os.Rename(db+suffix, db+".old"+suffix))
		}
		startsAgain(t, c)
		if n := keysIn(t, db, "", keys); n != 0 {
			t.Errorf("the new upkeep.db holds %d of the old one's rows", n)
		}
	})
	t.Run("a crash-left WAL deleted before the first open", func(t *testing.T) {
		c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
		crashLeftSaves(t, c, 2)
		must(t, os.Remove(c.Signets[0].Database+"-wal"))
		startsAgain(t, c)
	})
}

// The words for every mix of changes. A database file's change decides them;
// "kept" is said only when that file is untouched, and always with its
// exception.
func TestRefusalSaysOnlyWhatIsTrue(t *testing.T) {
	plain := errors.New("plain")
	db := []string{"", sqlstore.ChangeDeleted, sqlstore.ChangeMoved, sqlstore.ChangeReplaced}
	side := []string{"", sqlstore.ChangeDeleted, sqlstore.ChangeReplaced}
	for role, whose := range map[string]string{roleServer: "server.db", roleUpkeep: "upkeep.db", "a": "signet a's database"} {
		for _, d := range db {
			for _, wal := range side {
				for _, shm := range side {
					var fs []sqlstore.Finding
					for _, f := range []sqlstore.Finding{{File: sqlstore.FileSHM, Change: shm}, {File: sqlstore.FileWAL, Change: wal}, {File: sqlstore.FileDatabase, Change: d}} {
						if f.Change != "" {
							fs = append(fs, f)
						}
					}
					if len(fs) == 0 {
						continue
					}
					got := startupError(role, fmt.Errorf("open: %w", &sqlstore.FilesChangedError{Findings: fs, Cause: errors.New("/private/example")}), plain).Error()
					verb := map[string]string{sqlstore.ChangeDeleted: "deleted", sqlstore.ChangeMoved: "moved", sqlstore.ChangeReplaced: "replaced"}
					var parts []string
					if wal != "" {
						parts = append(parts, "its write-ahead log was "+wal)
					}
					if shm != "" {
						parts = append(parts, "its shared-memory file was "+shm)
					}
					cause := whose + ": " + strings.Join(parts, ", and ")
					if d != "" {
						cause = strings.Join(append([]string{whose + " was " + verb[d]}, parts...), ", and ")
					}
					if len(fs) > 1 {
						cause += ","
					}
					advice := map[string]string{"": saysKept, sqlstore.ChangeDeleted: saysDeleted, sqlstore.ChangeMoved: saysMoved, sqlstore.ChangeReplaced: saysStop + saysMayBe + saysNotYet}[d]
					switch {
					case d == "":
					case role == roleUpkeep:
						advice = saysUpkeep
					case d == sqlstore.ChangeReplaced && wal != "":
						advice = saysStop + saysNoWAL
					case role == roleServer && d == sqlstore.ChangeDeleted:
						advice = strings.Replace(saysDeleted, "Don't start", saysStop+"Don't start", 1)
					case role == roleServer && d == sqlstore.ChangeMoved:
						advice = saysStop + saysMoved
					}
					if wal != "" {
						advice = walChanged(advice)
						if strings.Contains(got, "may still be at the original path") {
							t.Errorf("a -wal at the path isn't the old file's: %s", got)
						}
					}
					if want := cause + startedOver + advice; got != want {
						t.Errorf("%s db=%q wal=%q shm=%q:\n%s\nwant\n%s", role, d, wal, shm, got, want)
					}
					// adopt runs beside a server that may be live: one next
					// step, and nothing about saves or moving files.
					if role != "a" {
						continue
					}
					adopt := adoptOpenError("a", &sqlstore.FilesChangedError{Findings: fs}).Error()
					if want := cause + " while this command was opening it, so it stopped. Don't run it again yet. If the server is running, don't stop it or move any file: wait two minutes, then run mandalore server status and follow its advice. If the server is stopped, don't start it until you have followed docs/server.md."; adopt != want {
						t.Errorf("adopt, db=%q wal=%q shm=%q:\n%s\nwant\n%s", d, wal, shm, adopt, want)
					}
					for _, never := range []string{"while the server was starting", "kept", "put it back", "restore", "aside", "nothing was changed"} {
						if strings.Contains(adopt, never) {
							t.Errorf("adopt says %q: %s", never, adopt)
						}
					}
				}
			}
		}
		if got := startupError(role, errors.New("other"), plain); got != plain {
			t.Errorf("%s: an error with no findings gave %v, want the plain one", role, got)
		}
	}
	gone := &sqlstore.FilesChangedError{Findings: []sqlstore.Finding{{File: sqlstore.FileDatabase, Change: sqlstore.ChangeDeleted}}}
	if got := registryError(gone).Error(); !strings.HasPrefix(got, "server.db was deleted") {
		t.Errorf("the device registry's refusal after a change: %s", got)
	}
	step := sqlstore.StepError{Step: 3, Err: errors.New("record r-1 has no scope")}
	if got := openError("a", step).Error(); got != "signet a: cannot upgrade its database: schema step 3: record r-1 has no scope" {
		t.Errorf("a schema step's refusal: %s", got)
	}
	changed := &sqlstore.FilesChangedError{Findings: []sqlstore.Finding{{File: sqlstore.FileDatabase, Change: sqlstore.ChangeDeleted}}, Cause: step}
	if got := openError("a", changed).Error(); !strings.HasPrefix(got, "signet a's database was deleted") {
		t.Errorf("a step that failed as the file went: %s", got)
	}
}

// The open adopt's commands share, the database deleted during it: it stops,
// and the message is adopt's own, not a start's.
func TestRefusalOfAdoptHasItsOwnWords(t *testing.T) {
	c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
	db := c.Signets[0].Database
	savedThenStopped(t, c, 1)
	needsUpgrade(t, &signetdb.Kind, once(func() { must(t, os.Remove(db)) }))
	sc, err := signetFor(c, "a")
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = adoptStore(c, sc, "adopt add")
	if err == nil || !strings.HasPrefix(err.Error(), "signet a's database was deleted while this command was opening it, so it stopped. ") {
		t.Fatalf("adopt: %v", err)
	}
}

// Recovery, by the steps docs/server.md gives, of a signet whose newest saves
// are only in the WAL a crash left.
func TestRecoversASignetPutBack(t *testing.T) {
	type state struct {
		c           Config
		db, old     string
		early, late map[string]string // in the file; only in the WAL
		aside       string
	}
	move := func(t *testing.T, from, to string) { t.Helper(); must(t, os.Rename(from, to)) }
	for _, tc := range []struct {
		name    string
		change  func(t *testing.T, s state)
		recover func(t *testing.T, s state)
	}{
		{"moved, its WAL still at the path", func(t *testing.T, s state) { move(t, s.db, s.old) }, func(t *testing.T, s state) {
			must(t, os.Remove(s.db+"-shm"))
			move(t, s.old, s.db)
		}},
		{"moved with its WAL", func(t *testing.T, s state) { move(t, s.db, s.old); move(t, s.db+"-wal", s.old+"-wal") }, func(t *testing.T, s state) {
			move(t, s.old, s.db)
			move(t, s.old+"-wal", s.db+"-wal")
		}},
		{"replaced, not started since", func(t *testing.T, s state) { replaceWithAnotherSignet(t, s.db, s.old) }, func(t *testing.T, s state) {
			move(t, s.db, filepath.Join(s.aside, "new.db"))
			move(t, s.old, s.db)
		}},
		// A start since the refusal applies the WAL to the new file and
		// deletes it. The copy it made first goes with the old file (#506).
		{"replaced, started once since", func(t *testing.T, s state) { replaceWithAnotherSignet(t, s.db, s.old) }, func(t *testing.T, s state) {
			refusedStart(t, s.c)
			if !gone(s.db + "-wal") {
				t.Fatal("the start left the WAL: update docs/server.md's steps")
			}
			move(t, s.db, filepath.Join(s.aside, "new.db"))
			logs, err := filepath.Glob(s.db + ".replaced-wal.*")
			if err != nil || len(logs) == 0 {
				t.Fatalf("no copy of the old WAL: %v", err)
			}
			newest := slices.Max(logs)
			leadsTo(t, 1, copied(t, s.old, ""), copied(t, s.old, newest))
			move(t, s.old, s.db)
			move(t, newest, s.db+"-wal")
		}},
		{"moved, its WAL deleted: the pre-upgrade copy", func(t *testing.T, s state) { move(t, s.db, s.old); must(t, os.Remove(s.db+"-wal")) }, func(t *testing.T, s state) {
			copies := copiesBeside(t, s.db)
			if len(copies) != 1 {
				t.Fatalf("pre-upgrade copies: %v", copies)
			}
			leadsTo(t, 1, copied(t, s.old, ""), copied(t, copies[0], ""))
			move(t, copies[0], s.db)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
			s := state{c: c, db: c.Signets[0].Database, aside: t.TempDir()}
			s.old = s.db + ".old"
			s.early = savedThenStopped(t, c, 2)
			s.late = crashLeftSaves(t, c, 3)
			needsUpgrade(t, &signetdb.Kind, once(func() { tc.change(t, s) }))
			refusedStart(t, c)
			tc.recover(t, s)
			startsAgain(t, c)
			holdsSaves(t, s.db, s.early)
			holdsSaves(t, s.db, s.late)
			sound(t, s.db, true)
		})
	}
}

// compared runs a comparison command from docs/server.md as written, on a
// copy, and returns the integrity check's answer and then each column, or
// nil where sqlite3 isn't installed.
func compared(t *testing.T, block, file string) []string {
	t.Helper()
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Log("sqlite3 isn't installed: the comparison isn't checked")
		return nil
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "server.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, after, ok := strings.Cut(string(raw), "<!-- "+block+" -->\n```sh\n")
	command, _, closed := strings.Cut(after, "\n```")
	if !ok || !closed {
		t.Fatalf("docs/server.md has no %s block", block)
	}
	out, err := exec.Command("sh", "-c", strings.ReplaceAll(command, "COPY", file)).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v %s", block, err, out)
	}
	return strings.Split(strings.Replace(strings.TrimRight(string(out), "\n"), "\n", "|", 1), "|")
}

// savesShown is the number of saves a signet comparison printed.
func savesShown(t *testing.T, got []string) int {
	t.Helper()
	n, err := strconv.Atoi(got[1])
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// leadsTo fails unless the signet comparison says to use copies[want]: the
// one with the most saves, then the newest.
func leadsTo(t *testing.T, want int, copies ...string) {
	t.Helper()
	best, most := -1, ""
	for i, file := range copies {
		got := compared(t, "compare-signet", file)
		if got == nil {
			return
		}
		if len(got) != 3 || got[0] != "ok" {
			t.Fatalf("the comparison of copy %d: %v", i, got)
		}
		if key := fmt.Sprintf("%09d %s", savesShown(t, got), got[2]); key > most {
			best, most = i, key
		}
	}
	if best != want {
		t.Errorf("the comparison leads to copy %d, want %d", best, want)
	}
}

func replaceWithAnotherSignet(t *testing.T, db, old string) {
	t.Helper()
	other := testfixture.NewServerSignet(t, "beta").Database
	must(t, os.Rename(db, old))
	must(t, os.Rename(other, db))
}

// The starts a service makes by itself after a refusal do no harm to a moved
// or deleted signet.db, or a server.db moved or deleted with its WAL left:
// they refuse, make no file and leave the WAL as it was.
func TestRefusalRepeatedLeavesALeftoverWALAlone(t *testing.T) {
	for _, role := range []string{roleServer, roleSignet} {
		for _, change := range fileChanges() {
			if change.name != "moved" && change.name != "deleted" {
				continue
			}
			t.Run(role+" "+change.name, func(t *testing.T) {
				c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
				db, kind := c.ServerDB(), &serverdb.Kind
				if role == roleServer {
					crashLeftDevices(t, c)
				} else {
					db, kind = c.Signets[0].Database, &signetdb.Kind
					crashLeftSaves(t, c, 3)
				}
				needsUpgrade(t, kind, once(func() { change.do(t, db) }))
				refusedStart(t, c)
				before, err := os.ReadFile(db + "-wal")
				if err != nil || len(before) == 0 {
					t.Fatalf("the leftover WAL: %d bytes, %v", len(before), err)
				}
				for range 2 {
					refusedStart(t, c)
				}
				if after, err := os.ReadFile(db + "-wal"); err != nil || string(after) != string(before) {
					t.Errorf("another start changed the leftover WAL: %v", err)
				}
				if !gone(db) {
					t.Error("another start made a file at the path")
				}
			})
		}
	}
}

// server.db moved with no WAL left; the next start makes an empty one, which
// records a client and is then killed. The WAL at the path is the new file's,
// so it goes aside with it, and the old file comes back alone with every
// client.
func TestRecoversServerDBMovedBeforeAnEmptyOneWasMade(t *testing.T) {
	c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
	db, aside := c.ServerDB(), t.TempDir()
	clients := crashLeftDevices(t, c)
	needsUpgrade(t, &signetdb.Kind, once(func() { must(t, os.Rename(db, db+".old")) }))
	if got := refusedStart(t, c); got != unreadable {
		t.Fatalf("the refusal: %s", got)
	}
	s, err := newServer(c, &syncBuffer{}, fastTiming)
	if err != nil {
		t.Fatalf("the start without server.db: %v", err)
	}
	h := httptest.NewServer(s.Handler())
	session := connect(t, h, "/mcp", writeToken)
	receipt(t, mustText(t, session, rememberArgs("on-the-empty-one-1", "Saved")))
	leaveAsKilled(t, db, func() { session.Close(); h.Close(); s.Close() })
	if got := deviceKeys(t, db, true); len(got) != 1 {
		t.Fatalf("the new server.db holds %v, want one client", got)
	}
	old := compared(t, "compare-server", copied(t, db+".old", ""))
	made := compared(t, "compare-server", copied(t, db, db+"-wal"))
	if (old != nil || made != nil) && (len(old) != 6 || old[0] != "ok" || old[4] != "3" || len(made) != 6 || made[0] != "ok" || made[4] != "1") {
		t.Errorf("the comparison shows %v for the old file and %v for the new one", old, made)
	}
	for _, suffix := range []string{"", "-wal"} {
		must(t, os.Rename(db+suffix, filepath.Join(aside, "server.db"+suffix)))
	}
	must(t, os.Rename(db+".old", db))
	startsAgain(t, c)
	if got := deviceKeys(t, db, false); !slices.Equal(got, clients) {
		t.Errorf("recovered server.db holds %v, want %v", got, clients)
	}
	sound(t, db, false)
}

// Recovery of a signet that has a backup, by the steps in docs/server.md. The
// backup has the first saves only.
func TestRecoversASignetWithABackup(t *testing.T) {
	for _, tc := range []struct {
		name        string
		crash       bool // the later saves are only in the WAL
		deleted     bool // else replaced, and started once since
		useOld, all bool // what the comparison leads to, and what comes back
	}{
		{"deleted", true, true, false, false},
		{"replaced, the later saves only in the WAL", true, false, false, false},
		{"replaced after a clean stop, the backup older", false, false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
			db, aside := c.Signets[0].Database, t.TempDir()
			withBackup := c
			withBackup.Backup = backupConfig(t, filepath.Join(t.TempDir(), "backup"))
			first := shippedSaves(t, withBackup, "first", 3)
			shipped, restored := first.saved, first.restore(t, time.Time{})
			var late map[string]string
			if tc.crash {
				late = crashLeftSaves(t, c, 2)
			} else {
				late = savedThenStopped(t, c, 2)
			}
			needsUpgrade(t, &signetdb.Kind, once(func() {
				if tc.deleted {
					must(t, os.Remove(db))
				} else {
					replaceWithAnotherSignet(t, db, db+".old")
				}
			}))
			refusedStart(t, c)
			if !tc.deleted {
				refusedStart(t, c) // the service's own restart
				if tc.useOld {
					leadsTo(t, 1, copied(t, restored, ""), copied(t, db+".old", ""))
				}
			}
			for _, suffix := range []string{"", "-wal", "-shm"} {
				if !gone(db + suffix) {
					must(t, os.Rename(db+suffix, filepath.Join(aside, "set-aside.db"+suffix)))
				}
			}
			if tc.useOld {
				must(t, os.Rename(db+".old", db))
			} else {
				must(t, os.Rename(restored, db))
			}
			startsAgain(t, c)
			holdsSaves(t, db, shipped)
			if tc.all {
				holdsSaves(t, db, late)
			}
			sound(t, db, true)
		})
	}
}

// A signet replaced by an older copy of itself and served since, which took a
// save and shipped it: the newest backup is of the replacement. Restored to
// just before the refusal, as docs/server.md says, it has every save the old
// file has, and the comparison isn't misled by the replacement's newer save.
func TestRecoversASignetServedSinceItWasReplaced(t *testing.T) {
	c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
	c.Backup = backupConfig(t, filepath.Join(t.TempDir(), "backup"))
	db := c.Signets[0].Database
	first := shippedSaves(t, c, "first", 1)
	older := copied(t, db, "")
	saved := shippedSaves(t, c, "second", 3)
	maps.Copy(saved.saved, first.saved)
	refusal := time.Now()
	must(t, os.Rename(db, db+".old"))
	must(t, os.Rename(older, db))
	latest := shippedSaves(t, c, "since", 1).restore(t, time.Time{})
	before := saved.restore(t, refusal)
	leadsTo(t, 1, copied(t, latest, ""), copied(t, before, ""))
	leadsTo(t, 1, copied(t, latest, ""), copied(t, db+".old", ""))
	must(t, os.Rename(db, filepath.Join(t.TempDir(), "set-aside.db")))
	must(t, os.Rename(before, db))
	c.Backup = nil
	startsAgain(t, c)
	holdsSaves(t, db, saved.saved)
	sound(t, db, true)
}

// shippedSet is saves whose backup is current, and what restores them.
type shippedSet struct {
	saved map[string]string
	dest  string
	keys  backup.Keys
}

// restore restores the signet's backup, to its last point at or before at
// when one is given.
func (b shippedSet) restore(t *testing.T, at time.Time) string {
	t.Helper()
	store, err := backup.Destination{Name: "local", Kind: "directory", Path: b.dest}.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	file := filepath.Join(t.TempDir(), "restored.db")
	if _, err := backup.Restore(context.Background(), store, "a", b.keys, backup.Target{At: at}, file); err != nil {
		t.Fatal(err)
	}
	return file
}

// shippedSaves makes n saves through a server with a backup, waits until
// every destination is current and stops the server.
func shippedSaves(t *testing.T, c Config, name string, n int) shippedSet {
	t.Helper()
	b := shippedSet{saved: map[string]string{}, dest: c.Backup.Destinations[0].Path}
	if err := os.MkdirAll(b.dest, 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The server unsets the key variables once it has read them.
	for _, v := range []string{c.Backup.IdentityEnv, c.Backup.SigningKeyEnv} {
		defer os.Setenv(v, os.Getenv(v))
	}
	s, h, _ := startServerUntil(t, ctx, c)
	b.keys = s.keys
	session := connect(t, h, "/mcp", writeToken)
	for i := range n {
		body := fmt.Sprintf("Shipped save %s %d", name, i)
		b.saved[receipt(t, mustText(t, session, rememberArgs(fmt.Sprintf("shipped-%s-%08d", name, i), body))).RecordID] = body
	}
	// "shipped" speaks of what is sealed, and right after a start of the run
	// before, so seal the last save and upload it first.
	ship := s.shipperOf("a")
	if _, err := ship.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if err := ship.Upload(ctx); err != nil {
		t.Fatal(err)
	}
	eventually(t, 20*time.Second, "every destination is current", func() bool {
		st, err := Status(context.Background(), c, nil)
		return err == nil && len(st[0].Backup) == 1 && st[0].Backup[0].State == "shipped"
	})
	session.Close()
	h.Close()
	cancel()
	s.wait()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return b
}

// A database replaced together with its -wal, as a folder copy or a restore
// script does: the refusal names both changes, so by docs/server.md's step 3
// the -wal at the path isn't the old file's, and goes aside with the new
// file. Paired with it, the old file loses saves and can still pass the
// integrity check.
func TestRecoversADatabaseReplacedWithItsWAL(t *testing.T) {
	for _, role := range []string{roleServer, roleSignet} {
		t.Run(role, func(t *testing.T) {
			c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
			db, kind := c.ServerDB(), &serverdb.Kind
			var clients []string
			var saved map[string]string
			// The files put at the path: an earlier state of the same
			// database, its newest rows only in its -wal.
			earlier := t.TempDir()
			keep := func() { locktest.Copy(t, earlier, db, db+"-wal") }
			if role == roleServer {
				clients = crashLeftDevices(t, c)
				keep()
				st, err := serverdb.Open(context.Background(), db)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := st.DB.Writer.Exec("INSERT INTO client_devices (signet_slug, device_key, device_id) VALUES ('a', 'client-4', 'device')"); err != nil {
					t.Fatal(err)
				}
				if err := st.Close(); err != nil {
					t.Fatal(err)
				}
				clients = append(clients, "client-4")
			} else {
				db, kind = c.Signets[0].Database, &signetdb.Kind
				saved = crashLeftSaves(t, c, 3)
				keep()
				maps.Copy(saved, savedThenStopped(t, c, 5))
			}
			old, aside := db+".old", t.TempDir()
			needsUpgrade(t, kind, once(func() {
				must(t, os.Rename(db, old))
				must(t, os.Remove(db+"-wal"))
				for _, suffix := range []string{"", "-wal"} {
					must(t, os.Rename(filepath.Join(earlier, filepath.Base(db)+suffix), db+suffix))
				}
			}))
			if got := refusedStart(t, c); !strings.Contains(got, " was replaced, and its write-ahead log was replaced,") {
				t.Errorf("the refusal: %s", got)
			}
			if role == roleSignet {
				// The check step 3 asks for: the file alone shows more.
				alone, pair := compared(t, "compare-signet", copied(t, old, "")), compared(t, "compare-signet", copied(t, old, db+"-wal"))
				if alone != nil && (alone[0] != "ok" || pair[0] == "ok" && !(savesShown(t, alone) > savesShown(t, pair))) {
					t.Errorf("the comparison shows %v for the old file alone and %v with the -wal at the path", alone, pair)
				}
			}
			for _, suffix := range []string{"", "-wal", "-shm"} {
				if !gone(db + suffix) {
					must(t, os.Rename(db+suffix, filepath.Join(aside, "set-aside.db"+suffix)))
				}
			}
			must(t, os.Rename(old, db))
			startsAgain(t, c)
			if role == roleServer {
				if got := deviceKeys(t, db, false); !slices.Equal(got, clients) {
					t.Errorf("recovered server.db holds %v, want %v", got, clients)
				}
			} else {
				holdsSaves(t, db, saved)
			}
			sound(t, db, role == roleSignet)
		})
	}
}
