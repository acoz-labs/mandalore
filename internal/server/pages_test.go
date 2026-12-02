package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// pageAgent is an MCP client writing pucks and records in page tests.
var pageAgent = Client{ID: "page-agent", Name: "Synthetic Agent", Kind: "claude-code", Scope: ScopeReadWrite}

// tool calls a tool on the first signet as pageAgent and returns its result.
func tool(t *testing.T, e *oauthEnv, name string, args any) map[string]any {
	t.Helper()
	raw, _ := json.Marshal(args)
	res := e.server.signets["/mcp"].call(context.Background(), pageAgent, name, raw)
	ok, r, code := envelope(t, textOf(res))
	if !ok {
		t.Fatalf("%s: %s (%s)", name, code, textOf(res))
	}
	return r
}

func get(t *testing.T, c *http.Client, path string, header ...string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, publicURL+path, nil)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(body)
}

// pagePuck saves a puck with an html, a record and a todos block in the
// orchard bounty, and a to-do there, and returns the puck's ID and the
// record's.
func pagePuck(t *testing.T, e *oauthEnv) (puck, record, todo string) {
	t.Helper()
	rec := tool(t, e, "memory_save", map[string]any{"request_id": "page-record-0000001", "record": map[string]any{
		"kind": "decision", "summary": "Mulch the quince", "body": "In autumn.", "basis": "user-direction", "reason": "Synthetic", "scope": orchardScope}})
	record = rec["record_id"].(string)
	r := tool(t, e, "puck_save", map[string]any{"request_id": "page-puck-000000001", "puck": map[string]any{"scope": orchardScope, "title": "Autumn <work>", "blocks": []any{
		map[string]any{"type": "html", "html": `<p onclick="fetch('/x')">Mulch <a href="https://x.example/guide">the guide</a>.</p><script>fetch('/x')</script>`},
		map[string]any{"type": "record", "record_id": record},
		map[string]any{"type": "todos"},
	}}})
	todo = insertTodo(t, e, "Buy <mulch>")
	return r["puck_id"].(string), record, todo
}

