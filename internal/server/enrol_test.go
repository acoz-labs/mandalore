package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/sqlstore/locktest"
	"github.com/acoz-labs/mandalore/internal/testfixture"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// Recording a client's device: putting back one that an older signet.db
// lacks (#511), and what a write says when it can't be recorded (#404).

// devicesIn is the running signet's devices, by ID.
func devicesIn(t *testing.T, g *signet) map[string]string {
	t.Helper()
	return readDevices(t, signetStore(t, g).DB().Reader())
}

func readDevices(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	r, err := db.Query("SELECT device_id, label, coalesce(enrolled_at, 0) FROM devices")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	out := map[string]string{}
	for r.Next() {
		var id, label string
		var at int64
		if err := r.Scan(&id, &label, &at); err != nil {
			t.Fatal(err)
		}
		out[id] = fmt.Sprintf("%s|%d", label, at)
	}
	if r.Err() != nil {
		t.Fatal(r.Err())
	}
	return out
}

// devicesInCopy is devicesIn for a stopped signet.db, read from a copy.
func devicesInCopy(t *testing.T, path string) map[string]string {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: copied(t, path, "")}).EscapedPath())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	return readDevices(t, db)
}

func labelOf(device string) string { label, _, _ := strings.Cut(device, "|"); return label }

// registered is the running server's registry for signet a, by device key.
func registered(t *testing.T, s *Server) map[string]string {
	t.Helper()
	r, err := s.state.DB.Reader.Query("SELECT device_key, device_id FROM client_devices WHERE signet_slug = 'a'")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	out := map[string]string{}
	for r.Next() {
		var key, id string
		if err := r.Scan(&key, &id); err != nil {
			t.Fatal(err)
		}
		out[key] = id
	}
	return out
}

// register puts a device ID in server.db for a client of signet a, while no
// server runs.
func register(t *testing.T, c Config, key, device string) {
	t.Helper()
	st, err := openServerDB(c)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.DB.Writer.Exec("INSERT INTO client_devices (signet_slug, device_key, device_id) VALUES ('a', ?, ?)", key, device); err != nil {
		t.Fatal(err)
	}
}

func today() string { return time.Now().UTC().Format("2006-01-02") }

