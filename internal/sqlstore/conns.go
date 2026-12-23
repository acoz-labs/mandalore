package sqlstore

import (
	"context"
	"database/sql/driver"
	"errors"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// ErrClosed refuses a pool connection once the database is closing.
var ErrClosed = errors.New("database closed")

// pathIDs is what lstat finds at a database's three paths: the database
// file, its WAL and its shared-memory file. ok[i] is false when nothing is
// there. unknown[i] is set only by statKnown, when lstat failed other than
// "not found": a check that couldn't run.
type pathIDs struct {
	ids     [3]fileID
	ok      [3]bool
	unknown [3]bool
}

func statPaths(path string) pathIDs {
	var p pathIDs
	for i, name := range [3]string{path, path + "-wal", path + "-shm"} {
		if id, err := lstatID(name); err == nil {
			p.ids[i], p.ok[i] = id, true
		}
	}
	return p
}

// statKnown is statPaths for a failed open's look: a file counts as gone
// only when lstat says it doesn't exist, so a failure to check is never
// evidence of a change (#459).
func statKnown(path string) pathIDs {
	var p pathIDs
	for i, name := range [3]string{path, path + "-wal", path + "-shm"} {
		switch id, err := lstatFile(name); {
		case err == nil:
			p.ids[i], p.ok[i] = id, true
		case !errors.Is(err, os.ErrNotExist):
			p.unknown[i] = true
		}
	}
	return p
}

// changedDuring returns the findings for files an open saw change: with a
// connection of ours live, or the database armed (held), a file that was
// there before the open must still be, as the live connections hold it
// (the guard's comparison found theirs there). One that wasn't, no live
// connection holds, and the open may create it. Our open makes a WAL or
// shared-memory file in place of a deleted one, so another one there reads
// deleted.
func changedDuring(held bool, before, after pathIDs) []Finding {
	var fs []Finding
	for i := range 3 {
		if held && before.ok[i] && !after.unknown[i] && (!after.ok[i] || after.ids[i] != before.ids[i]) {
			fs = append(fs, Finding{fileNames[i], changeAt(i, before.ids[i], i == 0 && after.ok[0])})
		}
	}
	return fs
}

// conns is the guard's account of a database's pool connections (#459):
// the files each live one opened, the ones it keeps open once a file has
// changed, and whether the database is closing. Opens, closes and every
// comparison of the files at the paths with what the live connections
// opened run under mu, so a comparison never sees a first open or a last
// close half done.
//
// Every connection the guard hands to database/sql passed the comparison
// and found the same files before and after its open, so the served
// connections that are live at one time all opened the same files, and the
// armed detection connection too. A connection that opened other files (a
// change during its open) is kept aside and never served, so it holds no
// save. Once a file has changed, that is what lets Close put the saves'
// WAL last: it closes the connections kept aside first, then the served
// ones, then the detection connection.
type conns struct {
	path string
	mu   sync.Mutex
	cond *sync.Cond
	live map[*conn]struct{}
	// armed is the identities the detection connection holds, once armed.
	armed *pathIDs
	// changed holds the findings a comparison latched: from then the guard
	// refuses every new connection, and a pool connection's close is kept
	// until Close.
	changed []Finding
	// aside: connections that opened other files than the live ones (a
	// change during their open), never served. kept: served connections
	// database/sql closed after a change. foreign: aside connections on
	// another database file than the live ones, never closed (closeConns).
	aside, kept, foreign []driver.Conn
	closing              bool // Close has begun: no connection opens
	closed               bool // Close has finished: late closes go through
	// seen is changed as last latched, read without mu (Verify runs under
	// the database's write lock and must not wait for an open).
	seen atomic.Pointer[[]Finding]
}

func newConns(path string) *conns {
	c := &conns{path: path, live: map[*conn]struct{}{}}
	c.cond = sync.NewCond(&c.mu)
	return c
}

// compare returns findings when a live connection's files, or the armed
// ones, aren't the files now at the paths. The caller holds mu.
func (c *conns) compare(path string, now pathIDs) []Finding {
	var recs []pathIDs
	for l := range c.live {
		recs = append(recs, l.ids)
	}
	if c.armed != nil {
		recs = append(recs, *c.armed)
	}
	var out []Finding
	for i := range 3 {
		// A file a connection didn't find at its open (a new database has
		// no WAL until its first write) holds nothing of its to lose.
		j := slices.IndexFunc(recs, func(r pathIDs) bool { return r.ok[i] && (!now.ok[i] || r.ids[i] != now.ids[i]) })
		if j < 0 {
			continue
		}
		out = append(out, Finding{fileNames[i], changeAt(i, recs[j].ids[i], now.ok[i])})
	}
	return out
}

// changeAt names what happened to file i, whose recorded identity was is
// no longer at its path: another file there is "replaced"; nothing there is
// "deleted", or, for the database file, "moved away" when the descriptor
// listing shows the recorded file still linked.
func changeAt(i int, was fileID, present bool) string {
	if present {
		return ChangeReplaced
	}
	if i != 0 {
		return ChangeDeleted
	}
	open, err := descriptors()
	if err == nil && slices.ContainsFunc(open, func(o descriptor) bool { return o.id == was && o.links > 0 }) {
		return ChangeMoved
	}
	return ChangeDeleted
}

// latch records findings; the first per file stays. The caller holds mu.
func (c *conns) latch(fs []Finding) {
	for _, f := range fs {
		if !slices.ContainsFunc(c.changed, func(g Finding) bool { return g.File == f.File }) {
			c.changed = append(c.changed, f)
		}
	}
	if len(fs) > 0 {
		snap := slices.Clone(c.changed)
		c.seen.Store(&snap)
	}
}

// look compares the files at the paths with the live connections' and
// latches any change; it reports whether the database has changed.
func (d *DB) look() bool {
	c := d.conns
	c.mu.Lock()
	defer c.mu.Unlock()
	c.latch(c.compare(d.Path, statPaths(d.Path)))
	return c.changed != nil
}

// changedFindings returns the findings the comparisons latched.
func (d *DB) changedFindings() []Finding {
	if p := d.conns.seen.Load(); p != nil {
		return slices.Clone(*p)
	}
	return nil
}

// open opens a pool connection when the files at the paths are the ones
// every live connection opened (and the armed ones), and records the files
// it opened. A change found before the open refuses it; a change during the
// open, while another connection of ours was live, keeps the new
// connection aside, unserved, and refuses. With none live, a first open
// creating the WAL and shared-memory file, or another process's last close
// removing them meanwhile, is normal, and there is nothing to protect.
//
// When SQLite's own open fails (a short read on a WAL deleted while it
// held saves, #465), a change it saw is latched and refused the same way,
// with SQLite's error as the refusal's cause; otherwise SQLite's error
// comes back as it is.
func (c *conns) open(path, dsn string) (driver.Conn, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return nil, ErrClosed
	}
	if c.changed != nil {
		return nil, ErrFilesChanged
	}
	before := statPaths(path)
	if fs := c.compare(path, before); len(fs) > 0 {
		c.latch(fs)
		return nil, ErrFilesChanged
	}
	held := len(c.live) > 0 || c.armed != nil
	if beforeConnect != nil {
		beforeConnect()
	}
	if beforeConnectAt != nil {
		beforeConnectAt(path)
	}
	raw, err := driverOpen(dsn)
	if err != nil {
		if afterFailedOpenAt != nil {
			afterFailedOpenAt(path, err)
		}
		if fs := changedDuring(held, before, statKnown(path)); len(fs) > 0 {
			c.latch(fs)
			return nil, &FilesChangedError{Cause: err}
		}
		return nil, err
	}
	after := statPaths(path)
	if fs := changedDuring(held, before, after); len(fs) > 0 {
		// The new connection opened other files than the live ones: kept
		// aside, never served, so it holds no save.
		c.latch(fs)
		if before.ok[0] && after.ok[0] && after.ids[0] != before.ids[0] {
			c.foreign = append(c.foreign, raw)
		} else {
			c.aside = append(c.aside, raw)
		}
		return nil, ErrFilesChanged
	}
	l := &conn{Conn: raw, c: c, ids: after}
	c.live[l] = struct{}{}
	return l, nil
}