// insertTodo writes an open to-do in the orchard bounty directly: build 3
// has no to-do tool.
func insertTodo(t *testing.T, e *oauthEnv, title string) string {
	t.Helper()
	store, err := e.server.signets["/mcp"].memory.Store()
	if err != nil {
		t.Fatal(err)
	}
	actor := "Synthetic Owner"
	id := signetdb.NewID("todo")
	if _, err := store.DB().Write(context.Background(), signetdb.Provenance{DeviceID: e.server.signets["/mcp"].device, Actor: &actor, Via: signetdb.ViaCLI}, func(w *signetdb.Tx) error {
		if _, err := w.ExecContext(context.Background(), "INSERT INTO todos (todo_id, scope, created_write) VALUES (?, 'project:orchard', ?)", id, w.WriteID); err != nil {
			return err
		}
		_, err := w.ExecContext(context.Background(), `INSERT INTO todo_versions (version_id, todo_id, parent_id, title, notes, state, position, write_id)
			VALUES (?, ?, NULL, ?, NULL, 'open', 'i', ?)`, signetdb.NewID("tv"), id, title, w.WriteID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return id
}

// A puck page needs the owner's session: without one, the page path shows
// the sign-in page (the same for a puck that doesn't exist), and every
// other page path answers 401. Signed in, the page carries the exact
// policy, re-sanitized HTML, and escaped titles, records and to-dos.
func TestPuckPageSessionAndPolicy(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "pagepolicy")
	e := startOAuth(t, sig)
	puck, _, _ := pagePuck(t, e)
	e.enrollOwner(t)
	anon := e.agent
	missing := "puck-01jdq5x8k2m4n6p8r0s2t4v6w8"
	r1, b1 := get(t, anon, "/p/"+puck)
	r2, b2 := get(t, anon, "/p/"+missing)
	strip := func(s string) string {
		if i := strings.Index(s, "nonce="); i >= 0 {
			return s[:i]
		}
		return s
	}
	if r1.StatusCode != 200 || r2.StatusCode != 200 || strip(b1) != strip(b2) || strings.Contains(b1, "Autumn") || !strings.Contains(b1, "Sign in with your owner passkey to open this page") {
		t.Fatalf("unsigned page: %d %d %q", r1.StatusCode, r2.StatusCode, b1)
	}
	for _, p := range []string{"/p/" + puck + "/events", "/b/" + strings.Repeat("a", 64), e.server.assets.Base() + "page.js"} {
		if r, _ := get(t, anon, p); r.StatusCode != http.StatusUnauthorized {
			t.Errorf("unsigned %s: %d", p, r.StatusCode)
		}
	}
	if r, _ := e.postJSON(t, anon, "/p/"+puck+"/edits", map[string]any{}); r.StatusCode != http.StatusForbidden && r.StatusCode != http.StatusUnauthorized {
		t.Errorf("unsigned edits: %d", r.StatusCode)
	}
	resp, page := get(t, e.browser, "/p/"+puck)
	if resp.StatusCode != 200 {
		t.Fatalf("signed page: %d %s", resp.StatusCode, page)
	}
	csp := resp.Header.Get("Content-Security-Policy")
	m := regexp.MustCompile(`'nonce-([^']+)'`).FindStringSubmatch(csp)
	if m == nil {
		t.Fatalf("no nonce in %s", csp)
	}
	nonce := m[1]
	if csp != pagePolicy(nonce) || resp.Header.Get("X-Frame-Options") != "DENY" || resp.Header.Get("Cache-Control") != "no-store, no-transform" || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("headers: %v", resp.Header)
	}
	if !strings.Contains(csp, "form-action 'none'") || strings.Contains(csp, "unsafe") {
		t.Fatalf("policy: %s", csp)
	}
	for _, want := range []string{"Autumn &lt;work&gt;", "Mulch the quince", "Buy &lt;mulch&gt;", `the guide</a><span class="host-label">x.example</span>`, `nonce="` + nonce + `"`} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	for _, bad := range []string{"<script>fetch", "onclick", "<work>", "<mulch>"} {
		if strings.Contains(page, bad) {
			t.Errorf("page holds %q", bad)
		}
	}
	if r, _ := get(t, e.browser, "/p/"+missing); r.StatusCode != http.StatusNotFound {
		t.Errorf("signed, missing puck: %d", r.StatusCode)
	}
	for _, p := range []string{"/p/" + puck + "/x", "/p/puck-x", "/b/" + strings.Repeat("A", 64), "/h/0000000000000000/page.js", e.server.assets.Base() + "nope.js"} {
		if r, _ := get(t, e.browser, p); r.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %d", p, r.StatusCode)
		}
	}
	// Assets: their type from the table, nosniff, immutable.
	r, js := get(t, e.browser, e.server.assets.Base()+"page.js")
	if r.StatusCode != 200 || r.Header.Get("Content-Type") != "text/javascript; charset=utf-8" || r.Header.Get("X-Content-Type-Options") != "nosniff" ||
		!strings.Contains(r.Header.Get("Cache-Control"), "immutable") || !strings.Contains(js, "EventSource") {
		t.Fatalf("asset: %d %v", r.StatusCode, r.Header)
	}
	if req, _ := http.NewRequest(http.MethodPost, publicURL+"/p/"+puck, nil); true {
		if resp, err := e.browser.Do(req); err != nil || resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("POST page: %v %v", resp, err)
		}
	}
}

// Rows 53–56 of the hostile table: a record, a title and a to-do holding
// script payloads show as literal text; a page edit carrying them is
// sanitized as puck_save is.
func TestHostileTextOnThePage(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "pagehostile")
	e := startOAuth(t, sig)
	payload := `<script>fetch('/canary/s/53')</script><img src=x onerror="fetch('/canary/s/53')"><a href="javascript:fetch(1)">x</a>`
	rec := tool(t, e, "memory_save", map[string]any{"request_id": "page-hostile-000001", "record": map[string]any{
		"kind": "fact", "summary": payload, "body": payload, "basis": "observation", "reason": "Synthetic", "scope": orchardScope}})
	r := tool(t, e, "puck_save", map[string]any{"request_id": "page-hostile-000002", "puck": map[string]any{"scope": orchardScope, "title": payload, "blocks": []any{
		map[string]any{"type": "record", "record_id": rec["record_id"]}, map[string]any{"type": "todos"}, map[string]any{"type": "html", "html": "<p>x</p>"}}}})
	insertTodo(t, e, payload)
	e.enrollOwner(t)
	_, page := get(t, e.browser, "/p/"+r["puck_id"].(string))
	if strings.Contains(page, "<script>fetch") || strings.Contains(page, "<img") || strings.Contains(page, `href="javascript`) || !strings.Contains(page, "&lt;script&gt;fetch") {
		t.Fatalf("hostile text reached the page as markup")
	}
}

