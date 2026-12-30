package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/acoz-labs/mandalore/internal/sqlstore"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

func reportNamed(t *testing.T, name string) reportCommand {
	t.Helper()
	for _, c := range reportCommands() {
		if c.name == name {
			return c
		}
	}
	t.Fatalf("no command %q", name)
	return reportCommand{}
}

// edit runs statements on a closed database, without its triggers.
func edit(t *testing.T, db *sql.DB, statements ...string) {
	t.Helper()
	db.SetMaxOpenConns(1)
	rows, err := db.Query("SELECT 'DROP TRIGGER \"' || name || '\"' FROM sqlite_schema WHERE type = 'trigger'")
	if err != nil {
		t.Fatal(err)
	}
	var all []string
	for rows.Next() {
		var q string
		if err := rows.Scan(&q); err != nil {
			t.Fatal(err)
		}
		all = append(all, q)
	}
	rows.Close()
	for _, q := range append(all, statements...) {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

func openRaw(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=rw&_pragma=foreign_keys(0)&_pragma=wal_autocheckpoint(0)")
	if err != nil {
		t.Fatal(err)
	}
	return db
}

// change edits a closed database's file.
func change(t *testing.T, path string, statements ...string) {
	t.Helper()
	db := openRaw(t, path)
	defer db.Close()
	edit(t, db, statements...)
}

// logged leaves statements only in a -wal beside the database, as a killed
// writer does. The database file keeps its number.
func logged(t *testing.T, path string, statements ...string) {
	t.Helper()
	db := openRaw(t, path)
	edit(t, db, statements...)
	file, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	wal, err := os.ReadFile(path + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string][]byte{path: file, path + "-wal": wal} {
		if err := os.WriteFile(name, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

// settle stops and starts the scene's server, so no log is left.
func (s scene) settle(t *testing.T) {
	t.Helper()
	serveScene(t, s.config()).end(syscall.SIGTERM)
	for db := range s.records() {
		if logContent(t, db) != "" {
			t.Fatalf("a stopped server left a log beside %s", filepath.Base(db))
		}
	}
}

func imported(t *testing.T, archive string) (records int) {
	t.Helper()
	into := filepath.Join(t.TempDir(), "imported")
	if got := runProgram(t, "", "signet", "import", archive, "--into", into); got.code != 0 {
		t.Fatalf("import: %s", got.stdout)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(into, "signet.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.QueryRow("SELECT count(*) FROM records").Scan(&records); err != nil {
		t.Fatal(err)
	}
	return records
}

// The rows that are only in a killed server's -wal are in the results.
func TestReportsShowWhatOnlyTheLogHolds(t *testing.T) {
	l := crashed(t)
	if got := runProgram(t, `{"limit":50}`, "call", "memory_recall", "--config", l.config()); !strings.Contains(got.stdout, "Only in the log 0") || !strings.Contains(got.stdout, "Only in the log 1") || got.stderr != "" {
		t.Errorf("recall: %s / %s", got.stdout, got.stderr)
	}
	if got := runProgram(t, "", "server", "clients", "list", "--config", l.oauth()); !strings.Contains(got.stdout, l.kept) || strings.Contains(got.stdout, l.revoked) || got.stderr != "" {
		t.Errorf("clients: %s / %s", got.stdout, got.stderr)
	}
	archive := filepath.Join(t.TempDir(), "archive.tar.zst")
	got := runProgram(t, "", "signet", "export", l.signet(), "--out", archive)
	if got.code != 0 || !strings.Contains(got.stderr, warnUndecided) {
		t.Fatalf("export: %s / %s", got.stdout, got.stderr)
	}
	if n := imported(t, archive); n != 6 {
		t.Errorf("the archive holds %d records, want 6", n)
	}
	if m := manifestOf(t, archive); len(m) != 1 || !strings.Contains(m[0], warnUndecided) {
		t.Errorf("the manifest's warnings: %q", m)
	}
}

// An archive without the saves a damaged log holds says so itself.
func TestAnExportBesideADamagedLogSaysSo(t *testing.T) {
	l := crashed(t)
	spoilLog(t, l.signet(), 20)
	archive := filepath.Join(t.TempDir(), "archive.tar.zst")
	got := runProgram(t, "", "signet", "export", l.signet(), "--out", archive)
	if got.code != 0 || !strings.Contains(got.stderr, warnDamagedLog) {
		t.Fatalf("export: exit %d, %s / %s", got.code, got.stdout, got.stderr)
	}
	if m := manifestOf(t, archive); len(m) != 1 || !strings.Contains(m[0], warnDamagedLog) {
		t.Errorf("the manifest's warnings: %q", m)
	}
	if n := imported(t, archive); n >= 6 {
		t.Errorf("the archive holds %d records: the damaged log was read", n)
	}
}

// server.db was never replaced and its log's end is cut: the message leaves
// the log in place, and a client revoked in it stays revoked after a start.
func TestACutLogKeepsARevokedClientOut(t *testing.T) {
	l := crashed(t)
	cutEnd(t, l.server())
	list := func() said { return runProgram(t, "", "server", "clients", "list", "--config", l.oauth()) }
	got := list()
	if !strings.Contains(got.stderr, warnCutEnd) || !strings.Contains(got.stderr, "Then start it with the log in place.") {
		t.Errorf("before the start: %s", got.stderr)
	}
	if strings.Contains(got.stdout, l.revoked) || !strings.Contains(got.stdout, "Revoked last") {
		t.Errorf("the cut end took something else than the last revocation: %s", got.stdout)
	}
	serveScene(t, l.oauth()).end(syscall.SIGTERM)
	if got = list(); got.stderr != "" || strings.Contains(got.stdout, l.revoked) || !strings.Contains(got.stdout, l.kept) {
		t.Errorf("after the start: %s / %s", got.stdout, got.stderr)
	}
}

// server status checks every database before it refuses, and names each.
func TestStatusNamesEveryDatabaseItRefuses(t *testing.T) {
	l := crashed(t)
	put(t, l.other.like(l.scene, l.signet()), l.signet())
	if err := os.Remove(l.records()[l.upkeep()]); err != nil {
		t.Fatal(err)
	}
	got := runProgram(t, "", "server", "status", "--config", l.config())
	if got.code != 1 || got.out.Error.Code != "server.invalid" || !strings.Contains(got.message(), "beside signet primary's signet.db isn't its own") ||
		len(got.out.Warnings) != 1 || !strings.Contains(got.out.Warnings[0], "beside upkeep.db") {
		t.Errorf("one refused, one undecided: %s", got.stdout)
	}
	put(t, os.DevNull, l.upkeep())
	got = runProgram(t, "", "server", "status", "--config", l.config())
	if !strings.Contains(got.message(), "beside signet primary's signet.db isn't its own") || !strings.Contains(got.message(), "beside upkeep.db isn't its own") {
		t.Errorf("two refused: %s", got.stdout)
	}
}

// A command that holds another file's -wal open silences no other command.
func TestAHeldCommandSilencesNoOther(t *testing.T) {
	l := crashed(t)
	put(t, l.signet(), l.signet())
	put(t, l.server(), l.server())
	for _, db := range []string{l.signet(), l.server()} { // this process isn't a server
		held, err := sql.Open("sqlite", "file:"+db+"?mode=ro")
		if err != nil {
			t.Fatal(err)
		}
		defer held.Close()
		var n int
		if err := held.QueryRow("SELECT count(*) FROM sqlite_schema").Scan(&n); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range reportCommands() {
		if got := l.run(t, c, l.scene); c.path {
			c.check(t, got, warnUndecided)
		} else {
			c.check(t, got, "", refuseMoved)
		}
	}
}

// Beside a running server nothing changes: no command warns or fails while
// it saves, and each sees the newest save.
func TestReportsBesideARunningServer(t *testing.T) {
	l := crashed(t)
	r := serveScene(t, l.config())
	var saved []string
	for i, c := range reportCommands() {
		if strings.HasPrefix(c.name, "server clients") {
			continue // this server has no OAuth; the next test's has
		}
		summary := fmt.Sprintf("Beside a server %d", i)
		r.save(summary)
		saved = append(saved, summary)
		before := string(mustRead(t, l.signet()))
		got := l.run(t, c, l.scene)
		if !c.fails {
			c.check(t, got, "")
		} else if got.stderr != "" || strings.Contains(got.stdout, "write-ahead") {
			t.Errorf("%s: %s / %s", c.name, got.stdout, got.stderr)
		}
		if string(mustRead(t, l.signet())) != before {
			t.Logf("%s: the server checkpointed meanwhile", c.name)
		}
	}
	got := runProgram(t, `{"limit":50,"budget_bytes":32768}`, "call", "memory_recall", "--config", l.config())
	for _, s := range saved {
		if !strings.Contains(got.stdout, `"`+s+`"`) {
			t.Errorf("recall beside the server lacks %q: %.400s", s, got.stdout)
			break
		}
	}
	// While it stops, starts and is killed, a command may read a leftover
	// log, but never fails.
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.end(syscall.SIGTERM)
		for i := range 4 {
			next := program(context.Background(), "serve", "--config", l.config())
			if next.Start() != nil {
				return
			}
			for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
				if resp, err := http.Get("http://" + r.address + "/healthz"); err == nil {
					resp.Body.Close()
					break
				}
			}
			if i%2 == 1 {
				killServer(t, next)
				continue
			}
			_ = next.Process.Signal(syscall.SIGTERM)
			_ = next.Wait()
		}
	}()
	for n := 0; ; n++ {
		select {
		case <-done:
			t.Logf("%d commands ran beside starts and stops", n)
			return
		default:
		}
		for _, name := range []string{"adopt list", "server status", "signet check"} {
			if got := l.run(t, reportNamed(t, name), l.scene); got.code != 0 {
				t.Errorf("%s beside a start or stop: %s", name, got.stdout)
			}
		}
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// server clients list beside a running OAuth server, and without a server.db,
// which it neither creates nor reads as one without clients.
func TestClientsListBesideAServerAndWithoutAFile(t *testing.T) {
	l := crashed(t)
	r := serveScene(t, l.oauth())
	id := r.register("Just registered")
	if got := runProgram(t, "", "server", "clients", "list", "--config", l.oauth()); !strings.Contains(got.stdout, id) || got.stderr != "" || got.code != 0 {
		t.Errorf("beside a server: %s / %s", got.stdout, got.stderr)
	}
	r.end(syscall.SIGTERM)
	state := filepath.Dir(l.server())
	if err := os.RemoveAll(state); err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"json", "text"} {
		got := runProgram(t, "", "server", "clients", "list", "--config", l.oauth(), "--format", format)
		if got.code != 1 || !strings.Contains(got.stdout, "server.db doesn't exist, so there are no clients to list. Nothing was created.") {
			t.Errorf("without server.db: exit %d, %s", got.code, got.stdout)
		}
	}
	if _, err := os.Lstat(state); err == nil {
		t.Error("the state folder was created")
	}
}

// An older schema is refused by every reporting command and upgraded by none.
func TestReportsRefuseAnOlderSchema(t *testing.T) {
	l := crashed(t)
	l.settle(t)
	const start = "Start the server on this version: it upgrades"
	older := func(db string) (restore func()) {
		raw := mustRead(t, db)
		d, err := sql.Open("sqlite", "file:"+db)
		if err != nil {
			t.Fatal(err)
		}
		var v int
		if err := d.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Exec(fmt.Sprintf("PRAGMA user_version = %d", v-1)); err != nil {
			t.Fatal(err)
		}
		d.Close()
		return func() {
			if err := os.WriteFile(db, raw, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, c := range reportCommands() {
		dbs := c.opens(l.scene)
		if c.name == "backup drill" {
			dbs = append(dbs, l.upkeep())
		}
		for _, db := range dbs {
			restore := older(db)
			before := bytesOf(t, l.scene)
			got := l.run(t, c, l.scene)
			if got.code == 0 || !strings.Contains(got.stdout, "This command only reports, so it changed nothing. "+start) {
				t.Errorf("%s, older %s: exit %d, %s", c.name, filepath.Base(db), got.code, got.stdout)
			}
			for name, was := range before {
				if bytesOf(t, l.scene)[name] != was {
					t.Errorf("%s changed %s", c.name, name)
				}
			}
			restore()
		}
	}
}

// The same on a signet 3.8.0 made, which a start would really upgrade.
func TestReportsLeaveARealOlderSignetAlone(t *testing.T) {
	l := crashed(t)
	l.settle(t)
	s := scene{filepath.Join(t.TempDir(), "own")}
	if err := os.MkdirAll(filepath.Dir(s.signet()), 0700); err != nil {
		t.Fatal(err)
	}
	s.write(t, freeAddress(t), s.from380(t))
	before := string(mustRead(t, s.signet()))
	for _, c := range reportCommands() {
		if strings.HasPrefix(c.name, "server clients") {
			continue // server.db
		}
		if got := l.run(t, c, s); got.code == 0 || !strings.Contains(got.stdout, "This command only reports, so it changed nothing.") {
			t.Errorf("%s: exit %d, %s", c.name, got.code, got.stdout)
		}
		if string(mustRead(t, s.signet())) != before {
			t.Fatalf("%s changed the signet", c.name)
		}
	}
}

// A stale search index is named by the commands that read it, and by no
// other; none rebuilds it.
func TestReportsNameAStaleIndex(t *testing.T) {
	l := crashed(t)
	l.settle(t)
	change(t, l.signet(), "DELETE FROM search_items WHERE rowid IN (SELECT rowid FROM search_items LIMIT 2)")
	uses := []string{"call memory_compile", "eval --signet", "eval replay"}
	const stale = "is out of date, so this result may lack records. "
	for _, c := range reportCommands() {
		if got := l.run(t, c, l.scene); strings.Contains(got.stderr, stale+"Start the server, which rebuilds it.") != slices.Contains(uses, c.name) {
			t.Errorf("%s: %s", c.name, got.stderr)
		}
	}
	if got := l.run(t, reportNamed(t, "signet check"), l.scene); got.stderr != "" {
		t.Errorf("signet check: %s", got.stderr)
	}
	// With an undecided log, a start isn't the advice.
	logged(t, l.signet(), "UPDATE signet_meta SET value = value || ' again' WHERE key = 'name'")
	for _, name := range uses {
		got := l.run(t, reportNamed(t, name), l.scene)
		if len(got.out.Warnings) != 2 || !strings.Contains(got.stderr, stale+"Don't start the server until") {
			t.Errorf("%s with an undecided log: %s", name, got.stderr)
		}
	}
}

// In a folder SQLite can't write to, a command says what it needs.
func TestReportsInAnUnwritableFolder(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes in any folder")
	}
	l := crashed(t)
	dir := filepath.Dir(l.signet())
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0700)
	c := reportNamed(t, "signet check")
	c.check(t, l.run(t, c, l.scene), warnUndecided)
	_ = os.Chmod(dir, 0700)
	if err := os.Remove(l.signet() + "-shm"); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(dir, 0500)
	got := l.run(t, c, l.scene)
	if got.code != 1 || !strings.Contains(got.message(), "signet.db can't be read: SQLite needs to create a file beside it and couldn't. Nothing was changed.") {
		t.Errorf("without a -shm: %s", got.stdout)
	}
}

// A correction whose link to the version it corrects is missing only when
// the log is read: refused, though SQLite's checks pass.
func TestALinkLostWithTheLogIsRefused(t *testing.T) {
	l := crashed(t)
	l.settle(t)
	r := serveScene(t, l.config())
	r.save("To correct")
	id := r.recordID("To correct")
	r.end(syscall.SIGTERM)
	var head struct {
		Result struct {
			ContentHeads []string `json:"content_heads"`
		} `json:"result"`
	}
	history := runProgram(t, `{"record_id":"`+id+`"}`, "call", "memory_history", "--config", l.config())
	if json.Unmarshal([]byte(history.stdout), &head) != nil || len(head.Result.ContentHeads) == 0 {
		m := regexp.MustCompile(`"id":"(rev[^"]+)"`).FindStringSubmatch(history.stdout)
		if m == nil {
			t.Fatalf("history: %s", history.stdout)
		}
		head.Result.ContentHeads = []string{m[1]}
	}
	fix, _ := json.Marshal(map[string]any{"kind": "fact", "summary": "Corrected", "body": "Corrected", "basis": "user-direction", "reason": "Test", "record_id": id, "supersedes": head.Result.ContentHeads})
	if got := runProgram(t, string(fix), "call", "memory_remember", "--config", l.config()); got.code != 0 {
		t.Fatalf("correction: %s", got.stdout)
	}
	whole := mustRead(t, l.signet())
	logged(t, l.signet(), "DELETE FROM revision_parents")
	if err := sqlstore.NewLeftover(l.signet(), l.records()[l.signet()], time.Now()).Armed(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"upkeep changes", "signet check", "signet export"} {
		c := reportNamed(t, name)
		c.check(t, l.run(t, c, l.scene), "", refuseForeign)
	}

	// Missing before the log was written, it isn't the log's doing: export
	// then fails the full check, and writes nothing.
	for _, s := range []string{"-wal", "-shm"} {
		_ = os.Remove(l.signet() + s)
	}
	if err := os.WriteFile(l.signet(), whole, 0600); err != nil {
		t.Fatal(err)
	}
	change(t, l.signet(), "DELETE FROM revision_parents")
	scratch := t.TempDir()
	archive := filepath.Join(scratch, "archive.tar.zst")
	export := func() said { return runProgram(t, "", "signet", "export", l.signet(), "--out", archive) }
	if got := export(); got.code != 0 || !strings.Contains(got.stdout, "failed; run mandalore signet check") {
		t.Errorf("a damaged signet without a log still exports: %s", got.stdout)
	}
	if err := os.Remove(archive); err != nil {
		t.Fatal(err)
	}
	logged(t, l.signet(), "UPDATE signet_meta SET value = value || ' again' WHERE key = 'name'")
	if got := export(); got.code != 1 || !strings.HasPrefix(got.message(), "The signet fails its full check, so no archive was written") || len(got.out.Warnings) != 1 {
		t.Errorf("with a log: exit %d, %s", got.code, got.stdout)
	}
	if left, _ := os.ReadDir(scratch); len(left) != 0 {
		t.Errorf("the refused export left %v", left)
	}
}

// An export gets its name only when complete: killed, it leaves none, and a
// file that takes the name meanwhile stays.
func TestAnExportIsNamedWhenComplete(t *testing.T) {
	l := crashed(t)
	l.settle(t)
	partial := func(dir string) bool {
		m, _ := filepath.Glob(filepath.Join(dir, ".mandalore-export-*.partial"))
		return len(m) == 1
	}
	killed := 0
	for range 40 {
		dir := t.TempDir()
		archive := filepath.Join(dir, "archive.tar.zst")
		cmd := program(context.Background(), "signet", "export", l.signet(), "--out", archive)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(10 * time.Second); !partial(dir) && time.Now().Before(deadline); {
			if _, err := os.Lstat(archive); err == nil {
				break
			}
		}
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if _, err := os.Lstat(archive); err == nil {
			imported(t, archive)
		} else if partial(dir) {
			if killed++; killed == 3 {
				break
			}
		}
	}
	if killed == 0 {
		t.Error("no export was caught before it was complete")
	}

	// The second round is a filesystem that can't rename without replacing,
	// such as exFAT.
	was := renameNew
	defer func() { renameNew, beforeNaming = was, nil }()
	for _, rename := range []func(string, string) error{was, func(string, string) error { return syscall.ENOTSUP }} {
		renameNew = rename
		archive := filepath.Join(t.TempDir(), "archive.tar.zst")
		args := []string{"signet", "export", l.signet(), "--out", archive}
		beforeNaming = func() {
			if err := os.WriteFile(archive, []byte("someone else's"), 0600); err != nil {
				t.Error(err)
			}
		}
		out, code := cli(t, args, "")
		if code != 1 || out.Error.Code != "signet.export_failed" || string(mustRead(t, archive)) != "someone else's" || partial(filepath.Dir(archive)) {
			t.Errorf("a name taken during the export: %d %+v", code, out.Error)
		}
		beforeNaming = nil
		if err := os.Remove(archive); err != nil {
			t.Fatal(err)
		}
		if out, code := cli(t, args, ""); code != 0 || partial(filepath.Dir(archive)) {
			t.Errorf("a free name: %d %+v", code, out.Error)
		} else {
			imported(t, archive)
		}
	}

	// There, the archive's own rename can fail once the name is claimed: here,
	// because the staged file is gone. The claim goes too.
	renameNew = func(from, _ string) error {
		if err := os.Remove(from); err != nil {
			t.Error(err)
		}
		return syscall.ENOTSUP
	}
	dir := t.TempDir()
	out, code := cli(t, []string{"signet", "export", l.signet(), "--out", filepath.Join(dir, "archive.tar.zst")}, "")
	if code != 1 || out.Error.Code != "signet.export_failed" {
		t.Errorf("a failed rename: %d %+v", code, out.Error)
	}
	if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
		t.Errorf("a failed rename left %v (%v)", left, err)
	}
}

// from380 puts v3.8.0's canvas fixture at the scene's signet: schema 12.
func (s scene) from380(t *testing.T) (signetID string) {
	t.Helper()
	gz, err := os.Open("../../internal/signetdb/testdata/v3.8.0-pucks/signet.db.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	zr, err := gzip.NewReader(gz)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(zr)
	if err == nil {
		err = os.WriteFile(s.signet(), raw, 0600)
	}
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+s.signet()+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var id string
	if err := db.QueryRow("SELECT value FROM signet_meta WHERE key = 'signet_id'").Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// A warning can carry a file's name, which is anyone's text.
func TestAWarningCantDriveATerminal(t *testing.T) {
	var out strings.Builder
	warn(&out, []string{"a\x1b[2J\u2028b\u202ec\nd é"})
	if out.String() != "warning: a?[2J?b?c?d é\n" {
		t.Errorf("%q", out.String())
	}
}

// A signet that an upgrade left with writes without rows, and one migrated
// from 2.x, pass beside their own logs.
func TestUpgradedAndMigratedSignetsPass(t *testing.T) {
	for name, make := range map[string]func(t *testing.T, s scene) (signetID string){
		"upgraded from 3.8.0": func(t *testing.T, s scene) string {
			return s.from380(t)
		},
		"migrated from 2.x": func(t *testing.T, s scene) string {
			two := testfixture.NewTwoXServer(t, false, "primary")
			if got := runProgram(t, "", "migrate", "from-2x", "--config", two.Config, "--slug", "primary", "--to", s.dir); got.code != 0 {
				t.Fatalf("migrate: %s", got.stdout)
			}
			return two.Signets["primary"].SignetID
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := scene{filepath.Join(t.TempDir(), "own")}
			if err := os.MkdirAll(filepath.Dir(s.signet()), 0700); err != nil {
				t.Fatal(err)
			}
			s.write(t, freeAddress(t), make(t, s))
			serveScene(t, s.config()).end(syscall.SIGTERM)
			r := serveScene(t, s.config())
			for i := range 5 {
				r.save(fmt.Sprintf("After it %d", i))
			}
			r.end(syscall.SIGKILL)
			got := runProgram(t, `{"limit":50,"budget_bytes":32768}`, "call", "memory_recall", "--config", s.config())
			if got.code != 0 || got.stderr != "" || !strings.Contains(got.stdout, "After it 4") {
				t.Errorf("recall: exit %d, %.600s / %s", got.code, got.stdout, got.stderr)
			}
			c := reportNamed(t, "signet check")
			c.check(t, runProgram(t, "", c.args(s, "")...), warnUndecided)
			if name == "migrated from 2.x" {
				c = reportNamed(t, "migrate verify")
				c.check(t, runProgram(t, "", c.args(s, "")...), warnUndecided)
			}
		})
	}
}

// Every command in the help is on this list as one that only reports, one
// that changes a database, or one that opens none; a new one must be placed.
// Those that report are the ones tested above.
func TestEveryCommandIsPlaced(t *testing.T) {
	reports := []string{"server status", "server clients list", "upkeep changes", "adopt list", "signet check", "signet export",
		"migrate verify", "backup drill", "eval", "eval replay", "call OPERATION"}
	changes := []string{"serve", "server owner enroll", "server clients label", "server clients prune", "server clients revoke", "server clients set-scope",
		"server clients role", "upkeep revert", "chaincode import-bookmarks", "adopt add", "adopt repin", "adopt remove",
		"signet create", "signet import", "migrate from-2x"}
	none := []string{"server migrate preflight", "server migrate retire", "server install-launchd", "server uninstall-launchd", "menu", "operations",
		"version", "release inspect", "release plan", "release apply", "release install", "backup restore", "call release_inspect"}
	placed := slices.Concat(reports, changes, none)
	word := regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)
	seen := map[string]bool{}
	for line := range strings.Lines(help) {
		rest, ok := strings.CutPrefix(line, "  mandalore ")
		if !ok {
			continue
		}
		var words []string
		for _, w := range strings.Fields(rest) {
			if w, _, _ = strings.Cut(w, "|"); w == "OPERATION" || word.MatchString(w) {
				words = append(words, w)
				continue
			}
			break
		}
		// A command's own words end where its description or operands begin.
		found := ""
		for n := len(words); n > 0 && found == ""; n-- {
			if name := strings.Join(words[:n], " "); slices.Contains(placed, name) {
				found = name
			}
		}
		if found == "" {
			t.Errorf("%q is on no list: does it only report?", strings.TrimSpace(line))
		}
		seen[found] = true
	}
	for _, name := range placed {
		if !seen[name] {
			t.Errorf("the help lacks %q", name)
		}
	}
	var tested []string
	for _, c := range reportCommands() {
		tested = append(tested, c.name)
	}
	for _, name := range reports {
		switch name {
		case "eval":
			name = "eval --signet"
		case "call OPERATION":
			continue
		}
		if !slices.Contains(tested, name) {
			t.Errorf("%s only reports and isn't tested", name)
		}
	}
	raw := runProgram(t, "", "operations")
	var catalog struct {
		Operations []struct {
			Name            string `json:"name"`
			ReadOnly        bool   `json:"read_only"`
			RequiresBinding bool   `json:"requires_binding"`
		} `json:"operations"`
	}
	b, _ := json.Marshal(raw.out.Result)
	if err := json.NewDecoder(bytes.NewReader(b)).Decode(&catalog); err != nil {
		t.Fatal(err)
	}
	reads := 0
	for _, op := range catalog.Operations {
		if op.ReadOnly && op.RequiresBinding {
			if reads++; !slices.Contains(tested, "call "+op.Name) {
				t.Errorf("call %s only reads and isn't tested", op.Name)
			}
		}
	}
	if reads != len(callReads) {
		t.Errorf("%d reading operations in the catalog, %d tested", reads, len(callReads))
	}
}

// manifestOf reads an archive's warnings.
func manifestOf(t *testing.T, archive string) []string {
	t.Helper()
	file, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	zr, err := zstd.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	if h, err := tr.Next(); err != nil || h.Name != "manifest.json" {
		t.Fatalf("first entry %v, %v", h, err)
	}
	var m struct {
		Warnings []string `json:"warnings"`
	}
	if err := json.NewDecoder(tr).Decode(&m); err != nil {
		t.Fatal(err)
	}
	return m.Warnings
}
