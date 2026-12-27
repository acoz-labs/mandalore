package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
)

// A record save on a SQLite signet validates what the save can break: the
// new revision against its own record's history, by the same 2.x rules the
// whole-graph pass applies, and the database's constraints. Withdraw,
// restore and move do the same for their record, and foundling promotion
// for the records citing the promoted content (#320). The whole graph
// is validated by CheckDB on a schedule, at import and in migrate verify
// (docs/changes/301-write-scaling/plan.md). A file signet keeps validating
// the whole graph on every save.

// work counts the rows the engine loads, validates and derives. The scaling
// guard reads it to show a save's work doesn't grow with the signet (#301).
var work struct {
	// rankings counts the in-memory rankings of a query, queryRankings
	// compile's full-text ones (#473).
	rankings, queryRankings atomic.Int64

	revisions, events, moves, sources, registrations, stateRows, derived, origins, adopted atomic.Int64
	// linkRows counts the rows a link write's checks read; linkCounts
	// counts LinkCounts' statements (#392).
	linkRows, linkCounts atomic.Int64
	// compileLinkRows counts the link rows a compile's traversal reads (#393).
	compileLinkRows atomic.Int64
}

// recordHistory is one record's stored history in a SQLite signet.
type recordHistory struct {
	revisions []Revision
	events    []VisibilityEvent
	moves     []RecordMove
}

// history reads one record's revisions, visibility events and moves in one
// snapshot. Inside a write, before its first insert, that snapshot is the
// write's own view.
func (b *sqliteStore) history(set recordSet) (recordHistory, error) {
	return readTx(b, func(q querier) (recordHistory, error) {
		var h recordHistory
		var err error
		if h.revisions, err = loadRevisionsOf(q, set); err != nil {
			return h, err
		}
		if h.events, err = loadVisibilityEventsOf(q, set); err != nil {
			return h, err
		}
		h.moves, err = loadMovesOf(q, set)
		return h, err
	})
}

// unusedIDs refuses an ID that any stored item already has, of any type.
// The whole-graph pass compared revision IDs only with event and move IDs;
// this is stricter, and an indexed lookup.
func (b *sqliteStore) unusedIDs(ids ...string) error {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	var n int
	err := b.db.Reader().QueryRowContext(bg, "SELECT count(*) FROM item_ids WHERE id IN (?"+strings.Repeat(", ?", len(ids)-1)+")", args...).Scan(&n)
	if err != nil {
		return err
	}
	if n > 0 {
		return errors.New("a new item reuses a stored ID")
	}
	return nil
}

// historyStates validates some records' revisions, visibility events and
// moves by the 2.x rules, through the functions the whole-graph pass uses,
// and returns each record's state with its placement.
func (s *Store) historyStates(revisions []Revision, events []VisibilityEvent, moves []RecordMove, pending map[string]Source) (map[string]VisibilityState, error) {
	device := memoizeDeviceValidation(s.deviceExists)
	if err := validateRevisionGraph(revisions, s.Signet.ID, s.Signet.Version, device, s.sourceCheck(pending, device)); err != nil {
		return nil, err
	}
	states, err := ResolveVisibility(revisions, events, device)
	if err != nil {
		return nil, err
	}
	placements, err := ResolvePlacements(revisions, moves, s.Signet.ID, device)
	if err != nil {
		return nil, err
	}
	for id, st := range states {
		st.Placement = placements[id]
		states[id] = st
	}
	return states, nil
}

// recordState is one record's stored history and its validated state, read
// under the writer lock before the write's first insert. ok is false for a
// record with no revisions.
func (s *Store) recordState(recordID string) (h recordHistory, state VisibilityState, ok bool, err error) {
	if h, err = s.db.history(oneRecord(recordID)); err != nil {
		return h, state, false, err
	}
	states, err := s.historyStates(h.revisions, h.events, h.moves, nil)
	if err != nil {
		return h, state, false, err
	}
	state, ok = states[recordID]
	return h, state, ok, nil
}

