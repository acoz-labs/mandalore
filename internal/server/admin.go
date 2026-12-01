package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/acoz-labs/mandalore/internal/backup"
	"github.com/acoz-labs/mandalore/internal/foundlings"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/serverdb"
)

type SignetStatus struct {
	Slug     string `json:"slug"`
	SignetID string `json:"signet_id,omitempty"` // empty for server.db's own stream
	// Backup is the signet's backup stream at each destination; empty when
	// the configuration has no backup.
	Backup []BackupStatus `json:"backup"`
	// Canon is each configured canon reference's served snapshot: state,
	// commit, age and last refresh error.
	Canon []foundlings.CanonReceipt `json:"canon,omitempty"`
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
func Status(ctx context.Context, c Config) ([]SignetStatus, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	for _, sc := range c.Signets {
		store, err := memory.OpenDB(sc.Database, memory.DBOptions{ReadOnly: true})
		if err != nil {
			return nil, fmt.Errorf("signet %s: database unreadable", sc.Slug)
		}
		id := store.Signet.ID
		store.Close()
		if id != sc.SignetID {
			return nil, fmt.Errorf("signet %s: database holds another signet", sc.Slug)
		}
	}
	var db *serverdb.Store
	if _, err := os.Lstat(c.UpkeepDB()); err == nil {
		if db, err = serverdb.OpenReadOnly(ctx, c.UpkeepDB()); err != nil {
			return nil, errors.New("backup state unreadable")
		}
		defer db.Close()
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("backup state unreadable")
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
				if h.Scope == st.Slug {
					st.Health = append(st.Health, h)
				}
			}
		}
		if i < len(c.Signets) && len(c.Signets[i].Canon) > 0 {
			m, err := canonManager(c.Signets[i])
			if err == nil {
				st.Canon, err = m.CanonStatus(ctx)
				m.Close()
			}
			if err != nil {
				return nil, fmt.Errorf("signet %s: canon status unreadable", st.Slug)
			}
		}
		out = append(out, st)
	}
	return out, nil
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

type CanonRefresh struct {
	Slug  string                    `json:"slug"`
	Canon []foundlings.CanonReceipt `json:"canon"`
}

// RefreshCanon refreshes the configured canon references now, for one signet
// or every signet when slug is empty. A running server serves the new
// snapshots from its next canon read.
func RefreshCanon(ctx context.Context, c Config, slug string) ([]CanonRefresh, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	out := []CanonRefresh{}
	for _, sc := range c.Signets {
		if slug != "" && sc.Slug != slug {
			continue
		}
		m, err := canonManager(sc)
		var receipts []foundlings.CanonReceipt
		if err == nil {
			receipts, err = m.Refresh(ctx)
			m.Close()
		}
		if err != nil {
			return nil, fmt.Errorf("signet %s: canon refresh failed", sc.Slug)
		}
		out = append(out, CanonRefresh{Slug: sc.Slug, Canon: receipts})
	}
	if slug != "" && len(out) == 0 {
		return nil, fmt.Errorf("unknown signet %q", slug)
	}
	return out, nil
}

// canonManager reads a signet's canon from a read-only view, as the server's
// refresh does.
func canonManager(sc SignetConfig) (*foundlings.Manager, error) {
	view, err := memory.OpenReadOnlyServiceDB(sc.Database, memory.DBOptions{})
	if err != nil {
		return nil, err
	}
	return foundlings.NewConfigured(view, foundlingConfig(sc)), nil
}
