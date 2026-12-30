package embedder

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/embedder/embedtest"
)

func TestMain(m *testing.M) {
	code := m.Run()
	embedtest.Cleanup()
	os.Exit(code)
}

func fakeBinary(t *testing.T, dir string, m map[string]any) string {
	return embedtest.Binary(t, dir, m)
}

func shortDir(t *testing.T) string { return embedtest.ShortDir(t) }

func fakeModel(t *testing.T, dir string) (string, string) {
	t.Helper()
	p := filepath.Join(dir, "Synthetic-Embedding-Q8_0.gguf")
	data := []byte("synthetic model bytes, not a model")
	if err := os.WriteFile(p, data, 0600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return p, hex.EncodeToString(sum[:])
}

// supervised starts a supervisor over the fake with short timings and
// stops it, and checks no child is left, when the test ends.
func supervised(t *testing.T, m map[string]any, edit func(*Config)) (*Supervisor, string) {
	t.Helper()
	dir := shortDir(t)
	model, sum := fakeModel(t, dir)
	cfg := &Config{Binary: fakeBinary(t, dir, m), Model: model, ModelSHA256: sum}
	if edit != nil {
		edit(cfg)
	}
	s, _ := supervisedWith(t, cfg, filepath.Join(dir, "state"))
	return s, dir
}

// supervisedWith starts a supervisor for cfg with its state in state.
func supervisedWith(t *testing.T, cfg *Config, state string) (*Supervisor, string) {
	t.Helper()
	s, err := NewSupervisor(cfg, state)
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(state, 0700)
	s.startTimeout, s.healthEvery, s.healthTimeout, s.minBackoff, s.maxBackoff, s.stopGrace = 3*time.Second, 50*time.Millisecond, time.Second, 20*time.Millisecond, 200*time.Millisecond, time.Second
	var pids []int
	var mu sync.Mutex
	stopWatch := make(chan struct{})
	go func() {
		for {
			select {
			case <-stopWatch:
				return
			case <-time.After(5 * time.Millisecond):
				if p := s.PID(); p != 0 {
					mu.Lock()
					if !slices.Contains(pids, p) {
						pids = append(pids, p)
					}
					mu.Unlock()
				}
			}
		}
	}()
	s.Start()
	t.Cleanup(func() {
		s.Stop()
		close(stopWatch)
		mu.Lock()
		defer mu.Unlock()
		for _, p := range pids {
			if syscall.Kill(p, 0) == nil && IsOurChild(p, s.cfg.Binary, s.socket) {
				// Signalled only once its command line shows it is still the
				// fake, so a reused PID is never hit.
				syscall.Kill(p, syscall.SIGKILL)
				t.Errorf("child %d outlived Stop", p)
			}
		}
	})
	return s, state
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSupervisorRunsEmbedsAndStops(t *testing.T) {
	record := filepath.Join(shortDir(t), "record.json")
	s, dir := supervised(t, map[string]any{"record": record}, nil)
	waitFor(t, "up", func() bool { return s.Status().Up })
	c := s.Client()
	vs, err := c.Embed(context.Background(), []string{"Garden beds are cedar", "The kettle descales monthly"})
	if err != nil || len(vs) != 2 || len(vs[0]) != Qwen3.Dimensions {
		t.Fatalf("embed: %v %d", err, len(vs))
	}
	var norm float64
	for _, x := range vs[0] {
		norm += float64(x) * float64(x)
	}
	if math.Abs(norm-1) > 1e-4 {
		t.Errorf("vector isn't unit length: %f", norm)
	}
	q, err := c.Query(context.Background(), "garden beds")
	if err != nil || len(q) != Qwen3.Dimensions {
		t.Fatalf("query: %v", err)
	}
	// The key is in the environment, never in argv; nothing else of the
	// server's environment reaches the child.
	var rec struct {
		Argv []string `json:"argv"`
		Env  []string `json:"env"`
	}
	raw, err := os.ReadFile(record)
	if err != nil || json.Unmarshal(raw, &rec) != nil {
		t.Fatalf("record: %v", err)
	}
	slices.Sort(rec.Env)
	if !slices.Equal(rec.Env, []string{"HOME", "LLAMA_API_KEY", "PATH", "TMPDIR"}) {
		t.Errorf("child environment: %v", rec.Env)
	}
	if s.client.key == "" || slices.ContainsFunc(rec.Argv, func(a string) bool { return strings.Contains(a, s.client.key) }) {
		t.Errorf("the key is missing or in argv: %v", rec.Argv)
	}
	if !slices.Contains(rec.Argv, "--offline") || !slices.Contains(rec.Argv, "--log-disable") || !slices.Contains(rec.Argv, filepath.Join(dir, "state", "embedder", "embed.sock")) {
		t.Errorf("argv: %v", rec.Argv)
	}
	info, err := os.Stat(filepath.Join(dir, "state", "embedder"))
	if err != nil || info.Mode().Perm() != 0700 {
		t.Errorf("socket directory: %v %v", info.Mode(), err)
	}
	// A request without the key is refused: other local callers can't use it.
	anon := unixClient(s.socket, "", Qwen3)
	if _, err := anon.Embed(context.Background(), []string{"x"}); err == nil {
		t.Error("a request without the key was answered")
	}
	pid := s.PID()
	s.Stop()
	if syscall.Kill(pid, 0) == nil {
		t.Errorf("child %d still runs after Stop", pid)
	}
	if _, err := os.Lstat(s.socket); !os.IsNotExist(err) {
		t.Errorf("socket left behind: %v", err)
	}
	if st := s.Status(); st.Up || s.Client() != nil {
		t.Errorf("status after stop: %+v", st)
	}
}

// A child an earlier server left running (it died without stopping it) is
// stopped, by its PID file's PID, before a new one starts.
func TestSupervisorStopsAnOrphanFromAnEarlierRun(t *testing.T) {
	dir := shortDir(t)
	model, sum := fakeModel(t, dir)
	state := filepath.Join(dir, "state")
	os.MkdirAll(filepath.Join(state, "embedder"), 0700)
	cfg := &Config{Binary: fakeBinary(t, dir, nil), Model: model, ModelSHA256: sum}
	first, err := NewSupervisor(cfg, state)
	if err != nil {
		t.Fatal(err)
	}
	orphan := exec.Command(cfg.Binary, first.args()...)
	orphan.Env = []string{"LLAMA_API_KEY=orphan"}
	if err := orphan.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { orphan.Wait(); close(exited) }()
	defer func() {
		select {
		case <-exited:
		default:
			orphan.Process.Kill()
		}
	}()
	os.WriteFile(first.pidFile(), []byte(fmt.Sprint(orphan.Process.Pid)), 0600)
	waitFor(t, "the orphan's socket", func() bool { _, err := os.Stat(first.socket); return err == nil })
	s, _ := supervisedWith(t, cfg, state)
	waitFor(t, "up", func() bool { return s.Status().Up })
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("the orphan still runs")
	}
	if s.PID() == orphan.Process.Pid {
		t.Error("the new child is the orphan")
	}
}

func TestSupervisorRefusesAModelWithAnotherHash(t *testing.T) {
	record := filepath.Join(shortDir(t), "record.json")
	s, _ := supervised(t, map[string]any{"record": record}, func(c *Config) { c.ModelSHA256 = strings.Repeat("0", 64) })
	waitFor(t, "refusal", func() bool { return s.Status().Refused })
	if st := s.Status(); st.Up || !strings.Contains(st.Message, "SHA-256") {
		t.Errorf("status: %+v", st)
	}
	if _, err := os.Stat(record); !os.IsNotExist(err) {
		t.Error("the binary ran with a model whose hash differs")
	}
}

func TestSupervisorRestartsACrashedChild(t *testing.T) {
	s, _ := supervised(t, map[string]any{"mode": "crash-after", "n": 1}, nil)
	waitFor(t, "up", func() bool { return s.Status().Up })
	first := s.PID()
	if _, err := s.Client().Embed(context.Background(), []string{"one"}); err != nil {
		t.Fatal(err)
	}
	s.Client().Embed(context.Background(), []string{"two"}) // crashes it
	waitFor(t, "a new child", func() bool { p := s.PID(); return p != 0 && p != first && s.Status().Up })
	if syscall.Kill(first, 0) == nil {
		t.Errorf("the crashed child %d still runs", first)
	}
}

func TestSupervisorRestartsAfterFailedHealthChecks(t *testing.T) {
	s, _ := supervised(t, map[string]any{"mode": "unhealthy", "n": 300}, nil)
	waitFor(t, "up", func() bool { return s.Status().Up })
	first := s.PID()
	waitFor(t, "a restart", func() bool { p := s.PID(); return p != 0 && p != first })
}

func TestSupervisorRefusesABuildWithoutUnixSockets(t *testing.T) {
	for _, m := range []string{"tcp", "exit"} {
		s, _ := supervised(t, map[string]any{"mode": m}, nil)
		waitFor(t, m+" down", func() bool { return strings.Contains(s.Status().Message, PinnedBuild) })
		if s.Status().Up {
			t.Errorf("%s: up", m)
		}
	}
}

func TestEmbedRefusesBadAnswers(t *testing.T) {
	for m, want := range map[string]string{"dims": "dimensions", "redirect": "redirect", "hang": "deadline"} {
		s, _ := supervised(t, map[string]any{"mode": m}, nil)
		waitFor(t, m+" up", func() bool { return s.Status().Up })
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		_, err := s.Client().Embed(ctx, []string{"x"})
		cancel()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", m, err)
		}
	}
}

