package embedder

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Status is the embedder's state as health and signet_status report it.
type Status struct {
	Configured bool
	Up         bool
	// Since is when the embedder last became up or down.
	Since time.Time
	// Refused means the server won't start the model at all (a model file
	// whose hash differs); it stays down until the configuration changes.
	Refused bool
	// WasUp: it has been up since the server started.
	WasUp   bool
	Message string
	// RecentDowns counts the times it went down in the last FlapWindow, so
	// an embedder that keeps restarting shows even while it is briefly up.
	RecentDowns int
}

// FlapWindow is how far back Status counts downs.
const FlapWindow = 5 * time.Minute

// Supervisor keeps the embedder answering: it starts and watches a
// llama-server (or, for an endpoint, watches it), and hands out a Client
// while it is up.
type Supervisor struct {
	cfg    Config
	socket string
	// judge runs the model as the fitted gate's second stage (chat
	// completions) instead of as the embedder.
	judge bool

	// Logf receives each failure's detail, which may name local paths;
	// Status.Message carries only fixed phrases, since health reaches agents.
	Logf func(format string, args ...any)

	// Timings; tests shorten them.
	startTimeout, healthEvery, healthTimeout, minBackoff, maxBackoff, stopGrace time.Duration

	mu       sync.Mutex
	status   Status
	downs    []time.Time
	client   *Client
	pid      int
	verified fileStamp

	started atomic.Bool
	stop    chan struct{}
	done    chan struct{}
}

// fileStamp is what the model file looked like when its hash last matched,
// so an unchanged file isn't hashed again at each restart.
type fileStamp struct {
	size  int64
	mtime time.Time
	ino   uint64
}

// NewSupervisor checks the configuration and the socket path. A nil
// *Config means no embedder: the server runs keyword-only.
func NewSupervisor(cfg *Config, stateDir string) (*Supervisor, error) {
	return newSupervisor(cfg, stateDir, false)
}

func newSupervisor(cfg *Config, stateDir string, judge bool) (*Supervisor, error) {
	s := &Supervisor{judge: judge, startTimeout: 2 * time.Minute, healthEvery: 15 * time.Second, healthTimeout: 5 * time.Second,
		minBackoff: time.Second, maxBackoff: time.Minute, stopGrace: 5 * time.Second,
		stop: make(chan struct{}), done: make(chan struct{})}
	if cfg == nil {
		s.status = Status{Message: "not configured; keyword-only"}
		close(s.done)
		return s, nil
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	s.cfg = *cfg
	if cfg.Supervised() {
		socket := SocketPath
		if judge {
			socket = judgeSocketPath
		}
		p, err := socket(stateDir)
		if err != nil {
			return nil, err
		}
		s.socket = p
	}
	s.status = Status{Configured: true, Since: time.Now(), Message: "starting"}
	return s, nil
}

// NewJudgeSupervisor is NewSupervisor for the fitted gate's second stage
// (02-retrieval.md): the same supervision, a small relevance model served
// for chat completions, in its own private directory and socket.
func NewJudgeSupervisor(cfg *Config, stateDir string) (*Supervisor, error) {
	if cfg == nil {
		return nil, errors.New("the second stage needs a model")
	}
	return newSupervisor(cfg, stateDir, true)
}

// role names what the supervised model is, in messages and logs.
func (s *Supervisor) role() string {
	if s.judge {
		return "second stage"
	}
	return "embedder"
}

// Version is the configured model's version, "" with no embedder.
func (s *Supervisor) Version() string {
	if !s.status.Configured {
		return ""
	}
	return s.cfg.Version()
}

// Settings is the configured model's settings (Qwen3's with no embedder).
func (s *Supervisor) Settings() Model { return s.cfg.Settings() }

// Status reports the embedder's state.
func (s *Supervisor) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.status
	cutoff := time.Now().Add(-FlapWindow)
	for _, t := range s.downs {
		if t.After(cutoff) {
			st.RecentDowns++
		}
	}
	return st
}

