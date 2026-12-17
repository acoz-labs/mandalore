package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// The owner's pages at one private https address (#433,
// docs/changes/433-private-owner-address/plan.md). The proxy here is
// simulated: it passes Host on and adds headers as Tailscale Serve does.

const (
	pagesHost = "host.tailnet.example"
	pagesAddr = "https://" + pagesHost
)

// pagesEnv is a server with both settings on. The embedded env is listen,
// as a local process reaches it; port is pages_listen with nothing between;
// away is the owner's browser on another device, behind the proxy.
type pagesEnv struct {
	*loopbackEnv
	port, away *loopbackEnv
	handler    atomic.Value
}

func pagesConfig(t *testing.T, sigs ...testfixture.ServerSignet) Config {
	t.Helper()
	c := loopbackConfig(t, sigs...)
	c.PagesURL, c.PagesListen = pagesAddr, "127.0.0.1:8731"
	return c
}

func startPages(t *testing.T, c Config) *pagesEnv {
	t.Helper()
	e := &pagesEnv{loopbackEnv: startLoopback(t, c)}
	e.handler.Store(e.server.pagesHandler())
	pages := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if peer := r.Header.Get(peerField); peer != "" {
			r.RemoteAddr = peer
			r.Header.Del(peerField)
		}
		e.handler.Load().(http.Handler).ServeHTTP(w, r)
	}))
	t.Cleanup(pages.Close)
	to, _ := url.Parse(pages.URL)
	proxy := httptest.NewUnstartedServer(&httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
		r.SetURL(to)
		r.Out.Host = r.In.Host
		r.SetXForwarded()
		r.Out.Header.Set("Tailscale-User-Login", "peer@example.com")
	}})
	proxy.EnableHTTP2 = true
	proxy.StartTLS()
	t.Cleanup(proxy.Close)

	view := func(base, addr string, transport *http.Transport) *loopbackEnv {
		transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		}
		t.Cleanup(transport.CloseIdleConnections)
		v := &loopbackEnv{oauthEnv: &oauthEnv{server: e.server, config: Config{PublicURL: base}},
			client: &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
		v.signOut()
		return v
	}
	e.port = view("http://"+pagesHost, pages.Listener.Addr().String(), &http.Transport{})
	trusting := proxy.Client().Transport.(*http.Transport).Clone()
	trusting.TLSClientConfig.ServerName = "example.com" // the test certificate's
	trusting.ForceAttemptHTTP2 = true
	e.away = view(pagesAddr, proxy.Listener.Addr().String(), trusting)
	return e
}

// serve restarts on c, which may have the settings off.
func (e *pagesEnv) serve(t *testing.T, c Config) {
	t.Helper()
	e.loopbackEnv.serve(t, c)
	e.port.server, e.away.server = e.server, e.server
	e.handler.Store(http.Handler(http.HandlerFunc(http.NotFound)))
	if c.PagesURL != "" {
		e.handler.Store(e.server.pagesHandler())
	}
}

// enroll registers a passkey at pages_url, which signs the browser there in.
func (e *pagesEnv) enroll(t *testing.T, replace bool) {
	t.Helper()
	link, _, err := EnrollOwner(e.config, replace)
	if err != nil {
		t.Fatal(err)
	}
	page, token, _ := strings.Cut(link, "#")
	if page != pagesAddr+"/owner/enroll" {
		t.Fatalf("enrollment link: %s", page)
	}
	e.away.passkey = newPasskey(t)
	e.away.passkey.origin = pagesAddr
	e.away.ceremony(t, "register", token, e.away.passkey.create)
}

// pagesSpellings are pages_url's host in forms that aren't the exact one.
var pagesSpellings = []string{pagesHost + ":443", pagesHost + ".", pagesHost + ".:443", pagesHost + ":8730", pagesHost + ":8731"}

// Criteria b and d on pages_listen: whatever the Host or method, nothing but
// the owner's paths has a route there.
func TestPagesPortServesOnlyOwnerPaths(t *testing.T) {
	e := startPages(t, pagesConfig(t, testfixture.NewServerSignet(t, "pagesroutes"), testfixture.NewServerSignet(t, "pagesroutesb")))
	hosts := append([]string{pagesHost, "localhost:8730", "127.0.0.1:8730", "localhost:8731", "127.0.0.1:8731", "localhost"}, pagesSpellings...)
	for _, host := range hosts {
		for _, path := range []string{"/mcp", "/s/a/mcp", "/healthz", "/ingest/pushed", "/register", "/authorize", "/consent", "/token", "/revoke",
			"/.well-known/oauth-authorization-server", "/.well-known/oauth-protected-resource/mcp", "/", "/owner/", "/owner/other", "/owner/enroll/", "/creed/", "/P/x", "/px"} {
			for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodOptions} {
				if resp, text := e.port.do(t, method, path, "", "Host", host); resp.StatusCode != http.StatusNotFound {
					t.Errorf("%s %s on %s: %d %.80s", method, path, host, resp.StatusCode, text)
				}
			}
		}
	}
	// No header or Host a proxy passes on opens a route either.
	for _, h := range append([]string{"Tailscale-User-Login", "Authorization"}, forwardingHeaders...) {
		for _, path := range []string{"/s/a/mcp", "/s/b/mcp", "/healthz", "/ingest/pushed", "/token"} {
			if resp, _ := e.port.do(t, http.MethodPost, path, "{}", h, "127.0.0.1"); resp.StatusCode != http.StatusNotFound {
				t.Errorf("%s with %s: %d", path, h, resp.StatusCode)
			}
		}
	}
	// The controls: the owner's paths answer, and MCP does on listen.
	for _, path := range []string{"/owner/enroll", "/p/x"} {
		if resp, _ := e.port.do(t, http.MethodGet, path, ""); (resp.StatusCode == http.StatusOK) != (path == "/owner/enroll") {
			t.Errorf("control %s: %d", path, resp.StatusCode)
		}
	}
	for _, path := range []string{"/s/a/mcp", "/s/b/mcp"} {
		if status, _ := e.mcp(t, path, "bounty_list", map[string]any{}); status != http.StatusOK {
			t.Errorf("control: %s on listen: %d", path, status)
		}
	}
	// loopback-trust has no OAuth endpoint anywhere; under oauth the same
	// requests find them.
	c := e.config
	c.PagesURL, c.PagesListen, c.Auth, c.LocalScope = "", "", AuthOAuth, ""
	e.serve(t, c)
	for _, path := range []string{"/register", "/authorize", "/consent", "/token", "/revoke", "/.well-known/oauth-authorization-server"} {
		if resp, _ := e.do(t, http.MethodPost, path, ""); resp.StatusCode == http.StatusNotFound {
			t.Errorf("control: %s is missing under oauth", path)
		}
	}
}

