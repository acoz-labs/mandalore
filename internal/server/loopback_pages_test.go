package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// The owner's pages under auth loopback-trust (#428,
// docs/changes/428-loopback-owner-pages/plan.md).

const (
	localURL  = "http://localhost:8730" // listen's port, as the docs configure it
	gateText  = "only direct requests from this machine"
	peerField = "Test-Peer" // sets the request's RemoteAddr
)

// loopbackEnv is a server reached over plain http with a browser's cookie
// jar. oauthEnv carries what the shared helpers (tool, captureText) read.
type loopbackEnv struct {
	*oauthEnv
	handler atomic.Value
	client  *http.Client
}

func loopbackConfig(t *testing.T, sigs ...testfixture.ServerSignet) Config {
	t.Helper()
	for _, sig := range sigs {
		nameBounties(t, sig, "orchard")
	}
	c := oauthConfig(t, sigs...)
	c.PublicURL, c.Auth, c.LocalScope = localURL, AuthLoopbackTrust, ScopeReadWrite
	return c
}

func startLoopback(t *testing.T, c Config) *loopbackEnv {
	t.Helper()
	l := &loopbackEnv{oauthEnv: &oauthEnv{}}
	l.serve(t, c)
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if peer := r.Header.Get(peerField); peer != "" {
			r.RemoteAddr = peer
			r.Header.Del(peerField)
		}
		l.handler.Load().(http.Handler).ServeHTTP(w, r)
	}))
	t.Cleanup(h.Close)
	transport := &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, h.Listener.Addr().String())
	}}
	t.Cleanup(transport.CloseIdleConnections)
	l.client = &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	l.signOut()
	return l
}

// serve runs a server for c in place of the running one, as a restart does.
func (l *loopbackEnv) serve(t *testing.T, c Config) {
	t.Helper()
	if l.server != nil {
		l.server.Close()
	}
	s, err := newServer(c, io.Discard, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	startUntilCleanup(t, context.Background(), s)
	l.config, l.server = c, s
	l.handler.Store(s.Handler())
}

func (l *loopbackEnv) signOut() { l.client.Jar, _ = cookiejar.New(nil) }

// do sends a request to public_url, with header pairs; "Host" sets the Host.
func (l *loopbackEnv) do(t *testing.T, method, path, body string, header ...string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, l.config.PublicURL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i+1 < len(header); i += 2 {
		if header[i] == "Host" {
			req.Host = header[i+1]
		} else {
			req.Header.Set(header[i], header[i+1])
		}
	}
	// An event stream never ends by itself: its headers are the answer.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resp, err := l.client.Do(req.WithContext(ctx))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK && strings.HasSuffix(path, "/events") {
		return resp, ""
	}
	text, _ := io.ReadAll(resp.Body)
	return resp, string(text)
}

