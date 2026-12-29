package server

import (
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/signetdb/signettest"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// The board page (/p/), its assets (/h/) and the canvas tools were removed
// in 4.0 (#441). This file names the paths and words that must not come
// back; the sweep for canvas words exempts it.
const (
	removedPageEdit  = "/p/puck-0123456789abcdefghjkmnpqrs/edits"
	removedPageAsset = "/h/0123456789abcdef/page.js"
)

// removedPagePaths are the 3.x board page's routes: the page, its event
// stream, edits, renders and record previews, and its assets.
var removedPagePaths = []string{
	"/p/puck-0123456789abcdefghjkmnpqrs",
	"/p/puck-0123456789abcdefghjkmnpqrs?at=a%2Fb",
	"/p/puck-0123456789abcdefghjkmnpqrs/events",
	removedPageEdit,
	"/p/puck-0123456789abcdefghjkmnpqrs/render.svg",
	"/p/puck-0123456789abcdefghjkmnpqrs/render.png",
	"/p/puck-0123456789abcdefghjkmnpqrs/records/rec-0123456789abcdefghjkmnpqrs",
	"/p/", "/p/x",
	removedPageAsset,
	"/h/", "/h/x",
}

// plainNotFound fails unless resp is a plain-text 404 with no page and no
// redirect: net/http's own, or the server's "not found".
func plainNotFound(t *testing.T, what string, resp *http.Response, text string) {
	t.Helper()
	plain := text == "404 page not found\n" || text == "not found\n"
	if resp.StatusCode != http.StatusNotFound || !plain || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") || resp.Header.Get("Location") != "" {
		t.Errorf("%s: %d %q to %q, want a plain 404", what, resp.StatusCode, text, resp.Header.Get("Location"))
	}
}

// Criterion 2 (#441): /p/ and /h/ answer a plain 404 on both listeners,
// signed in and signed out, for every method, where a source page (/c/)
// still answers.
func TestRemovedPageRoutesAreNotFound(t *testing.T) {
	check := func(t *testing.T, l *loopbackEnv, state string, header ...string) {
		t.Helper()
		for _, path := range removedPagePaths {
			for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost} {
				h := append([]string{"Content-Type", "application/json", "Origin", l.config.PublicURL}, header...)
				resp, text := l.do(t, method, path, "{}", h...)
				if method == http.MethodHead {
					text = "not found\n" // a HEAD answer has no body
				}
				plainNotFound(t, method+" "+path+", "+state, resp, text)
			}
		}
	}

	t.Run("listen", func(t *testing.T) {
		e := startLoopback(t, loopbackConfig(t, testfixture.NewServerSignet(t, "goneroutes")))
		page, _ := sourcePage(t, e.oauthEnv, "gone-chain-0000001")
		if e.signedIn(t, page) {
			t.Fatal("control: signed in before enrolling")
		}
		check(t, e, "signed out")
		e.enroll(t, false)
		if !e.signedIn(t, page) {
			t.Fatal("control: the source page doesn't open signed in")
		}
		check(t, e, "signed in")
	})

	t.Run("pages_listen", func(t *testing.T) {
		e := startPages(t, pagesConfig(t, testfixture.NewServerSignet(t, "goneroutespages")))
		page, _ := sourcePage(t, e.oauthEnv, "gone-chain-0000001")
		check(t, e.away, "signed out")
		e.enroll(t, false)
		if !e.away.signedIn(t, page) {
			t.Fatal("control: the source page doesn't open signed in")
		}
		check(t, e.away, "signed in")
		// On listen, where owner pages redirect to pages_url, the removed
		// routes don't.
		for _, host := range []string{"localhost:8730", "127.0.0.1:8730", "[::1]:8730"} {
			if resp, _ := e.do(t, http.MethodGet, "/c/x", "", "Host", host); resp.StatusCode != http.StatusFound {
				t.Fatalf("control: /c/x on %s: %d, want a redirect", host, resp.StatusCode)
			}
			for _, path := range removedPagePaths {
				resp, text := e.do(t, http.MethodGet, path, "", "Host", host)
				plainNotFound(t, "GET "+path+" on "+host, resp, text)
			}
		}
	})
}

// canvasWords are the words criterion 1 keeps out of the tool surface.
var canvasWords = []string{"puck", "holotable", "board", "excalidraw", "canvas"}

// canvasWordIn returns the first canvas word in text, in any case, or "".
func canvasWordIn(text string) string {
	lower := strings.ToLower(text)
	for _, w := range canvasWords {
		if strings.Contains(lower, w) {
			return w
		}
	}
	return ""
}

