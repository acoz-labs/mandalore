package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/acoz-labs/mandalore/internal/extract"
	"github.com/acoz-labs/mandalore/internal/fetch"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/acoz-labs/mandalore/internal/adoption"
	"github.com/acoz-labs/mandalore/internal/backup"
	"github.com/acoz-labs/mandalore/internal/embedder"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
	"github.com/acoz-labs/mandalore/internal/upkeep"
	"github.com/modelcontextprotocol/go-sdk/auth"
)

type Server struct {
	config  Config
	timing  timing
	log     *log.Logger
	signets map[string]*signet // by MCP path
	hosts   map[string]bool
	origins map[string]bool
	// owner serves passkey sign-in and the owner's pages; oauth, on top of
	// it, the OAuth clients. Each is nil where the mode has none.
	owner *ownerServer
	oauth *authServer
	state *serverdb.Store
	// upkeep is the server's operational state (upkeep.db): backup
	// bookkeeping, the upkeep schedule and health.
	upkeep *serverdb.Store
	// started is when New ran; inflight counts tool calls being served,
	// which heavy upkeep waits for; pending tracks unshipped backups.
	started time.Time
	// leftovers keeps each database's copies of a leftover WAL, by role
	// (#506).
	leftovers map[string]*sqlstore.Leftover
	inflight  atomic.Int64
	pending   unshipped
	clock     func() time.Time // upkeep's clock; tests set it
	upkeeping sync.WaitGroup
	// serverShip backs up server.db itself; nil without a backup.
	serverShip *backup.Shipper
	keys       backup.Keys
	// delivering tracks the backup loops Start runs.
	delivering sync.WaitGroup
	closed     atomic.Bool
	// pullSlots bounds adoption pulls server-wide; adopting tracks the
	// pull loop Start runs.
	pullSlots chan struct{}
	adopting  sync.WaitGroup
	// ingest counts push ingest's refusals and each source's batches;
	// pushSlots bounds push bodies read or applied at once, server-wide.
	ingest    ingestGate
	pushSlots chan struct{}
	// life is Start's context: work that must outlive a request (a push's
	// commit) stops with the server, not with its client.
	life context.Context
	// asked shares the checks server status asks for (#508).
	asked sharedChecks
	// files is the database files check's bookkeeping (#451).
	files liveFiles
	// recording is set once Start has begun recording each signet's last
	// write (#502), so Close makes one last pass.
	recording atomic.Bool
	// embed runs meaning search's model, or reports none configured; the
	// worker that fills vectors waits while lookups counts per-prompt
	// lookups in flight. Test hooks: yielding is called before the worker or
	// the link queue checks for lookups, yielded while it waits, and looking
	// once a lookup is counted, before it takes the signet's lock.
	embed    *embedder.Supervisor
	lookups  atomic.Int64
	yielding func()
	yielded  func()
	looking  func()
	// reloading is a test hook, called in index upkeep between loading a
	// signet's fresh matrix and swapping it in.
	reloading atomic.Pointer[func()]
	embedding sync.WaitGroup
	// extractor extracts attachment and chain-code text in a bounded child.
	extractor *extract.Runner
	// fetcher fetches chain codes; captures counts them per installation.
	fetcher  *fetch.Fetcher
	captures *captureLimiter
	// bodies admits MCP request bodies: per-device counts and the
	// large-body slots (bodies.go).
	bodies *bodyGate
	// gate is the per-prompt gate; judge runs its second stage's model,
	// nil without one.
	gate  Gate
	judge *embedder.Supervisor
	// observations counts calls per installation (06-creed-and-armorer.md);
	// observing tracks its flush loop.
	observations *observations
	observing    sync.WaitGroup
	// unembeddable holds items the embedder refused alone while healthy
	// (slug + "\x00" + item ID); they stay keyword-only, and health warns.
	unembeddable sync.Map
	// itemFailures counts, by item ID, an item's failures alone in a row
	// that left it queued (embedBatch, #478).
	itemFailures sync.Map
}