// writerOf is the device that made a saved revision.
func writerOf(t *testing.T, g *signet, revision string) string {
	t.Helper()
	var id string
	if err := signetStore(t, g).DB().Reader().QueryRow("SELECT w.device_id FROM revisions r JOIN writes w USING (write_id) WHERE r.revision_id = ?", revision).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// callAs calls a tool as c, past the HTTP side, and returns the envelope's text.
func callAs(g *signet, c Client, name string, args any) string {
	raw, _ := json.Marshal(args)
	return textOf(g.call(context.Background(), c, name, raw))
}

var (
	enrolAgent = Client{ID: "c1", Kind: "claude-code", Scope: ScopeReadWrite}
	enrolDroid = Client{ID: "d1", Kind: "droid-harness", Scope: ScopeReadWrite, Role: RoleDroid}
)

// enrolling is a server that can be stopped, its signet.db swapped, and
// started again, with one client that saves over MCP.
type enrolling struct {
	db     string
	older  []byte // signet.db from before the client's enrolment
	server func() *Server
	stop   func()
	start  func()
	// approve makes the client known, where that isn't its first save.
	approve func()
	session func() *sdk.ClientSession
	names   []string // what the device's label must name
}

// startStop serves e's configuration with servers that stop whole, their
// loops too, so a stopped signet.db is one file.
func startStop(t *testing.T, e *oauthEnv, handler *atomic.Value) (func(), func()) {
	stop := func() { e.server.Close() } // the one the environment started
	start := func() {
		t.Helper()
		s, err := newServer(e.config, io.Discard, fastTiming)
		if err != nil {
			t.Fatal(err)
		}
		if s.oauth != nil {
			s.oauth.now, s.oauth.store.now, s.oauth.documents.now = e.clock.now, e.clock.now, e.clock.now
		}
		ctx, cancel := context.WithCancel(context.Background())
		s.Start(ctx)
		stop = func() { cancel(); s.wait(); s.Close() }
		t.Cleanup(stop)
		e.server = s
		handler.Store(s.Handler())
	}
	stop()
	start()
	return start, func() { stop() }
}

func localClient(t *testing.T) *enrolling {
	c := loopbackConfig(t, testfixture.NewServerSignet(t, "alpha"))
	older, err := os.ReadFile(c.Signets[0].Database)
	must(t, err)
	l := startLoopback(t, c)
	start, stop := startStop(t, l.oauthEnv, &l.handler)
	return &enrolling{db: c.Signets[0].Database, older: older, server: func() *Server { return l.server }, stop: stop, start: start,
		approve: func() {}, names: []string{"local (local), "},
		session: func() *sdk.ClientSession {
			t.Helper()
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			t.Cleanup(cancel)
			s, err := sdk.NewClient(&sdk.Implementation{Name: "synthetic-client", Version: "1"}, nil).Connect(ctx,
				&sdk.StreamableClientTransport{Endpoint: localURL + "/mcp", HTTPClient: l.client, MaxRetries: -1, DisableStandaloneSSE: true}, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			return s
		}}
}

func oauthApproved(t *testing.T, document bool) (*enrolling, *oauthEnv, func() string) {
	c := oauthConfig(t, testfixture.NewServerSignet(t, "alpha"))
	older, err := os.ReadFile(c.Signets[0].Database)
	must(t, err)
	e := startOAuthConfig(t, c)
	start, stop := startStop(t, e, &e.handler)
	e.enrollOwner(t)
	token := ""
	en := &enrolling{db: c.Signets[0].Database, older: older, server: func() *Server { return e.server }, stop: stop, start: start,
		names:   []string{"Synthetic Chat (claude.ai), "},
		session: func() *sdk.ClientSession { t.Helper(); return e.bearer(t, "/mcp", token) }}
	en.approve = func() {
		t.Helper()
		redirect := "https://claude.ai/api/mcp/auth_callback"
		var client string
		if document {
			redirect, client = "http://127.0.0.1:7/callback", serveDocument(t, e)
			en.names = []string{"Synthetic Code installation inst-", " (127.0.0.1), "}
		} else {
			client = e.registerClient(t, "Synthetic Chat", redirect)
		}
		token = e.tokens(t, client, redirect, "/mcp", "", ScopeReadWrite)["access_token"].(string)
	}
	return en, e, func() string { return token }
}

// Criteria 1 and 4: with an older signet.db from before a client's
// enrolment put back, the client's next save works, as the same device,
// recorded once however many restarts and saves follow.
func TestUnenrolledAfterAnOlderCopy(t *testing.T) {
	for name, build := range map[string]func(*testing.T) *enrolling{
		"local":           localClient,
		"oauth":           func(t *testing.T) *enrolling { e, _, _ := oauthApproved(t, false); return e },
		"oauth, document": func(t *testing.T) *enrolling { e, _, _ := oauthApproved(t, true); return e },
	} {
		t.Run(name, func(t *testing.T) {
			e := build(t)
			g := func() *signet { return e.server().signets["/mcp"] }
			e.approve()
			args := rememberArgs("enrol-older-request-01", "Saved before the restore")
			first := receipt(t, mustText(t, e.session(), args))
			device := writerOf(t, g(), first.ID)
			had := devicesIn(t, g())
			if label := labelOf(had[device]); !strings.HasSuffix(label, "), approved "+today()) {
				t.Fatalf("the first label: %q", label)
			}
			registry := registered(t, e.server())
			e.stop()
			noWAL(t, e.db, "a stop")
			newer, err := os.ReadFile(e.db)
			must(t, err)

			must(t, os.WriteFile(e.db, e.older, 0600))
			e.start()
			before := devicesIn(t, g())
			if _, ok := before[device]; ok || len(before) != len(had)-1 {
				t.Fatalf("the older copy holds %v, or the start added a device", before)
			}
			saved := receipt(t, mustText(t, e.session(), rememberArgs("enrol-older-request-02", "Saved after the restore")))
			if got := writerOf(t, g(), saved.ID); got != device {
				t.Errorf("saved as device %s, want %s", got, device)
			}
			after := devicesIn(t, g())
			label := labelOf(after[device])
			for _, want := range append(e.names, "), device record added "+today()) {
				if !strings.Contains(label, want) {
					t.Errorf("the label %q lacks %q", label, want)
				}
			}
			for i := range 3 {
				e.stop()
				e.start()
				receipt(t, mustText(t, e.session(), rememberArgs(fmt.Sprintf("enrol-older-request-1%d", i), "Saved after a restart")))
			}
			if got := devicesIn(t, g()); fmt.Sprint(got) != fmt.Sprint(after) || len(got) != len(before)+1 {
				t.Errorf("devices after three restarts: %v, want %v", got, after)
			}
			if got := registered(t, e.server()); fmt.Sprint(got) != fmt.Sprint(registry) {
				t.Errorf("server.db's registry changed: %v, want %v", got, registry)
			}
			for id, was := range before {
				if after[id] != was {
					t.Errorf("device %s changed: %q, was %q", id, after[id], was)
				}
			}

			// The newer file back: the device is there, as it was.
			e.stop()
			must(t, os.WriteFile(e.db, newer, 0600))
			e.start()
			if again := receipt(t, mustText(t, e.session(), args)); again.ID != first.ID {
				t.Errorf("the first save's request gave %s, want its receipt %s", again.ID, first.ID)
			}
			receipt(t, mustText(t, e.session(), rememberArgs("enrol-older-request-20", "Saved on the newer file")))
			if got := devicesIn(t, g()); fmt.Sprint(got) != fmt.Sprint(had) {
				t.Errorf("devices with the newer file back: %v, want %v", got, had)
			}
		})
	}
}

// Criterion 2: only the enrolment is lost. The start adds nothing and gives
// #502's notice; the save works. A retried request from before keeps its
// receipt, as the digest names the device.
func TestUnenrolledAfterOnlyTheEnrolmentWasLost(t *testing.T) {
	r := newLastRig(t, false)
	r.start()
	r.save(2)
	r.stop()
	putBack := r.aside()
	r.start()
	other := Client{ID: "approved", Name: "Synthetic client", Kind: "claude-code", Scope: ScopeReadWrite}
	if err := r.s.signets["/mcp"].enroll(other); err != nil {
		t.Fatal(err)
	}
	device := registered(t, r.s)["approved"]
	r.stop()
	putBack()
	before := writesIn(t, r.db, false)
	r.start()
	if r.notice() == "" {
		t.Error("no notice of the lost enrolment")
	}
	if got := r.live("a"); !slices.Equal(got, before) {
		t.Errorf("the start wrote to the signet: %v, want %v", got, before)
	}
	g := r.s.signets["/mcp"]
	saved := receipt(t, callAs(g, other, "memory_save", rememberArgs("enrol-lost-request-001", "Saved after the loss")))
	if got := writerOf(t, g, saved.ID); got != device {
		t.Errorf("saved as device %s, want %s", got, device)
	}
}

// Approving a client again also puts its device back.
func TestUnenrolledAtAnotherApproval(t *testing.T) {
	c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
	register(t, c, "c1", "device-lost")
	s, _ := servedUnstarted(t, c)
	g := s.signets["/mcp"]
	if err := g.enroll(enrolAgent); err != nil {
		t.Fatal(err)
	}
	if label := labelOf(devicesIn(t, g)["device-lost"]); label != "c1 (claude-code), device record added "+today() {
		t.Errorf("label %q", label)
	}
}

// A device put back is a write of its own, so the backup is told of it even
// when the save after it is refused.
func TestUnenrolledDeviceIsBackedUpWhenTheSaveFails(t *testing.T) {
	c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
	c.Backup = backupConfig(t, t.TempDir())
	register(t, c, "c1", "device-lost")
	s, _ := servedUnstarted(t, c)
	g := s.signets["/mcp"]
	refused := func(id string) (nudged bool) {
		t.Helper()
		args := rememberArgs(id, "Synthetic")
		args["record"].(map[string]any)["record_id"] = "record-none"
		args["record"].(map[string]any)["supersedes"] = []string{"revision-none"}
		if ok, _, code := envelope(t, callAs(g, enrolAgent, "memory_save", args)); ok || code == "client.unenrolled" {
			t.Fatalf("the save: %v %s", ok, code)
		}
		select {
		case <-g.kick:
			return true
		default:
			return false
		}
	}
	if !refused("enrol-nudge-request-01") {
		t.Error("the device was put back and the backup not told")
	}
	if _, ok := devicesIn(t, g)["device-lost"]; !ok {
		t.Error("the device wasn't put back")
	}
	if refused("enrol-nudge-request-02") {
		t.Error("a refused save alone told the backup")
	}
}

// Criterion 3: access is server.db's alone, whichever signet.db is in place.
func TestUnenrolledWidensNoAccess(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, e *oauthEnv, client, installation string)
		status int
	}{
		{"client revoked", func(t *testing.T, e *oauthEnv, client, _ string) {
			_, err := RevokeClient(e.config, client)
			must(t, err)
		}, 401},
		{"installation revoked", func(t *testing.T, e *oauthEnv, _, installation string) {
			_, err := RevokeInstallation(e.config, installation)
			must(t, err)
		}, 401},
		{"token expired", func(t *testing.T, e *oauthEnv, _, _ string) { e.clock.advance(accessTTL + time.Second) }, 401},
		{"limited to reading", func(t *testing.T, e *oauthEnv, client, _ string) {
			must(t, SetClientScope(e.config, client, "", ScopeRead))
		}, 200},
	} {
		for _, copyFrom := range []string{"before the enrolment", "before the change", "after the change"} {
			t.Run(tc.name+", copy from "+copyFrom, func(t *testing.T) {
				en, e, token := oauthApproved(t, false)
				take := func() []byte {
					en.stop()
					noWAL(t, en.db, "a stop")
					raw, err := os.ReadFile(en.db)
					must(t, err)
					en.start()
					return raw
				}
				older := en.older
				en.approve()
				receipt(t, mustText(t, en.session(), rememberArgs("enrol-access-request-1", "Saved while allowed")))
				if copyFrom == "before the change" {
					older = take()
				}
				info := mustClients(t, e.config)[0]
				tc.change(t, e, info.ID, info.Installation)
				if copyFrom == "after the change" {
					older = take()
				}
				en.stop()
				must(t, os.WriteFile(en.db, older, 0600))
				before := devicesInCopy(t, en.db)
				en.start()
				g := en.server().signets["/mcp"]
				if got := e.mcpStatus(t, "/mcp", token()); got != tc.status {
					t.Errorf("status %d, want %d", got, tc.status)
				}
				if tc.status == 200 {
					if names := toolNames(t, e, "/mcp", token()); slices.Contains(names, "memory_save") {
						t.Errorf("offered write tools: %v", names)
					}
					if text := callAs(g, holderOf(t, en.server(), token()), "memory_save", rememberArgs("enrol-access-request-2", "Synthetic")); !strings.Contains(text, `"access.denied"`) {
						t.Errorf("a save: %s", text)
					}
				}
				if after := devicesIn(t, g); fmt.Sprint(after) != fmt.Sprint(before) {
					t.Errorf("devices %v, were %v", after, before)
				}
			})
		}
	}
}

