package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/acoz-labs/mandalore/internal/embedder"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
)

// server status asks the running server to check its files there and then,
// over a Unix socket in state_dir (#508). A connection is the whole question:
// the server reads nothing from it, checks, writes one liveAnswer and closes.
// Only the server's own user and root get an answer.

// liveSocket is where the server listens for that question.
func (c Config) liveSocket() string { return filepath.Join(c.StateDir, "live-check.sock") }

const (
	liveAnswerVersion = 1
	// liveAnswerMax bounds what status reads of an answer.
	liveAnswerMax = 1 << 20
	// liveAnswerWait bounds all of one status run's questions together.
	liveAnswerWait = 10 * time.Second
	// liveQuestions is how many connections the server holds at once.
	liveQuestions = 8
	// liveWriteWait bounds writing an answer to a caller that doesn't read.
	liveWriteWait = 5 * time.Second
)

// liveAnswer is the server's check of every database it holds.
type liveAnswer struct {
	Version   int              `json:"version"`
	CheckedAt int64            `json:"checked_at"` // when the check began
	Databases []liveAnsweredDB `json:"databases"`
}

type liveAnsweredDB struct {
	liveFinding
	// Path is the database's path in the server's configuration, which may
	// not be status's.
	Path string `json:"path"`
}

// sharedChecks runs one check at a time and shares it among the questions
// that came before it began: one that arrives during a check gets the next.
type sharedChecks struct {
	running sync.Mutex
	mu      sync.Mutex
	next    *sharedCheck // not begun yet
}

type sharedCheck struct {
	done   chan struct{}
	answer liveAnswer
	ok     bool
}

func (s *sharedChecks) ask(check func() (liveAnswer, bool)) (liveAnswer, bool) {
	s.mu.Lock()
	if c := s.next; c != nil {
		s.mu.Unlock()
		<-c.done
		return c.answer, c.ok
	}
	c := &sharedCheck{done: make(chan struct{})}
	s.next = c
	s.mu.Unlock()
	s.running.Lock()
	defer s.running.Unlock()
	defer close(c.done)
	s.mu.Lock()
	s.next = nil
	s.mu.Unlock()
	c.answer, c.ok = check()
	return c.answer, c.ok
}

// liveCheckNow checks every database's files, all at once, as each takes a
// second to confirm a change. ok is false when a stop cut it short or a check
// panicked: there is no answer then.
func (s *Server) liveCheckNow(ctx context.Context) (a liveAnswer, ok bool) {
	dbs := s.liveDBs()
	// The wall clock, as status is another process; tests also change the
	// server's own clock while it runs.
	a = liveAnswer{Version: liveAnswerVersion, CheckedAt: time.Now().UnixNano(), Databases: make([]liveAnsweredDB, len(dbs))}
	var panicked atomic.Bool
	var checks sync.WaitGroup
	for i, l := range dbs {
		checks.Go(func() {
			defer func() {
				if recover() != nil {
					panicked.Store(true)
					s.log.Printf("%s: %s: the check server status asked for panicked", l.scope, l.role)
				}
			}()
			a.Databases[i] = liveAnsweredDB{s.checkFiles(ctx, l), l.db.Path}
		})
	}
	checks.Wait()
	return a, ctx.Err() == nil && !panicked.Load()
}

// answerStatus listens for server status until ctx ends. Start calls it once
// the files are armed, and the server waits for it (upkeeping) before it
// closes a database, so a check never sees a start or a close half done.
// Without a socket the server runs as before, and status says that it got no
// answer.
func (s *Server) answerStatus(ctx context.Context) {
	path := s.config.liveSocket()
	l, own, err := listenLive(path)
	if err != nil {
		s.log.Printf("server status can't ask this server to check its files (%v); it shows only when they were last checked", err)
		return
	}
	s.upkeeping.Go(func() {
		<-ctx.Done()
		// Compared while the listener holds its file, whose number can't
		// go to another server's socket until then.
		if now, err := os.Lstat(path); err == nil && os.SameFile(own, now) {
			os.Remove(path)
		}
		l.Close()
	})
	s.upkeeping.Go(func() {
		var answering sync.WaitGroup
		defer answering.Wait()
		slots := make(chan struct{}, liveQuestions)
		failed := false
		for {
			slots <- struct{}{}
			conn, err := l.AcceptUnix()
			if ctx.Err() != nil {
				if err == nil {
					conn.Close()
				}
				return
			}
			if err != nil { // out of descriptors, say
				<-slots
				if !failed {
					failed = true
					s.log.Printf("server status can't be answered for now: the server can't accept a connection")
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Second):
				}
				continue
			}
			failed = false
			answering.Go(func() {
				defer func() { <-slots }()
				defer conn.Close()
				s.answer(ctx, conn, os.Getuid())
			})
		}
	})
}