var defaultTiming = timing{debounce: time.Second, upkeep: time.Minute, embedIdle: embedIdle, observe: time.Minute, adopt: time.Minute}

// openServerDB opens the server's state, creating it for a server that was
// never migrated.
func openServerDB(c Config) (*serverdb.Store, error) { return openStateDB(c.StateDir, c.ServerDB()) }

// openUpkeep opens the server's operational state (Config.Upkeep),
// creating it on first use.
func openUpkeep(c Config) (*serverdb.Store, error) {
	st, err := openStateDB(c.StateDir, c.UpkeepDB())
	if err != nil {
		return nil, err
	}
	// It isn't backed up, so no shipper checkpoints it (#445). A change to its
	// files found here doesn't refuse the start: it holds only bookkeeping, and
	// the database files check reports the change (#501). One found
	// before its pre-upgrade copy is made does (#505).
	if err := st.DB.SelfCheckpoint(); err != nil && !errors.Is(err, sqlstore.ErrFilesChanged) {
		st.Close()
		return nil, err
	}
	return st, nil
}

func openStateDB(dir, path string) (*serverdb.Store, error) {
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, errors.New("cannot create state_dir")
		}
		return serverdb.Create(bg, path)
	}
	return serverdb.Open(bg, path)
}

func newestWrite(ctx context.Context, tx *sql.Tx) (string, int64, error) {
	var id string
	var at int64
	err := tx.QueryRowContext(ctx, newestWriteSQL).Scan(&id, &at)
	return id, at, err
}

// New opens every configured signet and the server's state. It starts no
// loop; Start does.
func New(c Config, logs io.Writer) (*Server, error) {
	return newServer(c, logs, defaultTiming)
}

// shipperError names why a stream's shipper couldn't be made, without the
// error's own text, which can hold a path.
func shipperError(err error) string {
	if errors.Is(err, backup.ErrSelfCheckpointing) {
		return "its database checkpoints itself; a backup must be its only checkpointer"
	}
	return "cannot prepare the spool"
}