// holderOf is the client a token names, as server.db has it now.
func holderOf(t *testing.T, s *Server, token string) Client {
	t.Helper()
	info, err := s.oauth.verifier("a")(context.Background(), token, nil)
	if err != nil {
		t.Fatal(err)
	}
	return info.Extra["client"].(Client)
}

// writeCalls is every write tool, with arguments that get as far as
// recording the device.
func writeCalls() map[string]map[string]any {
	return map[string]map[string]any{
		"memory_save":       rememberArgs("enrol-tool-request-001", "Synthetic"),
		"journal_add":       {"request_id": "enrol-tool-request-002", "entry": map[string]any{"kind": "outcome", "summary": "Synthetic"}},
		"bounty_save":       {},
		"memory_move":       {},
		"memory_link":       {},
		"memory_withdraw":   {},
		"memory_restore":    {},
		"proposal_decide":   {"proposal_id": "proposal-none", "decision": "accept"},
		"droid_report":      {"job_id": "job-none", "actions": []any{}},
		"attachment_save":   {"request_id": "enrol-tool-request-003", "attachment": map[string]any{"scope": map[string]any{"kind": "project", "id": "garden"}, "name": "beds.md", "media_type": "text/markdown", "content": "IyBCZWRz"}},
		"chaincode_capture": {"request_id": "enrol-tool-request-004", "content": "IyBCZWRz", "media_type": "text/markdown", "filename": "beds.md"},
	}
}