// Criterion c on pages_listen: the exact Host, taken from a full URL target
// when there is one.
func TestPagesPortHost(t *testing.T) {
	e := startPages(t, pagesConfig(t, testfixture.NewServerSignet(t, "pageshost")))
	for _, host := range append([]string{"localhost:8730", "127.0.0.1:8731", "other.tailnet.example", "x." + pagesHost}, pagesSpellings...) {
		for _, path := range []string{"/owner/enroll", "/creed", "/p/x", "/owner/login/begin"} {
			if resp, _ := e.port.do(t, http.MethodGet, path, "", "Host", host); resp.StatusCode != http.StatusNotFound {
				t.Errorf("%s on %s: %d, want 404", path, host, resp.StatusCode)
			}
		}
	}
	for _, host := range []string{pagesHost, strings.ToUpper(pagesHost)} {
		if resp, _ := e.port.do(t, http.MethodGet, "/owner/enroll", "", "Host", host); resp.StatusCode != http.StatusOK {
			t.Errorf("control: %s: %d", host, resp.StatusCode)
		}
	}
	raw := func(target, host string) int {
		conn, err := e.port.client.Transport.(*http.Transport).DialContext(context.Background(), "tcp", "")
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", target, host)
		reply, _ := io.ReadAll(conn)
		var status int
		_, _ = fmt.Sscanf(string(reply), "HTTP/1.1 %d", &status)
		return status
	}
	if got := raw("http://localhost:8730/owner/enroll", pagesHost); got != http.StatusNotFound {
		t.Errorf("a target naming another host: %d, want 404", got)
	}
	if got := raw(pagesAddr+"/owner/enroll", "localhost:8730"); got != http.StatusOK {
		t.Errorf("a target naming pages_url: %d, want 200", got)
	}
}

// Criterion c on pages_listen: each refusal is one change from a request
// that works. Proxy headers are neither needed nor trusted.
func TestPagesPortRefusals(t *testing.T) {
	e := startPages(t, pagesConfig(t, testfixture.NewServerSignet(t, "pagesrefuse")))
	for name, c := range map[string]struct {
		header []string
		want   int
	}{
		"nothing more":                  {nil, 200},
		"its own Origin":                {[]string{"Origin", pagesAddr}, 200},
		"a proxy's headers":             {[]string{"X-Forwarded-For", "100.64.0.9", "Tailscale-User-Login", "peer@example.com"}, 200},
		"another machine":               {[]string{peerField, "192.0.2.1:50000"}, 403},
		"another machine saying it's 1": {[]string{peerField, "192.0.2.1:50000", "X-Forwarded-For", "127.0.0.1"}, 403},
		"a peer with no address":        {[]string{peerField, "@"}, 403},
		"Funnel":                        {[]string{funnelHeader, "?1"}, 403},
		"Funnel, empty":                 {[]string{funnelHeader, ""}, 403},
		"public_url's Origin":           {[]string{"Origin", localURL}, 403},
		"a foreign Origin":              {[]string{"Origin", "https://other.tailnet.example"}, 403},
		"its Origin on another port":    {[]string{"Origin", pagesAddr + ":8443"}, 403},
		"a null Origin":                 {[]string{"Origin", "null"}, 403},
		"an empty Origin":               {[]string{"Origin", ""}, 403},
	} {
		for _, path := range []string{"/owner/enroll", "/p/puck-0123456789abcdefghjkmnpqrs"} {
			if resp, text := e.port.do(t, http.MethodGet, path, "", c.header...); resp.StatusCode != c.want {
				t.Errorf("%s: %s: %d %.80s, want %d", name, path, resp.StatusCode, text, c.want)
			}
		}
	}
	req, _ := http.NewRequest(http.MethodGet, "http://"+pagesHost+"/owner/enroll", nil)
	req.Header["Origin"] = []string{pagesAddr, pagesAddr}
	resp, err := e.port.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("two Origins: %d", resp.StatusCode)
	}
}