// sse reads an event stream.
type sse struct {
	events chan sseEvent
	cancel context.CancelFunc
}

type sseEvent struct{ Event, ID, Data string }

func openEvents(t *testing.T, e *oauthEnv, puck string, header ...string) *sse {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, publicURL+"/p/"+puck+"/events", nil)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := e.browser.Do(req)
	if err != nil || resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		cancel()
		t.Fatalf("events: %v %v", resp, err)
	}
	s := &sse{events: make(chan sseEvent, 64), cancel: cancel}
	t.Cleanup(cancel)
	go func() {
		defer resp.Body.Close()
		defer close(s.events)
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		var ev sseEvent
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				if ev.Event != "" {
					s.events <- ev
				}
				ev = sseEvent{}
			case strings.HasPrefix(line, "event: "):
				ev.Event = line[7:]
			case strings.HasPrefix(line, "id: "):
				ev.ID = line[4:]
			case strings.HasPrefix(line, "data: "):
				ev.Data = line[6:]
			}
		}
	}()
	return s
}

// next waits for an event matching ok, within a bound.
func (s *sse) next(t *testing.T, ok func(sseEvent) bool) sseEvent {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev, open := <-s.events:
			if !open {
				t.Fatal("the stream ended")
			}
			if ok(ev) {
				return ev
			}
		case <-deadline:
			t.Fatal("no matching event within 5 s")
		}
	}
}

func eventIs(name, contains string) func(sseEvent) bool {
	return func(ev sseEvent) bool { return ev.Event == name && strings.Contains(ev.Data, contains) }
}

// Acceptance 4: an open page's stream gets an agent's revision of the
// record a block shows.
func TestPuckPageLiveUpdatesOnRecordSave(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "pagelive")
	e := startOAuth(t, sig)
	puck, record, _ := pagePuck(t, e)
	e.enrollOwner(t)
	s := openEvents(t, e, puck)
	s.next(t, eventIs("record", "Mulch the quince"))
	heads := currentRevisions(t, e, record)
	start := time.Now()
	tool(t, e, "memory_save", map[string]any{"request_id": "page-record-0000002", "record": map[string]any{"record_id": record, "supersedes": heads,
		"kind": "decision", "summary": "Mulch the quince and the medlar", "body": "In autumn.", "basis": "user-direction", "reason": "Synthetic", "scope": orchardScope}})
	s.next(t, eventIs("record", "Mulch the quince and the medlar"))
	t.Logf("revision reached the page in %s", time.Since(start).Round(time.Millisecond))
}

// Plan review round 2: a record revised while the page is disconnected
// shows after the reconnect, because every connect sends each live
// block's state.
func TestReconnectSendsRecordRevisedWhileAway(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "pageaway")
	e := startOAuth(t, sig)
	puck, record, _ := pagePuck(t, e)
	e.enrollOwner(t)
	s := openEvents(t, e, puck)
	s.next(t, eventIs("record", "Mulch the quince"))
	s.cancel()
	heads := currentRevisions(t, e, record)
	tool(t, e, "memory_save", map[string]any{"request_id": "page-record-0000003", "record": map[string]any{"record_id": record, "supersedes": heads,
		"kind": "decision", "summary": "Mulch while we were away", "body": "In autumn.", "basis": "user-direction", "reason": "Synthetic", "scope": orchardScope}})
	again := openEvents(t, e, puck, "Last-Event-ID", "1")
	again.next(t, eventIs("record", "Mulch while we were away"))
}