// Criterion 3: a client that may not write, or not with that tool, is
// refused before its device is looked at, on every write tool.
func TestUnenrolledComesAfterTheAccessChecks(t *testing.T) {
	c := droidConfig(t, testfixture.NewServerSignet(t, "alpha"))
	register(t, c, "c1", "device-lost-agent")
	register(t, c, "d1", "not a device ID")
	s, _ := servedUnstarted(t, c)
	g := s.signets["/mcp"]
	devices, registry := devicesIn(t, g), registered(t, s)
	for tool, args := range writeCalls() {
		for who, client := range map[string]Client{
			"a read-only agent": {ID: "c1", Kind: "claude-code", Scope: ScopeRead},
			"a read-only droid": {ID: "d1", Kind: "droid-harness", Scope: ScopeRead, Role: RoleDroid},
			"a new reader":      {ID: "r9", Kind: "claude-code", Scope: ScopeRead},
			"the other role":    map[bool]Client{true: enrolAgent, false: enrolDroid}[tool == "droid_report"],
		} {
			if _, _, code := envelope(t, callAs(g, client, tool, args)); code != "access.denied" {
				t.Errorf("%s by %s: %s", tool, who, code)
			}
		}
	}
	if got := devicesIn(t, g); fmt.Sprint(got) != fmt.Sprint(devices) {
		t.Errorf("devices %v, were %v", got, devices)
	}
	if got := registered(t, s); fmt.Sprint(got) != fmt.Sprint(registry) {
		t.Errorf("registry %v, was %v", got, registry)
	}
}