// Another tailnet host is the same site, so a page there sends the owner's
// cookie: it may link to a page, and start nothing else.
func TestPagesPortRefusesOtherSites(t *testing.T) {
	e := startPages(t, pagesConfig(t, testfixture.NewServerSignet(t, "pagessites")))
	puck, _ := pagePuckAt(t, e.loopbackEnv, "/mcp")
	e.enroll(t, false)
	for _, c := range []struct {
		site, mode, dest string
		want             int
	}{
		{"", "", "", 200},
		{"none", "navigate", "document", 200},
		{"same-origin", "cors", "empty", 200},
		{"same-origin", "no-cors", "image", 200},
		{"same-site", "navigate", "document", 200},
		{"cross-site", "navigate", "document", 200},
		{"cross-site", "navigate", "", 200},
		{"same-site", "no-cors", "empty", 403},
		{"same-site", "no-cors", "image", 403},
		{"cross-site", "no-cors", "image", 403},
		{"same-site", "cors", "empty", 403},
		{"same-site", "", "", 403},
		{"same-site", "navigate", "iframe", 403},
		{"cross-site", "navigate", "iframe", 403},
		{"same-site", "navigate", "object", 403},
		{"cross-site", "cors", "empty", 403},
		{"cross-site", "", "", 403},
		{"cross-site", "navigate", "object", 403},
		{"a-new-value", "cors", "empty", 403},
	} {
		var header []string
		for name, value := range map[string]string{"Sec-Fetch-Site": c.site, "Sec-Fetch-Mode": c.mode, "Sec-Fetch-Dest": c.dest} {
			if value != "" {
				header = append(header, name, value)
			}
		}
		for _, path := range []string{"/p/" + puck, "/p/" + puck + "/render.png"} {
			if resp, _ := e.away.do(t, http.MethodGet, path, "", header...); resp.StatusCode != c.want {
				t.Errorf("%s, %q %q %q: %d, want %d", path, c.site, c.mode, c.dest, resp.StatusCode, c.want)
			}
		}
	}
	// A link on another site to the page's localhost address still goes there.
	resp, _ := e.do(t, http.MethodGet, "/p/"+puck, "", "Sec-Fetch-Site", "cross-site", "Sec-Fetch-Mode", "navigate", "Sec-Fetch-Dest", "document")
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != pagesAddr+"/p/"+puck {
		t.Errorf("a link through localhost: %d to %s", resp.StatusCode, resp.Header.Get("Location"))
	}
}

// Another site's page can have Chrome load a page early, as the owner and as if
// the address were typed; only Sec-Purpose tells it apart.
func TestPagesPortRefusesSpeculativeLoads(t *testing.T) {
	e := startPages(t, pagesConfig(t, testfixture.NewServerSignet(t, "pagesprefetch")))
	puck, _ := pagePuckAt(t, e.loopbackEnv, "/mcp")
	e.enroll(t, false)
	typed := []string{"Sec-Fetch-Site", "none", "Sec-Fetch-Mode", "navigate", "Sec-Fetch-Dest", "document"}
	for _, path := range []string{"/p/" + puck, "/p/" + puck + "/render.png"} {
		for purpose, want := range map[string]int{"": 200, "prefetch": 403, "prefetch;prerender": 403, "Prefetch": 403, "prefetch;anonymous-client-ip": 403} {
			header := typed
			if purpose != "" {
				header = append(append([]string{}, typed...), "Sec-Purpose", purpose)
			}
			if resp, _ := e.away.do(t, http.MethodGet, path, "", header...); resp.StatusCode != want {
				t.Errorf("%s, Sec-Purpose %q: %d, want %d", path, purpose, resp.StatusCode, want)
			}
		}
	}
	// The main port keeps 3.7's answers: here, its redirect.
	if resp, _ := e.do(t, http.MethodGet, "/p/"+puck, "", "Sec-Purpose", "prefetch"); resp.StatusCode != http.StatusFound {
		t.Errorf("a prefetch on listen: %d, want 302", resp.StatusCode)
	}
}

// Criterion b on listen: pages_url's host is nowhere there, however it is
// spelled, so a proxy aimed at the wrong port shows no pages.
func TestPagesHostIsRefusedOnListen(t *testing.T) {
	e := startPages(t, pagesConfig(t, testfixture.NewServerSignet(t, "pageswrongport")))
	proxied := []string{"X-Forwarded-For", "100.64.0.9", "X-Forwarded-Host", pagesHost, "X-Forwarded-Proto", "https"}
	for _, host := range append([]string{pagesHost, strings.ToUpper(pagesHost)}, pagesSpellings...) {
		for _, path := range []string{"/mcp", "/healthz", "/ingest/pushed", "/owner/enroll", "/owner/login/begin", "/creed", "/p/x", "/nothing"} {
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				for _, extra := range [][]string{nil, proxied} {
					if resp, text := e.do(t, method, path, "", append([]string{"Host", host}, extra...)...); resp.StatusCode != http.StatusNotFound {
						t.Errorf("%s %s on %s: %d %.80s", method, path, host, resp.StatusCode, text)
					}
				}
			}
		}
	}
}