func newServer(c Config, logs io.Writer, t timing) (_ *Server, err error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if t.adopt == 0 {
		t.adopt = time.Minute
	}
	s := &Server{config: c, timing: t, started: time.Now(), pullSlots: make(chan struct{}, adoption.MaxConcurrentPulls), pushSlots: make(chan struct{}, maxConcurrentPushes), log: log.New(logs, "mandalore: ", log.LstdFlags), signets: map[string]*signet{}, hosts: map[string]bool{}, origins: map[string]bool{c.origin(): true}}
	public, _ := url.Parse(c.PublicURL)
	_, port, _ := net.SplitHostPort(c.Listen)
	s.hosts[strings.ToLower(public.Host)] = true
	for _, host := range []string{"127.0.0.1", "localhost", "[::1]"} {
		s.hosts[host+":"+port] = true
		s.origins["http://"+host+":"+port] = true
	}
	embed, err := embedder.NewSupervisor(c.Embedder, c.StateDir)
	if err != nil {
		return nil, fmt.Errorf("embedder: %w", err)
	}
	embed.Logf = s.log.Printf
	s.embed = embed
	if c.Gate != nil && c.Gate.SecondStage != nil {
		judge, err := embedder.NewJudgeSupervisor(c.Gate.SecondStage, c.StateDir)
		if err != nil {
			return nil, fmt.Errorf("gate: second_stage: %w", err)
		}
		judge.Logf = s.log.Printf
		s.judge = judge
	}
	if s.gate, err = newGate(c.Gate, func() *embedder.Client {
		if s.judge == nil {
			return nil
		}
		return s.judge.Client()
	}); err != nil {
		return nil, fmt.Errorf("gate: %w", err)
	}
	s.observations = newObservations()
	s.bodies = newBodyGate()
	fc, err := fetcherConfig(c)
	if err != nil {
		return nil, err
	}
	s.fetcher = fetch.New(fc)
	s.captures = newCaptureLimiter()
	// The extractor's child is this binary, resolved now, at start.
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("extractor: %w", err)
	}
	// An unusable cache directory (restored with another owner or mode)
	// disables extraction rather than the server: attachments save
	// without text and say so.
	if s.extractor, err = extract.NewRunner(exe, c.ExtractBuild, c.ExtractCacheDir()); err != nil {
		s.log.Printf("text extraction off: %v", err)
		s.extractor = nil
	}
	// Before anything opens a database: closing a file drops this process's
	// locks on it (#450), and an open can lose what the copies are for (#506).
	s.keepLeftovers()
	defer func() { s.leftoverRefused(err) }()
	s.opening(roleServer)
	state, err := openServerDB(c)
	if err != nil {
		return nil, startupError(roleServer, err, errors.New("server state unavailable"))
	}
	s.state = state
	// A request's server.db write (a token's last_used, a consent) waits for
	// an admin command's lock as briefly as a tool's save does.
	if err := state.DB.SetWriteWait(serverWriteWait); err != nil {
		state.Close()
		return nil, startupError(roleServer, err, errors.New("server state unavailable"))
	}
	if c.selfCheckpoint() {
		if err := state.DB.SelfCheckpoint(); err != nil {
			state.Close()
			return nil, startupError(roleServer, err, errors.New("server state unavailable"))
		}
	}
	fail := func(err error) (*Server, error) {
		s.Close()
		return nil, err
	}
	s.opening(roleUpkeep)
	if s.upkeep, err = openUpkeep(c); err != nil {
		return fail(startupError(roleUpkeep, err, errors.New("upkeep state unavailable")))
	}
	bySlug := map[string]*signet{}
	for _, sc := range c.Signets {
		s.opening(sc.Slug)
		g, err := openSignet(c, sc, state, s.log, t)
		if err != nil {
			return fail(err)
		}
		g.inflight, g.lookups, g.matrix, g.embed, g.server = &s.inflight, &s.lookups, embedder.NewMatrix(s.embed.Settings().Dimensions), s.embed, s
		if c.Gate != nil && c.Gate.Kind == gateMeaning {
			g.gate = newMeaningGate()
		}
		g.pulls.Slots = s.pullSlots
		s.signets[c.mcpPath(sc.Slug)], bySlug[sc.Slug] = g, g
	}
	if !c.selfCheckpoint() { // shippers checkpoint every database but upkeep.db
		if s.keys, err = c.Backup.LoadKeys(true); err != nil {
			return fail(fmt.Errorf("backup: %w", err))
		}
		// The keys and destination credentials are loaded; children such as
		// adoption's git and ssh never see them.
		for _, v := range c.Backup.SecretVariables() {
			os.Unsetenv(v)
		}
		for _, g := range bySlug {
			store, err := g.memory.Store()
			if err != nil {
				return fail(err)
			}
			src := backup.Source{Stream: g.config.Slug, Path: g.config.Database, Writer: store.DB().Writer(), Newest: newestWrite, Files: store.DB().Files()}
			g.upkeep, g.destinations = s.upkeep, c.Backup.Destinations
			if g.ship, err = backup.NewShipper(*c.Backup, s.keys, s.upkeep, src, nil); err != nil {
				return fail(startupError(g.config.Slug, err, fmt.Errorf("backup %s: %s", g.config.Slug, shipperError(err))))
			}
		}
		src := backup.Source{Stream: "server", Path: c.ServerDB(), Writer: state.DB.Writer, Files: state.DB}
		if s.serverShip, err = backup.NewShipper(*c.Backup, s.keys, s.upkeep, src, nil); err != nil {
			return fail(startupError(roleServer, err, fmt.Errorf("backup server: %s", shipperError(err))))
		}
	}
	// Under loopback-trust an IP public_url can't hold a passkey, so the
	// server runs without owner pages, as before 3.7.
	if c.auth() == AuthOAuth || (c.auth() == AuthLoopbackTrust && c.passkeyHost()) {
		if s.owner, err = newOwnerServer(c, state, time.Now); err != nil {
			return fail(err)
		}
	}
	if c.auth() == AuthOAuth {
		s.oauth = newAuthServer(c, s.owner, bySlug, state, s.log)
	}
	return s, nil
}

