package server

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/creed"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/signetdb/signettest"
	"github.com/acoz-labs/mandalore/internal/sqlstore/locktest"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// lastRig runs servers one after another on one configuration, as restarts
// do.
type lastRig struct {
	t      *testing.T
	c      Config
	db     string // signet a's
	env    map[string]string
	offset atomic.Int64 // the server's clock against the wall clock
	n      int

	s    *Server
	h    *httptest.Server
	logs *syncBuffer
	stop func()
}

func newLastRig(t *testing.T, backup bool) *lastRig {
	t.Helper()
	r := &lastRig{t: t, c: testConfig(t, testfixture.NewServerSignet(t, "alpha")), env: map[string]string{}}
	r.db = r.c.Signets[0].Database
	if backup {
		r.c.Backup = backupConfig(t, filepath.Join(t.TempDir(), "backup"))
		if err := os.Mkdir(r.c.Backup.Destinations[0].Path, 0700); err != nil {
			t.Fatal(err)
		}
		for _, v := range []string{r.c.Backup.IdentityEnv, r.c.Backup.SigningKeyEnv} {
			r.env[v] = os.Getenv(v)
		}
	}
	return r
}

func (r *lastRig) start() {
	r.t.Helper()
	for v, value := range r.env { // a server unsets them once read
		r.t.Setenv(v, value)
	}
	r.logs = &syncBuffer{}
	s, err := newServer(r.c, r.logs, fastTiming)
	if err != nil {
		r.t.Fatal(err)
	}
	s.clock = func() time.Time { return time.Now().Add(time.Duration(r.offset.Load())) }
	ctx, cancel := context.WithCancel(context.Background())
	s.Start(ctx)
	h := httptest.NewServer(s.Handler())
	r.s, r.h = s, h
	r.stop = func() { h.Close(); cancel(); s.wait(); s.Close() }
	r.t.Cleanup(r.stop)
}

func (r *lastRig) restart() { r.t.Helper(); r.stop(); r.start() }

// save saves n records over MCP, as c1.
func (r *lastRig) save(n int) {
	r.t.Helper()
	session := connect(r.t, r.h, r.c.mcpPath(r.c.Signets[0].Slug), writeToken)
	for range n {
		r.n++
		_, text := call(r.t, session, "memory_save", rememberArgs(fmt.Sprintf("last-write-request-%04d", r.n), fmt.Sprintf("Synthetic fact %d", r.n)))
		receipt(r.t, text)
	}
}

// aside copies the stopped signet.db and returns what puts the copy back.
func (r *lastRig) aside() (putBack func()) {
	r.t.Helper()
	noWAL(r.t, r.db, "a clean stop")
	raw, err := os.ReadFile(r.db)
	if err != nil {
		r.t.Fatal(err)
	}
	return func() {
		r.t.Helper()
		noWAL(r.t, r.db, "a clean stop")
		if err := os.WriteFile(r.db, raw, 0600); err != nil {
			r.t.Fatal(err)
		}
	}
}

type storedWrite struct {
	id  string
	at  int64
	via string
}

// writesIn reads a stopped signet's writes, oldest first, from the database
// file, with its -wal if wal, through a copy.
func writesIn(t *testing.T, path string, wal bool) []storedWrite {
	t.Helper()
	from := ""
	if wal {
		from = path + "-wal"
	}
	db, err := sql.Open("sqlite", "file:"+copied(t, path, from))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	return storedWrites(t, db)
}

func storedWrites(t *testing.T, db *sql.DB) (out []storedWrite) {
	t.Helper()
	rows, err := db.Query("SELECT write_id, at, via FROM writes ORDER BY rowid")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var w storedWrite
		if err := rows.Scan(&w.id, &w.at, &w.via); err != nil {
			t.Fatal(err)
		}
		out = append(out, w)
	}
	if rows.Err() != nil {
		t.Fatal(rows.Err())
	}
	return out
}

func newestOf(ws []storedWrite) string { return ws[len(ws)-1].id }

// live is the running server's writes for the signet at slug.
func (r *lastRig) live(slug string) []storedWrite {
	r.t.Helper()
	store, err := r.s.signets[r.c.mcpPath(slug)].memory.Store()
	if err != nil {
		r.t.Fatal(err)
	}
	return storedWrites(r.t, store.DB().Reader())
}

type servedRow struct {
	slug, id string
	missing  bool
}