// answer serves one question to a server run by the user own.
func (s *Server) answer(ctx context.Context, conn *net.UnixConn, own int) {
	if uid, err := peerUser(conn); err != nil || !mayAsk(uid, own) {
		return
	}
	a, ok := s.asked.ask(func() (liveAnswer, bool) { return s.liveCheckNow(ctx) })
	if !ok {
		return
	}
	_ = conn.SetWriteDeadline(time.Now().Add(liveWriteWait))
	_ = json.NewEncoder(conn).Encode(a)
}

// mayAsk: the server's own user and root, who can both stop the server.
func mayAsk(caller uint32, own int) bool { return caller == 0 || int64(caller) == int64(own) }

// peerUser is the user at the other end, as the kernel recorded it when they
// connected.
func peerUser(conn *net.UnixConn) (uint32, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var uid uint32
	var failed error
	if err := raw.Control(func(fd uintptr) { uid, failed = socketPeer(int(fd)) }); err != nil {
		return 0, err
	}
	return uid, failed
}

// checkSocketPath refuses a path a Unix socket can't have.
func checkSocketPath(path string) error {
	if len(path) > embedder.MaxSocketPath {
		return fmt.Errorf("state_dir's path is too long for a socket: %d bytes with its name, over %d", len(path), embedder.MaxSocketPath)
	}
	return nil
}

// listenLive listens at path in place of a socket left there, and returns
// the socket's file. The listener leaves its file when it closes: Go would
// remove it by name, whoever's it is by then.
func listenLive(path string) (*net.UnixListener, os.FileInfo, error) {
	if err := checkSocketPath(path); err != nil {
		return nil, nil, err
	}
	if left, err := os.Lstat(path); err == nil {
		if left.Mode()&os.ModeSocket == 0 {
			return nil, nil, errors.New("live-check.sock in state_dir isn't a socket")
		}
		if err := os.Remove(path); err != nil {
			return nil, nil, errors.New("the live-check.sock left in state_dir can't be removed")
		}
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, nil, errors.New("live-check.sock can't be made in state_dir")
	}
	l.SetUnlinkOnClose(false)
	own, err := os.Lstat(path)
	if err == nil {
		err = os.Chmod(path, 0600)
	}
	if err != nil {
		l.Close()
		return nil, nil, errors.New("live-check.sock in state_dir can't be made private")
	}
	return l, own, nil
}

// unanswered is why status has no answer to its question.
type unanswered struct {
	reason string
	// running: a server was there, so nothing about it is expected.
	running bool
	// late: the time for questions ran out.
	late bool
}

var (
	noServer      = &unanswered{reason: "no server answered (it may be stopped, starting, stopping or an older version)"}
	noFullAnswer  = &unanswered{reason: "the server closed the question without a full answer"}
	silentServer  = &unanswered{reason: "the server didn't answer within 10 seconds", running: true, late: true}
	unknownAnswer = &unanswered{reason: "the server's answer holds something this version doesn't know", running: true}
	otherConfig   = &unanswered{reason: "the running server doesn't hold every database in this configuration", running: true}
	unsettled     = &unanswered{reason: "the server's answers kept changing", running: true}
)

// next is what to do about it.
func (u *unanswered) next() string {
	if u.running {
		return "Don't stop the server or move any file, and run this again."
	}
	return "If the server was stopped on purpose or hasn't started yet, this is expected: its files are checked once it runs. " +
		"If it may be running, don't stop it or move any file, and run this again."
}

// liveQuestion asks for one status run. left is what remains of the time
// for all its questions; the reading between them doesn't count.
type liveQuestion struct {
	c    Config
	left time.Duration
}