// Criteria b and c on listen: a relayed request reaches nothing, whatever
// Host its sender chose, and MCP and the pages keep 3.7's own refusals.
func TestRelayedRequestsOnListen(t *testing.T) {
	c := pagesConfig(t, testfixture.NewServerSignet(t, "pagesrelay"), testfixture.NewServerSignet(t, "pagesrelayb"))
	e := startPages(t, c)
	health := func(extra ...string) int {
		resp, _ := e.do(t, http.MethodGet, "/healthz", "", extra...)
		return resp.StatusCode
	}
	relays := [][]string{{"X-Some-Proxy-Forwarded-Thing", "x"}, {peerField, "192.0.2.1:50000"}}
	for _, h := range forwardingHeaders {
		relays = append(relays, []string{h, "203.0.113.9"})
	}
	for _, extra := range relays {
		if got := health(extra...); got != http.StatusNotFound {
			t.Errorf("/healthz with %s: %d, want 404", extra[0], got)
		}
		if resp, _ := e.do(t, http.MethodPost, "/ingest/pushed", "{}", extra...); resp.StatusCode != http.StatusNotFound {
			t.Errorf("ingest with %s: %d, want 404", extra[0], resp.StatusCode)
		}
		for _, path := range []string{"/s/a/mcp", "/s/b/mcp"} {
			if status, _ := e.mcp(t, path, "bounty_list", map[string]any{}, extra...); status != http.StatusUnauthorized {
				t.Errorf("%s with %s: %d, want 401", path, extra[0], status)
			}
		}
		if resp, text := e.do(t, http.MethodGet, "/creed", "", extra...); resp.StatusCode != http.StatusForbidden || !strings.Contains(text, gateText) {
			t.Errorf("/creed with %s: %d %s", extra[0], resp.StatusCode, text)
		}
	}
	for _, path := range []string{"/s/a/mcp", "/healthz", "/creed", "/ingest/pushed"} {
		if resp, _ := e.do(t, http.MethodPost, path, "{}", funnelHeader, "?1"); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s through Funnel: %d, want 404", path, resp.StatusCode)
		}
	}
	// The controls: direct requests work, and with the settings off a
	// relayed /healthz answers as in 3.7.
	if got := health(); got != http.StatusOK {
		t.Errorf("control: /healthz: %d", got)
	}
	if status, _ := e.mcp(t, "/s/b/mcp", "bounty_list", map[string]any{}); status != http.StatusOK {
		t.Errorf("control: MCP: %d", status)
	}
	c.PagesURL, c.PagesListen = "", ""
	e.serve(t, c)
	if got := health("X-Forwarded-For", "203.0.113.9"); got != http.StatusOK {
		t.Errorf("control, settings off: relayed /healthz: %d", got)
	}
}