func (l *loopbackEnv) ceremony(t *testing.T, name, token string, answer func(*testing.T, map[string]any) map[string]any) *http.Response {
	t.Helper()
	raw, _ := json.Marshal(map[string]string{"token": token})
	resp, text := l.do(t, http.MethodPost, "/owner/"+name+"/begin", string(raw), "Content-Type", "application/json")
	var begin struct {
		Ceremony string         `json:"ceremony"`
		Options  map[string]any `json:"options"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal([]byte(text), &begin) != nil {
		t.Fatalf("%s begin: %d %s", name, resp.StatusCode, text)
	}
	raw, _ = json.Marshal(answer(t, begin.Options))
	resp, text = l.do(t, http.MethodPost, "/owner/"+name+"/finish?ceremony="+url.QueryEscape(begin.Ceremony), string(raw), "Content-Type", "application/json")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s finish: %d %s", name, resp.StatusCode, text)
	}
	return resp
}

// enroll registers a new passkey at public_url through a one-time link,
// which also signs the browser in.
func (l *loopbackEnv) enroll(t *testing.T, replace bool) {
	t.Helper()
	link, _, err := EnrollOwner(l.config, replace)
	if err != nil {
		t.Fatal(err)
	}
	path, token, _ := strings.Cut(link, "#")
	if path != l.config.PublicURL+"/owner/enroll" {
		t.Fatalf("enrollment link: %s", path)
	}
	l.passkey = newPasskey(t)
	l.passkey.origin = l.config.PublicURL
	l.ceremony(t, "register", token, l.passkey.create)
}

func (l *loopbackEnv) signIn(t *testing.T) *http.Response {
	t.Helper()
	l.signOut()
	return l.ceremony(t, "login", "", l.passkey.get)
}

func (l *loopbackEnv) cookie(t *testing.T) *http.Cookie {
	t.Helper()
	u, _ := url.Parse(l.config.PublicURL)
	for _, c := range l.client.Jar.Cookies(u) {
		if c.Name == l.server.owner.cookie.Name {
			return c
		}
	}
	t.Fatal("the browser holds no session cookie")
	return nil
}

// signedIn reports whether a page answers as to the owner.
func (l *loopbackEnv) signedIn(t *testing.T, path string, header ...string) bool {
	t.Helper()
	resp, page := l.do(t, http.MethodGet, path, "", header...)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s: %d %s", path, resp.StatusCode, page)
	}
	return !strings.Contains(page, `id="login"`)
}

// mcp calls a tool over HTTP with no token.
func (l *loopbackEnv) mcp(t *testing.T, path, name string, args any, header ...string) (int, map[string]any) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	resp, text := l.do(t, http.MethodPost, path, string(body), append([]string{"Content-Type", "application/json",
		"Accept", "application/json, text/event-stream", "Mcp-Protocol-Version", "2025-11-25"}, header...)...)
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, nil
	}
	if _, data, ok := strings.Cut(text, "data: "); ok {
		text, _, _ = strings.Cut(data, "\n")
	}
	var v struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(text), &v); err != nil || len(v.Result.Content) == 0 {
		t.Fatalf("%s: no tool result: %s", name, text)
	}
	ok, r, code := envelope(t, v.Result.Content[0].Text)
	if !ok {
		t.Fatalf("%s: %s", name, code)
	}
	return resp.StatusCode, r
}

// edit is one owner edit that adds a rectangle, as the page sends it.
func (l *loopbackEnv) edit(block, id string) string {
	raw, _ := json.Marshal(map[string]any{"edit_id": "loopback-edit-" + id, "ops": []any{map[string]any{"op": "elements", "block_id": block, "elements": []any{pageRect(id, 40, 1)}}}})
	return string(raw)
}

func (l *loopbackEnv) editHeader(t *testing.T) []string {
	return []string{"Content-Type", "application/json", "Origin", l.config.PublicURL, "X-CSRF-Token", csrfFor(l.cookie(t).Value)}
}

func (l *loopbackEnv) boardSeq(t *testing.T, puck string) any {
	return tool(t, l.oauthEnv, "get", map[string]any{"id": puck})["puck"].(map[string]any)["seq"]
}

// Criteria 1 to 5: the owner enrolls, signs in, reads and edits a board
// that an agent reads and edits with no token, before and after; and no
// endpoint for clients exists.
func TestLoopbackOwnerPages(t *testing.T) {
	a, b := testfixture.NewServerSignet(t, "loopa"), testfixture.NewServerSignet(t, "loopb")
	l := startLoopback(t, loopbackConfig(t, a, b))
	puck, block := pagePuckAt(t, l, "/s/a/mcp")
	mcpWorks := func(when string) {
		for _, host := range []string{"127.0.0.1:8730", "localhost:8730"} {
			for _, path := range []string{"/s/a/mcp", "/s/b/mcp"} {
				if status, r := l.mcp(t, path, "bounty_list", map[string]any{}, "Host", host); status != http.StatusOK || len(r) == 0 {
					t.Errorf("%s: MCP %s on %s: %d %v", when, path, host, status, r)
				}
			}
		}
		if status, _ := l.mcp(t, "/s/a/mcp", "bounty_list", map[string]any{}, "Host", "[::1]:8730"); status != http.StatusUnauthorized {
			t.Errorf("%s: MCP on [::1]: %d, want 401 as before", when, status)
		}
	}
	mcpWorks("before enrollment")
	if l.signedIn(t, "/p/"+puck) {
		t.Fatal("a board opened with no passkey enrolled")
	}
	l.enroll(t, false)
	mcpWorks("after enrollment")
	l.signOut()
	if l.signedIn(t, "/p/"+puck) {
		t.Fatal("a board opened signed out")
	}
	got := l.signIn(t).Header.Get("Set-Cookie")
	if name, rest, _ := strings.Cut(got, "="); name != "mandalore-owner-8730" || rest[secretLen:] != "; Path=/; Max-Age=43200; HttpOnly; SameSite=Lax" {
		t.Errorf("session cookie: %s", strings.ReplaceAll(got, rest[:min(secretLen, len(rest))], "…"))
	}
	if !l.signedIn(t, "/p/"+puck) {
		t.Fatal("the board didn't open after sign-in")
	}

	// Live both ways. The stream opens with the owner's cookie.
	stream := l.events(t, puck)
	stream.next(t, eventIs("scene", "r1"))
	seq := l.boardSeqAt(t, "/s/a/mcp", puck)
	l.mcp(t, "/s/a/mcp", "puck_save", map[string]any{"request_id": "loopback-live-000001", "puck": map[string]any{"puck_id": puck,
		"blocks": []any{map[string]any{"block_id": block, "base_seq": seq, "partial": true, "elements": []any{rect("agent-live", 300)}}}}})
	stream.next(t, eventIs("elements", "agent-live"))
	if resp, text := l.do(t, http.MethodPost, "/p/"+puck+"/edits", l.edit(block, "owner-live"), l.editHeader(t)...); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("owner edit: %d %s", resp.StatusCode, text)
	}
	_, r := l.mcp(t, "/s/a/mcp", "get", map[string]any{"id": block})
	if raw, _ := json.Marshal(r); !strings.Contains(string(raw), "owner-live") {
		t.Error("an agent's get lacks the owner's edit")
	}
	if _, r := l.mcp(t, "/s/a/mcp", "puck_render", map[string]any{"puck_id": puck, "format": "svg"}); r["element_count"] != float64(3) {
		t.Errorf("puck_render shows %v elements, want 3", r["element_count"])
	}

	// Criterion 5, on the Host that serves the owner's endpoints.
	if resp, _ := l.do(t, http.MethodGet, "/owner/enroll", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("/owner/enroll: %d", resp.StatusCode)
	}
	for _, path := range []string{"/register", "/authorize", "/consent", "/token", "/revoke",
		"/.well-known/oauth-authorization-server", "/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/s/a/mcp"} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			if resp, _ := l.do(t, method, path, ""); resp.StatusCode != http.StatusNotFound {
				t.Errorf("%s %s: %d, want 404", method, path, resp.StatusCode)
			}
		}
	}
}

func pagePuckAt(t *testing.T, l *loopbackEnv, path string) (puck, block string) {
	t.Helper()
	_, r := l.mcp(t, path, "puck_save", map[string]any{"request_id": "loopback-puck-0000001", "puck": map[string]any{"scope": orchardScope, "title": "Orchard",
		"blocks": []any{map[string]any{"type": "board", "elements": []any{rect("r1", 10)}}}}})
	return r["puck_id"].(string), r["blocks"].([]any)[0].(map[string]any)["block_id"].(string)
}

func (l *loopbackEnv) boardSeqAt(t *testing.T, path, puck string) any {
	t.Helper()
	_, r := l.mcp(t, path, "get", map[string]any{"id": puck})
	return r["puck"].(map[string]any)["seq"]
}

// events opens a page's stream on public_url; openEvents dials https.
func (l *loopbackEnv) events(t *testing.T, puck string) *sse {
	t.Helper()
	base := l.client.Transport
	e := &oauthEnv{browser: &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		r = r.Clone(r.Context())
		r.URL, _ = url.Parse(l.config.PublicURL + r.URL.Path)
		r.Host = ""
		r.AddCookie(l.cookie(t))
		return base.RoundTrip(r)
	})}}
	return openEvents(t, e, puck)
}

// ownerRequests is one request the signed-in owner can make to each kind of
// owner path, with the status it gets.
type ownerRequest struct {
	method, path, body string
	header             []string
	want               int
}

func (l *loopbackEnv) ownerRequests(t *testing.T) (puck string, reqs []ownerRequest) {
	t.Helper()
	puck, block := pagePuck(t, l.oauthEnv)
	chain := captureText(t, l.oauthEnv, "loopback-chain-00001", "Graft in early spring.")
	record := tool(t, l.oauthEnv, "memory_save", map[string]any{"request_id": "loopback-record-0001", "record": map[string]any{
		"kind": "decision", "summary": "Graft in spring", "body": "Whip and tongue.", "basis": "user-direction", "reason": "Synthetic", "scope": orchardScope}})
	l.enroll(t, false)
	_, page := l.do(t, http.MethodGet, "/p/"+puck, "")
	_, asset, ok := strings.Cut(page, `"/h/`)
	asset, _, _ = strings.Cut(asset, `"`)
	if !ok {
		t.Fatal("the board page names no asset")
	}
	jsonBody := []string{"Content-Type", "application/json"}
	reqs = []ownerRequest{
		{"GET", "/p/" + puck, "", nil, 200},
		{"GET", "/p/" + puck + "/events", "", nil, 200},
		{"GET", "/p/" + puck + "/render.svg", "", nil, 200},
		{"GET", "/p/" + puck + "/render.png", "", nil, 200},
		{"GET", "/p/" + puck + "/records/" + record["record_id"].(string), "", nil, 200},
		{"POST", "/p/" + puck + "/edits", l.edit(block, "gate-edit"), l.editHeader(t), 204},
		{"GET", "/c/" + chain["chaincode_id"].(string), "", nil, 200},
		{"GET", strings.TrimPrefix(chain["link"].(string), localURL), "", nil, 200},
		{"GET", "/h/" + asset, "", nil, 200},
		{"GET", "/creed", "", nil, 200},
		{"GET", "/owner/enroll", "", nil, 200},
		{"POST", "/owner/login/begin", "{}", jsonBody, 200},
		// Past the gate, these three refuse for want of a ceremony or token.
		{"POST", "/owner/login/finish", "{}", jsonBody, 403},
		{"POST", "/owner/register/begin", "{}", jsonBody, 403},
		{"POST", "/owner/register/finish", "{}", jsonBody, 403},
	}
	return puck, reqs
}

// Criterion 6: a proxied request, or one from another machine, is refused
// on every owner path before anything else. Each refusal's control is the
// same request sent directly.
func TestLoopbackOwnerGate(t *testing.T) {
	l := startLoopback(t, loopbackConfig(t, testfixture.NewServerSignet(t, "loopgate")))
	puck, reqs := l.ownerRequests(t)
	before := l.boardSeq(t, puck)
	refusals := [][]string{{peerField, "192.0.2.1:50000"}, {"X-Some-Proxy-Forwarded-Thing", "x"}}
	for _, h := range forwardingHeaders {
		refusals = append(refusals, []string{h, "203.0.113.9"})
	}
	for _, r := range reqs {
		for _, extra := range refusals {
			resp, text := l.do(t, r.method, r.path, r.body, append(append([]string{}, r.header...), extra...)...)
			if resp.StatusCode != http.StatusForbidden || !strings.Contains(text, gateText) {
				t.Errorf("%s %s with %s: %d %.80s", r.method, r.path, extra[0], resp.StatusCode, text)
			}
		}
	}
	if now := l.boardSeq(t, puck); now != before {
		t.Errorf("a refused edit moved the board from %v to %v", before, now)
	}
	for _, r := range reqs {
		if resp, text := l.do(t, r.method, r.path, r.body, r.header...); resp.StatusCode != r.want || strings.Contains(text, gateText) {
			t.Errorf("control %s %s: %d, want %d: %.120s", r.method, r.path, resp.StatusCode, r.want, text)
		}
	}
	if l.boardSeq(t, puck) == before {
		t.Error("the control edit changed nothing")
	}
}

// Criterion 6's other refusals, each one change from an edit that works.
func TestLoopbackPageRefusals(t *testing.T) {
	l := startLoopback(t, loopbackConfig(t, testfixture.NewServerSignet(t, "looprefuse")))
	puck, block := pagePuck(t, l.oauthEnv)
	l.enroll(t, false)
	before := l.boardSeq(t, puck)
	path, body, header := "/p/"+puck+"/edits", l.edit(block, "refused"), l.editHeader(t)
	for name, c := range map[string]struct {
		change []string
		want   int
	}{
		"another localhost port's Origin": {[]string{"Origin", "http://localhost:9999"}, 403},
		"foreign Origin":                  {[]string{"Origin", "https://other.example"}, 403},
		"unknown Host":                    {[]string{"Host", "other.example"}, 404},
		"wrong CSRF token":                {[]string{"X-CSRF-Token", "nope"}, 403},
	} {
		if resp, text := l.do(t, http.MethodPost, path, body, append(append([]string{}, header...), c.change...)...); resp.StatusCode != c.want || strings.Contains(text, gateText) {
			t.Errorf("%s: %d %s, want %d", name, resp.StatusCode, text, c.want)
		}
	}
	jar := l.client.Jar
	l.signOut()
	if resp, _ := l.do(t, http.MethodPost, path, body, header...); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("no session: %d", resp.StatusCode)
	}
	if now := l.boardSeq(t, puck); now != before {
		t.Errorf("a refused edit moved the board from %v to %v", before, now)
	}
	l.client.Jar = jar
	if resp, text := l.do(t, http.MethodPost, path, body, header...); resp.StatusCode != http.StatusNoContent {
		t.Errorf("control: %d %s", resp.StatusCode, text)
	}
}