// startupError is the error New returns for a database open that failed:
// when the guard found the database's files changed while the server was
// starting, it names every change and the next step (#459, #501), in fixed
// words with no path; otherwise it is plain. role is server.db, upkeep.db or
// a signet's slug.
//
// The saves are said to be kept only when the database file is untouched: the
// guard reports a changed WAL only while a connection holds it, and the
// refused start's close copies its saves in, unless another program has the
// database open. For the database file, the step depends on what the next
// start would do, as a service manager may make one at once: a replaced file
// would be paired with the old WAL, and a missing server.db made anew.
func startupError(role string, err, plain error) error {
	cause, database, wal := changeCause(whose(role), err)
	if cause == "" {
		return plain
	}
	const stop = "Stop the server first. "
	first := "" // for server.db, whose next start can make an empty one
	if role == roleServer {
		first = stop
	}
	// A -wal at the path is the old file's only while the WAL is unchanged;
	// one that moved with its database is reported as deleted.
	const own = ", with its -wal if that moved with it, but not with one now at the original path"
	putBack, back := "put it back with its -wal, which may still be at the original path.", " with its -wal"
	if wal {
		putBack, back = "put it back"+own+".", own
	}
	var advice string
	switch {
	case database == "":
		advice = "The saves made before are kept, unless another program had the database open. Keep other programs off its files, then start again."
	case role == roleUpkeep:
		advice = "It holds only the server's own bookkeeping, which a new one rebuilds, except the record of each signet's last write: the next start can't tell whether a signet.db is an older copy. Move what is left of it aside, with its -wal and -shm, then start again."
	case database == sqlstore.ChangeDeleted:
		advice = "Its records went with the file. " + first + "Don't start again yet. If the file was only moved to another disk, " + putBack + " Otherwise move any leftover -wal and -shm aside, then restore a backup if you have one."
	case database == sqlstore.ChangeMoved:
		advice = first + "Before you start again, " + putBack
	default: // replaced
		where := "The saves made before may be in the replaced file, if it still exists. "
		if wal {
			where = ""
		}
		advice = stop + where + "Don't start again until that file is back" + back + ", or a backup is restored if you have one."
	}
	return &changedAtStart{role, database != "", wal, cause + " while the server was starting, so it didn't start. " + advice + " See docs/server.md."}
}

// changedAtStart is a refusal over changed files, with what the leftover
// record needs (#506).
type changedAtStart struct {
	role          string
	database, wal bool // which changed
	message       string
}

func (e *changedAtStart) Error() string { return e.message }

// changeCause says what happened to a database's files, every change named
// and the database file's first: "signet a's database was moved, and its
// write-ahead log was deleted,". It also returns the database file's change
// and whether the WAL changed too. cause is "" when err records no change.
func changeCause(whose string, err error) (cause, database string, wal bool) {
	var changed *sqlstore.FilesChangedError
	if !errors.As(err, &changed) || len(changed.Findings) == 0 {
		return "", "", false
	}
	var files []sqlstore.Finding // the WAL's and the shared-memory file's, in that order
	for _, file := range []string{sqlstore.FileDatabase, sqlstore.FileWAL, sqlstore.FileSHM} {
		for _, f := range changed.Findings {
			switch {
			case f.File != file:
			case file == sqlstore.FileDatabase:
				database = f.Change
			default:
				wal = wal || file == sqlstore.FileWAL
				files = append(files, f)
			}
		}
	}
	cause = whose + ": " + sqlstore.Describe(files)
	if database != "" {
		cause = whose + " was " + strings.TrimSuffix(database, " away")
		if len(files) > 0 {
			cause += ", and " + sqlstore.Describe(files)
		}
	}
	if len(changed.Findings) > 1 {
		cause += ","
	}
	return cause, database, wal
}