// Plan review round 2: a tick on one page reaches a second open page; the
// tick is a to-do version written as the owner via the page.
func TestTickReachesOtherPage(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "pagetick")
	e := startOAuth(t, sig)
	puck, _, todo := pagePuck(t, e)
	e.enrollOwner(t)
	a, b := openEvents(t, e, puck), openEvents(t, e, puck)
	a.next(t, eventIs("todos", todo))
	b.next(t, eventIs("todos", todo))
	todos := e.server.signets["/mcp"]
	open, _ := todos.memory.OpenTodos(orchard())
	block := blockOf(t, e, puck, "todos")
	resp := pageEdit(t, e, puck, map[string]any{"edit_id": "edit-tick-0000000001", "ops": []any{map[string]any{"op": "tick", "block_id": block, "todo_id": todo, "base_version": open[0].VersionID}}})
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("tick: %d", resp.StatusCode)
	}
	b.next(t, func(ev sseEvent) bool { return ev.Event == "todos" && !strings.Contains(ev.Data, todo) })
	var via string
	store, _ := todos.memory.Store()
	if err := store.DB().Reader().QueryRow(`SELECT w.via FROM todo_versions v JOIN writes w ON w.write_id = v.write_id WHERE v.todo_id = ? AND v.state = 'done'`, todo).Scan(&via); err != nil || via != "page" {
		t.Fatalf("the tick's write: %q %v", via, err)
	}
	// A second tick of the done to-do writes nothing; a stale base is 409.
	if resp := pageEdit(t, e, puck, map[string]any{"edit_id": "edit-tick-0000000002", "ops": []any{map[string]any{"op": "tick", "block_id": block, "todo_id": todo, "base_version": open[0].VersionID}}}); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("second tick: %d", resp.StatusCode)
	}
	other := insertTodo(t, e, "Prune")
	if resp := pageEdit(t, e, puck, map[string]any{"edit_id": "edit-tick-0000000003", "ops": []any{map[string]any{"op": "tick", "block_id": block, "todo_id": other, "base_version": "tv-stale"}}}); resp.StatusCode != http.StatusConflict {
		t.Fatalf("stale tick: %d", resp.StatusCode)
	}
}

// currentRevisions is a record's only revision, what a correction
// supersedes in these tests.
func currentRevisions(t *testing.T, e *oauthEnv, record string) []string {
	t.Helper()
	items := tool(t, e, "get", map[string]any{"id": record})["record"].(map[string]any)["items"].([]any)
	return []string{items[len(items)-1].(map[string]any)["id"].(string)}
}

func orchard() memory.Scope { return memory.Scope{Kind: "project", ID: "orchard"} }

func blockOf(t *testing.T, e *oauthEnv, puck, typ string) string {
	t.Helper()
	for _, b := range tool(t, e, "get", map[string]any{"id": puck})["puck"].(map[string]any)["blocks"].([]any) {
		if b.(map[string]any)["type"] == typ {
			return b.(map[string]any)["block_id"].(string)
		}
	}
	t.Fatalf("no %s block", typ)
	return ""
}

// pageEdit posts edits as the signed-in page does.
func pageEdit(t *testing.T, e *oauthEnv, puck string, body any, header ...string) *http.Response {
	t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, publicURL+"/p/"+puck+"/edits", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", publicURL)
	req.Header.Set("X-CSRF-Token", e.csrf(t, puck))
	for i := 0; i+1 < len(header); i += 2 {
		if header[i+1] == "" {
			req.Header.Del(header[i])
		} else {
			req.Header.Set(header[i], header[i+1])
		}
	}
	resp, err := e.browser.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	// The body, read now so the connection is freed, stays readable.
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(got))
	return resp
}

// csrf reads the CSRF token a signed-in page carries.
func (e *oauthEnv) csrf(t *testing.T, puck string) string {
	t.Helper()
	_, page := get(t, e.browser, "/p/"+puck)
	const meta = `<meta name="csrf-token" content="`
	i := strings.Index(page, meta)
	if i < 0 {
		t.Fatalf("no CSRF token on the page")
	}
	rest := page[i+len(meta):]
	return rest[:strings.IndexByte(rest, '"')]
}