func (q *liveQuestion) ask(ctx context.Context) (liveAnswer, *unanswered) {
	ctx, cancel := context.WithTimeout(ctx, q.left)
	defer cancel()
	began := time.Now()
	defer func() { q.left -= time.Since(began) }()
	return askLive(ctx, q.c)
}

// askLive asks the running server for a check. An answer counts only whole:
// nothing in it is dropped to make it fit.
func askLive(ctx context.Context, c Config) (liveAnswer, *unanswered) {
	var a liveAnswer
	path := c.liveSocket()
	if err := checkSocketPath(path); err != nil {
		return a, &unanswered{reason: "no server can be asked, as " + err.Error()}
	}
	conn, err := new(net.Dialer).DialContext(ctx, "unix", path)
	if err != nil {
		if ctx.Err() != nil {
			return a, silentServer
		}
		return a, noServer
	}
	defer conn.Close()
	if by, ok := ctx.Deadline(); ok {
		_ = conn.SetReadDeadline(by)
	}
	raw, err := io.ReadAll(io.LimitReader(conn, liveAnswerMax+1))
	switch {
	case errors.Is(err, os.ErrDeadlineExceeded):
		return a, silentServer
	case err == nil && len(raw) > liveAnswerMax:
		return a, unknownAnswer
	case err != nil || !json.Valid(raw):
		return a, noFullAnswer
	}
	var format struct {
		Version int `json:"version"`
	}
	if json.Unmarshal(raw, &format) != nil || format.Version != liveAnswerVersion || json.Unmarshal(raw, &a) != nil {
		return liveAnswer{}, unknownAnswer
	}
	paths := map[string]string{}
	for _, d := range a.Databases {
		key := d.Scope + "\x00" + d.Role
		if _, twice := paths[key]; twice || !knownDatabase(d.liveFinding) || slices.ContainsFunc(d.Findings, func(f sqlstore.Finding) bool { return !knownFinding(f) }) {
			return liveAnswer{}, unknownAnswer
		}
		paths[key] = d.Path
	}
	// The server opens and reports the cleaned path.
	holds := func(scope, role, path string) bool { return paths[scope+"\x00"+role] == filepath.Clean(path) }
	for _, sc := range c.Signets {
		if !holds(sc.Slug, roleSignet, sc.Database) {
			return liveAnswer{}, otherConfig
		}
	}
	if !holds(serverdb.HealthScopeServer, roleServer, c.ServerDB()) || !holds(serverdb.HealthScopeServer, roleUpkeep, c.UpkeepDB()) {
		return liveAnswer{}, otherConfig
	}
	return a, nil
}

// knownDatabase reports a scope and role that belong together.
func knownDatabase(f liveFinding) bool {
	if f.Scope == serverdb.HealthScopeServer {
		return f.Role == roleServer || f.Role == roleUpkeep
	}
	return f.Role == roleSignet
}

// knownFinding reports a finding in words this version knows.
func knownFinding(f sqlstore.Finding) bool {
	return slices.Contains([]string{sqlstore.FileDatabase, sqlstore.FileWAL, sqlstore.FileSHM}, f.File) &&
		slices.Contains([]string{sqlstore.ChangeDeleted, sqlstore.ChangeReplaced, sqlstore.ChangeMoved, sqlstore.ChangeUnchecked, sqlstore.ChangeNotChecked}, f.Change)
}

// agrees reports two answers that differ at most in their time.
func (a liveAnswer) agrees(b liveAnswer) bool {
	return slices.EqualFunc(a.Databases, b.Databases, func(x, y liveAnsweredDB) bool {
		return x.Scope == y.Scope && x.Role == y.Role && x.Path == y.Path && x.Unarmed == y.Unarmed && slices.Equal(x.Findings, y.Findings)
	})
}

// record is the answer as the server's report.
func (a liveAnswer) record() liveCheck {
	c := liveCheck{WrittenAt: a.CheckedAt}
	for _, d := range a.Databases {
		c.Held = append(c.Held, liveFinding{Scope: d.Scope, Role: d.Role})
		if len(d.Findings) > 0 {
			c.Findings = append(c.Findings, d.liveFinding)
		}
	}
	return c
}
