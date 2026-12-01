package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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

	"github.com/acoz-labs/mandalore/internal/backup"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/modelcontextprotocol/go-sdk/auth"
)

type Server struct {
	config  Config
	timing  timing
	log     *log.Logger
	signets map[string]*signet // by MCP path
	hosts   map[string]bool
	origins map[string]bool
	oauth   *authServer
	state   *serverdb.Store
	// backupState is the backup's bookkeeping (backup-state.db); nil without
	// a backup.
	backupState *serverdb.Store
	// serverShip backs up server.db itself; nil without a backup.
	serverShip *backup.Shipper
	keys       backup.Keys
	// refreshing tracks the canon refresh loops Start runs; delivering tracks
	// its backup loops.
	refreshing, delivering sync.WaitGroup
	closed                 atomic.Bool
}

var defaultTiming = timing{debounce: time.Second}

// openServerDB opens the server's state, creating it for a server that was
// never migrated.
func openServerDB(c Config) (*serverdb.Store, error) { return openStateDB(c.StateDir, c.ServerDB()) }

// openBackupState opens the backup's own bookkeeping, creating it on first
// use.
func openBackupState(c Config) (*serverdb.Store, error) {
	return openStateDB(c.StateDir, c.BackupState())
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
	err := tx.QueryRowContext(ctx, "SELECT write_id, at FROM writes ORDER BY rowid DESC LIMIT 1").Scan(&id, &at)
	return id, at, err
}

// New opens every configured signet and the server's state. It starts no
// loop; Start does.
func New(c Config, logs io.Writer) (*Server, error) {
	return newServer(c, logs, defaultTiming)
}

func newServer(c Config, logs io.Writer, t timing) (*Server, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if t.canon == 0 {
		t.canon = c.canonInterval()
	}
	s := &Server{config: c, timing: t, log: log.New(logs, "mandalore: ", log.LstdFlags), signets: map[string]*signet{}, hosts: map[string]bool{}, origins: map[string]bool{c.origin(): true}}
	public, _ := url.Parse(c.PublicURL)
	_, port, _ := net.SplitHostPort(c.Listen)
	s.hosts[strings.ToLower(public.Host)] = true
	for _, host := range []string{"127.0.0.1", "localhost", "[::1]"} {
		s.hosts[host+":"+port] = true
		s.origins["http://"+host+":"+port] = true
	}
	state, err := openServerDB(c)
	if err != nil {
		return nil, errors.New("server state unavailable")
	}
	s.state = state
	// A request's server.db write (a token's last_used, a consent) waits for
	// an admin command's lock as briefly as a tool's save does.
	if err := state.DB.SetWriteWait(serverWriteWait); err != nil {
		state.Close()
		return nil, errors.New("server state unavailable")
	}
	fail := func(err error) (*Server, error) {
		s.Close()
		return nil, err
	}
	bySlug := map[string]*signet{}
	for _, sc := range c.Signets {
		g, err := openSignet(c, sc, state, s.log, t)
		if err != nil {
			return fail(err)
		}
		s.signets[c.mcpPath(sc.Slug)], bySlug[sc.Slug] = g, g
	}
	if c.Backup != nil {
		if s.keys, err = c.Backup.LoadKeys(true); err != nil {
			return fail(fmt.Errorf("backup: %w", err))
		}
		// The keys are loaded; children such as canon refresh's git and ssh
		// never see them.
		os.Unsetenv(c.Backup.IdentityEnv)
		os.Unsetenv(c.Backup.SigningKeyEnv)
		// Bookkeeping lives outside server.db: recording an upload in the
		// database being backed up would itself be the next thing to ship.
		if s.backupState, err = openBackupState(c); err != nil {
			return fail(errors.New("backup state unavailable"))
		}
		for _, g := range bySlug {
			store, err := g.memory.Store()
			if err != nil {
				return fail(err)
			}
			src := backup.Source{Stream: g.config.Slug, Path: g.config.Database, Writer: store.DB().Writer(), Newest: newestWrite}
			g.backupState = s.backupState
			if g.ship, err = backup.NewShipper(*c.Backup, s.keys, s.backupState, src, nil); err != nil {
				return fail(fmt.Errorf("backup %s: cannot prepare the spool", g.config.Slug))
			}
		}
		src := backup.Source{Stream: "server", Path: c.ServerDB(), Writer: state.DB.Writer}
		if s.serverShip, err = backup.NewShipper(*c.Backup, s.keys, s.backupState, src, nil); err != nil {
			return fail(errors.New("backup server: cannot prepare the spool"))
		}
	}
	if c.auth() == AuthOAuth {
		a, err := newAuthServer(c, bySlug, state, s.log, time.Now)
		if err != nil {
			return fail(err)
		}
		s.oauth = a
	}
	return s, nil
}

