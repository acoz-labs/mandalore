package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/upkeep"
)

// taskLastWrite is the check that a signet.db still holds the last write
// this server recorded for it (#502).
const taskLastWrite = "last write"

// lastWriteWait is how long one pass over all signets waits, in total, for
// another program's lock on upkeep.db. The start makes a pass before it
// serves, and the scheduler's writes queue behind the loop's.
const lastWriteWait = 250 * time.Millisecond

// lastWriteNotice is how long the notice of a missing write stands.
const lastWriteNotice = 7 * daily

// servedWritesTable is upkeep.db's record of the last write served for each
// signet. It isn't a schema step: a newer schema would stop 4.1.0 and
// earlier from starting after a rollback, while they ignore a table they
// don't know. server.db, which has the same schema, never gets it.
//
// A signet has one row with no missing_since, its last write, and one more
// for each write a start found missing, until its notice ends.
const servedWritesTable = `CREATE TABLE IF NOT EXISTS served_writes (
  signet_slug    TEXT NOT NULL,
  signet_id      TEXT NOT NULL,
  write_id       TEXT NOT NULL,
  at             INTEGER NOT NULL,
  missing_since  INTEGER, -- when a start found it missing
  newest_save_at INTEGER, -- the newest save present then; NULL: none
  PRIMARY KEY (signet_slug, signet_id, write_id)
) STRICT`

// newestWriteSQL is a signet's last write of any kind, in the order they
// were committed: a clock can move back.
const newestWriteSQL = "SELECT write_id, at FROM writes ORDER BY rowid DESC LIMIT 1"

// newestSaveSQL leaves out housekeeping, which a start itself can write, as
// an upgrade of a restored older copy does.
const newestSaveSQL = "SELECT at FROM writes WHERE via <> 'system' ORDER BY rowid DESC LIMIT 1"

// lastWrite is a signet's state for the check.
type lastWrite struct {
	mu sync.Mutex
	// compared: this start has looked for the recorded writes and stored
	// what it found. Nothing is recorded before, or the new write would
	// replace the evidence.
	compared bool
	// found is when this start first read the signet, and foundSave its newest
	// save then. A comparison that is tried again keeps them: a save made
	// meanwhile isn't one the file came with.
	found     time.Time
	foundSave sql.NullInt64
	// recorded is the write ID upkeep.db holds as the last one.
	recorded string
	// noticed: this start has logged its notice. failing: the last try
	// failed, and was logged.
	noticed, failing bool
}

// recordWrites compares each signet with its recorded last write, once a
// start, and from then on records its newest one. A failure never stops a
// start or a save: it is logged once and tried again at the next call. A
// lock on upkeep.db ends the pass.
func (s *Server) recordWrites(ctx context.Context) {
	until := time.Now().Add(lastWriteWait)
	for _, g := range s.signets {
		g.last.mu.Lock()
		err := s.recordWrite(ctx, g, until)
		if ctx.Err() == nil {
			if err != nil && !g.last.failing {
				s.log.Printf("signet %s: cannot check or record its last write; retrying", g.config.Slug)
			}
			g.last.failing = err != nil
		}
		g.last.mu.Unlock()
		if signetdb.IsBusy(err) {
			return
		}
	}
}

// recordWrite does recordWrites's work for one signet, under its last.mu,
// waiting for a lock on upkeep.db until then.
func (s *Server) recordWrite(ctx context.Context, g *signet, until time.Time) error {
	store, err := g.memory.Store()
	if err != nil {
		return err
	}
	signet := store.DB().Reader()
	if !g.last.compared {
		return s.compareWrites(ctx, g, signet, until)
	}
	var id string
	var at int64
	if err := signet.QueryRowContext(ctx, newestWriteSQL).Scan(&id, &at); err != nil || id == g.last.recorded {
		return err
	}
	if err := s.upkeep.DB.TransactWithin(ctx, time.Until(until), func(tx *sql.Tx) error { return setLastWrite(ctx, tx, g, id, at) }); err != nil {
		return err
	}
	g.last.recorded = id
	return nil
}