// Criterion 1 (#441): no tool any client is served names the canvas in its
// name, description or schemas (so puck_save and puck_render are gone), nor do the server's instructions; the
// removed arguments, types and class are refused; and the answers that
// carried pucks carry none.
func TestToolSurfaceHasNoCanvas(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "nocanvas")
	nameBounties(t, sig, "orchard")
	_, h, _ := startServer(t, droidConfig(t, sig))
	writer := connect(t, h, "/mcp", writeToken)
	for who, token := range map[string]string{"writer": writeToken, "reader": readToken, "droid": droidToken} {
		session := connect(t, h, "/mcp", token)
		if w := canvasWordIn(session.InitializeResult().Instructions); w != "" {
			t.Errorf("%s: the instructions name %q", who, w)
		}
		list, err := session.ListTools(context.Background(), nil)
		if err != nil || len(list.Tools) == 0 {
			t.Fatalf("%s: tools/list: %v", who, err)
		}
		for _, tool := range list.Tools {
			raw, err := json.Marshal(tool)
			if err != nil {
				t.Fatal(err)
			}
			if w := canvasWordIn(string(raw)); w != "" {
				t.Errorf("%s: %s names %q", who, tool.Name, w)
			}
		}
	}

	refused := func(name string, args map[string]any) {
		t.Helper()
		r, err := writer.CallTool(context.Background(), &sdk.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			return // refused by the input schema
		}
		var text strings.Builder
		for _, c := range r.Content {
			if tc, ok := c.(*sdk.TextContent); ok {
				text.WriteString(tc.Text)
			}
		}
		if ok, _, code := envelope(t, text.String()); ok || code != "input.invalid" {
			t.Errorf("%s %v: ok %t, code %q, want input.invalid", name, args, ok, code)
		}
	}
	withPuck := saveArgs("nocanvas-save-00001", "Prune the pear in winter")
	withPuck["record"].(map[string]any)["scope"] = orchardScope
	withPuck["puck"] = map[string]any{"title": "Pruning"}
	refused("memory_save", withPuck)
	delete(withPuck, "puck")
	okResult(t, writer, "memory_save", withPuck) // the control: the same save without puck
	rec := okResult(t, writer, "memory_save", saveArgs("nocanvas-save-00002", "Prune the plum in summer"))
	refused("get", map[string]any{"id": rec["record_id"], "type": "puck"})
	refused("get", map[string]any{"id": rec["record_id"], "type": "block"})
	refused("search", map[string]any{"query": "prune", "in": []any{"puck"}})

	for name, args := range map[string]map[string]any{
		"bounty_prime":  {"scope": orchardScope},
		"get":           {"id": rec["record_id"]},
		"search":        {"query": "prune plum"},
		"signet_status": {},
	} {
		raw, _ := json.Marshal(okResult(t, writer, name, args))
		if strings.Contains(strings.ToLower(string(raw)), "puck") {
			t.Errorf("%s's answer names a puck: %s", name, raw)
		}
	}
}