// Close releases every database and backup connection. Later calls do
// nothing.
func (s *Server) Close() error {
	if s.closed.Swap(true) {
		return nil
	}
	s.removeLiveCheck()
	// Every database waits for its connections in use until one shared
	// deadline, so the stop fits launchd's 60 s however many there are.
	closeBy := time.Now().Add(10 * time.Second)
	for _, l := range s.liveDBs() {
		l.db.CloseBy(closeBy)
	}
	// The model process stops first, by its own PID; nothing outlives Close.
	if s.embed != nil {
		s.embed.Stop()
	}
	if s.judge != nil {
		s.judge.Stop()
	}
	if s.recording.Load() {
		last, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		s.recordWrites(last)
		cancel()
	}
	var errs []error
	for _, g := range s.signets {
		if g.ship != nil {
			errs = append(errs, g.ship.Close())
		}
		if g.adoption != nil {
			errs = append(errs, g.adoption.Close())
		}
		errs = append(errs, g.memory.Close())
	}
	if s.serverShip != nil {
		errs = append(errs, s.serverShip.Close())
	}

	if s.upkeep != nil {
		errs = append(errs, s.upkeep.Close())
	}
	if s.state != nil {
		errs = append(errs, s.state.Close())
	}
	return errors.Join(errs...)
}

