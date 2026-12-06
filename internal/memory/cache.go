package memory

import "sync"

// readCache keeps the validated revision graph between reads. It is safe only
// in a process that is the signet's sole writer. On a SQLite signet each
// write here advances it (advanceReads), and a write by another process is
// seen at the next read, which compares signet.db's version; on a file
// signet every write drops it, and another process's change is not seen
// until this one writes.
type readCache struct {
	mu      sync.Mutex
	version int64 // signet.db's newest write when filled
	records []Revision
	states  map[string]VisibilityState
	terms   map[string]termIndex // by revision ID
}

// CacheReads makes recall and scope reads reuse the validated graph across
// reads, kept current by this service's own writes. Only a sole writer that
// serializes its reads with its writes may call it.
func (s *Service) CacheReads() {
	s.store.reads = &readCache{}
}

func (c *readCache) drop() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.records, c.states, c.terms = nil, nil, nil
	c.mu.Unlock()
}

// index returns the revision's terms, kept until the next write when caching.
func (c *readCache) index(r Revision) termIndex {
	if c == nil {
		return indexTerms(r)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	ix, ok := c.terms[r.ID]
	if !ok {
		if c.terms == nil {
			c.terms = map[string]termIndex{}
		}
		ix = indexTerms(r)
		c.terms[r.ID] = ix
	}
	return ix
}

// graph returns the validated revisions and their visibility states. Callers
// must not modify them.
func (s *Store) graph() ([]Revision, map[string]VisibilityState, error) {
	records, states, _, err := s.graphAt()
	return records, states, err
}

// graphAt is graph with signet.db's version read before the graph: the
// graph holds at least every write up to it (0 on a file signet). A
// compile compares it with its own read transaction's (#393).
func (s *Store) graphAt() ([]Revision, map[string]VisibilityState, int64, error) {
	var version int64
	readVersion := func() error {
		if s.db == nil {
			return nil
		}
		// Another process (the admin CLI) may have written signet.db.
		var err error
		version, err = s.db.version()
		return err
	}
	if c := s.reads; c != nil {
		// Read under the cache's lock, as before #393, so a read racing a
		// write can't stamp a fresher graph with an older version.
		c.mu.Lock()
		defer c.mu.Unlock()
		if err := readVersion(); err != nil {
			return nil, nil, 0, err
		}
		if s.db != nil && version != c.version {
			c.records, c.states, c.terms = nil, nil, nil
		}
		if c.states != nil {
			return c.records, c.states, version, nil
		}
	}
	if s.reads == nil {
		if err := readVersion(); err != nil {
			return nil, nil, 0, err
		}
	}
	records, err := s.revisions()
	if err != nil {
		return nil, nil, 0, err
	}
	states, err := s.validateGraphState(records, nil)
	if err != nil {
		return nil, nil, 0, err
	}
	if c := s.reads; c != nil {
		c.records, c.states, c.version = records, states, version
	}
	return records, states, version, nil
}

// afterCommit runs between a write's commit and its cache advance, in
// tests only, to land another process's write there.
var afterCommit func()

// advanceReads keeps a sole writer's validated graph across its own write
// instead of reloading it (#301). The cache advances only when it was
// current when the write took the write lock; it is then stamped with the
// write's own version, so a write by another process, before or after,
// still makes the next read reload. The touched records are read and
// validated again, and the new graph is built in new slices and maps:
// callers may still hold the old ones.
func (s *Store) advanceReads(w committed, err error) {
	c := s.reads
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil || !w.wrote {
		// Nothing committed, or nothing stored: the graph is unchanged. Had
		// a failed commit landed after all, the next read's version check
		// reloads.
		return
	}
	if w.whole || c.states == nil || c.version != w.before {
		c.records, c.states, c.terms = nil, nil, nil
		return
	}
	if !w.any {
		// A journal, label, registration or device write changes no
		// revision or record state.
		c.version = w.after
		return
	}
	h, err := s.db.history(w.touched)
	var states map[string]VisibilityState
	if err == nil {
		states, err = s.historyStates(h.revisions, h.events, h.moves, nil)
	}
	if err != nil {
		c.records, c.states, c.terms = nil, nil, nil
		return
	}
	// Both lists are in loader order (record, then revision ID), so one
	// merge keeps it.
	before := func(a, b Revision) bool {
		return a.RecordID < b.RecordID || (a.RecordID == b.RecordID && a.ID < b.ID)
	}
	fresh := h.revisions
	records := make([]Revision, 0, len(c.records)+len(fresh))
	for _, r := range c.records {
		if _, touched := states[r.RecordID]; touched {
			continue
		}
		for len(fresh) > 0 && before(fresh[0], r) {
			records, fresh = append(records, fresh[0]), fresh[1:]
		}
		records = append(records, r)
	}
	records = append(records, fresh...)
	next := make(map[string]VisibilityState, len(c.states)+1)
	for id, st := range c.states {
		next[id] = st
	}
	for id, st := range states {
		next[id] = st
	}
	c.records, c.states, c.version = records, next, w.after
}
