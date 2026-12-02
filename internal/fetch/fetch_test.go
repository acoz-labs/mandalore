package fetch

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"
)

// The public-looking addresses the test resolver hands out. They are never
// connected to: the test's dial routes each to a local server.
var (
	publicA = netip.MustParseAddr("93.184.216.34")
	publicB = netip.MustParseAddr("2606:2800:220:1:248:1893:25c8:1946")
)

// world is a test network: a resolver the test controls and a dial that
// reaches local servers only through public addresses the fetcher checked,
// failing the test if anything else is ever dialled.
type world struct {
	t      *testing.T
	mu     sync.Mutex
	names  map[string][]netip.Addr
	answer func(host string, call int) []netip.Addr // overrides names when set
	calls  map[string]int
	routes map[netip.Addr]string // checked address -> local listener
	dialed []netip.AddrPort
}

func newWorld(t *testing.T) *world {
	return &world{t: t, names: map[string][]netip.Addr{}, calls: map[string]int{}, routes: map[netip.Addr]string{}}
}

func (w *world) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.calls[host]++
	if w.answer != nil {
		if a := w.answer(host, w.calls[host]); a != nil {
			return a, nil
		}
	}
	if a, ok := w.names[host]; ok {
		return a, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

func (w *world) dial(ctx context.Context, ap netip.AddrPort) (net.Conn, error) {
	w.mu.Lock()
	w.dialed = append(w.dialed, ap)
	local, ok := w.routes[ap.Addr()]
	w.mu.Unlock()
	if !Public(ap.Addr()) {
		w.t.Errorf("dialled %s, which isn't public", ap)
		return nil, errors.New("test: non-public dial")
	}
	if !ok {
		return nil, errors.New("test: no route")
	}
	var d net.Dialer
	return d.DialContext(ctx, "tcp", local)
}

// serve starts a local server reachable as host at addr.
func (w *world) serve(host string, addr netip.Addr, h http.Handler) *httptest.Server {
	srv := httptest.NewServer(h)
	w.t.Cleanup(srv.Close)
	w.names[host] = []netip.Addr{addr}
	w.routes[addr] = srv.Listener.Addr().String()
	return srv
}

func (w *world) fetcher() *Fetcher {
	return New(Config{Resolver: w, dial: w.dial, Ports: []int{8080}})
}

func refusedErr(t *testing.T, err error) *Error {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || !e.Refused {
		t.Fatalf("got %v, want a refusal", err)
	}
	return e
}

func page(body string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, body)
	})
}

// The address table (acceptance 1): every non-public address, by name,
// by literal, after a changed DNS answer and behind a redirect, is refused
// and never dialled.
func TestNonPublicAddressesAreRefused(t *testing.T) {
	rows := []struct{ name, addr string }{
		{"loopback", "127.0.0.1"}, {"loopback elsewhere in 127/8", "127.1.2.3"}, {"IPv6 loopback", "::1"},
		{"unspecified", "0.0.0.0"}, {"this network", "0.1.2.3"}, {"IPv6 unspecified", "::"},
		{"private 10/8", "10.0.0.1"}, {"private 172.16/12", "172.16.0.1"}, {"private 192.168/16", "192.168.1.1"},
		{"shared (carrier NAT)", "100.64.0.1"},
		{"link-local", "169.254.169.254"}, {"IPv6 link-local", "fe80::1"},
		{"IETF protocol assignments", "192.0.0.1"},
		{"documentation 192.0.2", "192.0.2.1"}, {"documentation 198.51.100", "198.51.100.1"}, {"documentation 203.0.113", "203.0.113.1"},
		{"IPv6 documentation", "2001:db8::1"}, {"IPv6 documentation 3fff", "3fff::1"},
		{"benchmarking", "198.18.0.1"}, {"reserved", "240.0.0.1"}, {"broadcast", "255.255.255.255"},
		{"multicast", "224.0.0.1"}, {"IPv6 multicast", "ff02::1"},
		{"unique local", "fd00::1"}, {"site-local", "fec0::1"},
		{"IPv4-mapped loopback", "::ffff:127.0.0.1"}, {"IPv4-mapped private", "::ffff:10.0.0.1"}, {"IPv4-compatible", "::127.0.0.1"},
		{"NAT64", "64:ff9b::7f00:1"}, {"NAT64 local-use", "64:ff9b:1::a00:1"}, {"6to4", "2002:7f00:1::"}, {"Teredo", "2001::1"},
	}
	for _, row := range rows {
		addr := netip.MustParseAddr(row.addr)
		t.Run(row.name, func(t *testing.T) {
			if Public(addr) {
				t.Fatalf("%s counted as public", addr)
			}
			w := newWorld(t)
			w.names["inside.example"] = []netip.Addr{addr}
			w.names["mixed.example"] = []netip.Addr{publicA, addr}
			src := w.serve("outside.example", publicA, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
				http.Redirect(rw, r, "http://inside.example/", http.StatusFound)
			}))
			_ = src
			f := w.fetcher()
			host := row.addr
			if addr.Is6() {
				host = "[" + row.addr + "]"
			}
			for _, u := range []string{"http://inside.example/", "http://mixed.example/", "http://" + host + "/", "http://outside.example/"} {
				_, err := f.Fetch(context.Background(), u)
				refusedErr(t, err)
			}
			for _, ap := range w.dialed {
				if ap.Addr() == addr {
					t.Fatalf("dialled %s", ap)
				}
			}
		})
	}
}