// Start begins each stream's backup with a new generation, which covers
// anything written while the server was down, then starts the backup loops
// and adoption's pulls. It returns once every snapshot is taken.
func (s *Server) Start(ctx context.Context) {
	s.life = ctx
	// A previous server's report says nothing about this one, whose opens
	// remade each WAL: server status would read a gap as a deletion. It is
	// removed here, once this server holds its listeners, not in New: a
	// second server that fails to start leaves the running one's (#451).
	s.removeStaleLiveCheck()
	// Before anything else: every open is done, and from here SQLite never
	// deletes a WAL until the stop (#451).
	s.armFiles(ctx)
	s.answerStatus(ctx)
	// Before any loop or request can write: whether each signet still holds
	// the last write recorded for it (#502).
	s.recordWrites(ctx)
	s.recording.Store(true)
	s.upkeeping.Add(1)
	go func() {
		defer s.upkeeping.Done()
		s.recordLoop(ctx)
	}()
	// Compile PDFium into its cache before an attachment needs it.
	if s.extractor != nil && s.config.ExtractWarm {
		s.upkeeping.Add(1)
		go func() {
			defer s.upkeeping.Done()
			if err := s.extractor.Warm(ctx); err != nil && ctx.Err() == nil {
				s.log.Printf("extractor warm-up failed: %v", err)
			}
		}()
	}
	type stream struct {
		ship *backup.Shipper
		path string
		kick chan struct{}
		name string
	}
	var streams []stream
	for _, g := range s.signets {
		if g.ship != nil {
			streams = append(streams, stream{g.ship, g.config.Database, g.kick, g.config.Slug})
		}
	}
	if s.serverShip != nil {
		streams = append(streams, stream{s.serverShip, s.config.ServerDB(), make(chan struct{}), "server"})
		if err := backup.CheckOfflineKey(ctx, s.upkeep, s.keys); err != nil {
			s.log.Printf("backup: cannot record the offline key check")
		}
	}
	tasks := s.tasks()
	if err := s.dropStale(ctx, tasks); err != nil {
		s.log.Printf("upkeep: cannot drop stale health rows")
	}
	sched := &upkeep.Scheduler{State: s.upkeep, Tasks: tasks, Idle: func() bool { return s.inflight.Load() == 0 },
		Logf: s.log.Printf}
	for _, g := range s.signets {
		// Saves validate only their own record (#301), so the whole graph
		// is checked at every start.
		if err := sched.DueNow(ctx, taskDatabaseCheck, g.config.Slug); err != nil {
			s.log.Printf("upkeep: cannot schedule %s's start-time check", g.config.Slug)
		}
	}
	// A restart clears a database files alarm, and the backup failure it
	// caused, only once the checks run on the new files, so they run at
	// every start, not up to a minute later. So does the last write check,
	// whose finding is this start's, unless a lock on upkeep.db kept it from
	// one: then this write would wait for the lock too.
	for _, task := range tasks {
		if task.Name != taskDatabaseFiles && task.Name != taskBackup && task.Name != taskLeftover && task.Name != taskLastWrite {
			continue
		}
		if task.Name == taskLastWrite && !s.comparedWrites(task.Scope) {
			continue
		}
		if task.Name == taskLastWrite {
			// Stored before anything is served, as the stored notice may name a
			// copy this start deleted (#518). The run below tries a failure again.
			r := task.Run(ctx)
			_ = s.upkeep.SetHealth(ctx, task.Scope, task.Name, r.State, r.Message, s.now().UnixNano())
		}
		if err := sched.DueNow(ctx, task.Name, task.Scope); err != nil {
			s.log.Printf("upkeep: cannot schedule the start-time %s check", task.Name)
		}
	}
	for _, st := range streams {
		if err := st.ship.Start(ctx); err != nil {
			s.log.Printf("backup %s: no snapshot at start; the loop retries", st.name)
		} else if err := sched.Ran(ctx, taskSnapshot, st.name, daily, time.Now()); err != nil {
			// The start snapshot is the day's snapshot.
			s.log.Printf("backup %s: cannot record the start snapshot in the schedule", st.name)
		}
		// A server's first drill waits an hour, for something to have shipped.
		if err := sched.First(ctx, taskDrill, st.name, time.Now().Add(firstDrill)); err != nil {
			s.log.Printf("backup %s: cannot schedule the first drill", st.name)
		}
		s.delivering.Add(1)
		go func() {
			defer s.delivering.Done()
			deliver(ctx, st.ship, st.path, st.kick, func(f string, a ...any) { s.log.Printf(st.name+": "+f, a...) }, s.timing)
		}()
	}
	s.upkeeping.Add(1)
	go func() {
		defer s.upkeeping.Done()
		sched.Run(ctx, s.timing.upkeep)
	}()
	committing := s.recoverAdoption(ctx)
	s.adopting.Add(1)
	go func() {
		defer s.adopting.Done()
		s.adoptLoop(ctx, committing)
	}()
	s.observing.Add(1)
	go func() {
		defer s.observing.Done()
		every := s.timing.observe
		if every == 0 {
			every = time.Minute
		}
		s.flushObservations(ctx, every)
	}()
	if s.judge != nil {
		s.judge.Start()
	}
	if s.embed.Version() != "" {
		s.embed.Start()
		for _, g := range s.signets {
			records, err := s.loadVectors(ctx, g, g.matrix)
			if err != nil {
				s.log.Printf("embedding %s: cannot load vectors; they are rebuilt from the queue", g.config.Slug)
			} else if g.gate != nil {
				// The record pieces still to embed are the first fill; a
				// failed load never starts it, so the gate stays on 4.0.2's
				// rules (#478).
				g.gate.startFill(records)
			}
		}
		s.embedding.Add(1)
		go func() {
			defer s.embedding.Done()
			s.embedLoop(ctx)
		}()
	}
}

// now is upkeep's clock.
func (s *Server) now() time.Time {
	if s.clock != nil {
		return s.clock()
	}
	return time.Now()
}

// wait returns once every loop Start began has returned, after its context
// ends. Tests call it so no background work outlives their directories.
func (s *Server) wait() {
	s.delivering.Wait()
	s.adopting.Wait()
	s.upkeeping.Wait()
	s.embedding.Wait()
	s.observing.Wait()
}

