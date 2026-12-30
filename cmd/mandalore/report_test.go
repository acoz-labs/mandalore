package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"filippo.io/age"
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
	cmd.Env = append(os.Environ(), asProgram+"=1", "GORACE="+strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0"),
		"REPORT_BACKUP_IDENTITY="+backupKeys.identity, "REPORT_BACKUP_SIGNING="+backupKeys.sign)
	return cmd
}

// backupKeys are a synthetic backup's.
var backupKeys = func() (k struct{ identity, recipient, sign, verify string }) {
	id, err := age.GenerateX25519Identity()
	if err != nil {
		panic(err)
	}
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		panic(err)
	}
	k.identity, k.recipient = id.String(), id.Recipient().String()
	k.sign, k.verify = base64.StdEncoding.EncodeToString(priv.Seed()), base64.StdEncoding.EncodeToString(pub)
	return k
}()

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

// backup is the loopback one with a backup nothing was ever shipped to.
func (s scene) backup() string { return filepath.Join(s.dir, "backup.json") }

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
	if err := os.MkdirAll(filepath.Join(s.dir, "shipped"), 0700); err != nil {
		t.Fatal(err)
	}
	for path, extra := range map[string]map[string]any{
		s.backup(): {"auth": "loopback-trust", "local_scope": "read", "public_url": "http://" + address,
			"backup": map[string]any{"spool_dir": filepath.Join(s.dir, "spool"), "recipients": []string{backupKeys.recipient}, "verification_keys": []string{backupKeys.verify},
				"identity_env": "REPORT_BACKUP_IDENTITY", "signing_key_env": "REPORT_BACKUP_SIGNING",
				"destinations": []map[string]string{{"name": "local", "kind": "directory", "path": filepath.Join(s.dir, "shipped")}}}},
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
		if sig == syscall.SIGKILL {
			killServer(r.t, r.cmd)
			return
		}
		_ = r.cmd.Process.Signal(sig)
		_ = r.cmd.Wait()
	})
}

