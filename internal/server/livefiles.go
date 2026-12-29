package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
	"github.com/acoz-labs/mandalore/internal/upkeep"
)

// taskDatabaseFiles checks that each live database's files are still the
// ones the server holds open (#451).
const taskDatabaseFiles = "database files"

// Roles name a database in messages and the status file; never a path.
const (
	roleSignet = "signet"
	roleServer = "server.db"
	roleUpkeep = "upkeep.db"
)

// The advice that ends a database files message depends on what changed
// (#451 code review round 1, H1):
//   - The WAL or shared-memory file: a clean stop keeps the saves, as the
//     server's last connection copies its WAL into the database file.
//   - A database file moved away: moved back while the server runs, the
//     path names the server's file again and a clean stop keeps them; SQLite
//     skips that copy into a file that has moved.
//   - Deleted: the server writes to a file freed when it exits, so no stop
//     keeps them, and the backup, which goes on shipping, is the copy to
//     restore from, unless the WAL or shared-memory file changed too and
//     stopped it.
//   - Replaced: another program opening the new file would write into the
//     server's WAL, so the backup stops at the change and holds the saves
//     up to it.
//   - upkeep.db's file: it holds only the server's bookkeeping, which a new
//     one rebuilds.
const (
	stopAdvice  = "Don't SIGKILL the server or reboot the machine. Close every other program using the database, then stop the server cleanly: send it SIGTERM (kill -TERM PID) and allow 60 seconds for it to exit, since a service manager's own stop may kill it sooner. A clean stop can't keep the saves if another program still has the database open."
	walSection  = " See \"A deleted or replaced write-ahead log\" in docs/server.md."
	dbSection   = " See \"A deleted, replaced or moved database file\" in docs/server.md."
	movedAdvice = "Don't SIGKILL the server or reboot the machine. Move the database file back to its path now, while the server still runs, and close every other program using the database; then stop the server cleanly: send it SIGTERM (kill -TERM PID) and allow 60 seconds for it to exit, since a service manager's own stop may kill it sooner."
	goneAdvice  = "A clean stop won't keep them: the database file the server writes to is no longer at its path, and it is freed when the server exits. Don't stop the server yet, and don't SIGKILL it or reboot the machine. With a backup, wait until server status shows the backup check ok (every destination current), then stop the server cleanly (SIGTERM, allowing 60 seconds) and restore the stream with mandalore backup restore. Without a backup, read the docs before you stop it."
	goneStopped = "A clean stop won't keep them, and the backup has stopped too, as the write-ahead log or shared-memory file also changed: the saves since the change are lost when the server exits. Don't SIGKILL it or reboot the machine. Stop it cleanly (SIGTERM, allowing 60 seconds), then restore the stream with mandalore backup restore, which returns it as it was before the change."
	replaced    = "A clean stop won't keep them, and the backup stopped at the change: another program that opens the file now at the path would write into the server's write-ahead log. Don't open the database with any program, and don't SIGKILL the server or reboot the machine. Stop the server cleanly (SIGTERM, allowing 60 seconds), move the file now at the path aside with the -wal and -shm files beside it, and restore the stream with mandalore backup restore, which holds the saves up to the change."
	notChecked  = "Nothing is known to be wrong: each minute the server still compares the database's files with the ones its connections opened, and won't open them anew if they change. But it can't run the check that confirms which files it holds, so the backup has stopped. Restart the server cleanly (SIGTERM, allowing 60 seconds) when convenient; if it still can't check, the filesystem may not support the check (some FUSE, sshfs or NFS mounts): keep other programs away from the database's files. See \"When the server can't check its files\" in docs/server.md."
	upkeepNote  = " upkeep.db holds only the server's own bookkeeping (health, schedules, backup state), which a new one rebuilds, except the record of each signet's last write, so the next start can't tell whether a signet.db is an older copy: after the stop, move upkeep.db and its -wal and -shm files aside before you start the server."
)