// With local_scope read, MCP can't write and the signed-in owner still can
// (the owner's decision of 2026-12-16, stated in docs/server.md).
func TestLoopbackReadScopeOwnerEdits(t *testing.T) {
	c := loopbackConfig(t, testfixture.NewServerSignet(t, "loopread"))
	c.LocalScope = ScopeRead
	l := startLoopback(t, c)
	puck, block := pagePuck(t, l.oauthEnv)
	l.enroll(t, false)
	save := func(id string) string {
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "puck_save", "arguments": map[string]any{
			"request_id": "loopback-read-00000" + id, "puck": map[string]any{"puck_id": puck, "title": "Renamed " + id}}}})
		_, text := l.do(t, http.MethodPost, "/mcp", string(body), "Content-Type", "application/json",
			"Accept", "application/json, text/event-stream", "Mcp-Protocol-Version", "2025-11-25")
		return text
	}
	before := l.boardSeq(t, puck)
	if text := save("1"); !strings.Contains(text, `unknown tool`) || l.boardSeq(t, puck) != before {
		t.Errorf("a read-only local client's save: %s", text)
	}
	if resp, text := l.do(t, http.MethodPost, "/p/"+puck+"/edits", l.edit(block, "owner"), l.editHeader(t)...); resp.StatusCode != http.StatusNoContent {
		t.Errorf("owner edit: %d %s", resp.StatusCode, text)
	}
	// The control: the same save with read-write.
	c.LocalScope = ScopeReadWrite
	l.serve(t, c)
	if text := save("2"); !strings.Contains(text, `\"ok\":true`) {
		t.Errorf("the same save with read-write: %s", text)
	}
}

