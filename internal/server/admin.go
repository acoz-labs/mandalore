package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/acoz-labs/mandalore/internal/backup"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
)

type SignetStatus struct {
	Slug     string `json:"slug"`
	SignetID string `json:"signet_id,omitempty"` // empty for server.db's own stream
	// Backup is the signet's backup stream at each destination; empty when
	// the configuration has no backup.
	Backup []BackupStatus `json:"backup"`
	// Adoption is each adoption source with its item count and latest
	// run (a generic error code only).
	Adoption []AdoptListItem `json:"adoption,omitempty"`
	// Health is each upkeep check for this signet, or for the server as a
	// whole on the server entry; empty before the server's first start.
	Health []serverdb.HealthRow `json:"health"`
}

// BackupStatus is one stream's state at one destination.
type BackupStatus struct {
	Destination  string `json:"destination"`
	State        string `json:"state"` // shipped, pending or failing
	LastSegment  *int64 `json:"last_segment,omitempty"`
	LastSnapshot string `json:"last_snapshot,omitempty"`
	LastDrill    string `json:"last_drill,omitempty"`
}

// Status checks that each signet's database opens and holds its
// signet_id, and reports each stream's backup state and each upkeep check
// from upkeep.db. It changes nothing and touches no destination; before the
// server's first start with a backup there is no backup state.
//
// The database files row is the running server's check made for this answer
// (#508). Status asks for one, reads, and asks again: while the two differ
// it drops what it read and starts over, so what it reports was read from
// files the server still held afterwards, and an error from reading a file
// that changed gives way to the change. Without an answer the row says so,
// and when the files were last checked; it never calls them ok.
//
// It checks every database it opens before it reports: if a -wal beside one
// isn't its own, or one was replaced, it refuses as a whole and names each.
// w gets a warning for each it can't be sure of.
//
// It opens no database the server says has changed files, and with no answer
// none whose WAL or database file is missing beside a server that reported
// lately: an open makes a new WAL, which would hide the problem, or fails
// without saying why (#451). It reports those as failing database files rows
// instead.
func Status(ctx context.Context, c Config, w *sqlstore.Warnings) ([]SignetStatus, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	question := liveQuestion{c: c, left: liveAnswerWait}
	var f filesKnown
	answer, none := question.ask(ctx)
	if none == nil {
		f = filesKnown{record: answer.record(), known: true, fresh: true}
	} else {
		f = lastKnown(c, none, time.Now())
	}
	for round := 1; ; round++ {
		var warnings sqlstore.Warnings
		out, err := readStatus(ctx, c, f, &warnings)
		if f.none == nil {
			again, none := question.ask(ctx)
			if none != nil || !again.agrees(answer) {
				if none == nil {
					answer = again
					if round == liveRounds {
						none = unsettled
					}
				} else if none.late && round > 1 {
					none = unsettled
				}
				// The newest answer still says what is known to have changed.
				f = filesKnown{record: answer.record(), known: true, fresh: true, none: none}
				continue
			}
		}
		for _, text := range warnings {
			w.Say(text)
		}
		return out, err
	}
}

// liveRounds is how often status reads again while the answers differ.
const liveRounds = 4

// filesKnown is what status knows of the files the server holds: its answer
// to this run's question, or, with none set, the last record of a check.
type filesKnown struct {
	record liveCheck
	known  bool // there is a record
	fresh  bool // of a server that was running moments ago
	// dropped holds the scopes whose record has a finding status doesn't
	// show.
	dropped map[string]bool
	none    *unanswered
}

func lastKnown(c Config, none *unanswered, now time.Time) filesKnown {
	f := filesKnown{none: none}
	f.record, f.dropped, f.known = loadLiveCheck(c)
	f.fresh = f.known && f.record.fresh(now)
	return f
}