// A DNS answer that changes between check and connect is never used: the
// fetcher resolves once and connects to the address it checked.
func TestADNSAnswerThatChangesIsNeverDialled(t *testing.T) {
	w := newWorld(t)
	w.serve("rebind.example", publicA, page("<p>first answer</p>"))
	w.answer = func(host string, call int) []netip.Addr {
		if host == "rebind.example" && call > 1 {
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}
		}
		return nil
	}
	resp, err := w.fetcher().Fetch(context.Background(), "http://rebind.example/")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(resp.Body), "first answer") {
		t.Fatalf("body %q", resp.Body)
	}
	if w.calls["rebind.example"] != 1 || len(w.dialed) != 1 || w.dialed[0].Addr() != publicA {
		t.Fatalf("resolved %d times, dialled %v", w.calls["rebind.example"], w.dialed)
	}
}

// Hosts that name this machine or an address in a form resolvers
// disagree about are refused before any resolver is asked: shown with the
// production resolver, which is never called.
func TestHostFormsAreRefusedBeforeResolving(t *testing.T) {
	recorder := &recordingResolver{inner: net.DefaultResolver}
	f := New(Config{Resolver: recorder, dial: func(context.Context, netip.AddrPort) (net.Conn, error) {
		t.Error("dialled")
		return nil, errors.New("test: no dial")
	}})
	for _, u := range []string{
		"http://2130706433/", "http://0x7f.1/", "http://127.1/", "http://0177.0.0.1/", "http://0x7f000001/",
		"http://[::ffff:7f00:1]/", "http://[fe80::1%25en0]/",
		"http://localhost/", "http://localhost./", "http://a.localhost/", "http://LOCALHOST/",
		"http://127.0.0.1:22/", "http://example.com:8080/", "ftp://example.com/", "file:///etc/hosts",
		"gopher://example.com/", "javascript:alert(1)", "http://user:pass@example.com/", "http://user@example.com/",
		"http:///nohost", "http://example.com:99999/",
	} {
		_, err := f.Fetch(context.Background(), u)
		refusedErr(t, err)
	}
	if recorder.calls != 0 {
		t.Fatalf("the resolver was asked %d times", recorder.calls)
	}
}

type recordingResolver struct {
	mu    sync.Mutex
	inner Resolver
	calls int
}

func (r *recordingResolver) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	r.mu.Lock()
	r.calls++
	r.mu.Unlock()
	return nil, errors.New("test: not resolving")
}

// The socket's own check refuses a non-public address however it was
// reached.
func TestControlRefusesNonPublicSockets(t *testing.T) {
	for _, a := range []string{"127.0.0.1:80", "[::1]:443", "10.0.0.1:80", "[::ffff:127.0.0.1]:80"} {
		if control("tcp", a, nil) == nil {
			t.Errorf("%s allowed", a)
		}
	}
	if err := control("tcp", "93.184.216.34:443", nil); err != nil {
		t.Errorf("public refused: %v", err)
	}
	// Through the default dialer, a literal private host is refused before
	// the socket; Control is the layer below it.
	f := New(Config{Resolver: &recordingResolver{}})
	_, err := f.Fetch(context.Background(), "http://10.0.0.1/")
	refusedErr(t, err)
}

