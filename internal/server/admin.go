package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"time"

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
// signet_id, and reports each stream's backup state from the backup's
// bookkeeping. It changes nothing and touches no destination; before the
// server's first start with a backup there is no backup state.
func Status(ctx context.Context, c Config) ([]SignetStatus, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	for _, sc := range c.Signets {
		store, err := memory.OpenDB(sc.Database, memory.DBOptions{ReadOnly: true})
		if err != nil {
			return nil, fmt.Errorf("signet %s: database unreadable: %w", sc.Slug, err)
		}
		id := store.Signet.ID
		store.Close()
		if id != sc.SignetID {
			return nil, fmt.Errorf("signet %s: database holds another signet", sc.Slug)
		}
	}
	var db *serverdb.Store
	if _, err := os.Lstat(c.BackupState()); err == nil {
		if db, err = serverdb.OpenReadOnly(ctx, c.BackupState()); err != nil {
			return nil, fmt.Errorf("backup state unreadable: %w", err)
		}
		defer db.Close()
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("backup state unreadable")
	}
	out := []SignetStatus{}
	streams := []SignetStatus{}
	for _, sc := range c.Signets {
		streams = append(streams, SignetStatus{Slug: sc.Slug, SignetID: sc.SignetID})
	}
	streams = append(streams, SignetStatus{Slug: "server"})
	for i, st := range streams {
		st.Backup = []BackupStatus{}
		if db != nil {
			var err error
			if st.Backup, err = backupStatus(ctx, db, st.Slug); err != nil {
				return nil, err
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
func backupStatus(ctx context.Context, db *serverdb.Store, stream string) ([]BackupStatus, error) {
	out := []BackupStatus{}
	rows, err := db.DB.Reader.QueryContext(ctx, "SELECT destination, state, last_segment, last_snapshot_at, last_drill_at FROM backup_state WHERE stream = ? ORDER BY destination", stream)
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