// A page opened on another loopback name goes to public_url, where the
// passkey works, and never to a host the request names.
func TestLoopbackRedirect(t *testing.T) {
	l := startLoopback(t, loopbackConfig(t, testfixture.NewServerSignet(t, "loopredir")))
	for _, host := range []string{"127.0.0.1:8730", "[::1]:8730"} {
		for _, path := range []string{"/p/puck-x?at=a%2Fb", "/c/x", "/b/x", "/h/x", "/owner/enroll", "/creed", "/p/a%2Fb", "/p//other.example/x"} {
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				resp, _ := l.do(t, method, path, "", "Host", host)
				if got := resp.Header.Get("Location"); resp.StatusCode != http.StatusFound || got != localURL+path {
					t.Errorf("%s %s on %s: %d to %q", method, path, host, resp.StatusCode, got)
				}
			}
		}
		if resp, _ := l.do(t, http.MethodPost, "/owner/login/begin", "{}", "Host", host, "Content-Type", "application/json"); resp.StatusCode == http.StatusFound {
			t.Errorf("a POST on %s was redirected", host)
		}
	}
	// A request target that is a full URL: net/http takes the Host from it.
	raw := func(target string) (int, string) {
		r := httptest.NewRequest(http.MethodGet, target, nil)
		r.RequestURI, r.RemoteAddr = target, "127.0.0.1:50000"
		w := httptest.NewRecorder()
		l.server.Handler().ServeHTTP(w, r)
		return w.Code, w.Header().Get("Location")
	}
	if code, to := raw("http://127.0.0.1:8730/p/x?y=1"); code != http.StatusFound || to != localURL+"/p/x?y=1" {
		t.Errorf("a full URL on an allowed host: %d to %q", code, to)
	}
	if code, to := raw("http://other.example/p/x"); code != http.StatusNotFound || to != "" {
		t.Errorf("a full URL naming another host: %d to %q, want 404 from the Host check", code, to)
	}
	if status, _ := l.mcp(t, "/mcp", "bounty_list", map[string]any{}, "Host", "127.0.0.1:8730"); status != http.StatusOK {
		t.Errorf("MCP on 127.0.0.1: %d", status)
	}
	// auth oauth serves its pages on each allowed host, as before.
	c := l.config
	c.Auth, c.LocalScope = AuthOAuth, ""
	l.serve(t, c)
	if resp, _ := l.do(t, http.MethodGet, "/creed", "", "Host", "127.0.0.1:8730"); resp.StatusCode == http.StatusFound {
		t.Error("auth oauth redirected")
	}
}