func TestPublicAddresses(t *testing.T) {
	for _, a := range []netip.Addr{publicA, publicB, netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("2a00:1450:4001::1")} {
		if !Public(a) {
			t.Errorf("%s refused", a)
		}
	}
}

func TestRedirectsAreCheckedAndCounted(t *testing.T) {
	w := newWorld(t)
	hops := 0
	w.serve("hops.example", publicA, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		var n int
		fmt.Sscanf(r.URL.Path, "/%d", &n)
		if n > 0 {
			hops++
			http.Redirect(rw, r, fmt.Sprintf("/%d", n-1), http.StatusFound)
			return
		}
		rw.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(rw, "arrived")
	}))
	f := w.fetcher()
	resp, err := f.Fetch(context.Background(), "http://hops.example/5")
	if err != nil {
		t.Fatalf("5 redirects: %v", err)
	}
	if resp.URL != "http://hops.example/0" {
		t.Fatalf("final URL %s", resp.URL)
	}
	_, err = f.Fetch(context.Background(), "http://hops.example/6")
	refusedErr(t, err)
}

// No cookies, credentials or proxy: a cookie set on the first response
// isn't sent on the redirect, no Authorization header ever goes, and a
// proxy in the environment isn't used.
func TestNoCookiesCredentialsOrProxy(t *testing.T) {
	trap := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("the proxy was used") }))
	defer trap.Close()
	t.Setenv("HTTP_PROXY", trap.URL)
	t.Setenv("HTTPS_PROXY", trap.URL)
	w := newWorld(t)
	var seen []http.Header
	w.serve("jar.example", publicA, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Clone())
		if r.URL.Path == "/" {
			http.SetCookie(rw, &http.Cookie{Name: "session", Value: "secret"})
			http.Redirect(rw, r, "/next", http.StatusFound)
			return
		}
		rw.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(rw, "ok")
	}))
	if _, err := w.fetcher().Fetch(context.Background(), "http://jar.example/"); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 {
		t.Fatalf("%d requests", len(seen))
	}
	for _, h := range seen {
		if h.Get("Cookie") != "" || h.Get("Authorization") != "" || !strings.HasPrefix(h.Get("User-Agent"), "Mandalore") || h.Get("Accept-Encoding") != "identity" {
			t.Errorf("headers %v", h)
		}
	}
}

func TestTLS(t *testing.T) {
	w := newWorld(t)
	srv := httptest.NewTLSServer(page("<p>secure</p>"))
	defer srv.Close()
	w.names["example.com"] = []netip.Addr{publicA}
	w.routes[publicA] = srv.Listener.Addr().String()
	f := New(Config{Resolver: w, dial: w.dial, RootCAs: rootsOf(srv)})
	resp, err := f.Fetch(context.Background(), "https://example.com/")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(resp.Body), "secure") {
		t.Fatalf("body %q", resp.Body)
	}
	// Without the test root, the certificate isn't trusted.
	if _, err := New(Config{Resolver: w, dial: w.dial}).Fetch(context.Background(), "https://example.com/"); err == nil {
		t.Fatal("an untrusted certificate was accepted")
	}
}

func rootsOf(srv *httptest.Server) *x509.CertPool {
	return srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
}