// The edit endpoint refuses anything but the signed-in page's own JSON.
func TestPageEditRefusals(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "pageedits")
	e := startOAuth(t, sig)
	puck, _, todo := pagePuck(t, e)
	e.enrollOwner(t)
	block := blockOf(t, e, puck, "todos")
	ok := map[string]any{"edit_id": "edit-refusal-0000001", "ops": []any{map[string]any{"op": "tick", "block_id": block, "todo_id": todo, "base_version": "x"}}}
	for name, c := range map[string]struct {
		header []string
		want   int
	}{
		"no CSRF":      {[]string{"X-CSRF-Token", ""}, http.StatusForbidden},
		"wrong CSRF":   {[]string{"X-CSRF-Token", "nope"}, http.StatusForbidden},
		"no Origin":    {[]string{"Origin", ""}, http.StatusForbidden},
		"other Origin": {[]string{"Origin", "https://evil.example"}, http.StatusForbidden},
		"form body":    {[]string{"Content-Type", "application/x-www-form-urlencoded"}, http.StatusUnsupportedMediaType},
		"text body":    {[]string{"Content-Type", "text/plain"}, http.StatusUnsupportedMediaType},
	} {
		if r := pageEdit(t, e, puck, ok, c.header...); r.StatusCode != c.want {
			t.Errorf("%s: %d, want %d", name, r.StatusCode, c.want)
		}
	}
	for name, body := range map[string]any{
		"short edit_id": map[string]any{"edit_id": "x", "ops": []any{map[string]any{"op": "tick"}}},
		"no ops":        map[string]any{"edit_id": "edit-refusal-0000002", "ops": []any{}},
		"unknown op":    map[string]any{"edit_id": "edit-refusal-0000003", "ops": []any{map[string]any{"op": "delete", "block_id": block}}},
		"unknown field": map[string]any{"edit_id": "edit-refusal-0000004", "ops": []any{}, "x": 1},
		"wrong block":   map[string]any{"edit_id": "edit-refusal-0000005", "ops": []any{map[string]any{"op": "html", "block_id": block, "html": "<p>x</p>"}}},
	} {
		if r := pageEdit(t, e, puck, body); r.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: %d", name, r.StatusCode)
		}
	}
	// An html edit from the page is sanitized as puck_save is, and written
	// via the page.
	html := blockOf(t, e, puck, "html")
	var version string
	for _, b := range tool(t, e, "get", map[string]any{"id": puck})["puck"].(map[string]any)["blocks"].([]any) {
		if b.(map[string]any)["block_id"] == html {
			version = b.(map[string]any)["version_id"].(string)
		}
	}
	if r := pageEdit(t, e, puck, map[string]any{"edit_id": "edit-html-0000000001", "ops": []any{map[string]any{"op": "html", "block_id": html, "base_version": version,
		"html": `<p>Edited<script>fetch(1)</script></p>`}}}); r.StatusCode != http.StatusNoContent {
		t.Fatalf("html edit: %d", r.StatusCode)
	}
	for _, b := range tool(t, e, "get", map[string]any{"id": puck})["puck"].(map[string]any)["blocks"].([]any) {
		if b.(map[string]any)["block_id"] == html && b.(map[string]any)["html"] != "<p>Edited</p>" {
			t.Fatalf("edited html: %v", b)
		}
	}
	if r := pageEdit(t, e, puck, map[string]any{"edit_id": "edit-html-0000000002", "ops": []any{map[string]any{"op": "html", "block_id": html, "base_version": version, "html": "<p>Again</p>"}}}); r.StatusCode != http.StatusConflict {
		t.Fatalf("stale html edit: %d", r.StatusCode)
	}
}

// Last-Event-ID resumes a stream with every block change after it and
// nothing before; the last event of a batch carries the new number.
func TestEventsResumeFromLastEventID(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "pageresume")
	e := startOAuth(t, sig)
	puck, _, _ := pagePuck(t, e)
	e.enrollOwner(t)
	tool(t, e, "puck_save", map[string]any{"request_id": "page-resume-0000001", "puck": map[string]any{"puck_id": puck, "title": "Renamed", "blocks": []any{
		map[string]any{"type": "html", "html": "<p>Added while away</p>"}}}})
	s := openEvents(t, e, puck, "Last-Event-ID", "1")
	block := s.next(t, func(ev sseEvent) bool { return ev.Event == "block" })
	if !strings.Contains(block.Data, "Added while away") || block.ID != "" {
		t.Fatalf("block event: %+v", block)
	}
	p := s.next(t, func(ev sseEvent) bool { return ev.Event == "puck" })
	if p.ID != "2" || !strings.Contains(p.Data, "Renamed") {
		t.Fatalf("puck event: %+v", p)
	}
	// Resuming from the current number sends no block again.
	s.cancel()
	again := openEvents(t, e, puck, "Last-Event-ID", "2")
	ev := again.next(t, func(ev sseEvent) bool { return ev.Event == "record" || ev.Event == "block" })
	if ev.Event == "block" {
		t.Fatalf("a block was repeated: %+v", ev)
	}
}