// Client is the embedder's client while it is up, nil otherwise.
func (s *Supervisor) Client() *Client {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.client
}

// PID is the supervised process's ID while it runs, 0 otherwise.
func (s *Supervisor) PID() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pid
}

func (s *Supervisor) set(up bool, client *Client, msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if up != s.status.Up {
		s.status.Since = time.Now()
		if !up {
			s.downs = append(s.downs, s.status.Since)
			if len(s.downs) > 20 {
				s.downs = s.downs[len(s.downs)-20:]
			}
		}
	}
	s.status.Up, s.status.Message, s.client = up, msg, client
	s.status.WasUp = s.status.WasUp || up
}

// MissingModel is the message of an embedder down because its model file
// can't be read.
const MissingModel = "down: the model file can't be read"

// Start runs the supervision loop until Stop.
func (s *Supervisor) Start() {
	if !s.status.Configured || s.started.Swap(true) {
		return
	}
	go s.loop()
}

// Stop ends supervision and stops the process, waiting for it to exit.
func (s *Supervisor) Stop() {
	select {
	case <-s.stop:
	default:
		close(s.stop)
	}
	if s.started.Load() {
		<-s.done
	}
}

func (s *Supervisor) stopped() bool {
	select {
	case <-s.stop:
		return true
	default:
		return false
	}
}

func (s *Supervisor) loop() {
	defer close(s.done)
	backoff := s.minBackoff
	for !s.stopped() {
		start := time.Now()
		var err error
		if s.cfg.Supervised() {
			err = s.runChild()
		} else {
			err = s.watchEndpoint()
		}
		if s.stopped() {
			break
		}
		if errors.Is(err, errRefused) {
			s.mu.Lock()
			s.status.Refused = true
			s.mu.Unlock()
			s.set(false, nil, err.Error())
			<-s.stop
			break
		}
		s.set(false, nil, "down: "+err.Error())
		// A run that stayed up a while starts the backoff over.
		if time.Since(start) > 4*s.maxBackoff {
			backoff = s.minBackoff
		}
		select {
		case <-s.stop:
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, s.maxBackoff)
	}
	s.set(false, nil, "stopped")
}

// errRefused marks a failure restarting can't fix.
var errRefused = errors.New("refused")

// fail logs a failure's cause, which may name local paths, and returns an
// error with only the public phrase.
func (s *Supervisor) fail(public string, cause error) error {
	if s.Logf != nil && cause != nil {
		s.Logf("%s: %s: %v", s.role(), public, cause)
	}
	return errors.New(public)
}

// checkModel compares the model file's SHA-256 with the configured one,
// hashing again only when the file changed.
func (s *Supervisor) checkModel() error {
	info, err := os.Stat(s.cfg.Model)
	if err != nil {
		return s.fail("the model file can't be read", err)
	}
	stamp := fileStamp{size: info.Size(), mtime: info.ModTime()}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		stamp.ino = uint64(st.Ino)
	}
	if stamp == s.verified {
		return nil
	}
	f, err := os.Open(s.cfg.Model)
	if err != nil {
		return s.fail("the model file can't be read", err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return s.fail("the model file can't be read", err)
	}
	if hex.EncodeToString(h.Sum(nil)) != s.cfg.ModelSHA256 {
		return fmt.Errorf("%w: the model file's SHA-256 isn't model_sha256; not starting it", errRefused)
	}
	s.verified = stamp
	return nil
}