// Size, deadline, encoding, status and type: each fails rather than store
// a partial or wrong page.
func TestBoundsAndRefusals(t *testing.T) {
	w := newWorld(t)
	block := make(chan struct{})
	defer close(block)
	w.serve("bounds.example", publicA, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/big":
			rw.Header().Set("Content-Type", "text/plain")
			chunk := strings.Repeat("x", 1<<20)
			for i := 0; i <= MaxBytes>>20; i++ {
				fmt.Fprint(rw, chunk)
			}
		case "/declared-big":
			rw.Header().Set("Content-Type", "text/plain")
			rw.Header().Set("Content-Length", fmt.Sprint(MaxBytes+1))
			rw.WriteHeader(200)
		case "/exact":
			rw.Header().Set("Content-Type", "text/plain")
			fmt.Fprint(rw, strings.Repeat("y", MaxBytes))
		case "/slow-body":
			rw.Header().Set("Content-Type", "text/plain")
			fmt.Fprint(rw, "start")
			rw.(http.Flusher).Flush()
			<-block
		case "/slow-headers":
			<-block
		case "/gzip":
			rw.Header().Set("Content-Type", "text/plain")
			rw.Header().Set("Content-Encoding", "gzip")
			fmt.Fprint(rw, "\x1f\x8b")
		case "/404":
			http.NotFound(rw, r)
		case "/503":
			rw.WriteHeader(503)
		case "/svg":
			rw.Header().Set("Content-Type", "image/svg+xml")
			fmt.Fprint(rw, "<svg/>")
		case "/fake-pdf":
			rw.Header().Set("Content-Type", "application/pdf")
			fmt.Fprint(rw, "<html>not a pdf</html>")
		case "/png-as-text":
			rw.Header().Set("Content-Type", "text/plain")
			fmt.Fprint(rw, "\x89PNG\r\n\x1a\nrest")
		case "/no-type":
			rw.Header()["Content-Type"] = nil
			fmt.Fprint(rw, "%PDF-1.4 sniffed")
		case "/huge-headers":
			for i := 0; i < 200; i++ {
				rw.Header().Add(fmt.Sprintf("X-Pad-%d", i), strings.Repeat("h", 512))
			}
			rw.WriteHeader(200)
		}
	}))
	f := w.fetcher()
	f.cfg.timeout = 500 * time.Millisecond
	cases := []struct {
		path    string
		refused bool
		limit   bool
	}{
		{"/big", true, true}, {"/declared-big", true, true},
		{"/slow-body", false, false}, {"/slow-headers", false, false},
		{"/gzip", true, false}, {"/404", true, false}, {"/503", false, false},
		{"/svg", true, false}, {"/fake-pdf", true, false}, {"/png-as-text", true, false},
		{"/huge-headers", false, false},
	}
	for _, c := range cases {
		_, err := f.Fetch(context.Background(), "http://bounds.example"+c.path)
		var e *Error
		if !errors.As(err, &e) || e.Refused != c.refused || e.Limit != c.limit {
			t.Errorf("%s: got %v, want refused %v limit %v", c.path, err, c.refused, c.limit)
		}
	}
	f.cfg.timeout = Timeout
	if resp, err := f.Fetch(context.Background(), "http://bounds.example/exact"); err != nil || len(resp.Body) != MaxBytes {
		t.Errorf("exactly MaxBytes: %v", err)
	}
	if resp, err := f.Fetch(context.Background(), "http://bounds.example/no-type"); err != nil || resp.MediaType != "application/pdf" {
		t.Errorf("sniffed PDF: %v %+v", err, resp)
	}
}

// At most MaxConcurrent fetches run at once; one more waits, and fails if
// none frees within its deadline.
func TestConcurrencyIsCapped(t *testing.T) {
	w := newWorld(t)
	release := make(chan struct{})
	var mu sync.Mutex
	inside := 0
	w.serve("slow.example", publicA, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		mu.Lock()
		inside++
		mu.Unlock()
		<-release
		rw.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(rw, "ok")
	}))
	f := w.fetcher()
	var wg sync.WaitGroup
	for i := 0; i < MaxConcurrent; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = f.Fetch(context.Background(), "http://slow.example/")
		}()
	}
	for {
		mu.Lock()
		n := inside
		mu.Unlock()
		if n == MaxConcurrent {
			break
		}
		time.Sleep(time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := f.Fetch(ctx, "http://slow.example/")
	var e *Error
	if !errors.As(err, &e) || e.Refused || !strings.Contains(e.Reason, "busy") {
		t.Errorf("the extra fetch: %v", err)
	}
	close(release)
	wg.Wait()
}

func TestAllowedTypeForSuppliedFiles(t *testing.T) {
	if mt, err := AllowedType("text/html; charset=windows-1252; foo=bar", []byte("<p>x")); err != nil || mt != "text/html; charset=windows-1252" {
		t.Errorf("html: %q %v", mt, err)
	}
	if _, err := AllowedType("image/png", []byte("not png")); err == nil {
		t.Error("a PNG without its magic was allowed")
	}
	if _, err := AllowedType("application/x-sh", []byte("#!/bin/sh")); err == nil {
		t.Error("a shell script was allowed")
	}
}
