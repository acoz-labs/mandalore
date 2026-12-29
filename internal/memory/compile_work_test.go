package memory

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"modernc.org/sqlite"
)

// compileWork is what one compile did, in counts that load on the machine
// doesn't change (#495).
type compileWork struct {
	statements int // SQL statements sent to SQLite
	rows       int // rows SQLite returned
	pages      int // database pages SQLite looked at, cached or not
	allocs     int // Go heap allocations
	lookups    int // word lookups by the rerank's keyword ranker
}

// compileWatch runs compiles and records what each one did. It sees the SQL
// as it reaches the driver, from every pool connection, so a query added to
// compile later is counted, and its plan checked, without a list to keep.
type compileWatch struct {
	t     *testing.T
	s     *Service
	conns []*watchedConn
	name  string
	limit compileWork
	on    bool
	did   compileWork
	most  compileWork
	// args are the first arguments each distinct statement ran with; planned
	// marks the ones whose plan was checked.
	args    map[string][]any
	planned map[string]bool
}

func watchCompiles(t *testing.T, s *Service) *compileWatch {
	t.Helper()
	w := &compileWatch{t: t, s: s, args: map[string][]any{}, planned: map[string]bool{}}
	w.eachConn(func(inner reflect.Value) {
		raw := inner.Interface().(driver.Conn)
		c := &watchedConn{Conn: raw, Pinger: raw.(driver.Pinger), ExecerContext: raw.(driver.ExecerContext), ConnBeginTx: raw.(driver.ConnBeginTx),
			SessionResetter: raw.(driver.SessionResetter), Validator: raw.(driver.Validator), w: w}
		w.conns = append(w.conns, c)
		inner.Set(reflect.ValueOf(driver.Conn(c)))
	})
	return w
}

// eachConn calls fn with the driver connection inside each connection of
// the reader and writer pools: the exported Conn field of sqlstore's
// wrapper.
func (w *compileWatch) eachConn(fn func(inner reflect.Value)) {
	w.t.Helper()
	var held []*sql.Conn
	defer func() {
		for _, c := range held {
			c.Close()
		}
	}()
	db := w.s.store.db.db
	for _, pool := range []*sql.DB{db.Reader(), db.Writer()} {
		for range pool.Stats().MaxOpenConnections {
			c, err := pool.Conn(bg)
			if err != nil {
				w.t.Fatal(err)
			}
			held = append(held, c)
			if err := c.Raw(func(dc any) error {
				fn(reflect.ValueOf(dc).Elem().FieldByName("Conn"))
				return nil
			}); err != nil {
				w.t.Fatal(err)
			}
		}
	}
}

func (w *compileWatch) pages() int {
	sum := 0
	for _, c := range w.conns {
		for _, op := range []sqlite.DBStatusOp{sqlite.DBStatusCacheHit, sqlite.DBStatusCacheMiss} {
			n, _, err := c.Conn.(sqlite.DBStatus).Status(op, false)
			if err != nil {
				w.t.Fatal(err)
			}
			sum += n
		}
	}
	return sum
}

// compile runs one compile, fails the test if it did too much (check), and
// returns its result and its time. Every compile starts from the same cache
// state, the graph loaded and no record's terms indexed, so its work doesn't
// depend on which words came before.
func (w *compileWatch) compile(in CompileInput) (CompileResult, time.Duration) {
	w.t.Helper()
	var words workCount
	var before, after runtime.MemStats
	w.did = compileWork{}
	w.s.store.reads.mu.Lock()
	w.s.store.reads.terms = nil
	w.s.store.reads.mu.Unlock()
	pages := w.pages()
	runtime.ReadMemStats(&before)
	wordWork, w.on = &words, true
	began := time.Now()
	r, err := w.s.Compile(in, envelopeSize)
	took := time.Since(began)
	wordWork, w.on = nil, false
	runtime.ReadMemStats(&after)
	if err != nil {
		w.t.Fatal(err)
	}
	w.did.pages, w.did.allocs, w.did.lookups = w.pages()-pages, int(after.Mallocs-before.Mallocs), words.lookups
	w.most = compileWork{max(w.most.statements, w.did.statements), max(w.most.rows, w.did.rows), max(w.most.pages, w.did.pages),
		max(w.most.allocs, w.did.allocs), max(w.most.lookups, w.did.lookups)}
	w.check(took)
	return r, took
}

// compileRoom is what a compile may do beyond the most it did when the
// limits were set (#495). The seeded signet, the caps on what a compile reads
// and the cache state (compile) fix its work, so the counts repeat within
// about 2% whatever the load. The room is for harmless changes, and each part
// stops short of what it guards against, in code every compile runs. (The
// mixed compiles share one limit, set by the heaviest, so a lighter kind may
// do more before it fails.)
//   - statements: a query per record or per hit, 100 or more, and the
//     backfill's cap lost, about 19 more batches of link reads.
//   - rows: a full-text read repeated, 4,000 rows here, and every record
//     read again, 5,000.
//   - pages: every record looked up by its key, about four pages each.
//   - allocs: every record decoded or copied in Go, at ten or more each, and
//     the ranker's term cache lost, about 100,000.
//   - lookups: none. The rerank takes at most compileRerank records and
//     looks each query word and its other forms up once in each.
var compileRoom = compileWork{statements: 10, rows: 3000, pages: 15000, allocs: 40000}