// A server started on a 3.8.0 signet with pucks (the canvas fixture)
// upgrades it at start, after its pre-upgrade snapshot, and its health
// stays OK: the droid's line doesn't count the jobs the upgrade ended as
// failures (stage A attack, M3), and a blob sweep runs over the board
// images the upgrade left.
func TestServerStartsOnA3xSignetWithPucks(t *testing.T) {
	signettest.PlantsWrites(t)
	gz, err := os.Open("../signetdb/testdata/v3.8.0-pucks/signet.db.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	zr, err := gzip.NewReader(gz)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "signet.db")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	sig := testfixture.ServerSignet{Database: path}
	err = errors.Join(raw.QueryRow("SELECT value FROM signet_meta WHERE key = 'signet_id'").Scan(&sig.SignetID),
		raw.QueryRow("SELECT value FROM signet_meta WHERE key = 'server_device_id'").Scan(&sig.DeviceID))
	raw.Close()
	if err != nil {
		t.Fatal(err)
	}
	s, _, _ := startServer(t, testConfig(t, sig))
	if snaps, _ := filepath.Glob(fmt.Sprintf("%s.pre-v%d-*", path, signetdb.RemoveCanvasStep)); len(snaps) != 1 {
		t.Errorf("snapshots before the upgrade: %v", snaps)
	}
	g := s.signets["/mcp"]
	if r := s.droidUpkeep(context.Background(), g); r.State != serverdb.HealthOK || strings.Contains(r.Message, "failed") {
		t.Errorf("droid health after the upgrade: %+v", r)
	}
	store, err := g.memory.Store()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().SweepBlobs(context.Background()); err != nil {
		t.Errorf("a blob sweep after the upgrade: %v", err)
	}
}

// A 3.x server left its last droid line in server.db, counting puck
// pieces; the droid task runs hourly, so signet_status showed the removed
// canvas for up to an hour after the upgrade (#441's acceptance), as the
// installation's fit did with 3.x's calls to the removed tools and the
// removed show duty's sighting, which signet_status now leaves out. Start
// drops that row with its schedule, and keeps every other row, even one
// whose text holds an owner-chosen name such as a destination "board-nas".
func TestStartDropsA3xHealthLine(t *testing.T) {
	const old = "0 jobs queued (0 new), 0 leased, 0 puck pieces unlabelled, 0 attachment pieces unlabelled, 0 chain-code pieces unlabelled"
	plant := func(t *testing.T, s *Server) string {
		t.Helper()
		slug := s.signets["/mcp"].config.Slug
		far := time.Now().Add(time.Hour).UnixNano()
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{"INSERT INTO health (signet_slug, check_name, state, since, last_ok_at, message) VALUES (?, 'droid', 'ok', 1, 1, ?)", []any{slug, old}},
			{"INSERT INTO jobs_schedule (task, signet_slug, next_run_at) VALUES ('droid', ?, ?)", []any{slug, far}},
			{"INSERT INTO health (signet_slug, check_name, state, since, last_ok_at, message) VALUES (?, ?, 'ok', 1, 1, 'last upload to board-nas finished')", []any{slug, taskDatabaseCheck}},
			{"INSERT INTO jobs_schedule (task, signet_slug, next_run_at) VALUES (?, ?, ?)", []any{taskDatabaseCheck, slug, far}},
		} {
			if _, err := s.upkeep.DB.Writer.Exec(q.sql, q.args...); err != nil {
				t.Fatal(err)
			}
		}
		return slug
	}
	t.Run("the rows start drops", func(t *testing.T) {
		s := unstartedServer(t, "health")
		slug := plant(t, s)
		if err := s.dropStale(context.Background(), s.tasks()); err != nil {
			t.Fatal(err)
		}
		count := func(q, task string) (n int) {
			if err := s.upkeep.DB.Reader.QueryRow(q, slug, task).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		health := "SELECT count(*) FROM health WHERE signet_slug = ? AND check_name = ?"
		schedule := "SELECT count(*) FROM jobs_schedule WHERE signet_slug = ? AND task = ?"
		if count(health, "droid") != 0 || count(schedule, "droid") != 0 {
			t.Error("the 3.x droid line or its schedule survived start")
		}
		if count(health, taskDatabaseCheck) != 1 || count(schedule, taskDatabaseCheck) != 1 {
			t.Error("start dropped another task's row")
		}
		var since int64
		if err := s.upkeep.DB.Reader.QueryRow("SELECT since FROM health WHERE signet_slug = ? AND check_name = ?", slug, taskDatabaseCheck).Scan(&since); err != nil || since != 1 {
			t.Errorf("the kept row's since: %d %v", since, err)
		}
	})
	t.Run("signet_status right after start", func(t *testing.T) {
		s, err := newServer(testConfig(t, testfixture.NewServerSignet(t, "status")), io.Discard, fastTiming)
		if err != nil {
			t.Fatal(err)
		}
		slug := plant(t, s)
		// 3.8.0's observations of the calling installation (r1): calls and
		// errors for the removed tools, kept 14 days, and the removed show
		// duty's sighting, kept 90; beside each, one 4.0 still has.
		now := time.Now()
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{"INSERT INTO client_observations VALUES ('r1', ?, ?, 'puck_save', '', 3, 1), ('r1', ?, ?, 'puck_render', '', 2, 1), ('r1', ?, ?, 'search', '', 4, 0)",
				[]any{slug, now.UTC().Format(time.DateOnly), slug, now.UTC().Format(time.DateOnly), slug, now.UTC().Format(time.DateOnly)}},
			{"INSERT INTO installation_duties VALUES ('r1', ?, 'show', ?, 0), ('r1', ?, 'decision', ?, 0)", []any{slug, now.UnixNano(), slug, now.UnixNano()}},
		} {
			if _, err := s.state.DB.Writer.Exec(q.sql, q.args...); err != nil {
				t.Fatal(err)
			}
		}
		startUntilCleanup(t, context.Background(), s)
		h := httptest.NewServer(s.Handler())
		t.Cleanup(h.Close)
		st := okResult(t, connect(t, h, "/mcp", readToken), "signet_status", map[string]any{})
		raw, _ := json.Marshal(st)
		if strings.Contains(string(raw), "puck pieces") {
			t.Fatalf("signet_status after the upgrade still shows 3.x's droid line: %s", raw)
		}
		var fit struct {
			Installation InstallationFit `json:"installation"`
		}
		if err := json.Unmarshal(raw, &fit); err != nil {
			t.Fatal(err)
		}
		f := fit.Installation
		_, saveCalls := f.Calls["puck_save"]
		_, renderCalls := f.Calls["puck_render"]
		_, saveErrors := f.Errors["puck_save"]
		_, renderErrors := f.Errors["puck_render"]
		_, show := f.DutiesLastSeen["show"]
		if saveCalls || renderCalls || saveErrors || renderErrors || show {
			t.Errorf("the fit shows 3.x canvas activity: %s", raw)
		}
		if _, decision := f.DutiesLastSeen["decision"]; f.Calls["search"] != 4 || !decision {
			t.Errorf("the fit lost 4.0's own observations: %s", raw)
		}
	})
}