// Criterion 7: an IP public_url starts, serves MCP, refuses enrollment and
// says why its pages can't open.
func TestLoopbackIPPublicURL(t *testing.T) {
	for _, public := range []string{"http://127.0.0.1:8730", "http://[::1]:8730"} {
		c := loopbackConfig(t, testfixture.NewServerSignet(t, "loopip"))
		c.PublicURL = public
		l := startLoopback(t, c)
		if status, _ := l.mcp(t, "/mcp", "bounty_list", map[string]any{}, "Host", "127.0.0.1:8730"); status != http.StatusOK {
			t.Errorf("%s: MCP: %d", public, status)
		}
		for _, path := range []string{"/p/x", "/c/x", "/b/x", "/h/x", "/owner/enroll", "/owner/login/begin", "/creed"} {
			if resp, text := l.do(t, http.MethodGet, path, ""); resp.StatusCode != http.StatusNotFound || !strings.Contains(text, "public_url to be "+localURL) {
				t.Errorf("%s%s: %d %s", public, path, resp.StatusCode, text)
			}
		}
		if _, _, err := EnrollOwner(c, false); err == nil || !strings.Contains(err.Error(), "set public_url to "+localURL) {
			t.Errorf("%s: enroll: %v", public, err)
		}
	}
	c := testConfig(t, testfixture.NewServerSignet(t, "looptest"))
	if _, _, err := EnrollOwner(c, false); err == nil {
		t.Error("enrollment ran under insecure-test")
	}
}

// The pages' policies keep script off the token-free MCP endpoint, and only
// there: auth oauth's headers stay as they were.
func TestLoopbackPageHeaders(t *testing.T) {
	l := startLoopback(t, loopbackConfig(t, testfixture.NewServerSignet(t, "loopheaders")))
	puck, _ := pagePuck(t, l.oauthEnv)
	chain := "/c/" + captureText(t, l.oauthEnv, "loopback-chain-00001", "Graft in early spring.")["chaincode_id"].(string)
	l.enroll(t, false)
	check := func(mode, board, owner, opener string) {
		t.Helper()
		connect := func(path string) string {
			resp, _ := l.do(t, http.MethodGet, path, "")
			if got := resp.Header.Get("Cross-Origin-Opener-Policy"); resp.StatusCode != 200 || got != opener {
				t.Errorf("%s %s: %d, opener policy %q, want %q", mode, path, resp.StatusCode, got, opener)
			}
			_, rest, _ := strings.Cut(resp.Header.Get("Content-Security-Policy"), "connect-src ")
			rest, _, _ = strings.Cut(rest, ";")
			return rest
		}
		for path, want := range map[string]string{"/p/" + puck: board, "/owner/enroll": owner, "/creed": owner, chain: "'none'"} {
			if got := connect(path); got != want {
				t.Errorf("%s %s: connect-src %q, want %q", mode, path, got, want)
			}
		}
		jar := l.client.Jar
		l.signOut()
		if got := connect("/p/" + puck); got != owner {
			t.Errorf("%s sign-in page: connect-src %q, want %q", mode, got, owner)
		}
		l.client.Jar = jar
	}
	check("loopback-trust", localURL+"/p/ "+localURL+"/b/ "+localURL+"/h/", localURL+"/owner/", "same-origin")
	c := l.config
	c.Auth, c.LocalScope = AuthOAuth, ""
	l.serve(t, c)
	check("oauth", "'self'", "'self'", "")
}