// served reads upkeep.db's rows while the server is stopped; none without
// the file or the table.
func (r *lastRig) served() (out []servedRow) {
	r.t.Helper()
	if _, err := os.Stat(r.c.UpkeepDB()); err != nil {
		return nil
	}
	st, err := serverdb.OpenReadOnly(context.Background(), r.c.UpkeepDB())
	if err != nil {
		r.t.Fatal(err)
	}
	defer st.Close()
	return servedRows(r.t, st)
}

func servedRows(t *testing.T, st *serverdb.Store) (out []servedRow) {
	t.Helper()
	var table int
	if err := st.DB.Reader.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name = 'served_writes'").Scan(&table); err != nil || table == 0 {
		return nil
	}
	rows, err := st.DB.Reader.Query("SELECT signet_slug, write_id, missing_since IS NOT NULL FROM served_writes ORDER BY signet_slug, missing_since IS NOT NULL, missing_since")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var w servedRow
		if err := rows.Scan(&w.slug, &w.id, &w.missing); err != nil {
			t.Fatal(err)
		}
		out = append(out, w)
	}
	return out
}

// recordedIs fails unless the stopped server's record names id as the last
// write of signet a, so a silent start had something to compare.
func (r *lastRig) recordedIs(id string) {
	r.t.Helper()
	if got := r.served(); !slices.Contains(got, servedRow{"a", id, false}) {
		r.t.Fatalf("recorded %v, want the last write %s", got, id)
	}
}

const (
	lacks    = "lacks the last write this server recorded for it"
	expected = "This is expected after a deliberate restore of an older copy."
)

// notice returns signet a's notice, "" for none, having checked that the log
// and the health check agree.
func (r *lastRig) notice() string {
	r.t.Helper()
	res := r.s.lastWriteHealth(context.Background(), r.s.signets[r.c.mcpPath(r.c.Signets[0].Slug)])
	logged := strings.Count(r.logs.String(), lacks)
	switch {
	case res.State == serverdb.HealthOK && logged == 0:
		return ""
	case res.State == serverdb.HealthWarn && logged == 1 && strings.Contains(res.Message, lacks):
		return res.Message
	}
	r.t.Fatalf("health %+v, and the log has the notice %d times:\n%s", res, logged, r.logs)
	return ""
}

func (r *lastRig) silent() {
	r.t.Helper()
	if n := r.notice(); n != "" {
		r.t.Fatalf("a notice: %s", n)
	}
}

func inUTC(ns int64) string { return time.Unix(0, ns).UTC().Format("2006-01-02 15:04:05 UTC") }

// checkNotice checks the notice for the lost write everywhere it shows, over
// HTTP, and that the start and the server otherwise work as usual.
func (r *lastRig) checkNotice(lost storedWrite, before []storedWrite) {
	r.t.Helper()
	n := r.notice()
	newest := before[len(before)-1]
	for _, want := range []string{"signet a's database", lacks + ", made " + inUTC(lost.at), "was made " + inUTC(newest.at), expected, "The notice ends "} {
		if !strings.Contains(n, want) {
			r.t.Errorf("the notice lacks %q: %s", want, n)
		}
	}
	for _, leak := range []string{r.c.StateDir, r.db, lost.id} {
		if strings.Contains(n, leak) {
			r.t.Errorf("the notice holds %q", leak)
		}
	}
	if got := r.live("a"); !slices.Equal(got, before) {
		r.t.Errorf("the start changed the signet's writes: %v, want %v", got, before)
	}
	session := connect(r.t, r.h, "/mcp", writeToken)
	eventually(r.t, 10*time.Second, "signet_status shows the notice", func() bool {
		_, text := call(r.t, session, "signet_status", map[string]any{})
		return strings.Contains(text, lacks) && strings.Contains(text, expected) && strings.Contains(text, `"check":"last write","state":"warn"`)
	})
	if _, text := call(r.t, session, "memory_context", map[string]any{"event": "session-start", "shape": "text", "creed_version": creed.Version}); !strings.Contains(text, "warn (") || !strings.Contains(text, taskLastWrite) {
		r.t.Errorf("session start doesn't name the check:\n%s", text)
	}
	resp, err := http.Get(r.h.URL + "/healthz")
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	if body, _ := io.ReadAll(resp.Body); resp.StatusCode != http.StatusOK || string(body) != "warn\n" {
		r.t.Errorf("/healthz %d %q, want 200 and warn", resp.StatusCode, body)
	}
	r.save(1)
	if r.c.Backup != nil {
		eventually(r.t, 10*time.Second, "the backup ships", func() bool { return streamState(r.t, r.c, "a") == "shipped" })
	}
}

