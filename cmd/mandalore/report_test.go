package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
)

// The commands that only report, run as the installed program is: a process
// of its own beside what a killed server left (#514).

// asProgram makes the test binary run main with its arguments, so `serve` is
// its first argument, as it is the real server's.
const asProgram = "MANDALORE_TEST_AS_PROGRAM"

func program(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, os.Args[0], args...)
	cmd.Env = append(os.Environ(), asProgram+"=1", "GORACE="+strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0"))
	return cmd
}

// said is what one run of the program printed.
type said struct {
	out    api.Envelope
	code   int
	stdout string
	stderr string
}

func (s said) message() string {
	if s.out.Error == nil {
		return ""
	}
	return s.out.Error.Message
}

func runProgram(t *testing.T, stdin string, args ...string) said {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := program(ctx, args...)
	cmd.Stdin = strings.NewReader(stdin)
	var out, errout bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errout
	err := cmd.Run()
	if cmd.ProcessState == nil {
		t.Fatalf("%v: %v", args, err)
	}
	s := said{code: cmd.ProcessState.ExitCode(), stdout: out.String(), stderr: errout.String()}
	if json.Unmarshal(out.Bytes(), &s.out) != nil && !strings.Contains(strings.Join(args, " "), "--format text") {
		t.Fatalf("%v: exit %d, not JSON: %s / %s", args, s.code, s.stdout, s.stderr)
	}
	return s
}

// scene is one server's folder: a signet, its state and its configurations.
type scene struct{ dir string }

func (s scene) signet() string { return filepath.Join(s.dir, "signets", "primary", "signet.db") }
func (s scene) server() string { return filepath.Join(s.dir, "state", "server.db") }
func (s scene) upkeep() string { return filepath.Join(s.dir, "state", "upkeep.db") }

// config is the loopback server's configuration; oauth the same one with
// OAuth, which the client commands need.
func (s scene) config() string { return filepath.Join(s.dir, "config.json") }
func (s scene) oauth() string  { return filepath.Join(s.dir, "oauth.json") }

func (s scene) records() map[string]string {
	state := filepath.Join(s.dir, "state")
	return map[string]string{
		s.signet(): filepath.Join(state, "leftover-signet-primary.json"),
		s.server(): filepath.Join(state, "leftover-server.json"),
		s.upkeep(): filepath.Join(state, "leftover-upkeep.json"),
	}
}

func (s scene) write(t *testing.T, address, signetID string) {
	t.Helper()
	for path, extra := range map[string]map[string]any{
		s.config(): {"auth": "loopback-trust", "local_scope": "read-write", "public_url": "http://" + address},
		s.oauth():  {"auth": "oauth", "public_url": "http://localhost:" + address[strings.LastIndex(address, ":")+1:]},
	} {
		c := map[string]any{"listen": address, "state_dir": filepath.Join(s.dir, "state"), "owner": map[string]string{"name": "Example"},
			"signets": []map[string]string{{"slug": "primary", "database": s.signet(), "signet_id": signetID}}}
		for k, v := range extra {
			c[k] = v
		}
		raw, _ := json.Marshal(c)
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

// running is a started server, in its own process.
type running struct {
	t       *testing.T
	cmd     *exec.Cmd
	address string
	logs    *bytes.Buffer
	session *sdk.ClientSession
	saves   int
	once    sync.Once
}

func freeAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func serveScene(t *testing.T, config string) *running {
	t.Helper()
	var c struct{ Listen string }
	raw, err := os.ReadFile(config)
	if err != nil || json.Unmarshal(raw, &c) != nil {
		t.Fatal("configuration", err)
	}
	r := &running{t: t, cmd: program(context.Background(), "serve", "--config", config), address: c.Listen, logs: &bytes.Buffer{}}
	r.cmd.Stdout, r.cmd.Stderr = r.logs, r.logs
	if err := r.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.end(syscall.SIGKILL) })
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if resp, err := http.Get("http://" + r.address + "/healthz"); err == nil {
			resp.Body.Close()
			return r
		}
		if time.Now().After(deadline) {
			r.end(syscall.SIGKILL)
			t.Fatalf("the server doesn't answer: %s", r.logs)
		}
	}
}

// end stops exactly this process.
func (r *running) end(sig syscall.Signal) {
	r.once.Do(func() {
		if r.session != nil {
			_ = r.session.Close()
		}
		_ = r.cmd.Process.Signal(sig)
		_ = r.cmd.Wait()
	})
}

func (r *running) call(tool string, args any) *sdk.CallToolResult {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if r.session == nil {
		var err error
		r.session, err = sdk.NewClient(&sdk.Implementation{Name: "report-test", Version: "1"}, nil).Connect(context.Background(),
			&sdk.StreamableClientTransport{Endpoint: "http://" + r.address + "/mcp", MaxRetries: -1, DisableStandaloneSSE: true}, nil)
		if err != nil {
			r.t.Fatal(err)
		}
	}
	out, err := r.session.CallTool(ctx, &sdk.CallToolParams{Name: tool, Arguments: args})
	if err != nil || out.IsError {
		raw, _ := json.Marshal(out)
		r.t.Fatalf("%s: %v %s", tool, err, raw)
	}
	return out
}