// A1's cookie rule: only plain http on loopback goes without Secure.
func TestOwnerCookieRule(t *testing.T) {
	for public, want := range map[string]http.Cookie{
		"http://localhost:8730":      {Name: "mandalore-owner-8730"},
		"http://localhost":           {Name: "mandalore-owner"},
		"https://localhost:8730":     {Name: sessionCookie, Secure: true},
		"https://memory.example.com": {Name: sessionCookie, Secure: true},
		"http://memory.example.com":  {Name: sessionCookie, Secure: true}, // refused by Validate
	} {
		u, _ := url.Parse(public)
		if got := ownerCookie(u); got.Name != want.Name || got.Secure != want.Secure {
			t.Errorf("%s: %s, Secure %t", public, got.Name, got.Secure)
		}
	}
}

// Another localhost server can plant a cookie of the same name that the
// browser sends first; it doesn't hide the owner's session. Another name,
// the https one among them, is no session here.
func TestPlantedCookieDoesNotSignOut(t *testing.T) {
	l := startLoopback(t, loopbackConfig(t, testfixture.NewServerSignet(t, "loopplant")))
	puck, _ := pagePuck(t, l.oauthEnv)
	l.enroll(t, false)
	c := l.cookie(t)
	l.signOut()
	for name, tc := range map[string]struct {
		cookie string
		want   bool
	}{
		"the session":           {c.Name + "=" + c.Value, true},
		"short junk first":      {c.Name + "=junk; " + c.Name + "=" + c.Value, true},
		"full-length junk":      {c.Name + "=" + strings.Repeat("x", secretLen) + "; " + c.Name + "=" + c.Value, true},
		"junk alone":            {c.Name + "=" + strings.Repeat("x", secretLen), false},
		"the https name":        {sessionCookie + "=" + c.Value, false},
		"another server's port": {"mandalore-owner-9999=" + c.Value, false},
	} {
		if got := l.signedIn(t, "/p/"+puck, "Cookie", tc.cookie); got != tc.want {
			t.Errorf("%s: signed in %t, want %t", name, got, tc.want)
		}
	}
}

// Switching the same state to auth oauth: the passkey and the session carry
// over, MCP then needs a token, and a page request through a proxy, refused
// under loopback-trust, is served as oauth always did. --replace ends a
// session (the docs' advice before a switch).
func TestSwitchLoopbackToOAuth(t *testing.T) {
	l := startLoopback(t, loopbackConfig(t, testfixture.NewServerSignet(t, "loopswitch")))
	puck, _ := pagePuck(t, l.oauthEnv)
	l.enroll(t, false)
	c := l.config
	c.Auth, c.LocalScope = AuthOAuth, ""
	l.serve(t, c)
	if !l.signedIn(t, "/p/"+puck) {
		t.Error("the session didn't carry over; correct docs/server.md")
	}
	if got := l.signIn(t).Header.Get("Set-Cookie"); strings.Contains(got, "Secure") || !strings.HasPrefix(got, "mandalore-owner-8730=") {
		t.Error("oauth on http loopback sets another cookie than loopback-trust")
	}
	if !l.signedIn(t, "/p/"+puck, "X-Forwarded-For", "203.0.113.9") {
		t.Error("auth oauth refused a proxied page request")
	}
	if status, _ := l.mcp(t, "/mcp", "bounty_list", map[string]any{}); status != http.StatusUnauthorized {
		t.Errorf("MCP without a token under oauth: %d", status)
	}
	old := l.cookie(t)
	l.enroll(t, true)
	if !l.signedIn(t, "/p/"+puck) {
		t.Error("the new passkey's session isn't signed in")
	}
	l.signOut()
	if l.signedIn(t, "/p/"+puck, "Cookie", old.Name+"="+old.Value) {
		t.Error("a session from before --replace still works")
	}
}

// linkNotes calls every tool that returns an owner-page link and gives each
// result's link_note, "" when it has none.
func (l *loopbackEnv) linkNotes(t *testing.T, run string) map[string]string {
	t.Helper()
	e, notes := l.oauthEnv, map[string]string{}
	note := func(name string, r map[string]any) {
		if _, ok := r["link"].(string); !ok && name != "search" && name != "bounty_prime" {
			t.Errorf("%s: no link", name)
		}
		notes[name], _ = r["link_note"].(string)
	}
	puck := tool(t, e, "puck_save", map[string]any{"request_id": "note-puck-000000" + run, "puck": map[string]any{"scope": orchardScope, "title": "Grafting plan",
		"blocks": []any{map[string]any{"type": "board", "elements": []any{map[string]any{"id": "t" + run, "type": "text", "x": 10, "y": 10, "width": 200, "height": 30, "text": "Grafting plan " + run}}}}}})
	note("puck_save", puck)
	id := puck["puck_id"].(string)
	read := tool(t, e, "get", map[string]any{"id": id})["puck"].(map[string]any)
	note("get puck", read)
	note("get block", tool(t, e, "get", map[string]any{"id": read["blocks"].([]any)[0].(map[string]any)["block_id"]})["block"].(map[string]any))
	note("puck_render", tool(t, e, "puck_render", map[string]any{"puck_id": id, "format": "svg"}))
	chain := captureText(t, e, "note-chain-00000"+run, "Graft in early spring, run "+run)
	note("chaincode_capture", chain)
	note("chaincode_capture replay", captureText(t, e, "note-chain-00000"+run, "Graft in early spring, run "+run))
	note("get chaincode", tool(t, e, "get", map[string]any{"id": chain["chaincode_id"]})["chaincode"].(map[string]any))
	att := tool(t, e, "attachment_save", map[string]any{"request_id": "note-attach-0000" + run, "attachment": map[string]any{"scope": orchardScope,
		"name": "notes" + run + ".md", "media_type": "text/markdown", "content": base64.StdEncoding.EncodeToString([]byte("Grafting notes " + run))}})
	note("attachment_save", att)
	note("get attachment", tool(t, e, "get", map[string]any{"id": att["attachment_id"]})["attachment"].(map[string]any))
	if err := l.server.signets["/mcp"].memory.FlushAllBoardText(); err != nil {
		t.Fatal(err)
	}
	found := tool(t, e, "search", map[string]any{"query": "Grafting plan", "in": []string{"puck"}})
	if hits, _ := found["pucks"].([]any); len(hits) == 0 {
		t.Error("search found no puck")
	}
	note("search", found)
	prime := tool(t, e, "bounty_prime", map[string]any{"scope": orchardScope})
	if pucks, _ := prime["pucks"].([]any); len(pucks) == 0 {
		t.Error("bounty_prime lists no puck")
	}
	note("bounty_prime", prime)
	// No page link, no note.
	if r := tool(t, e, "search", map[string]any{"query": "Grafting plan"}); r["link_note"] != nil {
		t.Error("a search with no puck hits has a link_note")
	}
	return notes
}