// killServer kills a server and, on macOS, the extractor's child it leaves
// (Linux kills that one itself). A left child goes on compiling PDFium, and
// writes it into the server's state folder after the test has removed that
// (#520). Stopped first, the server starts no other child, and a listed one's
// PID isn't reused.
func killServer(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	var children []int
	// An ended server's PID may be another process's by now, so no lookup then.
	if runtime.GOOS == "darwin" && cmd.Process.Signal(syscall.SIGSTOP) == nil {
		list, err := exec.Command("/bin/ps", "-axo", "pid=,ppid=").Output()
		if err != nil {
			t.Errorf("ps: %v", err)
		}
		for line := range strings.Lines(string(list)) {
			var pid, parent int
			if n, _ := fmt.Sscan(line, &pid, &parent); n == 2 && pid > 1 && parent == cmd.Process.Pid {
				_ = syscall.Kill(pid, syscall.SIGKILL)
				children = append(children, pid)
			}
		}
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	for _, pid := range children {
		for deadline := time.Now().Add(5 * time.Second); syscall.Kill(pid, 0) == nil && time.Now().Before(deadline); {
			time.Sleep(5 * time.Millisecond)
		}
	}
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

// recordID finds a saved record by its summary.
func (r *running) recordID(summary string) string {
	r.t.Helper()
	raw, _ := json.Marshal(r.call("search", map[string]any{"query": summary}).StructuredContent)
	id := regexp.MustCompile(`"record_id":"([^"]+)"`).FindSubmatch(raw)
	if id == nil {
		r.t.Fatalf("no record in %s", raw)
	}
	return string(id[1])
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
	record        string // a saved record
	local         bool   // the server made the signet's .local folder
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
	extra := r.register("Revoked last")
	r.end(syscall.SIGTERM)
	r = serveScene(t, l.config())
	for i := range 3 {
		r.save(fmt.Sprintf("Settled %d", i))
	}
	l.record = r.recordID("Settled 0")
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
	for _, client := range []string{l.revoked, extra} {
		if out := runProgram(t, "", "server", "clients", "revoke", "--config", l.oauth(), "--client", client); out.code != 0 {
			t.Fatal("revoke", out)
		}
	}
	r.end(syscall.SIGKILL)
	for db := range l.records() {
		if info, err := os.Stat(db + "-wal"); err != nil || info.Size() <= 32 {
			t.Fatalf("the killed server left no log beside %s: %v", filepath.Base(db), err)
		}
	}
	_, err := os.Lstat(l.signet() + ".local")
	l.local = err == nil
	return l
}

// copyTree copies a stopped server's folder. The socket a killed one left
// goes first, as a Go copy refuses it.
func copyTree(t *testing.T, from, to string) {
	t.Helper()
	if err := os.Remove(filepath.Join(from, "state", "live-check.sock")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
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
	opens func(s scene) []string // the databases it reports from
	path  bool                   // given only a path, it can't find the server's record
	fails bool                   // it opens the scene's signet but has nothing to report from it
	text  bool                   // it prints text, so a warning is on stderr only
}

func signetOnly(s scene) []string { return []string{s.signet()} }

// callReads are the catalog's reading operations on a signet, with input.
var callReads = map[string]string{
	"memory_recall": `{"query":"settled"}`, "memory_scopes": `{}`, "memory_prime": `{"scope":{"kind":"project","id":"garden"}}`, "memory_compile": `{"query":"settled"}`,
	"memory_history": `{"record_id":"RECORD"}`, "memory_journal": `{"limit":5}`, "memory_inspect": `{}`,
	"memory_withheld": `{}`, "memory_visibility_history": `{"record_id":"RECORD"}`,
}

func reportCommands() []reportCommand {
	configured := func(args ...string) func(scene, string) []string {
		return func(s scene, _ string) []string { return append(args, "--config", s.config()) }
	}
	out := []reportCommand{
		{name: "server status", opens: func(s scene) []string { return []string{s.signet(), s.upkeep()} }, args: configured("server", "status")},
		{name: "adopt list", opens: signetOnly, args: configured("adopt", "list")},
		{name: "upkeep changes", opens: signetOnly, args: configured("upkeep", "changes", "--since", "2020-01-01T00:00:00Z")},
		{name: "server clients list", opens: func(s scene) []string { return []string{s.server()} },
			args: func(s scene, _ string) []string { return []string{"server", "clients", "list", "--config", s.oauth()} }},
		{name: "server clients list as text", text: true, opens: func(s scene) []string { return []string{s.server()} },
			args: func(s scene, _ string) []string {
				return []string{"server", "clients", "list", "--config", s.oauth(), "--format", "text"}
			}},
		{name: "signet check", path: true, opens: signetOnly,
			args: func(s scene, _ string) []string { return []string{"signet", "check", s.signet()} }},
		{name: "signet export", path: true, opens: signetOnly,
			args: func(s scene, scratch string) []string {
				return []string{"signet", "export", s.signet(), "--out", filepath.Join(scratch, "archive.tar.zst")}
			}},
		// The scene's signet has no probes, wasn't migrated and has no backup,
		// and no model is configured, so these four fail after reading it.
		{name: "eval --signet", path: true, fails: true, opens: signetOnly,
			args: func(s scene, scratch string) []string {
				return []string{"eval", "--signet", s.signet(), "--out", filepath.Join(scratch, "eval")}
			}},
		{name: "eval replay", path: true, fails: true, opens: signetOnly,
			args: func(s scene, scratch string) []string {
				return []string{"eval", "replay", "--signet", s.signet(), "--embedder", os.DevNull, "--prompt-file", os.DevNull}
			}},
		{name: "migrate verify", path: true, fails: true, opens: signetOnly,
			args: func(s scene, _ string) []string { return []string{"migrate", "verify", s.dir} }},
		{name: "backup drill", fails: true, opens: signetOnly,
			args: func(s scene, _ string) []string {
				return []string{"backup", "drill", "--config", s.backup(), "--stream", "primary"}
			}},
	}
	for op, input := range callReads {
		out = append(out, reportCommand{name: "call " + op, stdin: input, opens: signetOnly, args: configured("call", op)})
	}
	return out
}

func (l *left) run(t *testing.T, c reportCommand, s scene) said {
	t.Helper()
	return runProgram(t, strings.ReplaceAll(c.stdin, "RECORD", l.record), c.args(s, t.TempDir())...)
}

const (
	warnUndecided  = "Can't tell whether the write-ahead log beside"
	warnCutEnd     = "can't be read. A crash in the middle of a save"
	warnDamagedLog = "is damaged, and what it holds from the damage on can't be read. This result lacks any saves from there on."
	refuseForeign  = "isn't its own, or one of them is damaged, so nothing was reported"
	refuseMoved    = "was replaced since the server last ran, and"
)

// What a command must say: a warning on stderr and in the JSON, a refusal,
// or nothing.
func (c reportCommand) check(t *testing.T, got said, warning string, refusals ...string) {
	t.Helper()
	if len(refusals) > 0 {
		refused := false
		for _, r := range refusals {
			refused = refused || strings.Contains(got.stdout, r)
		}
		if !refused || got.code == 0 || got.stderr != "" {
			t.Errorf("exit %d, %s / %s; want a refusal saying one of %q", got.code, got.stdout, got.stderr, refusals)
		}
		return
	}
	if (got.code == 0) == c.fails {
		t.Errorf("exit %d: %s", got.code, got.stdout)
	}
	if warning == "" {
		if got.stderr != "" || strings.Contains(got.stdout, `"warnings"`) {
			t.Errorf("a needless warning: %s / %s", got.stdout, got.stderr)
		}
		return
	}
	if !strings.HasPrefix(got.stderr, "warning: ") || !strings.Contains(got.stderr, warning) {
		t.Errorf("stderr %q, want a warning saying %q", got.stderr, warning)
	}
	if !c.text && (len(got.out.Warnings) != 1 || !strings.Contains(got.out.Warnings[0], warning)) {
		t.Errorf("JSON warnings %q, want one saying %q", got.out.Warnings, warning)
	}
}

// besides are the files a leftover -wal can lie beside, and what a command
// must say of each: silent is what a command that finds the record says.
var besides = []struct {
	name             string
	place            func(t *testing.T, l *left, s scene, db string)
	warning, refusal string // with the record
	bare             string // a path-only command's warning; "" when it refuses too
	either           bool   // a path-only command may warn or refuse
}{
	{name: "its own file", place: func(*testing.T, *left, scene, string) {}, bare: warnUndecided},
	{name: "its own file, no record", warning: warnUndecided, bare: warnUndecided,
		place: func(t *testing.T, _ *left, s scene, db string) {
			if err := os.Remove(s.records()[db]); err != nil {
				t.Fatal(err)
			}
		}},
	{name: "its own file, a cut end", warning: warnCutEnd, bare: warnCutEnd,
		place: func(t *testing.T, _ *left, _ scene, db string) { cutEnd(t, db) }},
	{name: "its own file, a damaged log", warning: warnDamagedLog, bare: warnDamagedLog,
		place: func(t *testing.T, _ *left, _ scene, db string) { spoilLog(t, db, 20) }},
	{name: "an identical copy, a damaged log", refusal: refuseMoved, bare: warnDamagedLog,
		place: func(t *testing.T, _ *left, _ scene, db string) { put(t, db, db); spoilLog(t, db, 20) }},
	{name: "an unrelated file, a damaged log", refusal: refuseForeign,
		place: func(t *testing.T, l *left, s scene, db string) {
			put(t, l.other.like(s, db), db)
			spoilLog(t, db, len(mustRead(t, db+"-wal"))-4096-24+8) // its last page's header
		}},
	{name: "an unrelated file", refusal: refuseForeign,
		place: func(t *testing.T, l *left, s scene, db string) { put(t, l.other.like(s, db), db) }},
	{name: "an older copy", refusal: refuseForeign, either: true,
		place: func(t *testing.T, l *left, s scene, db string) { put(t, l.older.like(s, db), db) }},
	{name: "an identical copy", refusal: refuseMoved, bare: warnUndecided,
		place: func(t *testing.T, _ *left, _ scene, db string) { put(t, db, db) }},
	{name: "an empty file", refusal: refuseForeign,
		place: func(t *testing.T, _ *left, _ scene, db string) { put(t, os.DevNull, db) }},
}

// like is this scene's copy of another scene's database.
func (s scene) like(o scene, db string) string {
	rel, _ := filepath.Rel(o.dir, db)
	return filepath.Join(s.dir, rel)
}

// spoilLog changes one bit of a -wal. In its header, SQLite then reads none
// of it.
func spoilLog(t *testing.T, db string, at int) {
	t.Helper()
	raw := mustRead(t, db+"-wal")
	raw[at] ^= 1
	if err := os.WriteFile(db+"-wal", raw, 0600); err != nil {
		t.Fatal(err)
	}
}

// cutEnd leaves a -wal as a crash in the middle of its last save does.
func cutEnd(t *testing.T, db string) {
	t.Helper()
	info, err := os.Stat(db + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(db+"-wal", info.Size()-100); err != nil {
		t.Fatal(err)
	}
}

// Every command that only reports leaves the database file, and a -wal with
// content, byte for byte as they were, whichever file the log lies beside,
// and says what it can't be sure of.
func TestReportsLeaveTheFilesAlone(t *testing.T) {
	l := crashed(t)
	slots := make(chan struct{}, 6)
	for _, c := range reportCommands() {
		for i := range c.opens(l.scene) {
			for _, b := range besides {
				for _, shm := range []bool{true, false} {
					name := fmt.Sprintf("%s/%s beside %s, shm %v", c.name, filepath.Base(c.opens(l.scene)[i]), b.name, shm)
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						slots <- struct{}{}
						defer func() { <-slots }()
						s := l.again(t)
						db := c.opens(s)[i]
						b.place(t, l, s, db)
						if !shm {
							for db := range s.records() {
								os.Remove(db + "-shm")
							}
						}
						before := bytesOf(t, s)
						got := l.run(t, c, s)
						for name, was := range before {
							if c.name == "backup drill" && strings.HasPrefix(name, "upkeep.db") {
								continue // the drill records its result there
							}
							if now := bytesOf(t, s)[name]; now != was {
								t.Errorf("%s changed: %d bytes, now %d (exit %d: %.300s)", name, len(was), len(now), got.code, got.stdout)
							}
						}
						if _, err := os.Lstat(s.signet() + ".local"); err == nil && !l.local {
							t.Error("a .local folder appeared")
						}
						switch {
						case !c.path && b.refusal != "", c.path && b.bare == "" && !b.either:
							// Without content that fits, the record's word and the
							// check's can both be the reason.
							c.check(t, got, "", refuseForeign, refuseMoved)
							if b.refusal == refuseMoved && !strings.Contains(got.stdout, refuseMoved) {
								t.Errorf("%s, want %q", got.stdout, refuseMoved)
							}
						case c.path && b.either:
							if !strings.Contains(got.stdout+got.stderr, warnUndecided) && !strings.Contains(got.stdout, refuseForeign) {
								t.Errorf("an older copy passes in silence: %s", got.stdout)
							}
						case c.path:
							c.check(t, got, b.bare)
						default:
							c.check(t, got, b.warning)
						}
					})
				}
			}
		}
	}
}