func TestSocketPathMustFit(t *testing.T) {
	long := "/" + strings.Repeat("d", 90)
	if _, err := SocketPath(long); err == nil {
		t.Error("an over-long socket path was accepted")
	}
	dir := shortDir(t)
	model, sum := fakeModel(t, dir)
	if _, err := NewSupervisor(&Config{Binary: "/bin/false", Model: model, ModelSHA256: sum}, long); err == nil || err.Error() != "the embedder's socket path is 111 bytes, over the 103 a Unix socket allows; use a shorter state_dir" {
		t.Errorf("supervisor with a long state directory: %v", err)
	}
	if p, err := SocketPath("/var/lib/mandalore"); err != nil || len(p) > MaxSocketPath {
		t.Errorf("a short state directory: %q %v", p, err)
	}
}

func TestSupervisorRefusesAFileAtTheSocketPath(t *testing.T) {
	dir := shortDir(t)
	model, sum := fakeModel(t, dir)
	state := filepath.Join(dir, "state")
	os.MkdirAll(filepath.Join(state, "embedder"), 0700)
	os.WriteFile(filepath.Join(state, "embedder", "embed.sock"), []byte("not a socket"), 0600)
	s, err := NewSupervisor(&Config{Binary: fakeBinary(t, dir, nil), Model: model, ModelSHA256: sum}, state)
	if err != nil {
		t.Fatal(err)
	}
	s.Start()
	defer s.Stop()
	waitFor(t, "refusal", func() bool { return s.Status().Refused })
}