// Criterion 8: every page link a tool returns says what still stands
// between the owner and the page, and nothing once the passkey exists.
func TestLinkNotes(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "loopnotes")
	c := loopbackConfig(t, sig)
	c.PublicURL = "http://127.0.0.1:8730"
	l := startLoopback(t, c)
	want := func(state, run string, has ...string) {
		t.Helper()
		for name, got := range l.linkNotes(t, run) {
			if len(has) == 0 && got != "" {
				t.Errorf("%s: %s has link_note %q", state, name, got)
			}
			for _, part := range has {
				if !strings.Contains(got, part) {
					t.Errorf("%s: %s's link_note lacks %q: %q", state, name, part, got)
				}
			}
		}
	}
	want("IP public_url", "0001", "Set public_url to "+localURL, "restart the server", "server owner enroll --config FILE", "ask for the page's link again")
	c.PublicURL = localURL
	l.serve(t, c)
	want("no passkey", "0002", "needs owner enrollment", "server owner enroll --config FILE")
	l.enroll(t, false)
	want("enrolled", "0003")
	c.Auth, c.LocalScope = AuthOAuth, ""
	l.serve(t, c)
	if _, _, err := EnrollOwner(c, true); err != nil {
		t.Fatal(err)
	}
	want("oauth", "0004")
}