// Every write tool puts a missing device back, under its ID.
func TestUnenrolledOnEveryWriteTool(t *testing.T) {
	c := droidConfig(t, testfixture.NewServerSignet(t, "alpha"))
	names := map[string]Client{}
	for tool := range writeCalls() {
		client := enrolAgent
		if tool == "droid_report" {
			client = enrolDroid
		}
		client.ID = tool
		names[tool] = client
		register(t, c, tool, "device-"+strings.ReplaceAll(tool, "_", "-"))
	}
	s, _ := servedUnstarted(t, c)
	g := s.signets["/mcp"]
	for tool, args := range writeCalls() {
		text := callAs(g, names[tool], tool, args)
		if strings.Contains(text, "client.unenrolled") {
			t.Errorf("%s: %s", tool, text)
		}
		if _, ok := devicesIn(t, g)["device-"+strings.ReplaceAll(tool, "_", "-")]; !ok {
			t.Errorf("%s didn't put the device back: %s", tool, text)
		}
	}
}

// Criterion 4: calls at once, by a client whose device is missing, by a new
// one and by one whose ID is invalid, leave one device each.
func TestUnenrolledOnceForCallsAtOnce(t *testing.T) {
	c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
	register(t, c, "missing", "device-lost")
	register(t, c, "invalid", "not a device ID")
	s, _ := servedUnstarted(t, c)
	g := s.signets["/mcp"]
	had := len(devicesIn(t, g))
	var wg sync.WaitGroup
	for _, id := range []string{"missing", "new", "invalid"} {
		client := Client{ID: id, Kind: "claude-code", Scope: ScopeReadWrite}
		for i := range 6 {
			wg.Go(func() {
				tool, args := "memory_save", rememberArgs(fmt.Sprintf("enrol-once-%s-%08d", id, i), "Synthetic")
				if i%2 == 1 {
					tool, args = "chaincode_capture", map[string]any{"request_id": fmt.Sprintf("enrol-once-%s-%08d", id, i), "content": "IyBCZWRz", "media_type": "text/markdown", "filename": "beds.md"}
				}
				text := callAs(g, client, tool, args)
				// A capture's look for its receipt takes the writer lock
				// beside a save's, as it always did.
				for strings.Contains(text, "store.busy") {
					text = callAs(g, client, tool, args)
				}
				if !strings.Contains(text, `"ok":true`) && !strings.Contains(text, "text extraction is off") {
					t.Errorf("%s by %s: %s", tool, id, text)
				}
			})
		}
	}
	wg.Wait()
	devices, registry := devicesIn(t, g), registered(t, s)
	if len(devices) != had+3 || len(registry) != 3 || registry["missing"] != "device-lost" {
		t.Fatalf("devices %v, registry %v", devices, registry)
	}
	for id, device := range registry {
		if _, ok := devices[device]; !ok {
			t.Errorf("%s's device %s isn't in the signet", id, device)
		}
	}
}

// Criterion 6 and #404: another program holds either database's write lock
// while a device is recorded. Each write tool says so, retryable, with
// nothing saved; the same request then saves, with one device.
func TestUnenrolledLockTimeout(t *testing.T) {
	for _, tc := range []struct {
		name, locked, known string
	}{
		{"signet.db, a first save", "signet.db", ""},
		{"signet.db, a device put back", "signet.db", "device-lost"},
		{"server.db, a first save", "server.db", ""},
		{"server.db, an invalid ID", "server.db", "not a device ID"},
	} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, restart %v", tc.name, restart), func(t *testing.T) {
				r := newLastRig(t, false)
				if tc.known != "" {
					register(t, r.c, "c1", tc.known)
				}
				r.start()
				path := r.db
				if tc.locked == "server.db" {
					path = r.c.ServerDB()
				}
				had, wrote := devicesIn(t, r.s.signets["/mcp"]), signetRows(t, r.db)
				session := connect(t, r.h, "/mcp", writeToken)
				args := rememberArgs("enrol-locked-request-1", "Synthetic")
				release := locktest.HoldWriteLock(t, path)
				start := time.Now()
				e := failure(t, mustText(t, session, args))
				waited := time.Since(start)
				release()
				if e.Code != "store.busy" || !e.Retryable || e.WriteMayHaveOccurred || !strings.Contains(e.Message, "Lock timeout") || !strings.Contains(e.Message, tc.locked) {
					t.Errorf("refusal: %+v", e)
				}
				if waited < serverWriteWait || waited > 4*time.Second {
					t.Errorf("waited %s, want about %s", waited, serverWriteWait)
				}
				if got := devicesIn(t, r.s.signets["/mcp"]); fmt.Sprint(got) != fmt.Sprint(had) || signetRows(t, r.db) != wrote {
					t.Errorf("the refused save left something: %v, had %v", got, had)
				}
				if restart {
					r.restart()
					session = connect(t, r.h, "/mcp", writeToken)
				}
				g := r.s.signets["/mcp"]
				saved := receipt(t, mustText(t, session, args))
				device := registered(t, r.s)["c1"]
				if writerOf(t, g, saved.ID) != device || len(devicesIn(t, g)) != len(had)+1 {
					t.Errorf("after the retry: registered %s, devices %v", device, devicesIn(t, g))
				}
				if tc.known == "device-lost" && device != tc.known {
					t.Errorf("the device put back is %s", device)
				}
			})
		}
	}
}