// filesAdvice is the advice for one scope's findings, the most serious
// first, with upkeep.db's step after it. Whether a deleted database file's
// backup stopped too is decided from that database's own findings: a WAL
// or shared-memory file change to it (not upkeep.db's, which isn't backed
// up, and not a passing "unchecked").
//
// A database whose files couldn't be armed has no backup running (its
// shipper has nothing to verify against), so a deleted database file gets
// the "backup has stopped too" advice whatever else changed.
func filesAdvice(found []liveFinding) string {
	var del, delStopped, rep, moved, wal, upkeep, missing, notArmed bool
	sidecars := map[string]bool{} // by scope and role
	for _, f := range found {
		if slices.ContainsFunc(f.Findings, func(x sqlstore.Finding) bool { return x.File != sqlstore.FileDatabase }) {
			sidecars[f.Scope+"\x00"+f.Role] = true
		}
	}
	for _, f := range found {
		sidecar := sidecars[f.Scope+"\x00"+f.Role] || f.Unarmed
		for _, x := range f.Findings {
			switch {
			case x.Change == sqlstore.ChangeNotChecked:
				notArmed = true
			case x.File != sqlstore.FileDatabase || x.Change == sqlstore.ChangeUnchecked:
				wal = true
			case f.Role == roleUpkeep:
				upkeep = true
			case x.Change == changeMissing:
				missing = true
			case x.Change == sqlstore.ChangeReplaced:
				rep = true
			case x.Change == sqlstore.ChangeDeleted:
				del = true
				delStopped = delStopped || sidecar
			case x.Change == sqlstore.ChangeMoved:
				moved = true
			}
		}
	}
	var advice, section string
	switch {
	case rep:
		advice, section = replaced, dbSection
	case delStopped:
		advice, section = goneStopped, dbSection
	case del:
		advice, section = goneAdvice, dbSection
	case moved:
		advice, section = movedAdvice, dbSection
	case missing:
		advice, section = missingAdvice, dbSection
	case wal:
		advice, section = stopAdvice, walSection
	case notArmed:
		return notChecked
	default:
		advice, section = stopAdvice, dbSection
	}
	if upkeep {
		advice += upkeepNote
		section = dbSection
	}
	return advice + section
}

// changeMissing is server status's own kind for a database file missing
// from its path beside a server that didn't answer, which may have been
// deleted or moved; the server's check says which.
const changeMissing = "missing"

// missingAdvice covers both until the server's check says which.
const missingAdvice = "Don't stop the server yet, and don't SIGKILL it or reboot the machine. If the file was moved, move it back to its path while the server runs, then stop it cleanly (SIGTERM, allowing 60 seconds). If it was deleted, a clean stop won't keep the saves since: with a backup, wait until server status shows the backup check ok (every destination current), then stop it cleanly and restore the stream with mandalore backup restore. Run server status again: once the server has checked, it says which."

// liveDB is one database the server holds open, with its role and scope.
type liveDB struct {
	scope, role string
	db          *sqlstore.DB
}

// liveDBs lists every database the server checks: each signet's, then
// server.db and upkeep.db.
func (s *Server) liveDBs() []liveDB {
	var out []liveDB
	for _, g := range s.signets {
		if store, err := g.memory.Store(); err == nil {
			out = append(out, liveDB{g.config.Slug, roleSignet, store.DB().Files()})
		}
	}
	// A failed New closes the server before every database is open.
	if s.state != nil {
		out = append(out, liveDB{serverdb.HealthScopeServer, roleServer, s.state.DB})
	}
	if s.upkeep != nil {
		out = append(out, liveDB{serverdb.HealthScopeServer, roleUpkeep, s.upkeep.DB})
	}
	return out
}