// A passkey binds to its host: one enrolled for another doesn't open these
// pages, and the note says so until a passkey for this host is added. The
// port doesn't matter, and a passkey without its client data counts.
func TestLinkNoteAfterAMove(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "loopmove")
	nameBounties(t, sig, "orchard")
	e := startOAuthConfig(t, oauthConfig(t, sig))
	e.enrollOwner(t)
	e.server.Close()
	c := e.config
	c.PublicURL, c.Auth, c.LocalScope = localURL, AuthLoopbackTrust, ScopeReadWrite
	l := startLoopback(t, c)
	if got := l.server.linkNote(); !strings.Contains(got, "enrolled for another host name") || !strings.Contains(got, "server owner enroll --config FILE") {
		t.Fatalf("after the move: %q", got)
	}
	l.enroll(t, false)
	if got := l.server.linkNote(); got != "" {
		t.Errorf("after enrolling here: %q", got)
	}
	l.signIn(t)
	credentials := func() (n int) {
		if err := l.server.owner.store.view(func(st *oauthState) error { n = len(st.Owner.Credentials); return nil }); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := credentials(); n != 2 {
		t.Errorf("enroll kept %d passkeys, want the old one too", n)
	}
	l.enroll(t, true)
	if n := credentials(); n != 1 || l.server.linkNote() != "" {
		t.Errorf("enroll --replace left %d passkeys, note %q", n, l.server.linkNote())
	}

	c.Listen, c.PublicURL = "127.0.0.1:8731", "http://localhost:8731"
	l.serve(t, c)
	if got := l.server.linkNote(); got != "" {
		t.Errorf("a new port: %q", got)
	}
	strip := func(data []byte) {
		if err := l.server.owner.store.update(func(st *oauthState) error {
			st.Owner.Credentials[0].Attestation.ClientDataJSON = data
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, data := range []string{"", "not JSON", `{"origin":""}`} {
		strip([]byte(data))
		if got := l.server.linkNote(); got != "" {
			t.Errorf("client data %q: %q", data, got)
		}
	}
	// The control: the same edit naming another host brings the note back.
	strip([]byte(`{"origin":"https://memory.example.com"}`))
	if l.server.linkNote() == "" {
		t.Error("another host's client data has no note")
	}
}

// The note counts against every byte budget.
func TestLinkNoteFitsTheBudgets(t *testing.T) {
	c := loopbackConfig(t, testfixture.NewServerSignet(t, "loopbudget"))
	c.PublicURL = "http://127.0.0.1:8730" // the longest note
	l := startLoopback(t, c)
	l.linkNotes(t, "0001")
	for i := range 12 {
		tool(t, l.oauthEnv, "journal_add", map[string]any{"request_id": "budget-journal-000" + string(rune('a'+i)), "entry": map[string]any{
			"kind": "outcome", "scope": orchardScope, "summary": "Grafting day " + string(rune('a'+i)) + ": " + strings.Repeat("whip and tongue, ", 15)}})
	}
	noted := 0
	for budget := 1024; budget <= 8192; budget += 97 {
		raw, _ := json.Marshal(map[string]any{"scope": orchardScope, "budget_bytes": budget})
		text := textOf(l.server.signets["/mcp"].call(context.Background(), pageAgent, "bounty_prime", raw))
		ok, r, _ := envelope(t, text)
		if !ok {
			continue // too small for the bounty itself
		}
		pucks, _ := r["pucks"].([]any)
		if len(text) > budget || (r["link_note"] != nil) != (len(pucks) > 0) {
			t.Errorf("budget %d: %d bytes, %d pucks, note %v", budget, len(text), len(pucks), r["link_note"])
		}
		if r["link_note"] != nil {
			noted++
		}
	}
	if noted == 0 {
		t.Error("no packet held the note")
	}
	// Results that fill their page: search's puck hits, and a board read.
	call := func(name string, args map[string]any) (string, map[string]any) {
		raw, _ := json.Marshal(args)
		text := textOf(l.server.signets["/mcp"].call(context.Background(), pageAgent, name, raw))
		_, r, _ := envelope(t, text)
		return text, r
	}
	var full map[string]any
	for part := range 2 {
		var many []any
		for i := range 150 {
			id := part*150 + i
			many = append(many, map[string]any{"id": fmt.Sprintf("many-%d", id), "type": "text", "x": id, "y": 10, "width": 200, "height": 30, "text": fmt.Sprintf("Scion %d %s", id, strings.Repeat("scion wood ", 12))})
		}
		full = tool(t, l.oauthEnv, "puck_save", map[string]any{"request_id": fmt.Sprintf("budget-board-%06d", part), "puck": map[string]any{"scope": orchardScope, "title": "Grafting plan",
			"blocks": []any{map[string]any{"type": "board", "elements": many}}}})
	}
	for i := range 12 {
		scope := map[string]any{"kind": "project", "id": fmt.Sprintf("row-%d", i)}
		tool(t, l.oauthEnv, "bounty_save", map[string]any{"request_id": fmt.Sprintf("budget-bounty-%06d", i), "label": map[string]any{"scope": scope, "name": fmt.Sprintf("Row %d", i), "description": "A synthetic bounty.", "reason": "Test"}})
		tool(t, l.oauthEnv, "puck_save", map[string]any{"request_id": fmt.Sprintf("budget-puck-%08d", i), "puck": map[string]any{"scope": scope, "title": fmt.Sprintf("Espalier row %d", i),
			"blocks": []any{map[string]any{"type": "board", "elements": []any{map[string]any{"id": "e", "type": "text", "x": 1, "y": 1, "width": 200, "height": 30, "text": fmt.Sprintf("Espalier row %d", i)}}}}}})
	}
	if err := l.server.signets["/mcp"].memory.FlushAllBoardText(); err != nil {
		t.Fatal(err)
	}
	cut := 0
	for budget := 1024; budget <= 8192; budget += 61 {
		_, r := call("search", map[string]any{"query": "Espalier", "in": []string{"puck"}, "limit": 50, "budget_bytes": budget})
		pucks, _ := r["pucks"].([]any)
		raw, _ := json.Marshal(r)
		if len(raw) > budget || (r["link_note"] != nil) != (len(pucks) > 0) {
			t.Errorf("search budget %d: %d bytes, %d pucks, note %v", budget, len(raw), len(pucks), r["link_note"])
		}
		if r["truncated"] == true && len(pucks) > 0 {
			cut++
		}
	}
	if cut == 0 {
		t.Error("no search filled its budget with noted hits")
	}
	block := tool(t, l.oauthEnv, "get", map[string]any{"id": full["puck_id"]})["puck"].(map[string]any)["blocks"].([]any)[0].(map[string]any)["block_id"]
	if text, r := call("get", map[string]any{"id": block}); len(text) > getPuckBytes || r["block"].(map[string]any)["link_note"] == nil || r["block"].(map[string]any)["next_offset"] == nil {
		t.Errorf("get on a board of two pages: %d bytes of %d", len(text), getPuckBytes)
	}
	big := tool(t, l.oauthEnv, "attachment_save", map[string]any{"request_id": "budget-attach-00001", "attachment": map[string]any{"scope": orchardScope,
		"name": "long.md", "media_type": "text/markdown", "content": base64.StdEncoding.EncodeToString([]byte(strings.Repeat("Graft in spring. ", 8000)))}})
	raw, _ := json.Marshal(map[string]any{"id": big["attachment_id"]})
	text := textOf(l.server.signets["/mcp"].call(context.Background(), pageAgent, "get", raw))
	if len(text) > getPageBytes || !strings.Contains(text, "link_note") {
		t.Errorf("get on a long attachment: %d bytes of %d", len(text), getPageBytes)
	}
}