// The same answer on every path that records a device, for each database.
func TestUnenrolledLockTimeoutOnEveryPath(t *testing.T) {
	c := droidConfig(t, testfixture.NewServerSignet(t, "alpha"))
	register(t, c, "c1", "device-lost")
	register(t, c, "d1", "device-lost-droid")
	s, _ := servedUnstarted(t, c)
	g := s.signets["/mcp"]
	for _, locked := range []string{"signet.db", "server.db"} {
		path := c.Signets[0].Database
		if locked == "server.db" {
			path = c.ServerDB()
		}
		release := locktest.HoldWriteLock(t, path)
		// One tool for each path that records a device; the others share
		// memory_save's.
		for _, tool := range []string{"memory_save", "droid_report", "proposal_decide", "attachment_save", "chaincode_capture"} {
			client, args := enrolAgent, writeCalls()[tool]
			if tool == "droid_report" {
				client = enrolDroid
			}
			if locked == "server.db" {
				client.ID = "new-" + tool
			}
			if e := failure(t, callAs(g, client, tool, args)); e.Code != "store.busy" || !e.Retryable || e.WriteMayHaveOccurred || !strings.Contains(e.Message, locked) {
				t.Errorf("%s with %s locked: %+v", tool, locked, e)
			}
		}
		release()
	}
	if n := len(devicesIn(t, g)); n != 1 {
		t.Errorf("%d devices, want the server's alone", n)
	}
}

// An ID in server.db that can't name a device is replaced on a permitted
// write, not at start, and the log doesn't print it.
func TestUnenrolledReplacesAnInvalidID(t *testing.T) {
	for name, invalid := range map[string]string{"malformed": "Not A Device\nID", "empty": ""} {
		t.Run(name, func(t *testing.T) {
			r := newLastRig(t, false)
			register(t, r.c, "c1", invalid)
			r.start()
			r.restart()
			g := r.s.signets["/mcp"]
			if got := registered(t, r.s); got["c1"] != invalid || len(devicesIn(t, g)) != 1 {
				t.Fatalf("a start changed the registry to %q, or the devices to %v", got, devicesIn(t, g))
			}
			r.save(2)
			device := registered(t, r.s)["c1"]
			label := labelOf(devicesIn(t, g)[device])
			if memory.ValidateDeviceID(device) != nil || label != "c1 (claude-code), device record added "+today() {
				t.Errorf("registered %q, labelled %q", device, label)
			}
			logged := r.logs.String()
			if !strings.Contains(logged, "signet a: ") || !strings.Contains(logged, device) || strings.Contains(logged, "Not A Device") {
				t.Errorf("the log:\n%s", logged)
			}
			r.restart()
			r.save(1)
			if got := registered(t, r.s)["c1"]; got != device || len(devicesIn(t, r.s.signets["/mcp"])) != 2 {
				t.Errorf("after a restart: registered %q, devices %v", got, devicesIn(t, r.s.signets["/mcp"]))
			}
		})
	}
}

// A row that became good since the server read it is used, not replaced:
// one with an invalid ID, and one the server didn't know.
func TestUnenrolledKeepsAGoodRow(t *testing.T) {
	for name, was := range map[string]string{"invalid at start": "not a device ID", "absent at start": ""} {
		t.Run(name, func(t *testing.T) {
			c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
			if was != "" {
				register(t, c, "c1", was)
			}
			s, _ := servedUnstarted(t, c)
			g := s.signets["/mcp"]
			if _, err := s.state.DB.Writer.Exec(`INSERT INTO client_devices (signet_slug, device_key, device_id) VALUES ('a', 'c1', 'device-good')
				ON CONFLICT (signet_slug, device_key) DO UPDATE SET device_id = excluded.device_id`); err != nil {
				t.Fatal(err)
			}
			saved := receipt(t, callAs(g, enrolAgent, "memory_save", rememberArgs("enrol-good-request-001", "Synthetic")))
			if got := registered(t, s)["c1"]; got != "device-good" || writerOf(t, g, saved.ID) != got {
				t.Errorf("registered %q, saved as %q", got, writerOf(t, g, saved.ID))
			}
		})
	}
}