// Criterion b: a push with a good token, relayed, is refused before the
// token is looked at; sent directly, or with the settings off, it saves.
func TestRelayedPushOnListen(t *testing.T) {
	c := adoptConfig(t)
	c.Auth, c.LocalScope, c.TestClients, c.PublicURL = AuthLoopbackTrust, ScopeReadWrite, nil, localURL
	c.PagesURL, c.PagesListen = pagesAddr, "127.0.0.1:8731"
	r, err := AdoptAdd(c, "", AdoptAddInput{ID: "pushed", Name: "Pushed", Description: "Synthetic", Adapter: "push"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	e := startPages(t, c)
	push := func(id string, extra ...string) int {
		body, _ := json.Marshal(map[string]any{"upserts": []any{item(id, "x")}})
		resp, _ := e.do(t, http.MethodPost, "/ingest/pushed", string(body), append([]string{"Content-Type", "application/json", "Authorization", "Bearer " + r.IngestToken}, extra...)...)
		return resp.StatusCode
	}
	if got := push("a", "X-Forwarded-For", "100.64.0.9"); got != http.StatusNotFound {
		t.Errorf("relayed: %d, want 404", got)
	}
	if got := push("a", peerField, "192.0.2.1:50000"); got != http.StatusNotFound {
		t.Errorf("from another machine: %d, want 404", got)
	}
	if got := push("b"); got != http.StatusOK {
		t.Errorf("direct: %d", got)
	}
	c.PagesURL, c.PagesListen = "", ""
	e.serve(t, c)
	if got := push("c", "X-Forwarded-For", "100.64.0.9"); got != http.StatusOK {
		t.Errorf("settings off, relayed: %d", got)
	}
}

// Criterion e: an owner page opened on this machine goes to pages_url, and
// nothing else about the owner answers here.
func TestOwnerPagesOnListenRedirect(t *testing.T) {
	e := startPages(t, pagesConfig(t, testfixture.NewServerSignet(t, "pagesredir")))
	for _, host := range []string{"localhost:8730", "127.0.0.1:8730", "[::1]:8730"} {
		for _, path := range []string{"/p/puck-x?at=a%2Fb", "/c/x", "/b/x", "/h/x", "/owner/enroll", "/creed", "/p//other.example/x"} {
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				resp, _ := e.do(t, method, path, "", "Host", host)
				if got := resp.Header.Get("Location"); resp.StatusCode != http.StatusFound || got != pagesAddr+path {
					t.Errorf("%s %s on %s: %d to %q", method, path, host, resp.StatusCode, got)
				}
			}
		}
		for _, path := range []string{"/owner/login/begin", "/owner/register/begin", "/p/puck-0123456789abcdefghjkmnpqrs/edits"} {
			resp, text := e.do(t, http.MethodPost, path, "{}", "Host", host, "Content-Type", "application/json")
			if resp.StatusCode != http.StatusForbidden || !strings.Contains(text, pagesAddr) {
				t.Errorf("POST %s on %s: %d %s", path, host, resp.StatusCode, text)
			}
		}
	}
	for name, c := range map[string]struct {
		header []string
		want   int
	}{
		"pages_url's Origin": {[]string{"Origin", pagesAddr}, 403},
		"an unknown Host":    {[]string{"Host", "other.example"}, 404},
		"another machine":    {[]string{peerField, "192.0.2.1:50000"}, 403},
	} {
		if resp, _ := e.do(t, http.MethodGet, "/creed", "", c.header...); resp.StatusCode != c.want {
			t.Errorf("%s: %d, want %d", name, resp.StatusCode, c.want)
		}
	}
}

// Criteria d, e and f: the owner enrolls, signs in, watches and edits a
// board through the proxy while an agent uses MCP on loopback with no token.
// An IP public_url is no obstacle.
func TestOwnerThroughTheProxy(t *testing.T) {
	for _, public := range []string{localURL, "http://127.0.0.1:8730"} {
		t.Run(public, func(t *testing.T) {
			c := pagesConfig(t, testfixture.NewServerSignet(t, "pagesowner"))
			c.PublicURL = public
			e := startPages(t, c)
			puck, block := pagePuckAt(t, e.loopbackEnv, "/mcp")
			e.enroll(t, false)
			e.away.signOut()
			if e.away.signedIn(t, "/p/"+puck) {
				t.Fatal("a board opened signed out")
			}
			set := e.away.signIn(t).Header.Get("Set-Cookie")
			if name, rest, _ := strings.Cut(set, "="); name != sessionCookie || rest[secretLen:] != "; Path=/; Max-Age=43200; HttpOnly; Secure; SameSite=Lax" {
				t.Errorf("session cookie: %s", strings.ReplaceAll(set, rest[:min(secretLen, len(rest))], "…"))
			}
			resp, _ := e.away.do(t, http.MethodGet, "/p/"+puck, "")
			if policy := resp.Header.Get("Content-Security-Policy"); !e.away.signedIn(t, "/p/"+puck) || !strings.Contains(policy, "connect-src "+pagesAddr+"/p/ "+pagesAddr+"/b/ "+pagesAddr+"/h/;") {
				t.Errorf("the board: %d, policy %s", resp.StatusCode, policy)
			}

			stream := e.away.events(t, puck)
			stream.next(t, eventIs("scene", "r1"))
			_, r := e.mcp(t, "/mcp", "puck_save", map[string]any{"request_id": "pages-live-0000001", "puck": map[string]any{"puck_id": puck,
				"blocks": []any{map[string]any{"block_id": block, "base_seq": e.boardSeqAt(t, "/mcp", puck), "partial": true, "elements": []any{rect("agent-live", 300)}}}}})
			if r["link"] != pagesAddr+"/p/"+puck || r["link_note"] != nil {
				t.Errorf("the save's link %v, note %v", r["link"], r["link_note"])
			}
			stream.next(t, eventIs("elements", "agent-live"))

			edits, header := "/p/"+puck+"/edits", e.away.editHeader(t)
			for name, change := range map[string][]string{"public_url's Origin": {"Origin", public}, "no CSRF token": {"X-CSRF-Token", ""}} {
				if resp, _ := e.away.do(t, http.MethodPost, edits, e.edit(block, "refused"), append(append([]string{}, header...), change...)...); resp.StatusCode != http.StatusForbidden {
					t.Errorf("an edit with %s: %d", name, resp.StatusCode)
				}
			}
			if resp, _ := e.away.do(t, http.MethodPost, edits, e.edit(block, "refused"), "Content-Type", "application/json", "X-CSRF-Token", csrfFor(e.away.cookie(t).Value)); resp.StatusCode != http.StatusForbidden {
				t.Errorf("an edit with no Origin: %d", resp.StatusCode)
			}
			if resp, text := e.away.do(t, http.MethodPost, edits, e.edit(block, "owner-live"), header...); resp.StatusCode != http.StatusNoContent {
				t.Fatalf("owner edit: %d %s", resp.StatusCode, text)
			}
			_, r = e.mcp(t, "/mcp", "get", map[string]any{"id": block})
			if raw, _ := json.Marshal(r); !strings.Contains(string(raw), "owner-live") || strings.Contains(string(raw), "refused") {
				t.Error("an agent's get lacks the owner's edit, or has a refused one")
			}

			// MCP takes neither the new origin nor the owner's session.
			if status, _ := e.mcp(t, "/mcp", "bounty_list", map[string]any{}, "Origin", pagesAddr); status != http.StatusForbidden {
				t.Errorf("MCP from pages_url's Origin: %d, want 403", status)
			}
			if resp, _ := e.away.do(t, http.MethodPost, "/mcp", "{}", "Content-Type", "application/json"); resp.StatusCode != http.StatusNotFound {
				t.Errorf("MCP through the proxy, signed in: %d, want 404", resp.StatusCode)
			}
		})
	}
}

// Criterion f: an idle stream lives on its heartbeats, the largest edit
// saves and an asset loads, over HTTP/2 to the proxy.
func TestLongAndLargeThroughTheProxy(t *testing.T) {
	shorten(t, &heartbeat, 100*time.Millisecond)
	e := startPages(t, pagesConfig(t, testfixture.NewServerSignet(t, "pageslong")))
	puck, block := pagePuck(t, e.oauthEnv)
	e.enroll(t, false)
	resp, page := e.away.do(t, http.MethodGet, "/p/"+puck, "")
	if resp.ProtoMajor != 2 {
		t.Errorf("the proxy answered with %s", resp.Proto)
	}
	_, asset, _ := strings.Cut(page, `"/h/`)
	asset, _, _ = strings.Cut(asset, `"`)
	if resp, _ := e.away.do(t, http.MethodGet, "/h/"+asset, ""); asset == "" || resp.StatusCode != http.StatusOK {
		t.Errorf("asset %q: %d", asset, resp.StatusCode)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, pagesAddr+"/p/"+puck+"/events", nil)
	stream, err := e.away.client.Do(req)
	if err != nil || stream.StatusCode != http.StatusOK {
		t.Fatalf("events: %v %v", stream, err)
	}
	defer stream.Body.Close()
	lines := bufio.NewScanner(stream.Body)
	lines.Buffer(make([]byte, 1<<20), 1<<20)
	until := func(what string, ok func(string) bool) {
		t.Helper()
		for lines.Scan() {
			if ok(lines.Text()) {
				return
			}
		}
		t.Fatalf("the stream ended before %s: %v", what, lines.Err())
	}
	beats := 0
	until("three heartbeats", func(l string) bool {
		if strings.HasPrefix(l, ":") {
			beats++
		}
		return beats == 3
	})
	edit := e.edit(block, "largest")
	edit += strings.Repeat(" ", maxEditBytes-len(edit))
	if resp, text := e.away.do(t, http.MethodPost, "/p/"+puck+"/edits", edit, e.away.editHeader(t)...); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("a 12 MiB edit: %d %s", resp.StatusCode, text)
	}
	until("the edit", func(l string) bool { return strings.HasPrefix(l, "data: ") && strings.Contains(l, "largest") })
}