// bounded wraps a listener's routes: a refusal closes a connection whose
// body it left unread, and nothing is cached unless a route says so.
func bounded(routes http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := &readMark{ReadCloser: r.Body}
		r.Body = body
		// A request has a body to drain if it declares one or sends it
		// chunked; GETs and the like don't.
		refusal := &closeOnRefusal{ResponseWriter: w, body: body, hasBody: r.ContentLength != 0}
		defer refusal.finish()
		refusal.Header().Set("Cache-Control", "no-store")
		routes(refusal, r)
	})
}

// Handler serves listen.
func (s *Server) Handler() http.Handler {
	return bounded(func(w http.ResponseWriter, r *http.Request) {
		if s.config.PagesURL != "" && !s.besidePages(w, r) {
			return
		}
		if r.URL.Path == "/healthz" {
			if !boundUnauthenticated(w, r) {
				return
			}
			host, _, _ := net.SplitHostPort(r.RemoteAddr)
			if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() && r.Method == http.MethodGet {
				// The server answers, so it is alive; the body is the worst
				// upkeep check, for an operator's own monitoring.
				state := serverdb.HealthFail
				if rows, err := s.upkeep.Health(r.Context()); err == nil {
					state = serverdb.Overall(rows)
				}
				_, _ = io.WriteString(w, state+"\n")
				return
			}
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if s.config.auth() == AuthLoopbackTrust && ownerPath(r.URL.Path) && !s.admitOwner(w, r) {
			return
		}
		if pagePath(r.URL.Path) {
			if s.sameServer(w, r) {
				s.servePages(w, r)
			}
			return
		}
		if strings.HasPrefix(r.URL.Path, ingestPrefix) {
			s.serveIngest(w, r)
			return
		}
		var endpoint http.Handler
		if s.owner != nil {
			endpoint = s.owner.endpoints[r.URL.Path]
		}
		if endpoint == nil && s.oauth != nil {
			endpoint = s.oauth.clients[r.URL.Path]
		}
		g, ok := s.signets[r.URL.Path]
		if (!ok && endpoint == nil) || !s.hosts[strings.ToLower(r.Host)] {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		// Clients call the token, revocation, registration and metadata
		// endpoints from their own origins; every other route takes requests
		// from this one.
		if origins := r.Header.Values("Origin"); len(origins) > 1 || (len(origins) == 1 && !s.origins[origins[0]] && !crossOrigin(r.URL.Path)) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if endpoint != nil {
			if !boundUnauthenticated(w, r) {
				return
			}
			endpoint.ServeHTTP(w, r)
			return
		}
		if g.protected != nil {
			g.protected.ServeHTTP(w, r)
			return
		}
		c, err := g.auth.Authenticate(r)
		if errors.Is(err, ErrForbidden) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if err != nil {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		g.serve(c, w, r)
	})
}

func crossOrigin(path string) bool {
	return path == "/token" || path == "/revoke" || path == "/register" || strings.HasPrefix(path, "/.well-known/")
}

// serve runs an authenticated client's MCP request.
func (g *signet) serve(c Client, w http.ResponseWriter, r *http.Request) {
	// Heavy upkeep waits for no tool call to be in flight, from the
	// moment its body starts to arrive; a listen stream, once its method
	// shows, isn't one and would otherwise keep upkeep waiting.
	counted := r.Method == http.MethodPost && g.inflight != nil
	if counted {
		g.inflight.Add(1)
		defer func() {
			if counted {
				g.inflight.Add(-1)
			}
		}()
	}
	if r.Method == http.MethodPost {
		// A device has at most perDeviceInFlight bodies being read at
		// once; it leaves the count once its body is in, so a long-lived
		// stream (subscriptions/listen) never holds a place.
		leave, ok := g.server.bodies.enter(c.device())
		if !ok {
			earlyRefusal(w, http.StatusServiceUnavailable, "too many requests from this device are sending their bodies")
			return
		}
		read, ok := g.server.readBody(c, w, r)
		leave()
		if !ok {
			return
		}
		r = read.request
		// Held until the response is written: the read, the parse, the
		// tool and extraction all count against the large-body slot.
		defer read.release()
		if counted && read.method == "subscriptions/listen" {
			g.inflight.Add(-1)
			counted = false
		}
	}
	// The request is read: a prompt's deadline runs from here, whatever it
	// then waits for (#483).
	r = r.WithContext(context.WithValue(r.Context(), arrivalKey{}, arrival{at: time.Now(), request: r.Context()}))
	h := g.handler(c)
	issueSession(w, r)
	h.ServeHTTP(w, r)
}

// authorized serves MCP for the client a bearer token resolved to.
func (g *signet) authorized() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info := auth.TokenInfoFromContext(r.Context())
		c, ok := info.Extra["client"].(Client)
		if !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		g.serve(c, w, r)
	})
}