// args are llama-server's fixed arguments: nothing in them comes from the
// configuration but the model path and the socket. --offline stops any
// download, --log-disable keeps request text out of its output.
func (s *Supervisor) args() []string {
	if s.judge {
		// Three slots, one per candidate the second stage asks about at
		// once; a short context, since each question is one prompt and one
		// record.
		return []string{"--model", s.cfg.Model, "--ctx-size", fmt.Sprint(3 * JudgeContext), "--parallel", "3",
			"--host", s.socket, "--no-webui", "--offline", "--log-disable"}
	}
	// The model's slots: the worker's two-item batches take two, so a
	// prompt's query never waits behind indexing (Qwen3 runs three,
	// EmbeddingGemma four; models.go).
	m := s.cfg.Settings()
	return []string{"--model", s.cfg.Model, "--embedding", "--pooling", m.Pooling,
		"--ctx-size", fmt.Sprint(m.Slots * m.Context), "--parallel", fmt.Sprint(m.Slots), "--batch-size", fmt.Sprint(m.Context), "--ubatch-size", fmt.Sprint(m.Context),
		"--host", s.socket, "--no-webui", "--offline", "--log-disable"}
}

func (s *Supervisor) runChild() error {
	if err := s.checkModel(); err != nil {
		return err
	}
	if err := privateDir(filepath.Dir(s.socket)); err != nil {
		return fmt.Errorf("%w: %v", errRefused, s.fail("the "+s.role()+"'s directory isn't private", err))
	}
	s.reapOrphan()
	if info, err := os.Lstat(s.socket); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return fmt.Errorf("%w: %v", errRefused, s.fail("something other than a socket is at the "+s.role()+"'s socket path", nil))
		}
		os.Remove(s.socket)
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return err
	}
	key := hex.EncodeToString(raw)
	cmd := exec.Command(s.cfg.Binary, s.args()...)
	// A minimal environment: llama-server reads LLAMA_ARG_* variables as
	// arguments, so the server's own environment must not reach it. The
	// key travels here, not in argv, where every local user could read it.
	cmd.Env = []string{"LLAMA_API_KEY=" + key, "PATH=/usr/bin:/bin", "HOME=" + filepath.Dir(s.socket), "TMPDIR=" + filepath.Dir(s.socket)}
	cmd.Dir = filepath.Dir(s.socket)
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	// The child stays in the server's process group, so a terminal's or
	// launchd's signal to the group reaches it; on Linux the kernel also
	// kills it if the server dies.
	cmd.SysProcAttr = childAttrs()
	if err := cmd.Start(); err != nil {
		return s.fail("llama-server can't be started", err)
	}
	s.mu.Lock()
	s.pid = cmd.Process.Pid
	s.mu.Unlock()
	// The PID file lets the next start stop this child if the server dies
	// without stopping it.
	os.WriteFile(s.pidFile(), []byte(fmt.Sprint(cmd.Process.Pid)), 0600)
	// exited closes when the child exits, so every reader sees it; waitErr
	// is set before.
	exited := make(chan struct{})
	var waitErr error
	go func() { waitErr = cmd.Wait(); close(exited) }()
	defer func() {
		s.kill(cmd.Process, exited)
		s.mu.Lock()
		s.pid = 0
		s.mu.Unlock()
		os.Remove(s.socket)
		os.Remove(s.pidFile())
	}()
	client := unixClient(s.socket, key, s.cfg.Settings())
	if err := s.awaitReady(client, exited, &waitErr); err != nil {
		return err
	}
	s.set(true, client, "up")
	return s.watch(client, exited, &waitErr)
}

// awaitReady waits for /health on the socket. A child that exits first, or
// never creates its socket, can't be supervised: older llama-server builds
// don't listen on Unix sockets.
func (s *Supervisor) awaitReady(c *Client, exited <-chan struct{}, waitErr *error) error {
	deadline := time.Now().Add(s.startTimeout)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), s.healthTimeout)
		err := c.Health(ctx)
		cancel()
		if err == nil {
			return nil
		}
		select {
		case <-s.stop:
			return errors.New("stopping")
		case <-exited:
			if _, serr := os.Lstat(s.socket); serr != nil {
				return fmt.Errorf("llama-server exited without listening on its Unix socket (%v); it needs llama.cpp build %s or later", *waitErr, PinnedBuild)
			}
			return fmt.Errorf("llama-server exited: %v", *waitErr)
		case <-time.After(100 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			if _, serr := os.Lstat(s.socket); serr != nil {
				return fmt.Errorf("llama-server didn't listen on its Unix socket within %s; it needs llama.cpp build %s or later", s.startTimeout, PinnedBuild)
			}
			return fmt.Errorf("llama-server didn't answer its health check within %s", s.startTimeout)
		}
	}
}