// Criterion f: a stored file opens through the proxy, at the address a tool
// result gives.
func TestStoredFileThroughTheProxy(t *testing.T) {
	e := startPages(t, pagesConfig(t, testfixture.NewServerSignet(t, "pagesfile")))
	chain := captureText(t, e.oauthEnv, "pages-chain-0000001", "Graft in early spring.")
	link := chain["link"].(string)
	path, ok := strings.CutPrefix(link, pagesAddr)
	if !ok || !strings.HasPrefix(path, "/b/") {
		t.Fatalf("the file's link: %s", link)
	}
	if resp, _ := e.away.do(t, http.MethodGet, path, ""); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("signed out: %d", resp.StatusCode)
	}
	e.enroll(t, false)
	if resp, text := e.away.do(t, http.MethodGet, path, ""); resp.StatusCode != http.StatusOK || text != "Graft in early spring." {
		t.Errorf("signed in: %d %s", resp.StatusCode, text)
	}
}

// What a signed-out peer sees at pages_url (the plan's section 7): no row
// shows whether an ID exists.
func TestSignedOutPeer(t *testing.T) {
	e := startPages(t, pagesConfig(t, testfixture.NewServerSignet(t, "pagespeer")))
	puck, _ := pagePuck(t, e.oauthEnv)
	chain := captureText(t, e.oauthEnv, "pages-chain-0000001", "Graft in early spring.")
	const nobody = "0123456789abcdefghjkmnpqrs"
	js := []string{"Content-Type", "application/json"}
	if resp, _ := e.away.do(t, http.MethodPost, "/owner/login/begin", "{}", js...); resp.StatusCode != http.StatusForbidden {
		t.Errorf("sign-in with no passkey enrolled: %d", resp.StatusCode)
	}
	e.enroll(t, false)
	e.away.signOut()
	for _, row := range []struct {
		method, real, made string
		want               int
	}{
		{"GET", "/p/" + puck, "/p/puck-" + nobody, 200},
		{"GET", "/c/" + chain["chaincode_id"].(string), "/c/chc-" + nobody, 200},
		{"GET", "/p/" + puck + "/events", "/p/puck-" + nobody + "/events", 401},
		{"POST", "/p/" + puck + "/edits", "/p/puck-" + nobody + "/edits", 401},
		{"GET", "/p/" + puck + "/render.svg", "/p/puck-" + nobody + "/render.svg", 401},
		{"GET", strings.TrimPrefix(chain["link"].(string), pagesAddr), "/b/" + strings.Repeat("0", 64), 401},
		{"GET", "/h/" + e.server.assets.Digest + "/page.js", "/h/0123456789abcdef/x", 401},
	} {
		var texts []string
		for _, path := range []string{row.real, row.made} {
			resp, text := e.away.do(t, row.method, path, "", js...)
			if resp.StatusCode != row.want || (row.want == 200 && !strings.Contains(text, `id="login"`)) {
				t.Errorf("%s %s: %d, want %d", row.method, path, resp.StatusCode, row.want)
			}
			if _, rest, ok := strings.Cut(text, `nonce="`); ok {
				text = strings.ReplaceAll(text, rest[:secretLen], "")
			}
			texts = append(texts, text)
		}
		if texts[0] != texts[1] {
			t.Errorf("%s answers differently from a made-up ID", row.real)
		}
	}
	for path, want := range map[string]int{"/owner/login/begin": 200, "/owner/login/finish": 403, "/owner/register/begin": 403, "/owner/register/finish": 403} {
		if resp, text := e.away.do(t, http.MethodPost, path, "{}", js...); resp.StatusCode != want {
			t.Errorf("%s: %d %s, want %d", path, resp.StatusCode, text, want)
		}
	}
	if resp, _ := e.away.do(t, http.MethodGet, "/creed", ""); resp.StatusCode != http.StatusForbidden {
		t.Errorf("/creed: %d", resp.StatusCode)
	}
}

// Criterion e: a session opens pages only at the address that issued it,
// and unset sessions are 3.7's.
func TestSessionBelongsToItsAddress(t *testing.T) {
	on := pagesConfig(t, testfixture.NewServerSignet(t, "pagessession"))
	off := on
	off.PagesURL, off.PagesListen = "", ""
	moved := on
	moved.PagesURL = "https://other.tailnet.example"
	e := startPages(t, off)
	puck, _ := pagePuck(t, e.oauthEnv)
	e.loopbackEnv.enroll(t, false)
	local := e.cookie(t).Value
	var stored int
	if err := e.server.state.DB.Reader.QueryRow("SELECT count(*) FROM owner_sessions WHERE session_hash = ?", hashSecret(local)).Scan(&stored); err != nil || stored != 1 {
		t.Errorf("unset, the session isn't stored as 3.7 stores it: %d %v", stored, err)
	}

	opens := func(value, host string) bool {
		t.Helper()
		return e.port.signedIn(t, "/p/"+puck, "Host", host, "Cookie", sessionCookie+"="+value)
	}
	e.serve(t, on)
	if opens(local, pagesHost) {
		t.Error("a localhost session opened a board at pages_url")
	}
	e.enroll(t, false)
	away := e.away.cookie(t).Value
	if !opens(away, pagesHost) {
		t.Fatal("control: its own session doesn't open the board")
	}
	e.serve(t, moved)
	if opens(away, "other.tailnet.example") {
		t.Error("a session outlived a change of pages_url")
	}
	e.serve(t, off)
	name := e.server.owner.cookie.Name
	e.signOut()
	if e.signedIn(t, "/p/"+puck, "Cookie", name+"="+away) {
		t.Error("a pages_url session opened a board on localhost")
	}
	if !e.signedIn(t, "/p/"+puck, "Cookie", name+"="+local) {
		t.Error("control: the localhost session ended")
	}
	e.serve(t, on)
	if !opens(away, pagesHost) {
		t.Error("putting pages_url back didn't bring its session back")
	}
	e.enroll(t, true)
	if opens(away, pagesHost) {
		t.Error("enroll --replace left an old session")
	}
}