// comparedWrites reports whether this start has compared the signet at slug.
func (s *Server) comparedWrites(slug string) bool {
	for _, g := range s.signets {
		if g.config.Slug == slug {
			g.last.mu.Lock()
			defer g.last.mu.Unlock()
			return g.last.compared
		}
	}
	return false
}

func setLastWrite(ctx context.Context, tx *sql.Tx, g *signet, id string, at int64) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM served_writes WHERE signet_slug = ? AND signet_id = ? AND missing_since IS NULL", g.config.Slug, g.config.SignetID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO served_writes (signet_slug, signet_id, write_id, at) VALUES (?, ?, ?, ?)", g.config.Slug, g.config.SignetID, id, at)
	return err
}

// compareWrites looks each write recorded for g up in the signet by its ID.
// In one transaction it marks a last write that isn't there as missing, drops
// the missing ones that are back or whose notice has ended, and records the
// signet's newest write as the last one.
func (s *Server) compareWrites(ctx context.Context, g *signet, signet *sql.DB, until time.Time) error {
	if g.last.found.IsZero() {
		var newest sql.NullInt64
		if err := signet.QueryRowContext(ctx, newestSaveSQL).Scan(&newest); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		g.last.found, g.last.foundSave = s.now(), newest
	}
	found, newestSave := g.last.found, g.last.foundSave
	type served struct {
		id      string
		at      int64
		missing sql.NullInt64
		present bool
	}
	var recorded []served
	var table bool
	if err := s.upkeep.DB.Reader.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM sqlite_schema WHERE name = 'served_writes')").Scan(&table); err != nil {
		return err
	}
	if table {
		rows, err := s.upkeep.DB.Reader.QueryContext(ctx, "SELECT write_id, at, missing_since FROM served_writes WHERE signet_slug = ? AND signet_id = ?", g.config.Slug, g.config.SignetID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var w served
			if err := rows.Scan(&w.id, &w.at, &w.missing); err != nil {
				rows.Close()
				return err
			}
			recorded = append(recorded, w)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
	}
	var id string
	var at int64
	if err := signet.QueryRowContext(ctx, newestWriteSQL).Scan(&id, &at); err != nil {
		return err
	}
	for i := range recorded {
		if err := signet.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM writes WHERE write_id = ?)", recorded[i].id).Scan(&recorded[i].present); err != nil {
			return err
		}
	}
	// Logged before it is stored, so an upkeep.db that can't be written
	// doesn't hide the loss.
	for _, w := range recorded {
		if !w.present && !w.missing.Valid && !g.last.noticed {
			g.last.noticed = true
			s.log.Printf("warning: %s", s.missingNotice(g.config.Slug, w.at, found.UnixNano(), newestSave))
		}
	}
	err := s.upkeep.DB.TransactWithin(ctx, time.Until(until), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, servedWritesTable); err != nil {
			return err
		}
		for _, w := range recorded {
			var err error
			switch {
			case w.present || w.missing.Valid && noticeEnded(w.missing.Int64, s.now()):
				_, err = tx.ExecContext(ctx, "DELETE FROM served_writes WHERE signet_slug = ? AND signet_id = ? AND write_id = ?", g.config.Slug, g.config.SignetID, w.id)
			case !w.missing.Valid:
				_, err = tx.ExecContext(ctx, "UPDATE served_writes SET missing_since = ?, newest_save_at = ? WHERE signet_slug = ? AND signet_id = ? AND write_id = ?",
					found.UnixNano(), newestSave, g.config.Slug, g.config.SignetID, w.id)
			}
			if err != nil {
				return err
			}
		}
		return setLastWrite(ctx, tx, g, id, at)
	})
	if err != nil {
		return err
	}
	g.last.compared, g.last.recorded = true, id
	// A notice from an earlier start is logged again at each start.
	if notice, err := s.missingWrites(ctx, g); err == nil && notice != "" && !g.last.noticed {
		g.last.noticed = true
		s.log.Printf("warning: %s", notice)
	}
	return nil
}