// Criterion 5: a read or write that fails is not a missing device, says it
// can be retried, and changes nothing.
func TestUnenrolledFailures(t *testing.T) {
	const hidden = "ALTER TABLE %s RENAME TO hidden_%[1]s"
	const back = "ALTER TABLE hidden_%s RENAME TO %[1]s"
	for _, tc := range []struct {
		name, db, known, breaks, mends string
	}{
		{"signet.db can't be read", "signet.db", "device-lost", fmt.Sprintf(hidden, "devices"), fmt.Sprintf(back, "devices")},
		{"signet.db can't be written", "signet.db", "device-lost", "CREATE TRIGGER synthetic BEFORE INSERT ON devices BEGIN SELECT RAISE(ABORT, 'synthetic'); END", "DROP TRIGGER synthetic"},
		{"server.db can't be read", "server.db", "not a device ID", fmt.Sprintf(hidden, "client_devices"), fmt.Sprintf(back, "client_devices")},
		{"server.db's row can't be read", "server.db", "not a device ID", fmt.Sprintf(hidden, "client_devices") + "; CREATE TABLE client_devices AS SELECT signet_slug, device_key, NULL AS device_id FROM hidden_client_devices",
			"DROP TABLE client_devices; " + fmt.Sprintf(back, "client_devices")},
		{"server.db can't be written", "server.db", "", "CREATE TRIGGER synthetic BEFORE INSERT ON client_devices BEGIN SELECT RAISE(ABORT, 'synthetic'); END", "DROP TRIGGER synthetic"},
		{"server.db can't be updated", "server.db", "not a device ID", "CREATE TRIGGER synthetic BEFORE UPDATE ON client_devices BEGIN SELECT RAISE(ABORT, 'synthetic'); END", "DROP TRIGGER synthetic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
			if tc.known != "" {
				register(t, c, "c1", tc.known)
			}
			s, _ := servedUnstarted(t, c)
			g := s.signets["/mcp"]
			do := func(q string) {
				t.Helper()
				var err error
				if tc.db == "server.db" {
					_, err = s.state.DB.Writer.Exec(q)
				} else {
					_, err = signetStore(t, g).DB().Writer().Exec(q)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			logs := &syncBuffer{}
			g.log.SetOutput(logs)
			devices, registry := devicesIn(t, g), registered(t, s)
			do(tc.breaks)
			args := rememberArgs("enrol-failed-request-1", "Synthetic")
			e := failure(t, callAs(g, enrolAgent, "memory_save", args))
			if e.Code != "store.unavailable" || !e.Retryable || e.WriteMayHaveOccurred || !strings.Contains(e.Message, tc.db) || strings.Contains(e.Message, "synthetic") {
				t.Errorf("refusal: %+v", e)
			}
			if !strings.Contains(logs.String(), "signet a: cannot record a client's device: "+tc.db) {
				t.Errorf("the log:\n%s", logs.String())
			}
			do(tc.mends)
			if fmt.Sprint(devicesIn(t, g)) != fmt.Sprint(devices) || fmt.Sprint(registered(t, s)) != fmt.Sprint(registry) {
				t.Errorf("devices %v, registry %v; were %v, %v", devicesIn(t, g), registered(t, s), devices, registry)
			}
			receipt(t, callAs(g, enrolAgent, "memory_save", args))
			if n := len(devicesIn(t, g)); n != 2 {
				t.Errorf("%d devices after the retry, want 2", n)
			}
		})
	}
}

// Criterion 5: a device record with a blank label, which only another
// program can store, is the one thing a client can't be enrolled past. The
// advice, a copy from before the change, works, though it has fewer saves.
func TestUnenrolledDamagedDeviceRecord(t *testing.T) {
	r := newLastRig(t, false)
	r.start()
	r.save(1)
	device := registered(t, r.s)["c1"]
	r.stop()
	putBack := r.aside()
	r.start()
	r.save(3)
	r.stop()
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: r.db}).EscapedPath())
	must(t, err)
	for _, q := range []string{"DROP TRIGGER devices_no_update", "UPDATE devices SET label = ' ' WHERE device_id = '" + device + "'"} {
		_, err := db.Exec(q)
		must(t, err)
	}
	must(t, db.Close())
	r.start()
	e := failure(t, callAs(r.s.signets["/mcp"], enrolAgent, "memory_save", rememberArgs("enrol-damaged-request1", "Synthetic")))
	if e.Code != "client.unenrolled" || e.Retryable || e.WriteMayHaveOccurred {
		t.Errorf("refusal: %+v", e)
	}
	for _, want := range []string{"Another program must", "keep the current file", "from before", "even if it has fewer saves"} {
		if !strings.Contains(e.Message, want) {
			t.Errorf("the message lacks %q: %s", want, e.Message)
		}
	}
	r.stop()
	putBack()
	r.start()
	r.save(1)
}