// Run serves until ctx ends, then makes one last bounded seal and upload of
// each backup, so a clean stop leaves the destinations current.
func (s *Server) Run(ctx context.Context) error {
	listener, err := net.Listen("tcp", s.config.Listen)
	if err != nil {
		return err
	}
	if s.config.PagesListen == "" {
		return s.serveOn(ctx, listener, nil)
	}
	pages, err := net.Listen("tcp", s.config.PagesListen)
	if err != nil {
		listener.Close()
		return fmt.Errorf("%w: %v", ErrPagesListen, err)
	}
	return s.serveOn(ctx, listener, pages)
}

// closeRest closes the servers once one's Serve has returned, and waits for
// the others' to. Closing a server whose Serve hasn't begun doesn't close its
// port; Serve does, when it runs.
func closeRest(servers []*http.Server, served <-chan error) {
	for _, server := range servers {
		_ = server.Close()
	}
	for range servers[1:] {
		<-served
	}
}

// serveOn is Run on open listeners: listen's, and pages_listen's or nil.
func (s *Server) serveOn(ctx context.Context, listener, pages net.Listener) error {
	servers, listeners := []*http.Server{s.httpServer()}, []net.Listener{listener}
	if pages != nil {
		servers, listeners = append(servers, newHTTPServer(s.pagesHandler())), append(listeners, pages)
	}
	delivery, stop := context.WithCancel(context.Background())
	defer stop()
	s.Start(delivery)
	served := make(chan error, len(servers))
	for i, server := range servers {
		go func() { served <- server.Serve(listeners[i]) }()
	}
	s.log.Printf("serving %d signet(s) on %s", len(s.signets), s.config.Listen)
	if pages != nil {
		s.log.Printf("serving the owner's pages for %s on %s", s.config.PagesURL, s.config.PagesListen)
	}
	var err error
	select {
	case err = <-served:
		// One port without the other isn't served.
		closeRest(servers, served)
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		errs := make([]error, len(servers))
		var ending sync.WaitGroup
		for i, server := range servers {
			ending.Go(func() { errs[i] = server.Shutdown(shutdown) })
		}
		ending.Wait()
		err = errors.Join(errs...)
		cancel()
	}
	stop()
	// A refresh in flight finishes recording its receipts, within its budget.
	s.delivering.Wait()
	// The last observation flush writes server.db before its final upload.
	s.observing.Wait()
	final, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Each stream's final seal and upload; their bookkeeping is in
	// upkeep.db, so the order doesn't matter.
	var ships []*backup.Shipper
	for _, g := range s.signets {
		ships = append(ships, g.ship)
	}
	ships = append(ships, s.serverShip)
	for _, ship := range ships {
		if ship != nil {
			if _, err := ship.Poll(final); err == nil {
				_ = ship.Upload(final)
			}
		}
	}
	// Upkeep waits until after the final upload: a weekly database check
	// can take a while, and a service manager's kill may follow a stop.
	s.upkeeping.Wait()
	s.embedding.Wait()
	defer s.Close()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