func TestConfigValidation(t *testing.T) {
	sum := strings.Repeat("a", 64)
	for name, c := range map[string]Config{
		"nothing":             {},
		"no hash":             {Binary: "/bin/x", Model: "/m.gguf"},
		"relative binary":     {Binary: "x", Model: "/m.gguf", ModelSHA256: sum},
		"bad hash":            {Binary: "/bin/x", Model: "/m.gguf", ModelSHA256: "ABC"},
		"both":                {Binary: "/bin/x", Model: "/m.gguf", ModelSHA256: sum, Endpoint: "http://127.0.0.1:8080", ModelVersion: "m"},
		"endpoint no version": {Endpoint: "http://127.0.0.1:8080"},
		"remote host":         {Endpoint: "http://192.0.2.10:8080", ModelVersion: "m"},
		"named remote host":   {Endpoint: "http://embed.example.com:8080", ModelVersion: "m"},
		"https":               {Endpoint: "https://127.0.0.1:8080", ModelVersion: "m"},
		"userinfo":            {Endpoint: "http://user:pw@127.0.0.1:8080", ModelVersion: "m"},
		"path":                {Endpoint: "http://127.0.0.1:8080/v1", ModelVersion: "m"},
		"no port":             {Endpoint: "http://127.0.0.1", ModelVersion: "m"},
		"relative socket":     {Endpoint: "unix://embed.sock", ModelVersion: "m"},
		"supervised version":  {Binary: "/bin/x", Model: "/m.gguf", ModelSHA256: sum, ModelVersion: "m"},
	} {
		if err := c.Validate(); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	for name, c := range map[string]Config{
		"supervised":    {Binary: "/bin/x", Model: "/models/Qwen3-Embedding-0.6B-Q8_0.gguf", ModelSHA256: sum},
		"ipv4 loopback": {Endpoint: "http://127.0.0.1:8080", ModelVersion: "qwen3-0.6b-q8_0@sha256:" + sum},
		"ipv6 loopback": {Endpoint: "http://[::1]:8080", ModelVersion: "m"},
		"localhost":     {Endpoint: "http://localhost:8080", ModelVersion: "m"},
		"unix socket":   {Endpoint: "unix:///run/embed.sock", ModelVersion: "m"},
	} {
		if err := c.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	c := Config{Binary: "/bin/x", Model: "/models/Qwen3-Embedding-0.6B-Q8_0.gguf", ModelSHA256: sum}
	if c.Version() != "Qwen3-Embedding-0.6B-Q8_0@sha256:"+sum {
		t.Errorf("version: %s", c.Version())
	}
}

// A name is resolved at every dial and must resolve to loopback only, so a
// hosts file that points "localhost" elsewhere is refused.
func TestEndpointNamesMustResolveToLoopback(t *testing.T) {
	lookup := func(addrs ...string) func(context.Context, string) ([]net.IPAddr, error) {
		return func(context.Context, string) ([]net.IPAddr, error) {
			var out []net.IPAddr
			for _, a := range addrs {
				out = append(out, net.IPAddr{IP: net.ParseIP(a)})
			}
			return out, nil
		}
	}
	if got, err := loopbackAddr(context.Background(), lookup("127.0.0.1"), "localhost", "8080"); err != nil || got != "127.0.0.1:8080" {
		t.Errorf("loopback: %q %v", got, err)
	}
	for _, addrs := range [][]string{{"192.0.2.7"}, {"127.0.0.1", "192.0.2.7"}, {}} {
		if _, err := loopbackAddr(context.Background(), lookup(addrs...), "localhost", "8080"); err == nil {
			t.Errorf("localhost resolving to %v was accepted", addrs)
		}
	}
	if _, err := loopbackAddr(context.Background(), lookup(), "192.0.2.7", "8080"); err == nil {
		t.Error("a non-loopback IP was accepted")
	}
}

// An endpoint is watched like a supervised child, but nothing is started.
func TestEndpointIsWatched(t *testing.T) {
	healthy := true
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if !healthy {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte(`{"status":"ok"}`))
	}))
	defer srv.Close()
	s, err := NewSupervisor(&Config{Endpoint: srv.URL, ModelVersion: "synthetic"}, shortDir(t))
	if err != nil {
		t.Fatal(err)
	}
	s.healthEvery, s.minBackoff, s.maxBackoff = 20*time.Millisecond, 20*time.Millisecond, 50*time.Millisecond
	s.Start()
	defer s.Stop()
	waitFor(t, "up", func() bool { return s.Status().Up })
	mu.Lock()
	healthy = false
	mu.Unlock()
	waitFor(t, "down", func() bool { return !s.Status().Up })
	if s.Client() != nil {
		t.Error("a client while down")
	}
}