// release takes a pool connection's close. It compares the files first,
// while the connection still counts as live: a database that couldn't be
// armed has no detection connection, so the pools' last connection may be
// the only holder of a deleted WAL, and closing it unseen would lose its
// saves. Once a file has changed, the connection is kept open until Close
// orders the closes; otherwise it closes now, after clearing any interrupt
// (it may be the last close, and one with the flag set copies nothing in).
func (c *conns) release(l *conn) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.changed == nil && !c.closed {
		c.latch(c.compare(c.path, statPaths(c.path)))
	}
	delete(c.live, l)
	defer c.cond.Broadcast()
	if c.changed != nil && !c.closed {
		c.kept = append(c.kept, l.Conn)
		return nil
	}
	clearInterrupt(l.Conn)
	return l.Conn.Close()
}

// closeConns closes the pool connections after the pools: it waits until
// deadline for connections in use to come back, then, once a file has
// changed, closes the ones kept aside, then the served ones, each after a
// statement that clears an interrupt a cancelled statement left (a
// connection with one set copies nothing at its close), and leaves the
// detection connection to close last. A connection still in use at the
// deadline closes when database/sql returns it.
//
// Closing the ones kept aside first is a precaution, not shown necessary by
// a test: they never ran a statement and hold no save, and with the order
// reversed every sqlstore test, and the reviewer's probes, kept every save
// (#462, #464). What keeps the saves is that the last to close holds their WAL
// and can write.
func (c *conns) closeConns(deadline time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	timer := time.AfterFunc(time.Until(deadline), func() {
		c.mu.Lock()
		c.cond.Broadcast()
		c.mu.Unlock()
	})
	defer timer.Stop()
	for len(c.live) > 0 && time.Now().Before(deadline) {
		c.cond.Wait()
	}
	c.closed = true
	// A connection kept aside on another database file than the server's
	// (one put at the path during its open) is never closed. SQLite tracks
	// its locks apart from the server's connections, so its close would
	// count as the last and copy the server's WAL, which it opened by path,
	// into that other file, then delete the WAL (the second code attacker
	// review). Left open, it blocks no close of the server's, and the
	// process's exit runs no checkpoint.
	var errs []error
	for _, raw := range c.aside {
		errs = append(errs, raw.Close())
	}
	for _, raw := range c.kept {
		clearInterrupt(raw)
		errs = append(errs, raw.Close())
	}
	c.aside, c.kept = nil, nil
	return errors.Join(errs...)
}

