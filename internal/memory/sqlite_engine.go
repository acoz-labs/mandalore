package memory

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"time"

	"github.com/acoz-labs/mandalore/internal/searchindex"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// The helpers here route the engine's few path-addressed reads and writes
// (idempotency intents, publishOnce, a resumed save) to the right backend.

// readIntent reads the intent at loc: a file path, or a request name in
// signet.db. A missing intent wraps os.ErrNotExist either way.
func (s *Store) readIntent(loc string, out *writeIntent) error {
	if s.db != nil {
		return s.db.request(loc, out)
	}
	return readJSON(loc, out)
}

// writeIntent stores an intent. In signet.db it joins the write's
// transaction, so the intent and what it publishes commit together.
func (s *Store) writeIntent(loc, operation string, intent writeIntent) error {
	if s.db != nil {
		return s.db.putRequest(loc, operation, intent)
	}
	return writeNewJSON(loc, intent)
}

// readDoc reads the stored copy of doc, found by its relative path in a file
// signet and by its ID in signet.db.
func (s *Store) readDoc(rel string, doc, out any) error {
	if s.db == nil {
		return readJSON(filepath.Join(s.Root, rel), out)
	}
	var found any
	switch d := doc.(type) {
	case JournalEntry:
		entries, err := s.db.journal()
		if err != nil {
			return err
		}
		for _, e := range entries {
			if e.ID == d.ID {
				found = e
			}
		}
	case ScopeLabel:
		labels, err := s.db.labels()
		if err != nil {
			return err
		}
		for _, l := range labels {
			if l.ID == d.ID {
				found = l
			}
		}
	case RecordMove:
		moves, err := s.db.moves()
		if err != nil {
			return err
		}
		for _, m := range moves {
			if m.ID == d.ID {
				found = m
			}
		}
	default:
		return fmt.Errorf("no stored form for %T", doc)
	}
	if found == nil {
		return fmt.Errorf("%s: %w", rel, os.ErrNotExist)
	}
	reflect.ValueOf(out).Elem().Set(reflect.ValueOf(found))
	return nil
}

// sameDoc compares a stored document with the one an intent holds. 2.x
// gives ID lists no order and signet.db returns them sorted, so lists
// compare as sorted copies there.
func (s *Store) sameDoc(stored, want any) bool {
	if s.db == nil {
		return reflect.DeepEqual(stored, want)
	}
	return reflect.DeepEqual(canonicalLists(stored), canonicalLists(want))
}

func sorted(ids []string) []string {
	if ids == nil {
		return nil
	}
	out := append([]string{}, ids...)
	sort.Strings(out)
	return out
}

func canonicalLists(doc any) any {
	switch d := doc.(type) {
	case Revision:
		d.Supersedes, d.Evidence.SourceRefs = sorted(d.Supersedes), sorted(d.Evidence.SourceRefs)
		if d.VisibilityRefs != nil {
			refs := sorted(*d.VisibilityRefs)
			d.VisibilityRefs = &refs
		}
		return d
	case ScopeLabel:
		d.Supersedes = sorted(d.Supersedes)
		return d
	case RecordMove:
		d.Observed, d.Parents = sorted(d.Observed), sorted(d.Parents)
		return d
	case VisibilityEvent:
		d.Observed, d.Parents = sorted(d.Observed), sorted(d.Parents)
		return d
	}
	return doc
}

// storedRevision and storedSource read a resumed save's documents.
func (s *Store) storedRevision(recordID, id string, out *Revision) error {
	if s.db != nil {
		r, err := s.db.revision(recordID, id)
		*out = r
		return err
	}
	return readJSON(filepath.Join(s.Root, "memory/records", recordID, id+".json"), out)
}

func (s *Store) storedSource(id string, out *Source) error {
	if s.db != nil {
		src, err := s.db.source(id)
		*out = src
		return err
	}
	return readJSON(filepath.Join(s.Root, "memory/sources", id+".json"), out)
}

// validateDB checks everything a file signet's Validate checks beyond the
// revision graph: every source, device, registration, label and entry.
func (s *Store) validateDB() error {
	sources, err := s.db.sources()
	if err != nil {
		return err
	}
	for _, src := range sources {
		var checked Source
		if err := s.readSource(src.ID, &checked); err != nil {
			return err
		}
	}
	devices, err := s.db.deviceIDs()
	if err != nil {
		return err
	}
	for _, id := range devices {
		if err := s.deviceExists(id); err != nil {
			return err
		}
	}
	if _, err := s.FoundlingRegistrations(); err != nil {
		return err
	}
	if _, err := s.ScopeLabels(); err != nil {
		return err
	}
	_, err = s.Journal("", nil, 1)
	return err
}

// ErrMigrationNotVerified refuses to serve a signet whose latest migration
// never verified.
var ErrMigrationNotVerified = errors.New("signet's migration is not verified")