// armFiles starts detection on every database. Start calls it before
// anything else, once New has made every open: until then the opens delete
// and recreate the WALs. A database that can't be armed reports so at its
// first check.
func (s *Server) armFiles(ctx context.Context) {
	for _, l := range s.liveDBs() {
		err := l.db.Arm(ctx)
		s.leftoverArmed(l, err)
		switch {
		case err == nil:
		case errors.Is(err, sqlstore.ErrFilesChanged):
			s.log.Printf("%s: %s: its files changed before the server could check them; its database files check fails", l.scope, l.role)
		case errors.Is(err, sqlstore.ErrWarmUp):
			s.log.Printf("%s: %s: its files are checked, but not every connection could be opened at start; later ones are checked as they open", l.scope, l.role)
		default:
			s.log.Printf("%s: %s: its files can't be checked; its database files check fails until a later attempt succeeds", l.scope, l.role)
		}
	}
	s.files.done.Store(true)
}

// subject is the first sentence of a database's message.
func subject(role string, findings []sqlstore.Finding) string {
	whose := "Recent saves to " + role + " are at risk: "
	if role == roleSignet {
		whose = "Recent saves to this signet's database are at risk: "
	}
	var parts []string
	for _, f := range findings {
		switch f.Change {
		case sqlstore.ChangeUnchecked:
			parts = append(parts, "the server can no longer check that its files are the ones it holds open")
			continue
		case sqlstore.ChangeNotChecked:
			parts = append(parts, "the server couldn't arm its check of them, so it can't confirm they are the ones it holds open")
			continue
		}
		parts = append(parts, fmt.Sprintf("its %s was %s while the server held it open", f.File, f.Change))
	}
	return whose + strings.Join(parts, ", and ") + "."
}

// filesMessage is a scope's database files message: one sentence per
// affected database, then the advice.
func filesMessage(found []liveFinding) string {
	var b strings.Builder
	for _, f := range found {
		b.WriteString(subject(f.Role, f.Findings) + " ")
	}
	return b.String() + filesAdvice(found)
}

// liveFinding is one database's latched findings, as the status file
// records them.
type liveFinding struct {
	Scope    string             `json:"scope"`
	Role     string             `json:"database"`
	Findings []sqlstore.Finding `json:"findings"`
	// Unarmed: the check was never armed, so the backup isn't running.
	Unarmed bool `json:"unarmed,omitempty"`
}

// filesHealth is the database files task for one scope. Findings latch in
// sqlstore, so once a check fails it fails at every run until a restart.
func (s *Server) filesHealth(ctx context.Context, scope string) *upkeep.Result {
	var found []liveFinding
	for _, l := range s.liveDBs() {
		if l.scope != scope {
			continue
		}
		if f := s.checkFiles(ctx, l); len(f.Findings) > 0 {
			found = append(found, f)
		}
	}
	if err := s.writeLiveCheck(); err != nil {
		s.log.Printf("upkeep: cannot write the database files status for server status")
	}
	if len(found) > 0 {
		return &upkeep.Result{State: serverdb.HealthFail, Message: filesMessage(found)}
	}
	return &upkeep.Result{State: serverdb.HealthOK, Message: filesOK}
}

const filesOK = "every database's files are the ones the server holds open"

// checkFiles checks one database, for the task and for server status, and
// logs the first finding.
func (s *Server) checkFiles(ctx context.Context, l liveDB) liveFinding {
	f := liveFinding{Scope: l.scope, Role: l.role, Findings: l.db.CheckFiles(ctx)}
	if len(f.Findings) > 0 {
		f.Unarmed = !l.db.Armed()
		if s.files.first(l.scope + "\x00" + l.role) {
			s.log.Printf("%s: %s", l.scope, subject(l.role, f.Findings))
		}
	}
	return f
}

// backupStopped reports whether a backed-up stream's shipper refuses its
// database now: a signet's, or server.db's for "server" (upkeep.db isn't
// backed up). It asks what the shipper asks, so the backup check fails in
// the tick the shipper first refuses, not after the database files check
// latches its finding.
func (s *Server) backupStopped(stream string) (file string, stopped bool) {
	for _, l := range s.liveDBs() {
		if l.scope == stream && l.role != roleUpkeep {
			return l.db.StopsBackup()
		}
	}
	return "", false
}

