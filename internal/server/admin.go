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
// It checks every database it opens before it reports: if a -wal beside one
// isn't its own, or one was replaced, it refuses as a whole and names each.
// w gets a warning for each it can't be sure of.
//
// Beside a running server it opens no database the server reported changed
// files for, and none whose WAL or database file is missing: an open makes
// a new WAL, which would hide the problem, or fails without saying why
// (#451). It reports those as failing database files
// rows instead.
func Status(ctx context.Context, c Config, w *sqlstore.Warnings) ([]SignetStatus, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	holds, at := statusHolds(c, time.Now())
	held := func(scope, role string) bool {
		h := holds[scope]
		if h == nil {
			return false
		}
		is := func(f liveFinding) bool { return f.Role == role }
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
		if store.Signet.ID != sc.SignetID {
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
	if len(refused) > 0 {
		return nil, errors.New(strings.Join(refused, " "))
	}
	if failed != nil {
		return nil, failed
	}
	var health []serverdb.HealthRow
	if db != nil {
		var err error
		if health, err = db.Health(ctx); err != nil {
			return nil, errors.New("upkeep health unreadable")
		}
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
				if h.Scope == st.Slug && !(holds[st.Slug] != nil && h.Check == taskDatabaseFiles) {
					st.Health = append(st.Health, h)
				}
			}
		}
		if h := holds[st.Slug]; h != nil {
			st.Health = append(st.Health, h.row(st.Slug, at))
		}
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

// statusHolds reads the running server's status file, if it is fresh, and
// returns by scope what status must report and not open: each database the
// server reported, and each whose WAL or database file is missing. at is when the
// server wrote the file.
func statusHolds(c Config, now time.Time) (map[string]*statusHold, time.Time) {
	lc, running := readLiveCheck(c, now)
	if !running {
		return nil, time.Time{}
	}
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
	return out, time.Unix(0, lc.WrittenAt)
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