// watch checks health until the child exits, three checks in a row fail,
// or supervision stops.
func (s *Supervisor) watch(c *Client, exited <-chan struct{}, waitErr *error) error {
	failures := 0
	tick := time.NewTicker(s.healthEvery)
	defer tick.Stop()
	for {
		select {
		case <-s.stop:
			return errors.New("stopping")
		case <-exited:
			return fmt.Errorf("llama-server exited: %v", *waitErr)
		case <-tick.C:
			ctx, cancel := context.WithTimeout(context.Background(), s.healthTimeout)
			err := c.Health(ctx)
			cancel()
			if err == nil {
				failures = 0
				continue
			}
			if failures++; failures >= 3 {
				return s.fail("the "+s.role()+" failed three health checks in a row", err)
			}
		}
	}
}

// kill stops the process by its own PID: SIGTERM, then SIGKILL after the
// grace period. It never signals a process group or a name.
func (s *Supervisor) kill(p *os.Process, exited <-chan struct{}) {
	select {
	case <-exited:
		return
	default:
	}
	p.Signal(syscall.SIGTERM)
	select {
	case <-exited:
	case <-time.After(s.stopGrace):
		p.Kill()
		<-exited
	}
}

func (s *Supervisor) watchEndpoint() error {
	client, err := EndpointClient(s.cfg.Endpoint)
	if err != nil {
		return fmt.Errorf("%w: %v", errRefused, s.fail("the endpoint is invalid", err))
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.healthTimeout)
	err = client.Health(ctx)
	cancel()
	if err != nil {
		return s.fail("the endpoint doesn't answer its health check", err)
	}
	s.set(true, client, "up")
	var none error
	return s.watch(client, nil, &none)
}

func (s *Supervisor) pidFile() string {
	return filepath.Join(filepath.Dir(s.socket), "llama-server.pid")
}

// reapOrphan stops a llama-server an earlier server left running (it died
// without stopping its child): the PID in the PID file, but only while that
// process's command line is this binary serving this socket, so a reused
// PID never gets a signal. It signals that one PID, never a group or a name.
func (s *Supervisor) reapOrphan() {
	raw, err := os.ReadFile(s.pidFile())
	if err != nil {
		return
	}
	defer os.Remove(s.pidFile())
	var pid int
	if _, err := fmt.Sscan(string(raw), &pid); err != nil || pid <= 1 || !processAlive(pid) {
		return
	}
	if !IsOurChild(pid, s.cfg.Binary, s.socket) {
		return
	}
	if s.Logf != nil {
		s.Logf("%s: stopping a llama-server an earlier run left (PID %d)", s.role(), pid)
	}
	syscall.Kill(pid, syscall.SIGTERM)
	deadline := time.Now().Add(s.stopGrace)
	for processAlive(pid) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if processAlive(pid) && IsOurChild(pid, s.cfg.Binary, s.socket) {
		syscall.Kill(pid, syscall.SIGKILL)
	}
}

// IsOurChild reports whether process pid runs binary serving socket, by its
// command line. Tests use it before signalling a PID they recorded.
func IsOurChild(pid int, binary, socket string) bool {
	cmd, err := commandLine(pid)
	if err != nil {
		return false
	}
	return strings.HasPrefix(cmd, binary+" ") && strings.Contains(cmd, " --host "+socket+" ")
}

// SetHealthEvery changes how often a running embedder's health is checked;
// call it before Start. Tests use it to see a down endpoint quickly.
func (s *Supervisor) SetHealthEvery(d time.Duration) { s.healthEvery, s.minBackoff = d, d }