func (c compileWork) plus(o compileWork) compileWork {
	return compileWork{c.statements + o.statements, c.rows + o.rows, c.pages + o.pages, c.allocs + o.allocs, c.lookups + o.lookups}
}

// notTableScans are the SCAN lines a compile's plans may hold: a VALUES
// list, the CTE over it, and a full-text MATCH ("M" in the index string;
// without it SQLite reads the whole full-text table).
var notTableScans = regexp.MustCompile(`^SCAN (CONSTANT ROW|\d+ CONSTANT ROWS|ids|search_fts VIRTUAL TABLE INDEX \d+:.*M\d.*)$`)

// expect names the compiles that follow and sets what each may do: usual,
// the most one did when the limits were set, plus compileRoom.
func (w *compileWatch) expect(name string, usual compileWork) {
	w.name, w.limit, w.most = name, usual.plus(compileRoom), compileWork{}
}

// check stops the test when the last compile passed a limit, or when a
// statement it ran reads a whole table or index, or builds an index of its
// own because it has none to use. The plans are checked because the counts
// can miss a scan: with record_state's key lost on one join, a compile took
// seconds. The first big-bounty one looked at 155,228 pages against about
// 87,000, but the large-signet test stayed within its page limit.
//
// It can't see slow Go code that neither allocates nor queries (a sort made
// quadratic, a sleep, a wait for a lock), SQLite spending longer on the same
// pages, or work outside Service.Compile. The logged times show those, to a
// reader who knows the load.
func (w *compileWatch) check(took time.Duration) {
	t := w.t
	t.Helper()
	for _, c := range []struct {
		what       string
		did, limit int
	}{
		{"SQL statements", w.did.statements, w.limit.statements},
		{"rows returned", w.did.rows, w.limit.rows},
		{"database pages", w.did.pages, w.limit.pages},
		{"allocations", w.did.allocs, w.limit.allocs},
		{"ranker lookups", w.did.lookups, w.limit.lookups},
	} {
		if c.did > c.limit {
			t.Errorf("%s: a compile took %d %s, want at most %d", w.name, c.did, c.what, c.limit)
		}
	}
	for query, args := range w.args {
		if w.planned[query] {
			continue
		}
		w.planned[query] = true
		plan := queryPlan(t, w.s.store.db.db.Reader(), query, args...)
		for _, line := range strings.Split(plan, "\n") {
			if strings.HasPrefix(line, "SCAN ") && !notTableScans.MatchString(line) || strings.Contains(line, "AUTOMATIC") {
				t.Errorf("%s: a compile's query uses no index: %s\n%s\n%s", w.name, line, query, plan)
				break
			}
		}
	}
	if t.Failed() {
		t.Fatalf("%s: that compile took %v; load average %s", w.name, took.Round(time.Microsecond), loadAverage())
	}
}

// report logs the most one compile did since expect, and fails if anything
// went uncounted.
func (w *compileWatch) report() {
	t := w.t
	t.Helper()
	t.Logf("%s: the most one compile did: %+v; limits %+v", w.name, w.most, w.limit)
	if w.most.statements == 0 || w.most.rows == 0 || w.most.pages == 0 || w.most.allocs == 0 || w.limit.lookups > 0 && w.most.lookups == 0 {
		t.Errorf("%s: a counter counted nothing: %+v", w.name, w.most)
	}
	// A connection the pool replaced would have run unseen.
	w.eachConn(func(inner reflect.Value) {
		if _, ok := inner.Interface().(*watchedConn); !ok {
			t.Errorf("%s: a pool connection isn't watched", w.name)
		}
	})
}

// ran records one execution of a statement.
func (w *compileWatch) ran(query string, args []driver.NamedValue) {
	if !w.on {
		return
	}
	w.did.statements++
	if _, ok := w.args[query]; !ok {
		values := make([]any, len(args))
		for i, a := range args {
			values[i] = a.Value
		}
		w.args[query] = values
	}
}

// watchedConn is a driver connection that reports the SQL it runs. It
// has the methods sqlstore's wrapper forwards; the legacy Exec and Query
// aren't among them, as database/sql uses the context forms.
type watchedConn struct {
	driver.Conn
	driver.Pinger
	driver.ExecerContext
	driver.ConnBeginTx
	driver.SessionResetter
	driver.Validator
	w *compileWatch
}

func (c *watchedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.w.ran(query, args)
	rows, err := c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
	if err != nil {
		return nil, err
	}
	return &watchedRows{rows, c.w}, nil
}

func (c *watchedConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.w.ran(query, args)
	return c.ExecerContext.ExecContext(ctx, query, args)
}

// PrepareContext refuses during a compile, which prepares nothing: a
// prepared statement's runs would go uncounted.
func (c *watchedConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if c.w.on {
		return nil, errors.New("compileWatch doesn't count prepared statements: " + query)
	}
	return c.Conn.(driver.ConnPrepareContext).PrepareContext(ctx, query)
}

type watchedRows struct {
	driver.Rows
	w *compileWatch
}

func (r *watchedRows) Next(dest []driver.Value) error {
	err := r.Rows.Next(dest)
	if err == nil && r.w.on {
		r.w.did.rows++
	}
	return err
}