func (r *running) save(summary string) {
	r.t.Helper()
	r.saves++
	r.call("memory_save", map[string]any{"request_id": fmt.Sprintf("report-save-%s-%06d", strings.ReplaceAll(summary, " ", "-"), r.saves),
		"record": map[string]any{"kind": "fact", "summary": summary, "body": "Synthetic body", "basis": "user-direction", "reason": "Synthetic test"}})
}

// register adds an OAuth client over HTTP and returns its ID.
func (r *running) register(name string) string {
	r.t.Helper()
	body, _ := json.Marshal(map[string]any{"client_name": name, "redirect_uris": []string{"http://127.0.0.1:9/callback"}, "token_endpoint_auth_method": "none",
		"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"}})
	post := func(method, path string, body io.Reader, v any) {
		req, _ := http.NewRequest(method, "http://"+r.address+path, body)
		req.Host = "localhost:" + r.address[strings.LastIndex(r.address, ":")+1:]
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			r.t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode/100 != 2 || json.Unmarshal(raw, v) != nil {
			r.t.Fatalf("%s: %d %s", path, resp.StatusCode, raw)
		}
	}
	var meta struct {
		Endpoint string `json:"registration_endpoint"`
	}
	post("GET", "/.well-known/oauth-authorization-server", nil, &meta)
	var client struct {
		ID string `json:"client_id"`
	}
	post("POST", "/"+strings.SplitN(meta.Endpoint, "/", 4)[3], bytes.NewReader(body), &client)
	return client.ID
}

// left is what one killed server left: three saves and two clients in the
// files, two later saves and one client's removal only in the logs.
type left struct {
	scene
	signetID      string
	kept, revoked string // clients
	// Copies of the files as they were before the last run, and of another
	// server's.
	older, other scene
}

// crashed makes a new scene: a server that was killed with saves in its logs.
func crashed(t *testing.T) *left {
	t.Helper()
	base := t.TempDir()
	build := func(name string) (scene, string) {
		s := scene{filepath.Join(base, name)}
		if err := os.MkdirAll(filepath.Dir(s.signet()), 0700); err != nil {
			t.Fatal(err)
		}
		made := runProgram(t, "", "signet", "create", "--to", s.signet(), "--name", "Example", "--device-label", "Example server")
		id := made.out.Result.(map[string]any)["signet_id"].(string)
		s.write(t, freeAddress(t), id)
		return s, id
	}
	l := &left{}
	l.other, _ = build("other")
	r := serveScene(t, l.other.oauth())
	r.register("Another server's")
	r.end(syscall.SIGTERM)
	l.scene, l.signetID = build("own")
	r = serveScene(t, l.oauth())
	l.kept, l.revoked = r.register("Kept"), r.register("Revoked")
	r.end(syscall.SIGTERM)
	r = serveScene(t, l.config())
	for i := range 3 {
		r.save(fmt.Sprintf("Settled %d", i))
	}
	r.end(syscall.SIGTERM)
	l.older = scene{filepath.Join(base, "older")}
	copyTree(t, l.dir, l.older.dir)
	r = serveScene(t, l.config())
	r.save("Settled later")
	r.end(syscall.SIGTERM)
	r = serveScene(t, l.config())
	for i := range 2 {
		r.save(fmt.Sprintf("Only in the log %d", i))
	}
	if out := runProgram(t, "", "server", "clients", "revoke", "--config", l.oauth(), "--client", l.revoked); out.code != 0 {
		t.Fatal("revoke", out)
	}
	r.end(syscall.SIGKILL)
	for db := range l.records() {
		if info, err := os.Stat(db + "-wal"); err != nil || info.Size() <= 32 {
			t.Fatalf("the killed server left no log beside %s: %v", filepath.Base(db), err)
		}
	}
	return l
}

func copyTree(t *testing.T, from, to string) {
	t.Helper()
	if err := os.CopyFS(to, os.DirFS(from)); err != nil {
		t.Fatal(err)
	}
}