// A revoked session ends its streams.
func TestRevokedSessionEndsTheStream(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "pagerevoke")
	e := startOAuth(t, sig)
	puck, _, _ := pagePuck(t, e)
	e.enrollOwner(t)
	s := openEvents(t, e, puck)
	s.next(t, eventIs("record", ""))
	if _, err := e.server.state.DB.Writer.Exec("DELETE FROM owner_sessions"); err != nil {
		t.Fatal(err)
	}
	e.server.pages.Notify()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case _, open := <-s.events:
			if !open {
				return
			}
		case <-deadline:
			t.Fatal("the stream outlived its session")
		}
	}
}

// Stored files: the four raster types inline by their own bytes; anything
// else, SVG included, is a download; every response is inert.
func TestBlobDownloads(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "pageblobs")
	e := startOAuth(t, sig)
	e.enrollOwner(t)
	store, _ := e.server.signets["/mcp"].memory.Store()
	put := func(data []byte) string {
		var hash string
		actor := "Synthetic Owner"
		if _, err := store.DB().Write(context.Background(), signetdb.Provenance{DeviceID: e.server.signets["/mcp"].device, Actor: &actor, Via: signetdb.ViaCLI}, func(w *signetdb.Tx) error {
			var err error
			hash, err = w.PutBlob(data)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return hash
	}
	for name, c := range map[string]struct {
		data   []byte
		inline string
	}{
		"png":  {[]byte("\x89PNG\r\n\x1a\nrest"), "image/png"},
		"jpeg": {[]byte("\xff\xd8\xffrest"), "image/jpeg"},
		"gif":  {[]byte("GIF89arest"), "image/gif"},
		"webp": {[]byte("RIFF\x00\x00\x00\x00WEBPrest"), "image/webp"},
		"svg":  {[]byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`), ""},
		"html": {[]byte(`<html><script>alert(1)</script>`), ""},
	} {
		r, _ := get(t, e.browser, "/b/"+put(c.data))
		h := r.Header
		if r.StatusCode != 200 || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Content-Security-Policy") != filePolicy || h.Get("Cross-Origin-Resource-Policy") != "same-origin" {
			t.Errorf("%s: %d %v", name, r.StatusCode, h)
		}
		if c.inline != "" && (h.Get("Content-Type") != c.inline || h.Get("Content-Disposition") != "") {
			t.Errorf("%s inline: %v", name, h)
		}
		if c.inline == "" && (h.Get("Content-Type") != "application/octet-stream" || !strings.HasPrefix(h.Get("Content-Disposition"), "attachment")) {
			t.Errorf("%s download: %v", name, h)
		}
	}
	if r, _ := get(t, e.browser, "/b/"+strings.Repeat("0", 64)); r.StatusCode != http.StatusNotFound {
		t.Errorf("unknown blob: %d", r.StatusCode)
	}
}

// A puck ID in two served signets is refused with 409 and a health line,
// signed in; unsigned, it gets the same sign-in page as any ID. MCP tools
// resolve pucks only in their own signet.
func TestDuplicatePuckAcrossSignets(t *testing.T) {
	a, b := testfixture.NewServerSignet(t, "pagedupa"), testfixture.NewServerSignet(t, "pagedupb")
	e := startOAuth(t, a, b)
	g := e.server.signets["/s/a/mcp"]
	raw, _ := json.Marshal(map[string]any{"request_id": "page-dup-0000000001", "puck": map[string]any{"scope": orchardScope, "title": "Dup"}})
	res := g.call(context.Background(), pageAgent, "puck_save", raw)
	_, r, _ := envelope(t, textOf(res))
	puck := r["puck_id"].(string)
	other := e.server.signets["/s/b/mcp"]
	getRaw, _ := json.Marshal(map[string]any{"id": puck})
	if res := other.call(context.Background(), pageAgent, "get", getRaw); !res.IsError {
		t.Fatalf("signet b's get found signet a's puck: %s", textOf(res))
	}
	store, _ := other.memory.Store()
	if _, err := store.DB().Writer().Exec("INSERT INTO item_ids (id, type) VALUES (?, 'puck')", puck); err != nil {
		t.Fatal(err)
	}
	r1, b1 := get(t, e.agent, "/p/"+puck)
	if r1.StatusCode != 200 || !strings.Contains(b1, "open this page") {
		t.Fatalf("unsigned duplicate: %d", r1.StatusCode)
	}
	e.enrollOwner(t)
	if r, _ := get(t, e.browser, "/p/"+puck); r.StatusCode != http.StatusConflict {
		t.Fatalf("signed duplicate: %d", r.StatusCode)
	}
	rows, _ := e.server.upkeep.Health(context.Background())
	found := false
	for _, h := range rows {
		if h.Check == "puck links" && strings.Contains(h.Message, "signets a and b") || h.Check == "puck links" && strings.Contains(h.Message, "signets b and a") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no health line: %+v", rows)
	}
}

// #312 PR 4 attack review M1: record blocks added in a burst while a
// stream is open each get their live state, and never before their block
// event (the page drops a live state for a block it doesn't have yet).
func TestBlocksAddedInABurstGetTheirLiveState(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "pageburst")
	e := startOAuth(t, sig)
	puck, record, _ := pagePuck(t, e)
	e.enrollOwner(t)
	announced := map[string]bool{blockOf(t, e, puck, "record"): true} // on the rendered page
	s := openEvents(t, e, puck, "Last-Event-ID", "1")
	s.next(t, eventIs("record", "Mulch the quince"))
	const n = 30
	for i := range n {
		tool(t, e, "puck_save", map[string]any{"request_id": fmt.Sprintf("page-burst-%08d", i), "puck": map[string]any{"puck_id": puck, "blocks": []any{
			map[string]any{"type": "record", "record_id": record}}}})
	}
	live := map[string]bool{}
	deadline := time.After(10 * time.Second)
	for len(live) < n {
		select {
		case ev, open := <-s.events:
			if !open {
				t.Fatal("the stream ended")
			}
			var d struct {
				BlockID string `json:"block_id"`
			}
			_ = json.Unmarshal([]byte(ev.Data), &d)
			switch ev.Event {
			case "block":
				announced[d.BlockID] = true
			case "record":
				if !announced[d.BlockID] {
					t.Fatalf("live state for %s before its block event", d.BlockID)
				}
				live[d.BlockID] = true
			}
		case <-deadline:
			t.Fatalf("%d of %d added blocks got their live state", len(live)-1, n)
		}
	}
}

// #312 PR 4 attack review M2: a page edit is held to the same readable
// size as puck_save, so it can't make the puck unreadable over MCP.
func TestPageEditKeepsThePuckReadable(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "pagebig")
	e := startOAuth(t, sig)
	puck, _, _ := pagePuck(t, e)
	e.enrollOwner(t)
	html := blockOf(t, e, puck, "html")
	var version string
	for _, b := range tool(t, e, "get", map[string]any{"id": puck})["puck"].(map[string]any)["blocks"].([]any) {
		if b.(map[string]any)["block_id"] == html {
			version = b.(map[string]any)["version_id"].(string)
		}
	}
	big := "<p>" + strings.Repeat("quince ", 20000) + "</p>"
	if r := pageEdit(t, e, puck, map[string]any{"edit_id": "edit-big-0000000001", "ops": []any{map[string]any{"op": "html", "block_id": html, "base_version": version, "html": big}}}); r.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("a block get couldn't return: %d", r.StatusCode)
	}
	tool(t, e, "get", map[string]any{"id": puck})
}

// #312 PR 4 attack review L2: a resume point past the puck's sequence
// number resumes from now, so later changes still arrive.
func TestFutureResumePointStillGetsChanges(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "pagefuture")
	e := startOAuth(t, sig)
	puck, _, _ := pagePuck(t, e)
	e.enrollOwner(t)
	s := openEvents(t, e, puck, "Last-Event-ID", "999999999")
	s.next(t, eventIs("record", ""))
	tool(t, e, "puck_save", map[string]any{"request_id": "page-future-0000001", "puck": map[string]any{"puck_id": puck, "title": "Later"}})
	s.next(t, eventIs("puck", "Later"))
}

// #323 review M1: page edits queue on the signet's lock with agents' tool
// calls, so an owner's tick while an agent saves is never refused as busy.
func TestPageEditsQueueWithAgentSaves(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "pagequeue")
	e := startOAuth(t, sig)
	puck, _, _ := pagePuck(t, e)
	e.enrollOwner(t)
	block := blockOf(t, e, puck, "todos")
	const n = 20
	todos := make([]string, n)
	for i := range todos {
		todos[i] = insertTodo(t, e, fmt.Sprintf("Task %d", i))
	}
	open, _ := e.server.signets["/mcp"].memory.OpenTodos(orchard())
	versions := map[string]string{}
	for _, td := range open {
		versions[td.TodoID] = td.VersionID
	}
	csrf := e.csrf(t, puck)
	done := make(chan error, 1)
	go func() {
		for i := range n {
			raw, _ := json.Marshal(map[string]any{"request_id": fmt.Sprintf("queue-agent-%08d", i), "record": map[string]any{
				"kind": "fact", "summary": fmt.Sprintf("Agent note %d", i), "body": "x", "basis": "observation", "reason": "Synthetic", "scope": orchardScope}})
			if res := e.server.signets["/mcp"].call(context.Background(), pageAgent, "memory_save", raw); res.IsError {
				done <- fmt.Errorf("agent save %d: %s", i, textOf(res))
				return
			}
		}
		done <- nil
	}()
	for i, td := range todos {
		r := pageEdit(t, e, puck, map[string]any{"edit_id": fmt.Sprintf("edit-queue-%010d", i), "ops": []any{map[string]any{"op": "tick", "block_id": block, "todo_id": td, "base_version": versions[td]}}},
			"X-CSRF-Token", csrf)
		if r.StatusCode != http.StatusNoContent {
			t.Fatalf("tick %d while an agent saves: %d", i, r.StatusCode)
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// #323 review L2: every op of a batch is checked before any is written, so
// a batch with an op refused on its face ticks nothing.
func TestEditBatchIsCheckedFirst(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "pagebatch")
	e := startOAuth(t, sig)
	puck, _, todo := pagePuck(t, e)
	e.enrollOwner(t)
	open, _ := e.server.signets["/mcp"].memory.OpenTodos(orchard())
	html := blockOf(t, e, puck, "html")
	r := pageEdit(t, e, puck, map[string]any{"edit_id": "edit-batch-0000000001", "ops": []any{
		map[string]any{"op": "tick", "block_id": blockOf(t, e, puck, "todos"), "todo_id": todo, "base_version": open[0].VersionID},
		map[string]any{"op": "html", "block_id": html, "base_version": "x", "html": "<p>" + strings.Repeat("quince ", 20000) + "</p>"},
	}})
	if r.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("batch: %d", r.StatusCode)
	}
	if still, _ := e.server.signets["/mcp"].memory.OpenTodos(orchard()); len(still) != 1 {
		t.Fatalf("a refused batch ticked its to-do: %d open", len(still))
	}
}

// The page policy, word for word (the plan's layer 2, with what PR 6's
// browser test showed the real Excalidraw needs: data: images, for its
// stylesheet and for board images, which it draws from data URLs, and
// blob: images, for an image the owner inserts). No worker-src: the bundle
// never starts a worker.
func TestPagePolicyIsExact(t *testing.T) {
	want := "default-src 'none'; script-src 'nonce-N'; style-src 'self' 'nonce-N'; font-src 'self'; img-src 'self' data: blob:; " +
		"connect-src 'self'; frame-src 'none'; object-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'"
	if got := pagePolicy("N"); got != want {
		t.Fatalf("page policy:\n got %s\nwant %s", got, want)
	}
}