// filesChanged reports whether a stream's database (a signet's, or
// server.db's for "server") has changed files: a latched finding, or one the
// shipper refuses for now. The tasks that open the database by path from
// inside the server, the database check and the restore drill, skip it
// then: a connection opened on a file put at the path would pair it with
// the server's WAL and shared-memory file, and its close drops the
// process's locks on them (#450), and one opened after a WAL deletion makes
// a new WAL at the path.
func (s *Server) filesChanged(stream string) bool {
	for _, l := range s.liveDBs() {
		if l.scope == stream && l.role != roleUpkeep {
			_, stopped := l.db.StopsBackup()
			return len(l.db.FileFindings()) > 0 || stopped
		}
	}
	return false
}

// filesSkip is the result of a task skipped for changed files.
var filesSkip = &upkeep.Result{State: serverdb.HealthWarn, Message: "skipped: the database's files changed under the server; see the database files check"}

// liveFiles is the server's bookkeeping for the check: which findings it
// has logged, and whether it wrote the status file.
type liveFiles struct {
	mu     sync.Mutex
	logged map[string]bool
	wrote  bool
	done   atomic.Bool // armFiles has run
}

func (l *liveFiles) armed() bool { return l.done.Load() }

func (l *liveFiles) first(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.logged == nil {
		l.logged = map[string]bool{}
	}
	if l.logged[key] {
		return false
	}
	l.logged[key] = true
	return true
}

// liveCheckFile is where the server tells other processes (server status)
// what its check found each minute, for when they get no answer from it
// (livecheck_socket.go): upkeep.db can't, when its own WAL is the one
// deleted. It holds a time and fixed words, never a path.
func (c Config) liveCheckFile() string { return filepath.Join(c.StateDir, "live-check.json") }

type liveCheck struct {
	WrittenAt int64         `json:"written_at"`
	Findings  []liveFinding `json:"findings"`
	// Held lists the databases the server holds, by scope and role, so
	// status reports a missing file only for those.
	Held []liveFinding `json:"held"`
}

// liveCheckFresh is how recently a running server wrote its status file.
// The task runs every minute.
const liveCheckFresh = 3 * time.Minute

// liveCheckMax bounds what server status reads of the file.
const liveCheckMax = 64 << 10

func (s *Server) writeLiveCheck() error {
	// The snapshot is taken under the lock, so a task that runs beside
	// another can't overwrite a newer snapshot with an older one.
	s.files.mu.Lock()
	defer s.files.mu.Unlock()
	c := liveCheck{WrittenAt: s.now().UnixNano(), Findings: []liveFinding{}}
	for _, l := range s.liveDBs() {
		c.Held = append(c.Held, liveFinding{Scope: l.scope, Role: l.role})
		if fs := l.db.FileFindings(); len(fs) > 0 {
			c.Findings = append(c.Findings, liveFinding{l.scope, l.role, fs, !l.db.Armed()})
		}
	}
	if err := writeState(s.config.liveCheckFile(), c); err != nil {
		return err
	}
	s.files.wrote = true
	return nil
}

// removeLiveCheck removes the status file at a stop, if this server wrote
// it: a second server that failed to start leaves the running one's.
func (s *Server) removeLiveCheck() {
	s.files.mu.Lock()
	defer s.files.mu.Unlock()
	if s.files.wrote {
		if err := os.Remove(s.config.liveCheckFile()); err != nil && !errors.Is(err, os.ErrNotExist) {
			s.log.Printf("cannot remove the database files status")
		}
		s.files.wrote = false
	}
}

// removeStaleLiveCheck removes a previous server's status file at start.
func (s *Server) removeStaleLiveCheck() {
	s.files.mu.Lock()
	defer s.files.mu.Unlock()
	if err := os.Remove(s.config.liveCheckFile()); err != nil && !errors.Is(err, os.ErrNotExist) {
		s.log.Printf("cannot remove the previous server's database files status")
	}
}