// Criterion 1: an older copy of a signet.db put back while the server was
// stopped is served as usual, with a notice.
func TestLastWriteMissingFromAnOlderCopy(t *testing.T) {
	r := newLastRig(t, true)
	r.start()
	r.save(2)
	r.stop()
	putBack := r.aside()
	r.start()
	r.silent()
	r.save(3)
	r.stop()
	ws := writesIn(t, r.db, false)
	r.recordedIs(newestOf(ws))
	putBack()
	before := writesIn(t, r.db, false)
	r.start()
	r.checkNotice(ws[len(ws)-1], before)
}

// Criterion 1: a write-ahead log deleted while the server was stopped. A
// clean stop leaves none, so the files are left as a kill leaves them.
func TestLastWriteMissingAfterADeletedWAL(t *testing.T) {
	r := newLastRig(t, false)
	r.start()
	r.save(2)
	r.restart()
	r.save(2)
	want := newestOf(r.live("a"))
	eventually(t, 10*time.Second, "the last write recorded", func() bool {
		return slices.Contains(servedRows(t, r.s.upkeep), servedRow{"a", want, false})
	})
	leaveAsKilled(t, r.db, r.stop)
	ws, before := writesIn(t, r.db, true), writesIn(t, r.db, false)
	if newestOf(ws) != want || len(before) != len(ws)-2 {
		t.Fatalf("%d writes with the WAL and %d without: the last saves aren't only in it", len(ws), len(before))
	}
	r.recordedIs(want)
	if err := os.Remove(r.db + "-wal"); err != nil {
		t.Fatal(err)
	}
	r.start()
	r.checkNotice(ws[len(ws)-1], before)
}

// Losing only a client's enrolment, a housekeeping write, gives a notice
// too (#502 plan review M1), though the client's next save puts its device
// back (#511). And a signet that never held a save has no time to show for
// one.
func TestLastWriteMissingEnrolment(t *testing.T) {
	for _, saves := range []int{0, 2} {
		t.Run(fmt.Sprintf("%d saves before", saves), func(t *testing.T) {
			r := newLastRig(t, false)
			r.start()
			r.save(saves)
			r.stop()
			putBack := r.aside()
			r.start()
			if err := r.s.signets["/mcp"].enroll(Client{ID: "approved", Name: "Synthetic client", Kind: "claude-code", Scope: ScopeReadWrite}); err != nil {
				t.Fatal(err)
			}
			r.stop()
			ws := writesIn(t, r.db, false)
			if ws[len(ws)-1].via != "system" {
				t.Fatalf("the enrolment was written via %s", ws[len(ws)-1].via)
			}
			r.recordedIs(newestOf(ws))
			putBack()
			before := writesIn(t, r.db, false)
			if len(before) != len(ws)-1 {
				t.Fatalf("%d writes lost, want the enrolment alone", len(ws)-len(before))
			}
			r.start()
			n := r.notice()
			held := "it held no saves when the server found this"
			if saves > 0 {
				held = "the newest save it held when the server found this was made " + inUTC(before[len(before)-1].at)
			}
			if !strings.Contains(n, lacks+", made "+inUTC(ws[len(ws)-1].at)+"; "+held+". "+expected) {
				t.Fatalf("notice: %s", n)
			}
		})
	}
}

// An older copy saved to elsewhere can have more writes than the file it
// replaces, and a later one. It still lacks the write.
func TestLastWriteMissingFromACopyWithMoreWrites(t *testing.T) {
	r := newLastRig(t, false)
	r.start()
	r.save(1)
	r.stop()
	putBack := r.aside()
	r.start()
	r.save(1)
	r.stop()
	ws := writesIn(t, r.db, false)
	r.recordedIs(newestOf(ws))
	putBack()
	m, err := OpenCLISignet(r.c, "a")
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if _, err := m.Remember(memory.Write{Kind: "fact", Summary: fmt.Sprintf("Saved elsewhere %d", i), Body: "Synthetic", Basis: "user-direction", Reason: "Synthetic"}); err != nil {
			t.Fatal(err)
		}
	}
	m.Close()
	before := writesIn(t, r.db, false)
	if last := before[len(before)-1]; len(before) <= len(ws) || last.at <= ws[len(ws)-1].at {
		t.Fatalf("the copy has %d writes to %d, the last at %d to %d", len(before), len(ws), last.at, ws[len(ws)-1].at)
	}
	r.start()
	r.checkNotice(ws[len(ws)-1], before)
}