// A unix:// endpoint must be a socket this user owns; anything else at the
// path is refused before any text is sent.
func TestUnixEndpointMustBeOurSocket(t *testing.T) {
	dir := shortDir(t)
	sock := filepath.Join(dir, "embed.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"status":"ok"}`)) }))
	c, err := EndpointClient("unix://" + sock)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Health(context.Background()); err != nil {
		t.Errorf("our own socket: %v", err)
	}
	file := filepath.Join(dir, "file.sock")
	os.WriteFile(file, nil, 0600)
	c, _ = EndpointClient("unix://" + file)
	if err := c.Health(context.Background()); err == nil || !strings.Contains(err.Error(), "isn't a socket") {
		t.Errorf("a file at the endpoint path: %v", err)
	}
}

func TestNoEmbedderIsKeywordOnly(t *testing.T) {
	s, err := NewSupervisor(nil, "")
	if err != nil {
		t.Fatal(err)
	}
	s.Start()
	s.Stop()
	if st := s.Status(); st.Configured || st.Up || st.Message != "not configured; keyword-only" || s.Client() != nil || s.Version() != "" {
		t.Errorf("status: %+v", st)
	}
}

func TestMatrixSearchesExactly(t *testing.T) {
	m := NewMatrix(Qwen3.Dimensions)
	vec := func(i int) []float32 {
		v := make([]float32, Qwen3.Dimensions)
		v[i] = 1
		return v
	}
	m.Set("a", "sha-a", "project:p", vec(0))
	m.Set("b", "sha-b", "project:p", vec(1))
	m.Set("c", "sha-c", "project:p", vec(2))
	q := make([]float32, Qwen3.Dimensions)
	q[1], q[2] = 0.8, 0.6
	if got := m.Search(q, 2, nil); len(got) != 2 || got[0].ItemID != "b" || got[1].ItemID != "c" || got[0].ContentSHA256 != "sha-b" {
		t.Errorf("search: %+v", got)
	}
	if got := m.Search(q, 3, func(s string) bool { return s == "project:other" }); len(got) != 0 {
		t.Errorf("a scope with no rows: %+v", got)
	}
	m.Set("d", "sha-d", "project:small", vec(3))
	if got := m.Search(q, 1, func(s string) bool { return s == "project:small" }); len(got) != 1 || got[0].ItemID != "d" {
		t.Errorf("the small scope's own row, though others score higher: %+v", got)
	}
	m.Remove("d")
	m.Remove("b")
	m.Set("c", "sha-c2", "project:p", vec(1))
	if got := m.Search(q, 3, nil); m.Len() != 2 || got[0].ItemID != "c" || got[0].ContentSHA256 != "sha-c2" || got[1].ItemID != "a" {
		t.Errorf("after remove and replace: %+v", got)
	}
}

// The socket's directory must be a private directory of this user's: a
// group- or world-readable one, or a link, is refused.
func TestSocketDirectoryMustBePrivate(t *testing.T) {
	base := shortDir(t)
	ok := filepath.Join(base, "ok")
	if err := privateDir(ok); err != nil {
		t.Fatalf("a new directory: %v", err)
	}
	if info, _ := os.Stat(ok); info.Mode().Perm() != 0700 {
		t.Errorf("created with %v", info.Mode().Perm())
	}
	open := filepath.Join(base, "open")
	os.Mkdir(open, 0700)
	os.Chmod(open, 0755)
	if err := privateDir(open); err == nil {
		t.Error("a 0755 directory was accepted")
	}
	link := filepath.Join(base, "link")
	os.Symlink(ok, link)
	if err := privateDir(link); err == nil {
		t.Error("a link was accepted")
	}
	file := filepath.Join(base, "file")
	os.WriteFile(file, nil, 0600)
	if err := privateDir(file); err == nil {
		t.Error("a file was accepted")
	}
}