// readLiveCheck reads a running server's status file: ok is false when
// there is none, or it is unreadable or stale, meaning no server is
// running as far as status can tell.
func readLiveCheck(c Config, now time.Time) (lc liveCheck, ok bool) {
	lc, _, ok = loadLiveCheck(c)
	if !ok || !lc.fresh(now) {
		return liveCheck{}, false
	}
	return lc, true
}

func (lc liveCheck) fresh(now time.Time) bool {
	return now.Sub(time.Unix(0, lc.WrittenAt)).Abs() <= liveCheckFresh
}

// loadLiveCheck reads the status file whatever its age. Only entries of the
// fixed shapes, for a configured scope, are shown; dropped holds the scopes
// that had a finding of another, "couldn't be checked" among them, which the
// health row words.
func loadLiveCheck(c Config) (lc liveCheck, dropped map[string]bool, ok bool) {
	f, err := os.Open(c.liveCheckFile())
	if err != nil {
		return liveCheck{}, nil, false
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, liveCheckMax+1))
	if err != nil || len(raw) > liveCheckMax || json.Unmarshal(raw, &lc) != nil {
		return liveCheck{}, nil, false
	}
	scopes := map[string]bool{serverdb.HealthScopeServer: true}
	for _, sc := range c.Signets {
		scopes[sc.Slug] = true
	}
	shape := func(f liveFinding) bool { return scopes[f.Scope] && knownDatabase(f) }
	lc.Held = slices.DeleteFunc(lc.Held, func(f liveFinding) bool { return !shape(f) || len(f.Findings) != 0 })
	dropped = map[string]bool{}
	lc.Findings = slices.DeleteFunc(lc.Findings, func(f liveFinding) bool {
		drop := !shape(f) || len(f.Findings) == 0 || slices.ContainsFunc(f.Findings, func(x sqlstore.Finding) bool {
			return !knownFinding(x) || x.Change == sqlstore.ChangeNotChecked
		})
		if drop {
			dropped[f.Scope] = true
		}
		return drop
	})
	return lc, dropped, true
}

// statusHold is what server status says, and doesn't open, for one
// scope while a server runs: its findings, or that its WAL or database
// file is missing, as findings of their own (a WAL or database deleted).
type statusHold struct {
	found   []liveFinding
	missing []liveFinding
}

// holdRow is the database files row status shows for a scope. It is worded
// for the time the server reported, since the server may have stopped since.
func (h statusHold) row(scope string, at time.Time) serverdb.HealthRow {
	when := at.UTC().Format(time.RFC3339)
	msg := ""
	if len(h.found) > 0 {
		var b strings.Builder
		for _, f := range h.found {
			b.WriteString(subject(f.Role, f.Findings) + " ")
		}
		msg = "The server reported at " + when + ": " + b.String()
	}
	for _, m := range h.missing {
		db := m.Role
		if m.Role == roleSignet {
			db = "this signet's database"
		}
		what := "no write-ahead log is beside the database now"
		if m.Findings[0].File == sqlstore.FileDatabase {
			what = "its database file isn't at its path now (deleted or moved)"
		}
		msg += "Recent saves to " + db + " are at risk: at " + when + ", when the server last reported, it was running, and " + what + ". "
	}
	return serverdb.HealthRow{Scope: scope, Check: taskDatabaseFiles, State: serverdb.HealthFail, Since: at.UnixNano(), Message: msg + filesAdvice(append(slices.Clone(h.found), h.missing...))}
}