// Close releases every database and backup connection. Later calls do
// nothing.
func (s *Server) Close() error {
	if s.closed.Swap(true) {
		return nil
	}
	var errs []error
	for _, g := range s.signets {
		if g.ship != nil {
			errs = append(errs, g.ship.Close())
		}
		if g.canon != nil {
			errs = append(errs, g.canon.Close())
		}
		errs = append(errs, g.memory.Close())
	}
	if s.serverShip != nil {
		errs = append(errs, s.serverShip.Close())
	}

	if s.backupState != nil {
		errs = append(errs, s.backupState.Close())
	}
	if s.state != nil {
		errs = append(errs, s.state.Close())
	}
	return errors.Join(errs...)
}

// Start begins each stream's backup with a new generation, which covers
// anything written while the server was down, then starts the backup loops
// and canon refresh. It returns once every snapshot is taken.
func (s *Server) Start(ctx context.Context) {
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
		if err := backup.CheckOfflineKey(ctx, s.backupState, s.keys); err != nil {
			s.log.Printf("backup: cannot record the offline key check")
		}
	}
	for _, st := range streams {
		if err := st.ship.Start(ctx); err != nil {
			s.log.Printf("backup %s: no snapshot at start; the loop retries", st.name)
		}
		s.delivering.Add(1)
		go func() {
			defer s.delivering.Done()
			deliver(ctx, st.ship, st.path, st.kick, func(f string, a ...any) { s.log.Printf(st.name+": "+f, a...) }, s.timing)
		}()
	}
	for _, g := range s.signets {
		s.refreshing.Add(1)
		go func() {
			defer s.refreshing.Done()
			g.refreshCanon(ctx)
		}()
	}
}

// wait returns once every loop Start began has returned, after its context
// ends. Tests call it so no background work outlives their directories.
func (s *Server) wait() {
	s.delivering.Wait()
	s.refreshing.Wait()
}

func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.Path == "/healthz" {
			host, _, _ := net.SplitHostPort(r.RemoteAddr)
			if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() && r.Method == http.MethodGet {
				_, _ = io.WriteString(w, "alive\n")
				return
			}
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		var endpoint http.Handler
		if s.oauth != nil {
			endpoint = s.oauth.endpoints[r.URL.Path]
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
	g.mu.Lock()
	h := g.handler(c)
	g.mu.Unlock()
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
	delivery, stop := context.WithCancel(context.Background())
	defer stop()
	s.Start(delivery)
	server := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16384}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	s.log.Printf("serving %d signet(s) on %s", len(s.signets), s.config.Listen)
	select {
	case err = <-served:
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err = server.Shutdown(shutdown)
		cancel()
	}
	stop()
	// A refresh in flight finishes recording its receipts, within its budget.
	s.refreshing.Wait()
	s.delivering.Wait()
	final, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Each stream's final seal and upload; their bookkeeping is in
	// backup-state.db, so the order doesn't matter.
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
	defer s.Close()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