// A very long host, with or without a name, still gives a label the signet
// takes, first and put back (#511).
func TestUnenrolledLongHost(t *testing.T) {
	host := strings.Repeat("a", 60) + "." + strings.Repeat("b", 60) + "." + strings.Repeat("c", 60) + "." + strings.Repeat("d", 47) + ".example.com"
	c := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
	register(t, c, "inst-known-named", "device-lost-named")
	register(t, c, "inst-known-unnamed", "device-lost-unnamed")
	s, _ := servedUnstarted(t, c)
	g := s.signets["/mcp"]
	for _, state := range []string{"known", "new"} {
		for form, name := range map[string]string{"named": strings.Repeat("n", 64), "unnamed": host} {
			key := "inst-" + state + "-" + form
			client := Client{ID: "https://" + host + "/client", Name: name, Kind: host, Installation: key, Scope: ScopeReadWrite, Harness: "Synthetic"}
			text := callAs(g, client, "memory_save", rememberArgs("enrol-host-"+key, "Synthetic"))
			if ok, _, _ := envelope(t, text); !ok {
				t.Errorf("%s: %s", key, text)
				continue
			}
			label := labelOf(devicesIn(t, g)[registered(t, s)[key]])
			end := map[string]string{"known": ".example.com), device record added ", "new": ".example.com), approved "}[state] + today()
			if len(label) > 256 || !strings.Contains(label, " installation "+key+" (") || !strings.HasSuffix(label, end) {
				t.Errorf("%s: %d bytes: %s", key, len(label), label)
			}
		}
	}
}

// A withdrawal or restore behind a held lock can be retried too, by a
// client already enrolled, as every other save can.
func TestVisibilityLockTimeoutIsRetryable(t *testing.T) {
	r := newLastRig(t, false)
	r.start()
	session := connect(t, r.h, "/mcp", writeToken)
	rec := okResult(t, session, "memory_save", saveArgs("enrolled-busy-request1", "Synthetic"))["record_id"]
	for i, tool := range []string{"memory_withdraw", "memory_restore"} {
		st := okResult(t, session, "get", map[string]any{"id": rec})["visibility"].(map[string]any)["visibility"].(map[string]any)
		args := map[string]any{"request_id": fmt.Sprintf("enrolled-busy-request-%d", i), "record_id": rec, "expected_content_heads": st["content_heads"], "expected_visibility_heads": st["visibility_heads"], "reason": "Synthetic"}
		release := locktest.HoldWriteLock(t, r.db)
		e := failure(t, toolText(t, session, tool, args))
		release()
		if e.Code != "store.busy" || !e.Retryable || e.WriteMayHaveOccurred {
			t.Errorf("%s: %+v", tool, e)
		}
		okResult(t, session, tool, args)
	}
}

func toolText(t *testing.T, s *sdk.ClientSession, tool string, args any) string {
	t.Helper()
	_, text := call(t, s, tool, args)
	return text
}

// Criterion 7: the file in use has 7 saves and the newer time, an older one
// 10, half of them only in its own -wal. The documented comparison leads to
// the 10, and the documented step puts all 10 in place.
func TestUnenrolledRestoreStepsLeadToMoreSaves(t *testing.T) {
	r := newLastRig(t, false)
	r.start()
	r.stop()
	empty := r.aside()
	r.start()
	r.save(5)
	r.restart()
	r.save(5)
	leaveAsKilled(t, r.db, r.stop)
	aside := t.TempDir()
	for _, suffix := range []string{"", "-wal"} {
		must(t, os.Rename(r.db+suffix, filepath.Join(aside, "signet.db"+suffix)))
	}
	old := filepath.Join(aside, "signet.db")
	empty()
	r.start()
	r.save(7)
	r.stop()
	inUse, moved, alone := copied(t, r.db, ""), copied(t, old, old+"-wal"), copied(t, old, "")
	if got := compared(t, "compare-signet", inUse); got != nil {
		with, without := compared(t, "compare-signet", moved), compared(t, "compare-signet", alone)
		if savesShown(t, got) != 7 || savesShown(t, with) != 10 || savesShown(t, without) != 5 || got[2] < with[2] {
			t.Errorf("in use %v, moved aside %v, without its -wal %v", got, with, without)
		}
	}
	leadsTo(t, 1, inUse, moved)
	must(t, os.Rename(r.db, filepath.Join(aside, "was-in-use.db")))
	for _, suffix := range []string{"", "-wal"} {
		must(t, os.Rename(old+suffix, r.db+suffix))
	}
	r.start()
	saves := 0
	for _, w := range r.live("a") {
		if w.via == "mcp" {
			saves++
		}
	}
	if saves != 10 {
		t.Errorf("%d saves in the file put in place, want 10", saves)
	}
	r.save(1)
}
