package memory

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Batch is a group of writes that commit together, in one transaction of a
// signet.db, under the writer lock: a droid report's fixes and proposals,
// or a proposal's decision and the write it applies (11-droid.md). Writes
// in one batch must name different records: each reads the history as it
// stood before the batch.
type Batch struct{ s *Service }

// Batch runs fn under the writer lock in one transaction; an error from fn
// rolls back every write it made.
func (s *Service) Batch(fn func(b *Batch) error) error {
	if s.store.db == nil {
		return errors.New("a batch needs a signet.db signet")
	}
	// One time for every write in the batch.
	c := *s
	c.at = time.Now().UTC().Format(time.RFC3339Nano)
	return s.store.withLock(func() error { return fn(&Batch{s: &c}) })
}

// Remember saves or corrects a record, as Service.Remember does; the named-scope check (RequireBounty, #389) is the caller's to run.
func (b *Batch) Remember(in Write) (Revision, error) {
	r, source, err := b.s.prepareRemember(in)
	if err != nil {
		return Revision{}, err
	}
	if err := b.s.store.putSourcedLocked(&r, source, nil, false); err != nil {
		return Revision{}, err
	}
	return r, nil
}

// Move moves a record, as Service.Move does; the named-scope check (RequireBounty, #389) is the caller's to run.
func (b *Batch) Move(in MoveWrite) (MoveReceipt, error) {
	m, receipt, err := b.s.prepareMove(in)
	if err != nil || m == nil {
		return receipt, err
	}
	return receipt, b.s.store.publishMove(*m)
}

// NameScope names a scope or revises its name, as Service.NameScope does.
func (b *Batch) NameScope(in ScopeLabelWrite) (ScopeLabel, error) {
	existing, err := b.s.store.ScopeLabels()
	if err != nil {
		return ScopeLabel{}, err
	}
	l, err := b.s.prepareLabel(in, existing)
	if err != nil {
		return ScopeLabel{}, err
	}
	return l, b.s.store.publishLabel(l)
}

// Visibility withdraws or restores a record, as ChangeVisibility does.
func (b *Batch) Visibility(ctx context.Context, action string, in VisibilityWrite) (VisibilityReceipt, error) {
	return b.s.changeVisibility(ctx, "", action, in, writeNewJSON, func(fn func() error) error { return fn() })
}

// Exec and QueryRow run SQL in the batch's transaction, for the tables
// outside the history the memory layer keeps (droid_jobs, proposals).
func (b *Batch) Exec(query string, args ...any) (sql.Result, error) {
	tx, err := b.s.store.db.writing()
	if err != nil {
		return nil, err
	}
	return tx.ExecContext(bg, query, args...)
}

func (b *Batch) QueryRow(query string, args ...any) *sql.Row {
	tx, err := b.s.store.db.writing()
	if err != nil {
		// A query that can't run reports the error from Scan.
		return b.s.store.db.db.Reader().QueryRowContext(canceled, query, args...)
	}
	return tx.QueryRowContext(bg, query, args...)
}

// Query runs a query in the batch's transaction.
func (b *Batch) Query(query string, args ...any) (*sql.Rows, error) {
	tx, err := b.s.store.db.writing()
	if err != nil {
		return nil, err
	}
	return tx.QueryContext(bg, query, args...)
}

// PuckRef is the puck link a revision was saved with, its element
// included, for a change that carries it on to a new revision (#419).
func (b *Batch) PuckRef(revisionID string) (*PuckLink, error) {
	tx, err := b.s.store.db.writing()
	if err != nil {
		return nil, err
	}
	return puckRefOf(tx, revisionID)
}

// WriteID is the batch's writes row, recorded for the service's author
// if no write has made it yet: what a proposal's created_write or
// decided_write names.
func (b *Batch) WriteID() (string, error) {
	tx, err := b.s.store.db.writing()
	if err != nil {
		return "", err
	}
	if tx.WriteID == "" {
		if err := b.s.store.db.record(tx, b.s.author, b.s.writeTime()); err != nil {
			return "", err
		}
	}
	return tx.WriteID, nil
}

// canceled is a context that is already done.
var canceled = func() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}()

// Journal adds a journal entry in the batch's write: the droid's notes
// (#415, kind droid-note), whose text is a finding of up to a change
// reason's length. A nil scope is signet-wide.
func (b *Batch) Journal(kind, summary string, scope *Scope) (JournalEntry, error) {
	if err := checkText("summary", summary, MaxReasonBytes); err != nil {
		return JournalEntry{}, err
	}
	e := newJournalEntry(kind, summary, scope, b.s.author)
	e.RecordedAt = b.s.writeTime()
	return e, b.s.store.db.putJournal(e)
}