func copyOver(t *testing.T, from, to string) {
	t.Helper()
	raw, err := os.ReadFile(from)
	if err == nil {
		err = os.WriteFile(to, raw, 0600)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// again is a copy of the scene in its own folder, whose records name its own
// files, as the server's would.
func (l *left) again(t *testing.T) scene {
	t.Helper()
	s := scene{filepath.Join(t.TempDir(), "own")}
	copyTree(t, l.dir, s.dir)
	s.write(t, freeAddress(t), l.signetID)
	for db, record := range s.records() {
		if err := sqlstore.NewLeftover(db, record, time.Now()).Armed(); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// put replaces a database file as mv does: a new file at its path, the log
// left beside it.
func put(t *testing.T, content, db string) {
	t.Helper()
	copyOver(t, content, db+".new")
	if err := os.Rename(db+".new", db); err != nil {
		t.Fatal(err)
	}
}

// logContent is a -wal's bytes; an absent one and one with no content count
// as the same.
func logContent(t *testing.T, db string) string {
	t.Helper()
	raw, err := os.ReadFile(db + "-wal")
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if len(raw) <= 32 {
		return ""
	}
	return string(raw)
}

func bytesOf(t *testing.T, s scene) map[string]string {
	t.Helper()
	out := map[string]string{}
	for db := range s.records() {
		raw, err := os.ReadFile(db)
		if err != nil {
			t.Fatal(err)
		}
		out[filepath.Base(db)] = string(raw)
		out[filepath.Base(db)+"-wal"] = logContent(t, db)
	}
	return out
}

// reportCommand is one command that only reports.
type reportCommand struct {
	name  string
	args  func(s scene, scratch string) []string
	stdin string
	opens func(s scene) []string // the databases it opens
}

func signetOnly(s scene) []string { return []string{s.signet()} }

// callReads are the catalog's reading operations on a signet, with input.
var callReads = map[string]string{
	"memory_recall": `{"query":"settled"}`, "memory_scopes": `{}`, "memory_prime": `{}`, "memory_compile": `{"query":"settled"}`,
	"memory_history": `{"record_id":"RECORD"}`, "memory_journal": `{}`, "memory_inspect": `{"record_id":"RECORD"}`,
	"memory_withheld": `{}`, "memory_visibility_history": `{"record_id":"RECORD"}`,
}

func reportCommands() []reportCommand {
	out := []reportCommand{
		{name: "server status", opens: func(s scene) []string { return []string{s.signet(), s.upkeep()} },
			args: func(s scene, _ string) []string { return []string{"server", "status", "--config", s.config()} }},
		{name: "adopt list", opens: signetOnly,
			args: func(s scene, _ string) []string { return []string{"adopt", "list", "--config", s.config()} }},
		{name: "upkeep changes", opens: signetOnly,
			args: func(s scene, _ string) []string {
				return []string{"upkeep", "changes", "--config", s.config(), "--since", "2020-01-01T00:00:00Z"}
			}},
		{name: "server clients list", opens: func(s scene) []string { return []string{s.server()} },
			args: func(s scene, _ string) []string { return []string{"server", "clients", "list", "--config", s.oauth()} }},
		{name: "server clients list as text", opens: func(s scene) []string { return []string{s.server()} },
			args: func(s scene, _ string) []string {
				return []string{"server", "clients", "list", "--config", s.oauth(), "--format", "text"}
			}},
		{name: "signet check", opens: signetOnly,
			args: func(s scene, _ string) []string { return []string{"signet", "check", s.signet()} }},
		{name: "signet export", opens: signetOnly,
			args: func(s scene, scratch string) []string {
				return []string{"signet", "export", s.signet(), "--out", filepath.Join(scratch, "archive.tar.zst")}
			}},
		{name: "eval --signet", opens: signetOnly,
			args: func(s scene, scratch string) []string {
				return []string{"eval", "--signet", s.signet(), "--out", filepath.Join(scratch, "eval")}
			}},
		{name: "migrate verify", opens: signetOnly,
			args: func(s scene, _ string) []string { return []string{"migrate", "verify", s.dir} }},
	}
	for op, input := range callReads {
		out = append(out, reportCommand{name: "call " + op, stdin: input, opens: signetOnly,
			args: func(s scene, _ string) []string { return []string{"call", op, "--config", s.config()} }})
	}
	return out
}

// Every command that only reports leaves the database file, and a -wal with
// content, byte for byte as they were, whichever file the log lies beside.
func TestReportsLeaveTheFilesAlone(t *testing.T) {
	l := crashed(t)
	files := map[string]func(t *testing.T, s scene, db string){
		"its own file": func(*testing.T, scene, string) {},
		"an unrelated file": func(t *testing.T, s scene, db string) {
			rel, _ := filepath.Rel(s.dir, db)
			put(t, filepath.Join(l.other.dir, rel), db)
		},
		"an older copy": func(t *testing.T, s scene, db string) {
			rel, _ := filepath.Rel(s.dir, db)
			put(t, filepath.Join(l.older.dir, rel), db)
		},
		"an empty file": func(t *testing.T, s scene, db string) {
			put(t, os.DevNull, db)
		},
	}
	slots := make(chan struct{}, 6)
	for _, c := range reportCommands() {
		for i := range c.opens(l.scene) {
			for file, place := range files {
				for _, shm := range []bool{true, false} {
					name := fmt.Sprintf("%s/%s beside %s, shm %v", c.name, filepath.Base(c.opens(l.scene)[i]), file, shm)
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						slots <- struct{}{}
						defer func() { <-slots }()
						s := l.again(t)
						db := c.opens(s)[i]
						place(t, s, db)
						if !shm {
							for db := range s.records() {
								os.Remove(db + "-shm")
							}
						}
						before := bytesOf(t, s)
						got := runProgram(t, c.stdin, c.args(s, t.TempDir())...)
						for name, was := range before {
							if now := bytesOf(t, s)[name]; now != was {
								t.Errorf("%s changed: %d bytes, now %d (exit %d: %.300s)", name, len(was), len(now), got.code, got.stdout)
							}
						}
					})
				}
			}
		}
	}
}