// OpenServiceDB opens a SQLite signet for an author.
func OpenServiceDB(path string, author Authorship, o DBOptions) (*Service, error) {
	if o.Via == "" || o.ReadOnly {
		// A server passes ViaMCP so its writes keep the 2.x transport session.
		return nil, errors.New("a signet service needs an explicit write path and a writable store")
	}
	s, err := OpenDB(path, o)
	if err != nil {
		return nil, err
	}
	if err := s.ValidateAuthorship(author); err != nil {
		s.Close()
		return nil, err
	}
	// The server refuses a signet whose latest migration isn't verified
	// (docs/design/3.0/01-data-model.md, migrations).
	_, state, migrated, err := s.db.db.LatestMigration(bg)
	if err == nil && !migrated {
		// A migrated signet whose migration was never recorded.
		if origin, merr := s.db.db.Meta(bg, "origin"); merr == nil && origin == signetdb.OriginMigration {
			state, migrated = "unrecorded", true
		}
	}
	if err != nil || migrated && state != signetdb.MigrationVerified {
		s.Close()
		if err == nil {
			err = fmt.Errorf("%w: it is %s; rerun or verify it first", ErrMigrationNotVerified, state)
		}
		return nil, err
	}
	// A signet written before the search index existed, or whose index
	// disagrees with its history, gets a fresh index before it serves.
	if err := s.db.ensureIndex(); err != nil {
		s.Close()
		return nil, fmt.Errorf("search index: %w", err)
	}
	// Foundling connections and canon snapshots live here (LocalDir).
	if err := os.MkdirAll(s.db.local, 0700); err != nil {
		s.Close()
		return nil, err
	}
	if info, err := os.Lstat(s.db.local); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		s.Close()
		return nil, errors.New("invalid machine-local state directory")
	}
	return &Service{store: s, author: author}, nil
}

// OpenReadOnlyServiceDB opens a SQLite signet for reads with no author, for
// a view such as canon refresh that runs beside the writer. Its LocalDir is
// created if missing.
func OpenReadOnlyServiceDB(path string, o DBOptions) (*Service, error) {
	o.ReadOnly = true
	s, err := OpenDB(path, o)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(s.db.local, 0700); err != nil {
		s.Close()
		return nil, err
	}
	return &Service{store: s}, nil
}

// LocalDir holds the signet's machine-local state: the checkout itself for
// a file signet (its ignored .mandalore folder), and a directory beside
// signet.db for a SQLite one.
func (s *Service) LocalDir() string {
	if s.store.db != nil {
		return s.store.db.local
	}
	return s.store.Root
}

// Store returns the service's store for adapters that need it directly. A
// file signet is reopened, so its identity is checked again; a SQLite
// signet returns its open store.
func (s *Service) Store() (*Store, error) {
	if s.store.db != nil {
		return s.store, nil
	}
	return Open(s.store.Root)
}

// DB is a SQLite signet's own store, for migration and checks; nil for a
// file signet.
func (s *Store) DB() *signetdb.Store {
	if s.db == nil {
		return nil
	}
	return s.db.db
}

// Close releases a SQLite signet's connections.
func (s *Service) Close() error { return s.store.Close() }

// flushBoards rebuilds the search pieces of boards marked at or before
// before, in one transaction that records no write, when any are marked.
func (b *sqliteStore) flushBoards(before int64) error {
	n, err := readTx(b, func(q querier) (int, error) {
		var n int
		err := q.QueryRowContext(bg, "SELECT count(*) FROM board_text_dirty WHERE since <= ?", before).Scan(&n)
		return n, err
	})
	if err != nil || n == 0 {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.db.Transact(bg, func(tx *signetdb.Tx) error {
		_, err := searchindex.FlushBoards(bg, tx, before)
		return err
	})
}

// FlushBoardText rebuilds the search pieces of boards whose first
// unindexed change is older than searchindex.BoardTextSettle at now
// (#419): upkeep's settle-then-reindex.
func (s *Service) FlushBoardText(now time.Time) error {
	if s.store.db == nil {
		return nil
	}
	return s.store.db.flushBoards(now.Add(-searchindex.BoardTextSettle).UnixNano())
}

// FlushAllBoardText rebuilds the search pieces of every marked board,
// settled or not: before the index check compares them.
func (s *Service) FlushAllBoardText() error {
	if s.store.db == nil {
		return nil
	}
	return s.store.db.flushBoards(math.MaxInt64)
}

// ensureIndex rebuilds the search index when it differs from the one
// history derives, or search_fts disagrees with search_items, in one
// transaction that records no write: the index is derived data
// (docs/design/3.0/02-retrieval.md).
func (b *sqliteStore) ensureIndex() error {
	// Boards marked by a server that stopped before their edits settled
	// are rebuilt first (#419).
	if err := b.flushBoards(math.MaxInt64); err != nil && !signetdb.IsBusy(err) {
		return err
	}
	diffs, err := readTx(b, func(q querier) ([]string, error) { return searchindex.Check(bg, q) })
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	err = b.db.Transact(bg, func(tx *signetdb.Tx) error {
		if len(diffs) == 0 && searchindex.CheckFTS(bg, tx) == nil {
			return nil
		}
		return searchindex.Rebuild(bg, tx)
	})
	if len(diffs) == 0 && signetdb.IsBusy(err) {
		// Another process held the write lock past the write wait;
		// search_items is exact, and only the FTS5 check needed the lock.
		// Open anyway.
		return nil
	}
	return err
}