func noticeEnded(since int64, now time.Time) bool {
	return !now.Before(time.Unix(0, since).Add(lastWriteNotice))
}

// missingWrites is the notice for the writes a start found missing from g in
// the last 7 days: the latest in full and how many earlier ones there are;
// "" with none. The latest is the last row: each last write is inserted after
// the one before it, and a clock can move back. It holds the slug, times and
// at most part of a copy's name.
func (s *Server) missingWrites(ctx context.Context, g *signet) (string, error) {
	var at, since int64
	var newestSave sql.NullInt64
	var n int
	err := s.upkeep.DB.Reader.QueryRowContext(ctx, `SELECT at, missing_since, newest_save_at, count(*) OVER () FROM served_writes
		WHERE signet_slug = ? AND signet_id = ? AND missing_since > ? ORDER BY rowid DESC LIMIT 1`,
		g.config.Slug, g.config.SignetID, s.now().Add(-lastWriteNotice).UnixNano()).Scan(&at, &since, &newestSave, &n)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	notice := s.missingNotice(g.config.Slug, at, since, newestSave)
	if n > 1 {
		notice += fmt.Sprintf(" Earlier notices still standing: %d.", n-1)
	}
	return notice, nil
}

// missingNotice says what a start found at since: that a signet lacks the
// write made at. It says "write" for what is missing, which may be a
// client's enrolment, not a save. It names the crash copy that may hold the
// write (#518), but not one that goes before the check's next run or two: the
// text is stored.
func (s *Server) missingNotice(slug string, at, since int64, newestSave sql.NullInt64) string {
	utc := func(ns int64) string { return time.Unix(0, ns).UTC().Format("2006-01-02 15:04:05 UTC") }
	present := "it held no saves when the server found this"
	if newestSave.Valid {
		present = "the newest save it held when the server found this was made " + utc(newestSave.Int64)
	}
	kept := ""
	if name, until := s.leftovers[slug].CrashCopy(time.Unix(0, at), time.Unix(0, since), s.now().Add(2*time.Minute)); name != "" {
		kept = fmt.Sprintf(" An older write-ahead log may hold what is missing: a copy of it is beside the database, in the file with %s in its name. Before anything else, keep a copy of that file elsewhere: the server deletes it 7 days after it was made (%s), or sooner after more crashes.", name, utc(until.UnixNano()))
	}
	return fmt.Sprintf("signet %s's database lacks the last write this server recorded for it, made %s; %s. This is expected after a deliberate restore of an older copy. If nobody restored one, writes were lost: see docs/server.md.%s The notice ends %s, or at a start with that write back.",
		slug, utc(at), present, kept, utc(since+int64(lastWriteNotice)))
}

// lastWriteHealth is the last write task for one signet.
func (s *Server) lastWriteHealth(ctx context.Context, g *signet) *upkeep.Result {
	g.last.mu.Lock()
	failing := !g.last.compared || g.last.failing
	g.last.mu.Unlock()
	notice, err := s.missingWrites(ctx, g)
	switch {
	case err == nil && notice != "":
		return &upkeep.Result{State: serverdb.HealthWarn, Message: notice}
	case err != nil || failing:
		return &upkeep.Result{State: serverdb.HealthWarn, Message: "the signet's last write couldn't be checked or recorded; the server tries again every second"}
	}
	return &upkeep.Result{State: serverdb.HealthOK, Message: "no write this server recorded was missing at a start in the last 7 days"}
}

// recordLoop records each signet's newest write until ctx ends. It reads
// what is committed, whichever path wrote it.
func (s *Server) recordLoop(ctx context.Context) {
	t := time.NewTicker(s.timing.debounce)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.recordWrites(ctx)
		}
	}
}