// putRecordRevision is a save on a SQLite signet: the new revision, and its
// source when it has one, checked against its record's history only. Called
// under the writer lock, before the write's first insert.
func (s *Store) putRecordRevision(r *Revision, source *Source, verify func() error, resume bool) error {
	h, err := s.db.history(oneRecord(r.RecordID))
	if err != nil {
		return err
	}
	ids := []string{r.ID}
	pending := map[string]Source{}
	if source != nil {
		ids = append(ids, source.ID)
		pending[source.ID] = *source
	}
	if err := s.db.unusedIDs(ids...); err != nil {
		return err
	}
	// A record whose stored history is invalid refuses every save to it,
	// as an invalid graph refused every save.
	before, err := s.historyStates(h.revisions, h.events, h.moves, nil)
	if err != nil {
		return err
	}
	if !resume {
		placements := map[string]Placement{}
		if st, ok := before[r.RecordID]; ok {
			placements[r.RecordID] = st.Placement
		}
		if err := placeCorrectionWith(r, h.revisions, placements); err != nil {
			return err
		}
	}
	if err := prepareContentWrite(r, s.Signet.Version, before); err != nil {
		return err
	}
	after, err := s.historyStates(append(h.revisions, *r), h.events, h.moves, pending)
	if err != nil {
		// The record's history is valid on its own, so the new revision
		// doesn't fit it.
		return s.newRevisionFailure(err, nil, resume)
	}
	if r.link != nil && len(r.link.links) > 0 && !resume {
		// Links need the saved record visible and in no conflict as it
		// stands after this revision, and every target linkable; read
		// before the write's first insert (#392).
		if st := after[r.RecordID]; st.State != "visible" || st.Placement.Conflicted() {
			return invalidInput("links need the saved record visible and in no conflict after the save")
		}
		if err := s.db.checkLinkTargets(r.RecordID, r.link.links, false); err != nil {
			return err
		}
	}
	if _, err := encodeJSON(r); err != nil {
		return err
	}
	if source != nil {
		if _, err := encodeJSON(*source); err != nil {
			return err
		}
	}
	if verify != nil {
		if err := verify(); err != nil {
			return err
		}
	}
	if source == nil {
		return s.db.putRevision(*r)
	}
	return s.db.putSourced(*r, *source)
}

// sourceCheck validates a cited source: a pending one from the write, or a
// stored one, with its device and foundling origin.
func (s *Store) sourceCheck(pending map[string]Source, device func(string) error) func(string) error {
	return func(id string) error {
		work.sources.Add(1)
		source, exists := pending[id]
		if !exists && s.db != nil {
			var err error
			if source, err = s.db.source(id); err != nil {
				return err
			}
		} else if !exists {
			if err := readJSON(filepath.Join(s.Root, "memory/sources", id+".json"), &source); err != nil {
				return fmt.Errorf("source %s: %w", id, err)
			}
		}
		if source.ID != id {
			return errors.New("source ID mismatch")
		}
		return s.validateSourceWithDevice(source, device)
	}
}

// ValidateGraph validates a SQLite signet's whole revision graph through
// tx, by the 2.x rules a save checks per record: every revision, its
// device and sources, and every record's visibility events and moves. An
// import runs it before committing, so an archive with a graph fault, such
// as a parent in another record, loads nothing (#301).
func ValidateGraph(ctx context.Context, tx *sql.Tx, signetID string) error {
	revisions, err := loadRevisions(tx)
	if err != nil {
		return err
	}
	events, err := loadVisibilityEvents(tx)
	if err != nil {
		return err
	}
	moves, err := loadMoves(tx)
	if err != nil {
		return err
	}
	regs, err := loadRegistrations(tx)
	if err != nil {
		return err
	}
	device := memoizeDeviceValidation(func(id string) error {
		if err := ValidateDeviceID(id); err != nil {
			return err
		}
		d := Device{Version: 1, ID: id}
		if err := tx.QueryRowContext(ctx, "SELECT label FROM devices WHERE device_id = ?", id).Scan(&d.Label); err != nil {
			return fmt.Errorf("device %s: %w", id, err)
		}
		return validateDeviceMetadata(d, id)
	})
	source := func(id string) error {
		src, err := scanSource(tx.QueryRowContext(ctx, "SELECT "+sourceColumns+" WHERE s.source_ref = ?", id))
		if err != nil {
			return fmt.Errorf("source %s: %w", id, err)
		}
		if err := validateSourceMetadata(src, device); err != nil {
			return err
		}
		return validateOriginAgainst(src.ExternalOrigin, regs)
	}
	if err := validateRevisionGraph(revisions, signetID, 2, device, source); err != nil {
		return err
	}
	if _, err := ResolveVisibility(revisions, events, device); err != nil {
		return err
	}
	if _, err = ResolvePlacements(revisions, moves, signetID, device); err != nil {
		return err
	}
	return validateItems(ctx, tx)
}