// The newest save shown is a save: housekeeping in the copy, as an upgrade
// of an older schema writes at the start itself, isn't shown as one.
func TestLastWriteNoticeSkipsHousekeeping(t *testing.T) {
	r := newLastRig(t, false)
	r.start()
	r.save(1)
	r.stop()
	ws := writesIn(t, r.db, false)
	db, err := signetdb.Open(context.Background(), r.db, signetdb.Options{Now: func() time.Time { return time.Now().Add(time.Hour) }})
	if err != nil {
		t.Fatal(err)
	}
	device, err := db.Meta(context.Background(), "server_device_id")
	if err != nil {
		t.Fatal(err)
	}
	actor := signetdb.SystemActor
	if _, err := db.Write(context.Background(), signetdb.Provenance{DeviceID: device, Actor: &actor, Via: signetdb.ViaSystem}, func(*signetdb.Tx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	db.Close()
	putBack := r.aside()
	r.start()
	r.save(1)
	r.stop()
	putBack()
	r.start()
	if n := r.notice(); !strings.Contains(n, "was made "+inUTC(ws[len(ws)-1].at)) {
		t.Fatalf("notice: %s", n)
	}
}

// Criterion 4: the starts that must say nothing. Each checks what was
// recorded first, so none passes because nothing works.
func TestLastWriteSilentStarts(t *testing.T) {
	run := func(name string, f func(t *testing.T, r *lastRig)) {
		t.Run(name, func(t *testing.T) { f(t, newLastRig(t, false)) })
	}
	recordedAfter := func(r *lastRig) {
		r.t.Helper()
		r.silent()
		r.save(1)
		r.stop()
		r.recordedIs(newestOf(writesIn(r.t, r.db, false)))
	}
	run("first start", func(t *testing.T, r *lastRig) {
		if got := r.served(); got != nil {
			t.Fatalf("rows before the first start: %v", got)
		}
		r.start()
		recordedAfter(r)
	})
	for _, how := range []string{"missing", "new"} {
		run("upkeep.db "+how, func(t *testing.T, r *lastRig) {
			r.start()
			r.save(2)
			r.stop()
			putBack := r.aside()
			r.start()
			r.save(1)
			r.stop()
			// With an older copy, so only the missing record keeps it silent.
			putBack()
			for _, suffix := range []string{"", "-wal", "-shm"} {
				os.Remove(r.c.UpkeepDB() + suffix)
			}
			if how == "new" {
				st, err := serverdb.Create(context.Background(), r.c.UpkeepDB())
				if err != nil {
					t.Fatal(err)
				}
				st.Close()
			}
			if got := r.served(); got != nil {
				t.Fatalf("rows left: %v", got)
			}
			r.start()
			recordedAfter(r)
		})
	}
	run("clean restart", func(t *testing.T, r *lastRig) {
		r.start()
		r.save(2)
		r.stop()
		r.recordedIs(newestOf(writesIn(t, r.db, false)))
		r.start()
		r.silent()
	})
	run("upgrade", func(t *testing.T, r *lastRig) {
		r.start()
		r.save(2)
		r.stop()
		signettest.RollBack(t, r.db, len(signetdb.Kind.Steps)-1)
		r.recordedIs(newestOf(writesIn(t, r.db, false)))
		r.start()
		r.silent()
		if copies, _ := filepath.Glob(r.db + ".pre-v*"); len(copies) != 1 {
			t.Fatalf("the start upgraded nothing: %v", copies)
		}
	})
	run("kill", func(t *testing.T, r *lastRig) {
		r.start()
		r.save(2)
		want := newestOf(r.live("a"))
		eventually(t, 10*time.Second, "the last write recorded", func() bool {
			return slices.Contains(servedRows(t, r.s.upkeep), servedRow{"a", want, false})
		})
		leaveAsKilled(t, r.db, r.stop)
		if n := len(writesIn(t, r.db, true)) - len(writesIn(t, r.db, false)); n == 0 {
			t.Fatal("no write was left in the WAL alone")
		}
		r.recordedIs(want)
		r.start()
		r.silent()
	})
	// A kill between a signet's commit and its recording, and an older
	// version run after a rollback, both leave writes nothing recorded.
	run("unrecorded writes", func(t *testing.T, r *lastRig) {
		r.start()
		r.save(1)
		r.stop()
		recorded := newestOf(writesIn(t, r.db, false))
		m, err := OpenCLISignet(r.c, "a")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.Remember(memory.Write{Kind: "fact", Summary: "Unrecorded", Body: "Synthetic", Basis: "user-direction", Reason: "Synthetic"}); err != nil {
			t.Fatal(err)
		}
		m.Close()
		if newestOf(writesIn(t, r.db, false)) == recorded {
			t.Fatal("the write wasn't made")
		}
		r.recordedIs(recorded)
		r.start()
		r.silent()
	})
	rename := func(r *lastRig, slug string) {
		r.c.Signets = slices.Clone(r.c.Signets)
		r.c.Signets[0].Slug = slug
		for i := range r.c.TestClients {
			r.c.TestClients[i].Signets = []string{slug}
		}
	}
	run("renamed signet", func(t *testing.T, r *lastRig) {
		r.start()
		r.save(2)
		r.stop()
		r.recordedIs(newestOf(writesIn(t, r.db, false)))
		rename(r, "renamed")
		r.start()
		r.silent()
	})
	// Two slugs may serve copies of one signet: neither's writes are the
	// other's.
	run("copies at two slugs", func(t *testing.T, r *lastRig) {
		db := filepath.Join(t.TempDir(), "copy.db")
		raw, err := os.ReadFile(r.db)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(db, raw, 0600); err != nil {
			t.Fatal(err)
		}
		r.c.Signets = append(r.c.Signets, SignetConfig{Slug: "b", Database: db, SignetID: r.c.Signets[0].SignetID})
		r.start()
		r.save(1)
		saveRecord(t, r.s.signets["/s/b/mcp"], 1)
		r.stop()
		a, b := newestOf(writesIn(t, r.db, false)), newestOf(writesIn(t, db, false))
		if got := r.served(); a == b || !slices.Equal(got, []servedRow{{"a", a, false}, {"b", b, false}}) {
			t.Fatalf("recorded %v, want %s and %s", got, a, b)
		}
		r.start()
		r.silent()
	})
	run("new signet at an old slug", func(t *testing.T, r *lastRig) {
		r.start()
		r.save(2)
		r.stop()
		r.recordedIs(newestOf(writesIn(t, r.db, false)))
		other := testfixture.NewServerSignet(t, "another")
		r.c.Signets = []SignetConfig{{Slug: "a", Database: other.Database, SignetID: other.SignetID}}
		r.db = other.Database
		r.start()
		r.silent()
		// Through the service: server.db still names this slug's client by
		// its device in the old signet.
		saveRecord(t, r.s.signets["/mcp"], 1)
		r.stop()
		r.recordedIs(newestOf(writesIn(t, r.db, false)))
	})
	run("removed signet", func(t *testing.T, r *lastRig) {
		r.start()
		r.save(2)
		r.stop()
		old := newestOf(writesIn(t, r.db, false))
		r.recordedIs(old)
		other := testfixture.NewServerSignet(t, "remaining")
		r.c.Signets = []SignetConfig{{Slug: "b", Database: other.Database, SignetID: other.SignetID}}
		for i := range r.c.TestClients {
			r.c.TestClients[i].Signets = []string{"b"}
		}
		r.start()
		r.silent()
		r.stop()
		r.recordedIs(old)
	})
}

// How a notice ends (criterion 3), and what doesn't end it.
func TestLastWriteNoticeEnds(t *testing.T) {
	r := newLastRig(t, false)
	r.start()
	r.save(1)
	r.stop()
	oldest := r.aside()
	r.start()
	r.save(2)
	r.stop()
	newer, lost := r.aside(), writesIn(t, r.db, false)
	oldest()
	r.start()
	first := r.notice()
	if !strings.Contains(first, inUTC(lost[len(lost)-1].at)) {
		t.Fatalf("notice: %s", first)
	}
	// A second restart before any save, then new saves and a third: the
	// same notice, with the same dates.
	r.offset.Store(int64(time.Hour))
	r.restart()
	if n := r.notice(); n != first {
		t.Fatalf("after a second restart: %s\nwas: %s", n, first)
	}
	time.Sleep(time.Until(time.Unix(0, lost[len(lost)-1].at).Truncate(time.Second).Add(time.Second)))
	r.save(1)
	r.restart()
	if n := r.notice(); n != first {
		t.Fatalf("after a new save: %s\nwas: %s", n, first)
	}
	// A second restore, with the clock moved back meanwhile: the save just
	// made is missing too, and is the one shown; the first is counted.
	r.offset.Store(-int64(time.Hour))
	r.stop()
	between := writesIn(t, r.db, false)
	if inUTC(between[len(between)-1].at) == inUTC(lost[len(lost)-1].at) {
		t.Fatal("the two losses would read the same")
	}
	oldest()
	r.start()
	if n := r.notice(); !strings.Contains(n, inUTC(between[len(between)-1].at)) || !strings.HasSuffix(n, "Earlier notices still standing: 1.") {
		t.Fatalf("after a second restore: %s", n)
	}
	// The newer file back: its notice ends. The save made meanwhile on the
	// older copy isn't in it, so that notice stays.
	r.stop()
	newer()
	r.start()
	if n := r.notice(); !strings.Contains(n, inUTC(between[len(between)-1].at)) || strings.Contains(n, "Earlier notices") {
		t.Fatalf("with the newer file back: %s", n)
	}
	r.stop()
	if got := r.served(); len(got) != 2 {
		t.Fatalf("rows: %v", got)
	}
}

// With no save made on the older copy, the newer file ends every notice.
func TestLastWriteNewerFileBack(t *testing.T) {
	r := newLastRig(t, false)
	r.start()
	r.save(1)
	r.stop()
	older := r.aside()
	r.start()
	r.save(1)
	r.stop()
	newer := r.aside()
	older()
	r.start()
	if r.notice() == "" {
		t.Fatal("no notice for the older copy")
	}
	r.stop()
	newer()
	r.start()
	r.silent()
}

// The notice ends by itself after 7 days, while the server runs, and no
// session start calls that a recovery: the write is still missing (#502 plan
// review M2).
func TestLastWriteNoticeExpires(t *testing.T) {
	r := newLastRig(t, false)
	r.start()
	r.save(1)
	r.stop()
	older := r.aside()
	r.start()
	r.save(1)
	r.stop()
	older()
	r.start()
	if r.notice() == "" {
		t.Fatal("no notice for the older copy")
	}
	session := connect(t, r.h, "/mcp", writeToken)
	begin := func() string {
		_, text := call(t, session, "memory_context", map[string]any{"event": "session-start", "shape": "text", "creed_version": creed.Version})
		return text
	}
	state := func(want string) func() bool {
		return func() bool { return healthOf(t, r.c)["a/"+taskLastWrite].State == want }
	}
	eventually(t, 10*time.Second, "the warning", state(serverdb.HealthWarn))
	if text := begin(); !strings.Contains(text, taskLastWrite) {
		t.Fatalf("session start:\n%s", text)
	}
	r.offset.Store(int64(lastWriteNotice - time.Minute))
	if res := r.s.lastWriteHealth(context.Background(), r.s.signets["/mcp"]); res.State != serverdb.HealthWarn {
		t.Fatalf("a minute before its end: %+v", res)
	}
	r.offset.Store(int64(lastWriteNotice + time.Second))
	// The scheduler keeps the wall clock: make the check due.
	if _, err := r.s.upkeep.DB.Writer.Exec("UPDATE jobs_schedule SET next_run_at = 0 WHERE task = ?", taskLastWrite); err != nil {
		t.Fatal(err)
	}
	eventually(t, 10*time.Second, "the end of the notice", state(serverdb.HealthOK))
	if text := begin(); strings.Contains(text, taskLastWrite) {
		t.Fatalf("session start after the end:\n%s", text)
	}
	r.restart()
	r.silent()
	r.stop()
	if got := r.served(); len(got) != 1 || got[0].missing {
		t.Fatalf("rows after the end: %v", got)
	}
}

// Newest is the order of the writes, not their times: a save made after the
// clock moved back is recorded, by a loop pass as well as at the stop.
func TestLastWriteClockMovedBack(t *testing.T) {
	signettest.PlantsWrites(t)
	r := newLastRig(t, false)
	m, err := memory.OpenDB(r.db, memory.DBOptions{})
	if err != nil {
		t.Fatal(err)
	}
	m.Close()
	db, err := signetdb.Open(context.Background(), r.db, signetdb.Options{Now: func() time.Time { return time.Now().Add(time.Hour) }})
	if err != nil {
		t.Fatal(err)
	}
	device, _ := db.Meta(context.Background(), "server_device_id")
	actor := "Synthetic Owner"
	ahead, err := db.Write(context.Background(), signetdb.Provenance{DeviceID: device, Actor: &actor, Via: signetdb.ViaCLI}, func(*signetdb.Tx) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	r.start()
	if got := servedRows(t, r.s.upkeep); !slices.Equal(got, []servedRow{{"a", ahead, false}}) {
		t.Fatalf("recorded at the start: %v, want %s", got, ahead)
	}
	r.save(1)
	want := newestOf(r.live("a"))
	eventually(t, 10*time.Second, "the later save recorded", func() bool {
		return slices.Equal(servedRows(t, r.s.upkeep), []servedRow{{"a", want, false}})
	})
}

// A clean stop records what the loop hadn't yet.
func TestLastWriteRecordedAtAStop(t *testing.T) {
	c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
	slow := fastTiming
	slow.debounce = time.Hour
	s, err := newServer(c, &syncBuffer{}, slow)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.Start(ctx)
	saveRecord(t, s.signets["/mcp"], 1)
	cancel()
	s.wait()
	s.Close()
	r := &lastRig{t: t, c: c}
	r.recordedIs(newestOf(writesIn(t, c.Signets[0].Database, false)))
}

// Writes reach the record whichever path makes them: a tool and the
// enrolment before it, pushed adoption, and a command beside the server.
// TestDroidTidyEndToEnd checks the droid's.
func TestLastWriteEveryPath(t *testing.T) {
	e, _ := startPush(t)
	g := e.s.signets["/mcp"]
	store, err := g.memory.Store()
	if err != nil {
		t.Fatal(err)
	}
	last := func() storedWrite { ws := storedWrites(t, store.DB().Reader()); return ws[len(ws)-1] }
	for _, p := range []struct {
		via string
		do  func()
	}{
		{"system", func() {
			if err := g.enroll(Client{ID: "approved", Name: "Synthetic client", Kind: "claude-code"}); err != nil {
				t.Fatal(err)
			}
		}},
		{"mcp", func() {
			_, text := call(t, connect(t, e.h, "/mcp", writeToken), "memory_save", rememberArgs("every-path-request-1", "Synthetic"))
			receipt(t, text)
		}},
		{"adoption", func() {
			if status, out := e.push(t, "pushed", e.token, map[string]any{"upserts": []any{item("a", "apple")}}); status != 200 {
				t.Fatalf("push: %d %v", status, out)
			}
		}},
		{"cli", func() {
			m, err := OpenCLISignet(e.c, "a")
			if err != nil {
				t.Fatal(err)
			}
			defer m.Close()
			if _, err := m.Remember(memory.Write{Kind: "fact", Summary: "From the command line", Body: "Synthetic", Basis: "user-direction", Reason: "Synthetic"}); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		was := last()
		p.do()
		now := last()
		if now.id == was.id || now.via != p.via {
			t.Fatalf("%s: the newest write is %+v", p.via, now)
		}
		eventually(t, 10*time.Second, "the "+p.via+" write recorded", func() bool { return lastRecorded(t, e.s, "a") == now.id })
	}
}

func lastRecorded(t *testing.T, s *Server, slug string) string {
	t.Helper()
	for _, w := range servedRows(t, s.upkeep) {
		if w.slug == slug && !w.missing {
			return w.id
		}
	}
	return ""
}

// An upkeep.db whose record can't be read or written stops no start and no
// save, and the evidence outlasts it: once it works again, the running
// server finds the loss.
func TestLastWriteRecordUnusable(t *testing.T) {
	for name, q := range map[string]struct{ breaks, mends string }{
		"unreadable": {"ALTER TABLE served_writes RENAME COLUMN write_id TO broken", "ALTER TABLE served_writes RENAME COLUMN broken TO write_id"},
		// Marking the write missing fails; the new last write would go in.
		"unwritable": {"CREATE TRIGGER broken BEFORE UPDATE ON served_writes BEGIN SELECT RAISE(ABORT, 'synthetic'); END", "DROP TRIGGER broken"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newLastRig(t, false)
			r.start()
			r.save(1)
			r.stop()
			older := r.aside()
			r.start()
			r.save(1)
			r.stop()
			lost := newestOf(writesIn(t, r.db, false))
			older()
			before := writesIn(t, r.db, false)
			held := before[len(before)-1].at
			st, err := serverdb.Open(context.Background(), r.c.UpkeepDB())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.DB.Writer.Exec(q.breaks); err != nil {
				t.Fatal(err)
			}
			st.Close()
			r.start()
			// Notices give whole seconds: put the new saves in a later one.
			time.Sleep(time.Until(time.Unix(0, held).Truncate(time.Second).Add(time.Second)))
			r.save(2)
			time.Sleep(5 * fastTiming.debounce) // some passes that must not record
			if res := r.s.lastWriteHealth(context.Background(), r.s.signets["/mcp"]); res.State != serverdb.HealthWarn || strings.Contains(res.Message, lacks) {
				t.Errorf("health %+v", res)
			}
			if n := strings.Count(r.logs.String(), "cannot check or record its last write"); n != 1 {
				t.Errorf("the failure was logged %d times:\n%s", n, r.logs)
			}
			// The loss itself is known, and logged, when only storing it fails.
			if n := strings.Count(r.logs.String(), lacks); (n == 1) != (name == "unwritable") {
				t.Errorf("the notice was logged %d times:\n%s", n, r.logs)
			}
			if _, err := r.s.upkeep.DB.Writer.Exec(q.mends); err != nil {
				t.Fatal(err)
			}
			eventually(t, 10*time.Second, "the loss found once the record works", func() bool {
				return slices.Contains(servedRows(t, r.s.upkeep), servedRow{"a", lost, true})
			})
			// It describes the file the server started on, not the saves made
			// before the record worked: the log, written first, says the same.
			n := r.notice()
			if n == "" || !strings.Contains(r.logs.String(), n) || !strings.Contains(n, "was made "+inUTC(held)) {
				t.Errorf("notice %q, want the newest save %s as in the log:\n%s", n, inUTC(held), r.logs)
			}
		})
	}
}

// Another program holding upkeep.db's write lock at the start: the start's
// comparison waits once, not once a signet, and logs the loss; no save is
// recorded over the lost write; and once the lock goes, the notice describes
// the file the start found, not a save made since.
func TestLastWriteRecordLocked(t *testing.T) {
	r := newLastRig(t, false)
	for _, slug := range []string{"b", "c", "d"} {
		sig := testfixture.NewServerSignet(t, "extra "+slug)
		r.c.Signets = append(r.c.Signets, SignetConfig{Slug: slug, Database: sig.Database, SignetID: sig.SignetID})
	}
	r.start()
	r.save(1)
	r.stop()
	older := r.aside()
	r.start()
	r.save(1)
	r.stop()
	lost := newestOf(writesIn(t, r.db, false))
	older()
	before := writesIn(t, r.db, false)
	held := before[len(before)-1].at

	logs := &syncBuffer{}
	s, err := newServer(r.c, logs, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	release := locktest.HoldWriteLock(t, r.c.UpkeepDB())
	began := time.Now()
	s.recordWrites(context.Background())
	// Four signets waiting in turn take a second; the bound leaves room for
	// a loaded machine only below that.
	if took := time.Since(began); took >= 4*lastWriteWait {
		t.Errorf("one pass over 4 signets took %s behind the lock, want about %s", took, lastWriteWait)
	}
	// Every other start-time write waits out the writer's own 5 s, so that is
	// shortened for the start.
	if err := s.upkeep.DB.SetWriteWait(20 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.Start(ctx)
	defer func() { cancel(); s.wait(); s.Close() }()
	time.Sleep(time.Until(time.Unix(0, held).Truncate(time.Second).Add(time.Second)))
	saveRecord(t, s.signets["/s/a/mcp"], 1)
	time.Sleep(3 * lastWriteWait) // some passes behind the lock
	for _, w := range servedRows(t, s.upkeep) {
		if w.slug == "a" && w != (servedRow{"a", lost, false}) {
			t.Fatalf("a row while locked: %v", w)
		}
	}
	if n := strings.Count(logs.String(), lacks); n != 1 {
		t.Errorf("the notice was logged %d times behind the lock:\n%s", n, logs)
	}
	release()
	eventually(t, 10*time.Second, "the loss stored once the lock is gone", func() bool {
		return slices.Contains(servedRows(t, s.upkeep), servedRow{"a", lost, true})
	})
	res := s.lastWriteHealth(context.Background(), s.signets["/s/a/mcp"])
	if res.State != serverdb.HealthWarn || !strings.Contains(res.Message, "was made "+inUTC(held)) {
		t.Fatalf("health %+v, want the newest save %s", res, inUTC(held))
	}
}
