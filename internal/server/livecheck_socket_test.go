package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/embedder/embedtest"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
	"github.com/acoz-labs/mandalore/internal/sqlstore/locktest"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// The server's side of server status's question (#508). What status does with
// the answers is tested with the built program (cmd/mandalore).

// askable is a server not started yet, with a state_dir short enough for its
// socket.
func askable(t *testing.T) (Config, *Server) {
	t.Helper()
	c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
	c.StateDir = filepath.Join(embedtest.ShortDir(t), "state")
	s, err := newServer(c, &syncBuffer{}, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	return c, s
}

// asks sends one question and returns the whole answer, "" for none.
func asks(t *testing.T, c Config) string {
	t.Helper()
	conn, err := net.Dial("unix", c.liveSocket())
	if err != nil {
		t.Error(err)
		return ""
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	raw, err := io.ReadAll(conn)
	if err != nil {
		t.Error(err)
	}
	return string(raw)
}

// A question that arrives during a check gets the next one, and all that wait
// share it.
func TestLiveCheckAnswersOnlyWithACheckBegunLater(t *testing.T) {
	var shared sharedChecks
	var mu sync.Mutex
	began := int64(0)
	inside, release := make(chan struct{}, 10), make(chan struct{})
	check := func() (liveAnswer, bool) {
		mu.Lock()
		began++
		a := liveAnswer{CheckedAt: began}
		mu.Unlock()
		inside <- struct{}{}
		<-release
		return a, true
	}
	results := make(chan int64, 10)
	ask := func() { a, _ := shared.ask(check); results <- a.CheckedAt }
	go ask()
	<-inside
	for range 5 {
		go ask()
	}
	for { // all five wait, one of them for its turn to check
		shared.mu.Lock()
		waiting := shared.next != nil
		shared.mu.Unlock()
		if waiting {
			break
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	release <- struct{}{}
	if got := <-results; got != 1 {
		t.Fatalf("the first question got check %d", got)
	}
	<-inside
	release <- struct{}{}
	for range 5 {
		if got := <-results; got != 2 {
			t.Errorf("a question during check 1 got check %d", got)
		}
	}
	if began != 2 {
		t.Errorf("%d checks for 6 questions", began)
	}
}

func TestLiveCheckAnswersOnlyTheServersUserAndRoot(t *testing.T) {
	for _, c := range []struct {
		caller uint32
		own    int
		want   bool
	}{{501, 501, true}, {0, 501, true}, {0, 0, true}, {502, 501, false}, {501, 0, false}, {4294967295, -1, false}} {
		if got := mayAsk(c.caller, c.own); got != c.want {
			t.Errorf("user %d asking user %d's server: %v", c.caller, c.own, got)
		}
	}
	path := filepath.Join(embedtest.ShortDir(t), "s")
	l, own, err := listenLive(path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if now, err := os.Lstat(path); err != nil || now.Mode().Perm() != 0600 || !os.SameFile(own, now) {
		t.Errorf("the socket: %v %v", now, err)
	}
	client, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	conn, err := l.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if uid, err := peerUser(conn); err != nil || int(uid) != os.Getuid() {
		t.Errorf("the caller is user %d, %v; want %d", uid, err, os.Getuid())
	}
}

// The server itself turns another user away: one user's server is asked here
// by a caller of a different one.
func TestLiveCheckTurnsAnotherUserAway(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root may ask any server")
	}
	_, s := askable(t)
	defer s.Close()
	l, _, err := listenLive(filepath.Join(embedtest.ShortDir(t), "s"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	for own, want := range map[int]bool{os.Getuid(): true, os.Getuid() + 1: false} {
		client, err := net.Dial("unix", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		conn, err := l.AcceptUnix()
		if err != nil {
			t.Fatal(err)
		}
		go func() { s.answer(context.Background(), conn, own); conn.Close() }()
		raw, err := io.ReadAll(client)
		client.Close()
		if err != nil || (len(raw) > 0) != want {
			t.Errorf("user %d asks user %d's server: %q %v", os.Getuid(), own, raw, err)
		}
	}
}

// The time for questions runs only while one is asked.
func TestLiveCheckTimesOnlyTheQuestions(t *testing.T) {
	c, s := askable(t)
	startUntilCleanup(t, context.Background(), s)
	q := liveQuestion{c: c, left: 5 * time.Second}
	if _, none := q.ask(context.Background()); none != nil {
		t.Fatal(none.reason)
	}
	after := q.left
	if after >= 5*time.Second || after < 0 {
		t.Fatalf("%v left after a question", after)
	}
	q.left = 500 * time.Millisecond
	time.Sleep(time.Second) // a long read
	if _, none := q.ask(context.Background()); none != nil {
		t.Errorf("after a read longer than the time for questions: %s", none.reason)
	}
	q.left = 0
	if _, none := q.ask(context.Background()); none != silentServer {
		t.Errorf("with no time left: %+v", none)
	}
}

// The socket is there only between arming and the stop, and a stop waits for
// a question being answered before any database closes.
func TestLiveCheckRunsOnlyWhileTheFilesAreHeld(t *testing.T) {
	c, s := askable(t)
	defer s.Close()
	opens, early := 0, 0
	restore := sqlstore.SetBeforeConnect(func(string) {
		if !s.files.armed() {
			opens++
			if _, err := os.Lstat(c.liveSocket()); !errors.Is(err, fs.ErrNotExist) {
				early++
			}
		}
	})
	defer restore()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.Start(ctx)
	if opens == 0 || early > 0 {
		t.Fatalf("%d opens while arming, %d with the socket there", opens, early)
	}
	if a := asks(t, c); !strings.Contains(a, `"version":1`) || strings.Contains(a, `"change"`) {
		t.Fatalf("a healthy server's answer: %s", a)
	}
	// A check in progress, and a question waiting for the next one.
	inside, release := make(chan struct{}), make(chan struct{})
	go s.asked.ask(func() (liveAnswer, bool) { close(inside); <-release; return liveAnswer{}, true })
	<-inside
	answer := make(chan string)
	go func() { answer <- asks(t, c) }()
	for waiting := false; !waiting; time.Sleep(time.Millisecond) {
		s.asked.mu.Lock()
		waiting = s.asked.next != nil
		s.asked.mu.Unlock()
	}
	cancel()
	waited := make(chan struct{})
	go func() { s.wait(); close(waited) }()
	select {
	case <-waited:
		t.Error("the stop didn't wait for the question being answered")
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	if a := <-answer; a != "" {
		t.Errorf("a check cut short by the stop was given as an answer: %s", a)
	}
	<-waited
	if _, err := os.Lstat(c.liveSocket()); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the socket is still there after a clean stop: %v", err)
	}
}

// An untidy path in the configuration is still the database the server holds.
func TestLiveCheckOfAnUntidyPath(t *testing.T) {
	c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
	c.StateDir = filepath.Join(embedtest.ShortDir(t), "state")
	dir, file := filepath.Split(c.Signets[0].Database)
	c.Signets[0].Database = dir + "./" + file
	startServerUntil(t, context.Background(), c)
	if _, none := askLive(context.Background(), c); none != nil {
		t.Errorf("%s: %s", c.Signets[0].Database, none.reason)
	}
}

// Many callers at once hold at most eight of the server's descriptors, and
// all get their answer.
func TestLiveCheckHoldsFewCallersAtOnce(t *testing.T) {
	c, s := askable(t)
	startUntilCleanup(t, context.Background(), s)
	descriptors := func() int {
		d, err := os.Open("/dev/fd")
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		names, _ := d.Readdirnames(-1)
		return len(names)
	}
	inside, release := make(chan struct{}), make(chan struct{})
	go s.asked.ask(func() (liveAnswer, bool) { close(inside); <-release; return liveAnswer{}, true })
	<-inside
	const callers = 40
	before := descriptors()
	var clients []net.Conn
	for range callers {
		conn, err := net.Dial("unix", c.liveSocket())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		clients = append(clients, conn)
	}
	time.Sleep(300 * time.Millisecond) // for the server to take what it takes
	// Room for descriptors the server's other work opens meanwhile.
	if held := descriptors() - before - callers; held < 1 || held > liveQuestions+8 {
		t.Errorf("the server holds about %d of %d callers", held, callers)
	}
	close(release)
	for i, conn := range clients {
		_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
		if raw, err := io.ReadAll(conn); err != nil || len(raw) == 0 {
			t.Fatalf("caller %d: %q %v", i, raw, err)
		}
	}
}

// Several changed databases are confirmed at the same time.
func TestLiveCheckConfirmsChangesTogether(t *testing.T) {
	c, s := askable(t)
	defer s.Close()
	delay := sqlstore.ConfirmDelay
	sqlstore.ConfirmDelay = time.Second
	defer func() { sqlstore.ConfirmDelay = delay }()
	// Not started: the minute's task would read the delay meanwhile.
	s.armFiles(context.Background())
	for _, db := range []string{c.Signets[0].Database, c.ServerDB(), c.UpkeepDB()} {
		if err := os.Remove(db + "-shm"); err != nil {
			t.Fatal(err)
		}
	}
	began := time.Now()
	answer, _ := s.liveCheckNow(context.Background())
	if took := time.Since(began); took < time.Second || took > 1900*time.Millisecond {
		t.Errorf("three changed databases took %v", took)
	}
	raw, _ := json.Marshal(answer)
	a := string(raw)
	if n := strings.Count(a, `{"file":"shared-memory file","change":"deleted"}`); n != 3 {
		t.Errorf("%d of 3 changes: %s", n, a)
	}
}

// The check waits for no save: neither the signet's lock nor the write lock.
func TestLiveCheckTakesNoLock(t *testing.T) {
	c, s := askable(t)
	startUntilCleanup(t, context.Background(), s)
	g := s.signets["/mcp"]
	release := locktest.HoldWriteLock(t, c.Signets[0].Database)
	defer release()
	g.mu.Lock()
	defer g.mu.Unlock()
	answer := make(chan string, 1)
	go func() { answer <- asks(t, c) }()
	select {
	case a := <-answer:
		if !strings.Contains(a, `"version":1`) {
			t.Errorf("no answer: %q", a)
		}
	case <-time.After(2 * time.Second): // under the store's wait for a write lock
		t.Error("the check waits for a lock saves take")
	}
}

// A database whose check couldn't be armed is never called ok, and one more
// question can arm it.
func TestLiveCheckOfAnUnarmedDatabase(t *testing.T) {
	c, s := askable(t)
	restore := sqlstore.FailDescriptorListing()
	defer restore()
	startUntilCleanup(t, context.Background(), s)
	a, none := askLive(context.Background(), c)
	if none != nil || len(a.Databases) != 3 {
		t.Fatalf("%+v %+v", a, none)
	}
	for _, d := range a.Databases {
		if len(d.Findings) != 1 || d.Findings[0].Change != sqlstore.ChangeNotChecked || !d.Unarmed {
			t.Errorf("%+v", d)
		}
	}
	for _, scope := range []string{"a", serverdb.HealthScopeServer} {
		if row, _ := statusRow(t, c, scope); row.State != serverdb.HealthFail || !strings.Contains(row.Message, "couldn't arm its check") {
			t.Errorf("%+v", row)
		}
	}
	restore()
	if row, _ := statusRow(t, c, "a"); row.State != serverdb.HealthOK {
		t.Errorf("once it can be armed: %+v", row)
	}
}

// A panic in the check ends the question, not the server.
func TestLiveCheckSurvivesAPanic(t *testing.T) {
	_, s := askable(t)
	logs := s.log.Writer().(*syncBuffer)
	defer s.Close()
	state := s.state
	s.state = &serverdb.Store{} // not started: only this test uses it
	_, ok := s.liveCheckNow(context.Background())
	s.state = state
	if ok || !strings.Contains(logs.String(), "the check server status asked for panicked") {
		t.Errorf("answered %v, log %s", ok, logs.String())
	}
}

// Without a socket the server runs, and status says that nothing was checked.
func TestLiveCheckWithoutASocket(t *testing.T) {
	c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
	c.StateDir = filepath.Join(embedtest.ShortDir(t), strings.Repeat("long", 25))
	_, _, logs := startServerUntil(t, context.Background(), c)
	if !strings.Contains(logs.String(), "state_dir's path is too long for a socket") {
		t.Errorf("the log: %s", logs.String())
	}
	if row, _ := statusRow(t, c, "a"); row.State != serverdb.HealthWarn || !strings.HasPrefix(row.Message, "Not checked for this answer: no server can be asked, as state_dir's path is too long for a socket") {
		t.Errorf("%+v", row)
	}
}

// A stopped server's failing row in upkeep.db stays failing, with its advice,
// when no report of the check itself is left.
func TestLiveCheckKeepsAStoppedServersFailingRow(t *testing.T) {
	c, s := askable(t)
	const advice = "The recorded advice."
	if err := s.upkeep.SetHealth(context.Background(), "a", taskDatabaseFiles, serverdb.HealthFail, advice, 1); err != nil {
		t.Fatal(err)
	}
	s.Close()
	row, _ := statusRow(t, c, "a")
	if row.State != serverdb.HealthFail || row.Since != 1 || !strings.HasPrefix(row.Message, "Not checked for this answer: no server answered") ||
		!strings.HasSuffix(row.Message, "The last check recorded, at a time that isn't known, found a problem, and its advice is for a server that is still running: "+advice) {
		t.Errorf("%+v", row)
	}
}

// An upgrade at start, with its copy, works beside a socket left in the state
// folder and one in the signet's.
func TestLiveCheckSocketLeftBesideAnUpgrade(t *testing.T) {
	c, s := askable(t)
	s.Close()
	for _, path := range []string{c.liveSocket(), filepath.Join(filepath.Dir(c.ServerDB()), "copied.sock")} {
		l, _, err := listenLive(path)
		if err != nil {
			t.Fatal(err)
		}
		l.Close() // its file stays, as after a kill
	}
	needsUpgrade(t, &serverdb.Kind, func(int) {})
	s, err := newServer(c, &syncBuffer{}, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	startUntilCleanup(t, context.Background(), s)
	if copies, _ := filepath.Glob(c.ServerDB() + ".pre-v*"); len(copies) != 1 {
		t.Errorf("pre-upgrade copies: %v", copies)
	}
	if row, _ := statusRow(t, c, "a"); row.State != serverdb.HealthOK {
		t.Errorf("%+v", row)
	}
	var a liveAnswer
	if err := json.NewDecoder(bytes.NewBufferString(asks(t, c))).Decode(&a); err != nil || a.Version != liveAnswerVersion {
		t.Errorf("%+v %v", a, err)
	}
}