// link_note follows pages_url's host (the plan's section 6).
func TestLinkNoteAtPagesURL(t *testing.T) {
	on := pagesConfig(t, testfixture.NewServerSignet(t, "pagesnote"))
	off := on
	off.PagesURL, off.PagesListen = "", ""
	e := startPages(t, on)
	note := func(step, want string) {
		t.Helper()
		if got := e.server.linkNote(); (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Errorf("%s: %q, want %q", step, got, want)
		}
	}
	note("nothing enrolled", "needs owner enrollment")
	e.serve(t, off)
	e.loopbackEnv.enroll(t, false)
	note("unset, enrolled on localhost", "")
	e.serve(t, on)
	note("turned on", "enrolled for another host name")
	strip := func(index int) {
		t.Helper()
		if err := e.server.owner.store.update(func(st *oauthState) error {
			st.Owner.Credentials[index].Attestation.ClientDataJSON = nil
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	strip(0)
	note("a passkey that names no host", "doesn't record which host")
	e.serve(t, off)
	note("the same, unset", "")
	e.serve(t, on)
	e.enroll(t, false)
	note("enrolled here too", "")
	e.enroll(t, true)
	note("replaced", "")
	e.serve(t, off)
	note("turned off after replace", "enrolled for another host name")
}

// A board keeps no absolute link to either of the server's addresses; its
// own page paths work at both.
func TestBoardLinksToOwnAddresses(t *testing.T) {
	e := startPages(t, pagesConfig(t, testfixture.NewServerSignet(t, "pageslinks")))
	puck, block := pagePuck(t, e.oauthEnv)
	links := map[string]bool{pagesAddr + "/p/" + puck: false, "http://" + pagesHost + ":81/x": false, localURL + "/p/" + puck: false, "/p/" + puck: true, "https://other.tailnet.example/x": true}
	i, found := 0, 0
	for link, kept := range links {
		i++
		el := rect(fmt.Sprintf("linked-%d", i), 400)
		el["link"] = link
		tool(t, e.oauthEnv, "puck_save", map[string]any{"request_id": fmt.Sprintf("pages-link-%07d", i), "puck": map[string]any{"puck_id": puck,
			"blocks": []any{map[string]any{"block_id": block, "base_seq": e.boardSeq(t, puck), "partial": true, "elements": []any{el}}}}})
		for _, v := range tool(t, e.oauthEnv, "get", map[string]any{"id": block})["block"].(map[string]any)["elements"].([]any) {
			stored := v.(map[string]any)
			if stored["id"] != el["id"] {
				continue
			}
			if found++; (stored["link"] == link) != kept {
				t.Errorf("%s: stored as %v, want it kept: %t", link, stored["link"], kept)
			}
		}
	}
	if found != len(links) {
		t.Errorf("found %d of %d elements", found, len(links))
	}
}

// openPort returns a loopback port nothing uses.
func openPort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// runPages runs c's server as the command does, on ports of its own, until
// stop, which returns Run's error.
func runPages(t *testing.T, c Config) (s *Server, run func() (stop func() error)) {
	t.Helper()
	s, err := newServer(c, io.Discard, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { removeSettled(t, c.StateDir) })
	t.Cleanup(func() { s.Close() })
	return s, func() func() error {
		ctx, cancel := context.WithCancel(context.Background())
		ended := make(chan error, 1)
		go func() { ended <- s.Run(ctx) }()
		stop := func() error {
			cancel()
			select {
			case err := <-ended:
				ended <- err
				return err
			case <-time.After(30 * time.Second):
				return errors.New("Run didn't return")
			}
		}
		t.Cleanup(func() { _ = stop() })
		for range 500 {
			if listening(c.Listen) {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		return stop
	}
}

func listening(addr string) bool {
	conn, err := net.Dial("tcp", addr)
	if err == nil {
		conn.Close()
	}
	return err == nil
}

func runConfig(t *testing.T) Config {
	c := pagesConfig(t, testfixture.NewServerSignet(t, "pagesrun"))
	c.Listen, c.PagesListen = openPort(t), openPort(t)
	_, port, _ := net.SplitHostPort(c.Listen)
	c.PublicURL = "http://localhost:" + port
	return c
}

// Run serves both ports with the same bounds and stops both, an open event
// stream among them.
func TestRunServesBothPorts(t *testing.T) {
	shorten(t, &headerDeadline, 300*time.Millisecond)
	shorten(t, &unauthBodyDeadline, 300*time.Millisecond)
	c := runConfig(t)
	s, run := runPages(t, c)
	stop := run()
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, c.PagesListen)
	}}}
	defer client.CloseIdleConnections()
	jar, _ := cookiejar.New(nil)
	browser := &loopbackEnv{oauthEnv: &oauthEnv{server: s, config: Config{PublicURL: "http://" + pagesHost}}, client: client}
	client.Jar = jar
	if resp, _ := browser.do(t, http.MethodGet, "/owner/enroll", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("pages_listen: %d", resp.StatusCode)
	}
	if resp, _ := browser.do(t, http.MethodGet, "/owner/enroll", "", "X-Large", strings.Repeat("x", 2*maxHeaderBytes)); resp.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
		t.Errorf("a large header: %d", resp.StatusCode)
	}
	resp, err := http.Get("http://" + c.Listen + "/healthz")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("listen: %v %v", resp, err)
	}
	resp.Body.Close()
	const body = 4000
	if sent, _ := trickle(t, c.PagesListen, "GET /owner/enroll HTTP/1.1\r\nHost: "+pagesHost+"\r\nX-Slow: ", body, 20*time.Millisecond); sent >= body/4 {
		t.Errorf("the pages port read %d of %d trickled header bytes", sent, body)
	}
	for _, path := range []string{"/owner/register/begin", "/p/x", "/nothing"} {
		head := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n", path, pagesHost, body)
		if sent, _ := trickle(t, c.PagesListen, head, body, 20*time.Millisecond); sent >= body/4 {
			t.Errorf("%s: the pages port read %d of %d trickled bytes", path, sent, body)
		}
	}

	// The cap cuts the body short, so its JSON is malformed; a body under it
	// is read and its token refused.
	for size, want := range map[int]int{2 * maxFormBytes: http.StatusBadRequest, maxFormBytes / 2: http.StatusForbidden} {
		if resp, text := browser.do(t, http.MethodPost, "/owner/register/begin", `{"token":"`+strings.Repeat("x", size)+`"}`, "Content-Type", "application/json"); resp.StatusCode != want {
			t.Errorf("a %d-byte body: %d %s, want %d", size, resp.StatusCode, text, want)
		}
	}

	// Sign in with a session planted as startSession stores it.
	puck, _ := pagePuck(t, browser.oauthEnv)
	value := secret()
	now := time.Now()
	if _, err := s.state.DB.Writer.Exec("INSERT INTO owner_sessions (session_hash, csrf_hash, created_at, expires_at) VALUES (?, ?, ?, ?)",
		s.owner.sessionHash(value), hashSecret(csrfFor(value)), now.UnixNano(), now.Add(time.Hour).UnixNano()); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodGet, "http://"+pagesHost+"/p/"+puck+"/events", nil)
	req.Header.Set("Cookie", sessionCookie+"="+value)
	stream, err := client.Do(req)
	if err != nil || stream.StatusCode != http.StatusOK {
		t.Fatalf("events: %v %v", stream, err)
	}
	defer stream.Body.Close()
	began := time.Now()
	if err := stop(); err != nil {
		t.Errorf("stop: %v", err)
	}
	if took := time.Since(began); took > 9*time.Second {
		t.Errorf("the stop took %v: an open stream held it", took)
	}
	if listening(c.Listen) || listening(c.PagesListen) {
		t.Error("a port still answers after the stop")
	}
}