// setRow puts the database files row for a scope among its health rows, which
// are in the order of their names. hold is what is known to be wrong there.
func (f filesKnown) setRow(rows []serverdb.HealthRow, scope string, hold *statusHold, now time.Time) []serverdb.HealthRow {
	i, had := slices.BinarySearchFunc(rows, taskDatabaseFiles, func(h serverdb.HealthRow, name string) int { return strings.Compare(h.Check, name) })
	var last *serverdb.HealthRow // the minute's, if it can be read
	if had {
		last = &rows[i]
	}
	row := f.row(scope, last, hold, now)
	if had {
		rows[i] = row
		return rows
	}
	return slices.Insert(rows, i, row)
}

func (f filesKnown) row(scope string, last *serverdb.HealthRow, hold *statusHold, now time.Time) serverdb.HealthRow {
	checked := f.record.WrittenAt
	row := serverdb.HealthRow{Scope: scope, Check: taskDatabaseFiles}
	if last != nil {
		row.LastOK = last.LastOK
	}
	since := func(state string, at int64) {
		row.State, row.Since = state, at
		if last != nil && last.State == state {
			row.Since = last.Since
		}
	}
	if f.none == nil {
		if hold != nil {
			since(serverdb.HealthFail, checked)
			row.Message = filesMessage(hold.found)
			return row
		}
		since(serverdb.HealthOK, checked)
		row.LastOK, row.Message = &checked, filesOK
		return row
	}
	if hold != nil {
		out := hold.row(scope, time.Unix(0, checked))
		out.LastOK = row.LastOK
		return out
	}
	message := "Not checked for this answer: " + f.none.reason + ". "
	const advice = "found a problem, and its advice is for a server that is still running: "
	of := f.covers(scope)
	var found []liveFinding // in a record too old to say a server runs
	for _, x := range f.record.Findings {
		if x.Scope == scope {
			found = append(found, x)
		}
	}
	switch {
	case len(found) > 0:
		since(serverdb.HealthFail, checked)
		row.Message = message + "The last check recorded, at " + utcTime(checked) + ", " + advice + filesMessage(found)
	case last != nil && last.State == serverdb.HealthFail:
		at := "at a time that isn't known"
		if of {
			at = "at " + utcTime(checked)
		}
		since(serverdb.HealthFail, last.Since)
		row.Message = message + "The last check recorded, " + at + ", " + advice + last.Message
	default:
		since(serverdb.HealthWarn, now.UnixNano())
		row.Message = message + f.lastCheck(scope, last) + " " + f.none.next()
	}
	return row
}

func utcTime(at int64) string { return time.Unix(0, at).UTC().Format(time.RFC3339) }

// covers reports a record that is about all of a scope's databases.
func (f filesKnown) covers(scope string) bool {
	roles := []string{roleSignet}
	if scope == serverdb.HealthScopeServer {
		roles = []string{roleServer, roleUpkeep}
	}
	return f.known && !slices.ContainsFunc(roles, func(role string) bool {
		return !slices.ContainsFunc(f.record.Held, func(h liveFinding) bool { return h.Scope == scope && h.Role == role })
	})
}

// lastCheck says when a scope's files were last checked and that nothing was
// found, or that no check is known. last is the scope's row in upkeep.db.
func (f filesKnown) lastCheck(scope string, last *serverdb.HealthRow) string {
	at := int64(0)
	switch {
	case f.covers(scope) && f.dropped[scope]:
		return "The last check, at " + utcTime(f.record.WrittenAt) + ", recorded something this command can't show."
	case f.covers(scope):
		at = f.record.WrittenAt
	case last != nil && last.LastOK != nil:
		at = *last.LastOK
	default:
		return "No earlier check is known."
	}
	return "The last check, at " + utcTime(at) + ", found no change; a later change wouldn't show here."
}

// beside is what to add to "database holds another signet" when a server
// that was running moments ago didn't answer: it may hold the file that was
// there before.
func (f filesKnown) beside(scope string) string {
	if f.none == nil || !f.fresh || !f.covers(scope) {
		return ""
	}
	return ". Not checked for this answer: " + f.none.reason + ". " + f.lastCheck(scope, nil) + " Don't stop the server or move any file, and run this again."
}