// readStatus reads everything status reports, given what is known of the
// files.
func readStatus(ctx context.Context, c Config, f filesKnown, w *sqlstore.Warnings) ([]SignetStatus, error) {
	now := time.Now()
	holds := f.holds(c)
	held := func(scope, role string) bool {
		h := holds[scope]
		if h == nil {
			return false
		}
		// One that only couldn't be armed is read, as nothing is known to
		// have changed.
		is := func(f liveFinding) bool {
			return f.Role == role && slices.ContainsFunc(f.Findings, func(x sqlstore.Finding) bool { return x.Change != sqlstore.ChangeNotChecked })
		}
		return slices.ContainsFunc(h.missing, is) || slices.ContainsFunc(h.found, is)
	}
	var refused []string
	var failed error
	fail := func(err error, instead string) {
		if errors.Is(err, sqlstore.ErrLogRefused) {
			refused = append(refused, reportText(err, instead).Error())
		} else if failed == nil {
			failed = reportText(err, instead)
		}
	}
	stores := map[string]*memory.Store{}
	defer func() {
		for _, s := range stores {
			s.Close()
		}
	}()
	other := "" // the signet whose database holds another one
	for _, sc := range c.Signets {
		if held(sc.Slug, roleSignet) {
			continue
		}
		store, log, err := c.openReport(sc)
		if err != nil {
			fail(err, "signet "+sc.Slug+": database unreadable")
			continue
		}
		stores[sc.Slug] = store
		w.Add(log)
		if store.Signet.ID != sc.SignetID && failed == nil {
			other = sc.Slug
			fail(nil, "signet "+sc.Slug+": database holds another signet")
		}
	}
	var db *serverdb.Store
	if held(serverdb.HealthScopeServer, roleUpkeep) {
		// Its backup state and health would be stale; the row says why.
	} else if _, err := os.Lstat(c.UpkeepDB()); err == nil {
		var log sqlstore.Log
		if db, log, err = serverdb.OpenReport(ctx, c.UpkeepDB(), "upkeep.db", c.leftRecord(roleUpkeep)); err != nil {
			fail(err, "backup state unreadable")
		} else {
			defer db.Close()
			w.Add(log)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		fail(nil, "backup state unreadable")
	}
	var health []serverdb.HealthRow
	if db != nil {
		var err error
		if health, err = db.Health(ctx); err != nil {
			fail(nil, "upkeep health unreadable")
		}
	}
	if len(refused) > 0 {
		return nil, errors.New(strings.Join(refused, " "))
	}
	if other != "" {
		return nil, fmt.Errorf("%w%s", failed, f.beside(other, filesRow(health, other)))
	}
	if failed != nil {
		return nil, failed
	}
	out := []SignetStatus{}
	streams := []SignetStatus{}
	for _, sc := range c.Signets {
		streams = append(streams, SignetStatus{Slug: sc.Slug, SignetID: sc.SignetID})
	}
	streams = append(streams, SignetStatus{Slug: "server"})
	for i, st := range streams {
		st.Backup = []BackupStatus{}
		st.Health = []serverdb.HealthRow{}
		if db != nil {
			var err error
			var dests []backup.Destination
			if c.Backup != nil {
				dests = c.Backup.Destinations
			}
			if st.Backup, err = backupStatus(ctx, db, st.Slug, dests); err != nil {
				return nil, err
			}
			for _, h := range health {
				if h.Scope == st.Slug && h.Check != taskDatabaseFiles {
					st.Health = append(st.Health, h)
				}
			}
		}
		// Among the rows in the order of their names, as they are stored.
		at, _ := slices.BinarySearchFunc(st.Health, taskDatabaseFiles, func(h serverdb.HealthRow, name string) int { return strings.Compare(h.Check, name) })
		st.Health = slices.Insert(st.Health, at, f.row(st.Slug, filesRow(health, st.Slug), holds[st.Slug], now))
		if i < len(c.Signets) && !held(st.Slug, roleSignet) {
			adopt, err := adoptList(c.Signets[i], stores[st.Slug])
			if err != nil {
				return nil, fmt.Errorf("signet %s: adoption sources unreadable", st.Slug)
			}
			st.Adoption = adopt
		}
		out = append(out, st)
	}
	return out, nil
}

// holds returns by scope what status must report and not open: each database
// with findings and, when the server didn't answer but reported lately, each
// whose WAL or database file is missing.
func (f filesKnown) holds(c Config) map[string]*statusHold {
	if !f.fresh {
		return nil
	}
	lc := f.record
	out := map[string]*statusHold{}
	hold := func(scope string) *statusHold {
		if out[scope] == nil {
			out[scope] = &statusHold{}
		}
		return out[scope]
	}
	reported := map[string]bool{}
	for _, f := range lc.Findings {
		hold(f.Scope).found = append(hold(f.Scope).found, f)
		reported[f.Scope+"\x00"+f.Role] = true
	}
	if f.none == nil {
		return out
	}
	held := map[string]bool{}
	for _, h := range lc.Held {
		held[h.Scope+"\x00"+h.Role] = true
	}
	missing := func(scope, role, path string) {
		if reported[scope+"\x00"+role] || !held[scope+"\x00"+role] {
			return
		}
		gone := func(file string) {
			hold(scope).missing = append(hold(scope).missing, liveFinding{Scope: scope, Role: role, Findings: []sqlstore.Finding{{File: file, Change: sqlstore.ChangeDeleted}}})
		}
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			hold(scope).missing = append(hold(scope).missing, liveFinding{Scope: scope, Role: role, Findings: []sqlstore.Finding{{File: sqlstore.FileDatabase, Change: changeMissing}}})
		} else if _, err := os.Lstat(path + "-wal"); err == nil || !errors.Is(err, os.ErrNotExist) {
			return
		} else {
			gone(sqlstore.FileWAL)
		}
	}
	for _, sc := range c.Signets {
		missing(sc.Slug, roleSignet, sc.Database)
	}
	missing(serverdb.HealthScopeServer, roleServer, c.ServerDB())
	missing(serverdb.HealthScopeServer, roleUpkeep, c.UpkeepDB())
	return out
}

// backupStatus reads one stream's backup state at each destination.
// Only configured destinations are reported, even before a restart drops a
// removed one's rows.
func backupStatus(ctx context.Context, db *serverdb.Store, stream string, dests []backup.Destination) ([]BackupStatus, error) {
	out := []BackupStatus{}
	rows, err := db.DB.Reader.QueryContext(ctx, "SELECT destination, state, last_segment, last_snapshot_at, last_drill_at FROM backup_state WHERE stream = ? AND destination IN (SELECT value FROM json_each(?)) ORDER BY destination",
		stream, destinationNames(dests))
	if err != nil {
		return nil, errors.New("backup state unreadable")
	}
	for rows.Next() {
		var b BackupStatus
		var seg, snap, drill sql.NullInt64
		if err := rows.Scan(&b.Destination, &b.State, &seg, &snap, &drill); err != nil {
			rows.Close()
			return nil, errors.New("backup state unreadable")
		}
		if seg.Valid {
			b.LastSegment = &seg.Int64
		}
		if snap.Valid {
			b.LastSnapshot = time.Unix(0, snap.Int64).UTC().Format(time.RFC3339)
		}
		if drill.Valid {
			b.LastDrill = time.Unix(0, drill.Int64).UTC().Format(time.RFC3339)
		}
		out = append(out, b)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, errors.New("backup state unreadable")
	}
	return out, nil
}