// A taken port stops the start before any work begins, and frees the other.
func TestRunNeedsBothPorts(t *testing.T) {
	for _, taken := range []string{"pages_listen", "listen"} {
		t.Run(taken, func(t *testing.T) {
			c := runConfig(t)
			addr, other := c.PagesListen, c.Listen
			if taken == "listen" {
				addr, other = other, addr
			}
			ln, err := net.Listen("tcp", addr)
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			s, _ := runPages(t, c)
			err = s.Run(context.Background())
			if err == nil || errors.Is(err, ErrPagesListen) != (taken == "pages_listen") {
				t.Errorf("Run: %v", err)
			}
			if s.life != nil {
				t.Error("background work started")
			}
			if listening(other) {
				t.Error("the other port is still open")
			}
		})
	}
}

// One port without the other isn't served: a listener that fails ends both.
func TestRunEndsWhenOneListenerFails(t *testing.T) {
	for _, failed := range []string{"listen", "pages_listen"} {
		t.Run(failed, func(t *testing.T) {
			s, _ := runPages(t, runConfig(t))
			var lns [2]net.Listener
			for i := range lns {
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				defer ln.Close()
				lns[i] = ln
			}
			ended := make(chan error, 1)
			go func() { ended <- s.serveOn(context.Background(), lns[0], lns[1]) }()
			closing, other := lns[1], lns[0]
			if failed == "listen" {
				closing, other = other, closing
			}
			closing.Close()
			select {
			case err := <-ended:
				if err == nil {
					t.Error("no error")
				}
			case <-time.After(30 * time.Second):
				t.Fatal("the server kept running")
			}
			if listening(other.Addr().String()) {
				t.Error("the other port still answers")
			}
		})
	}
}

// A server closed before its Serve began keeps its port until Serve runs, so
// closeRest waits for that.
func TestCloseRestWaitsForALateServe(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	late := &http.Server{}
	served, closed := make(chan error, 1), make(chan struct{})
	go func() {
		closeRest([]*http.Server{{}, late}, served)
		close(closed)
	}()
	// late's Serve begins only after closeRest has had a second to return.
	select {
	case <-closed:
		t.Fatalf("returned before the other server's Serve; its port still answers: %v", listening(ln.Addr().String()))
	case <-time.After(time.Second):
	}
	go func() { served <- late.Serve(ln) }()
	select {
	case <-closed:
	case <-time.After(30 * time.Second):
		t.Fatal("didn't return once Serve had")
	}
	if listening(ln.Addr().String()) {
		t.Error("the port still answers")
	}
}

// With the settings off there is no second listener.
func TestRunWithoutPagesListen(t *testing.T) {
	c := runConfig(t)
	unused := c.PagesListen
	c.PagesURL, c.PagesListen = "", ""
	_, run := runPages(t, c)
	stop := run()
	if !listening(c.Listen) || listening(unused) {
		t.Errorf("listen answers %t, the pages port %t", listening(c.Listen), listening(unused))
	}
	if err := stop(); err != nil {
		t.Errorf("stop: %v", err)
	}
}