// clearInterrupt runs a statement on raw, which resets the interrupt flag a
// cancelled statement leaves: SQLite stops a close's checkpoint while it is
// set. SELECT 1 reads no page, so it runs whatever the WAL.
func clearInterrupt(raw driver.Conn) {
	if q, ok := raw.(driver.QueryerContext); ok {
		if rows, err := q.QueryContext(context.Background(), "SELECT 1", nil); err == nil {
			rows.Close()
		}
	}
}

// conn is a pool connection the guard opened: the driver's connection, with
// the files it opened, which tells the guard when database/sql closes it.
// It forwards every optional interface the driver's connection implements
// (TestTheConnectionWrapperKeepsTheDriversInterfaces).
type conn struct {
	driver.Conn
	c   *conns
	ids pathIDs // what lstat found at the paths right after its open
}

func (l *conn) Close() error { return l.c.release(l) }

func (l *conn) Ping(ctx context.Context) error { return l.Conn.(driver.Pinger).Ping(ctx) }

func (l *conn) Exec(query string, args []driver.Value) (driver.Result, error) {
	return l.Conn.(driver.Execer).Exec(query, args) //nolint:staticcheck // forwarded as the driver implements it
}

func (l *conn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	return l.Conn.(driver.ExecerContext).ExecContext(ctx, query, args)
}

func (l *conn) Query(query string, args []driver.Value) (driver.Rows, error) {
	return l.Conn.(driver.Queryer).Query(query, args) //nolint:staticcheck // forwarded as the driver implements it
}

func (l *conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	return l.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
}

func (l *conn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	return l.Conn.(driver.ConnPrepareContext).PrepareContext(ctx, query)
}

func (l *conn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return l.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
}

func (l *conn) ResetSession(ctx context.Context) error {
	return l.Conn.(driver.SessionResetter).ResetSession(ctx)
}

func (l *conn) IsValid() bool { return l.Conn.(driver.Validator).IsValid() }

var (
	_ driver.Pinger             = (*conn)(nil)
	_ driver.Execer             = (*conn)(nil) //nolint:staticcheck
	_ driver.ExecerContext      = (*conn)(nil)
	_ driver.Queryer            = (*conn)(nil) //nolint:staticcheck
	_ driver.QueryerContext     = (*conn)(nil)
	_ driver.ConnPrepareContext = (*conn)(nil)
	_ driver.ConnBeginTx        = (*conn)(nil)
	_ driver.SessionResetter    = (*conn)(nil)
	_ driver.Validator          = (*conn)(nil)
)
