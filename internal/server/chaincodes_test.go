package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/fetch"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// web is a test network for the server's fetcher: names resolve to
// public-looking addresses, and only those reach local servers. Any other
// dial fails the test.
type web struct {
	t      *testing.T
	mu     sync.Mutex
	names  map[string][]netip.Addr
	routes map[netip.Addr]string
	dialed []netip.AddrPort
}

func (w *web) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if a, ok := w.names[host]; ok {
		return a, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

func (w *web) dial(ctx context.Context, ap netip.AddrPort) (net.Conn, error) {
	w.mu.Lock()
	w.dialed = append(w.dialed, ap)
	local, ok := w.routes[ap.Addr()]
	w.mu.Unlock()
	if !fetch.Public(ap.Addr()) {
		w.t.Errorf("dialled %s, which isn't public", ap)
		return nil, errors.New("test: non-public dial")
	}
	if !ok {
		return nil, errors.New("test: no route")
	}
	var d net.Dialer
	return d.DialContext(ctx, "tcp", local)
}

// captureServer starts a server whose fetcher uses a test web with one
// site, site.example, at a public-looking address.
func captureServer(t *testing.T, c Config, site http.Handler) (*Server, *httptest.Server, *web) {
	t.Helper()
	s, h, _ := startServer(t, c)
	w := &web{t: t, names: map[string][]netip.Addr{}, routes: map[netip.Addr]string{}}
	public := netip.MustParseAddr("93.184.216.34")
	srv := httptest.NewServer(site)
	t.Cleanup(srv.Close)
	w.names["site.example"] = []netip.Addr{public}
	w.routes[public] = srv.Listener.Addr().String()
	s.fetcher = fetch.New(fetch.Config{Resolver: w, Dial: w.dial})
	return s, h, w
}

func site() http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hedges":
			rw.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(rw, "<html><body><nav>menu</nav><article><h1>Hedge laying</h1><p>Lay the hedge in winter, when the sap is down.</p><h2>Tools</h2><p>A billhook and gloves.</p></article></body></html>")
		case "/to-private":
			http.Redirect(rw, r, "http://10.0.0.1/", http.StatusFound)
		case "/busy":
			rw.WriteHeader(http.StatusServiceUnavailable)
		default:
			http.NotFound(rw, r)
		}
	})
}

// Fetching a page: a chain code with its text and headings, found only
// when search asks for chain codes, never injected.
func TestChaincodeCaptureFetchesAPage(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "capture")
	_, h, _ := captureServer(t, testConfig(t, sig), site())
	session := connect(t, h, "/mcp", writeToken)
	r := okResult(t, session, "chaincode_capture", map[string]any{"request_id": "capture-page-0001", "url": "http://site.example/hedges"})
	id := r["chaincode_id"].(string)
	if r["kind"] != "page" || r["origin"] != "fetched" || r["title"] != "Hedge laying" || r["deduplicated"] != false || len(r["headings"].([]any)) != 2 {
		t.Fatalf("receipt %v", r)
	}
	got := okResult(t, session, "get", map[string]any{"id": id})["chaincode"].(map[string]any)
	if !strings.Contains(got["text"].(string), "sap is down") || strings.Contains(got["text"].(string), "menu") || got["text_source"] != "extracted" {
		t.Fatalf("get %v", got)
	}
	if hits := okResult(t, session, "search", map[string]any{"query": "sap", "in": []string{"chaincode"}})["chaincodes"].([]any); len(hits) != 1 {
		t.Fatalf("search %v", hits)
	}
	if recs := okResult(t, session, "search", map[string]any{"query": "sap"})["records"].([]any); len(recs) != 0 {
		t.Fatalf("chain-code text in records: %v", recs)
	}
	if _, text := call(t, session, "memory_context", map[string]any{"event": "prompt", "prompt": "when is the sap down for hedge laying?", "shape": "text"}); strings.Contains(text, "sap") {
		t.Fatalf("memory_context injected a chain code: %s", text)
	}
	// The same bytes supplied with a claimed URL join the chain code.
	html := "<html><body><nav>menu</nav><article><h1>Hedge laying</h1><p>Lay the hedge in winter, when the sap is down.</p><h2>Tools</h2><p>A billhook and gloves.</p></article></body></html>"
	again := okResult(t, session, "chaincode_capture", map[string]any{"request_id": "capture-page-0002", "content": base64.StdEncoding.EncodeToString([]byte(html)),
		"media_type": "text/html", "url": "https://example.com/hedges"})
	if again["chaincode_id"] != id || again["deduplicated"] != true {
		t.Fatalf("supplied same bytes %v", again)
	}
	caps := okResult(t, session, "get", map[string]any{"id": id})["chaincode"].(map[string]any)["captures"].([]any)
	if len(caps) != 2 || caps[0].(map[string]any)["claimed"] != true || caps[1].(map[string]any)["claimed"] != false {
		t.Fatalf("captures %v", caps)
	}
}

// Acceptance 1 through the tool: every non-public address, by name, by
// literal and behind a redirect, is refused and never dialled.
func TestChaincodeCaptureRefusesNonPublicAddresses(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "capture-private")
	_, h, w := captureServer(t, testConfig(t, sig), site())
	for _, addr := range []string{"127.0.0.1", "10.0.0.1", "169.254.169.254", "100.64.0.1", "::1", "fd00::1", "::ffff:127.0.0.1", "64:ff9b::7f00:1"} {
		w.names["inside-"+strings.NewReplacer(":", "-", ".", "-").Replace(addr)+".example"] = []netip.Addr{netip.MustParseAddr(addr)}
	}
	session := connect(t, h, "/mcp", writeToken)
	var urls []string
	for name := range w.names {
		if name != "site.example" {
			urls = append(urls, "http://"+name+"/")
		}
	}
	urls = append(urls, "http://127.0.0.1/", "http://[::1]/", "http://0x7f.1/", "http://localhost/", "http://site.example/to-private", "file:///etc/hosts", "http://site.example:22/")
	for i, u := range urls {
		if code := failCode(t, session, "chaincode_capture", map[string]any{"request_id": fmt.Sprintf("capture-private-%04d", i), "url": u}); code != "input.invalid" {
			t.Errorf("%s: %s", u, code)
		}
	}
	for _, ap := range w.dialed {
		if !fetch.Public(ap.Addr()) {
			t.Errorf("dialled %s", ap)
		}
	}
}

// Supplied files, images and their descriptions, the type allow-list,
// failures that may work later, the rate limit and the storage cap.
func TestChaincodeCaptureInputsAndLimits(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "capture-limits")
	c := testConfig(t, sig)
	c.ChainCodes = &ChainCodeConfig{MaxStorageBytes: 4096}
	s, h, _ := captureServer(t, c, site())
	session := connect(t, h, "/mcp", writeToken)
	png := base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\nhedge sketch"))
	img := okResult(t, session, "chaincode_capture", map[string]any{"request_id": "capture-image-0001", "content": png, "media_type": "image/png",
		"filename": "sketch.png", "description": "A laid hedge, pleachers at forty-five degrees."})
	if img["kind"] != "image" || img["title"] != "sketch.png" {
		t.Fatalf("image %v", img)
	}
	if got := okResult(t, session, "get", map[string]any{"id": img["chaincode_id"]})["chaincode"].(map[string]any); got["text_source"] != "agent" {
		t.Fatalf("image text %v", got)
	}
	cases := []struct {
		args map[string]any
		code string
	}{
		{map[string]any{"content": png}, "input.invalid"},                                                    // no media type
		{map[string]any{"url": "http://site.example/hedges", "content": png, "media_type": "image/png"}, ""}, // claimed URL: fine
		{map[string]any{"content": base64.StdEncoding.EncodeToString([]byte("<p>x</p>")), "media_type": "text/html", "description": "no"}, "input.invalid"},
		{map[string]any{"content": base64.StdEncoding.EncodeToString([]byte("#!/bin/sh")), "media_type": "application/x-sh"}, "input.invalid"},
		{map[string]any{"content": png, "media_type": "image/png", "url": "javascript:alert(1)"}, "input.invalid"},
		{map[string]any{"url": "http://site.example/missing"}, "input.invalid"},
		{map[string]any{"url": "http://site.example/busy"}, "capture.failed"},
		{map[string]any{"content": base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("big text "), 600)), "media_type": "text/plain"}, "limit.exceeded"},
	}
	for i, tc := range cases {
		tc.args["request_id"] = fmt.Sprintf("capture-case-%04d", i)
		_, text := call(t, session, "chaincode_capture", tc.args)
		ok, _, code := envelope(t, text)
		if tc.code == "" && !ok || tc.code != "" && code != tc.code {
			t.Errorf("case %d: %s", i, text)
		}
	}
	// The rate limit counts every capture: the 31st in an hour is refused.
	s.captures = newCaptureLimiter()
	for i := 0; i < capturesPerHour; i++ {
		if !s.captures.allow("x") {
			t.Fatalf("capture %d refused", i)
		}
	}
	if s.captures.allow("x") || !s.captures.allow("y") {
		t.Fatal("the hourly limit isn't per installation")
	}
	later := time.Now().Add(61 * time.Minute)
	s.captures.now = func() time.Time { return later }
	if !s.captures.allow("x") {
		t.Fatal("the limit didn't reset after an hour")
	}
}

// pdfPages is a PDF whose page tree names one page n times.
func pdfPages(n int) []byte {
	var b bytes.Buffer
	b.WriteString("%PDF-1.7\n1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n")
	fmt.Fprintf(&b, "2 0 obj\n<< /Type /Pages /Kids [%s] /Count %d >>\nendobj\n", strings.TrimSuffix(strings.Repeat("3 0 R ", n), " "), n)
	b.WriteString("3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 10 10] >>\nendobj\ntrailer\n<< /Root 1 0 R >>\n%%EOF\n")
	return b.Bytes()
}

// A 5 MiB PDF captures and extracts (acceptance 7); a PDF over the page
// cap fails the capture with nothing stored, no partial text (the
// requester's condition on PDFium). PDFium compiles in the test's child,
// so this runs on a plain build in bin/ci's plain step.
func TestChaincodeCapturePDFs(t *testing.T) {
	plainBuildOnly(t)
	sig := testfixture.NewServerSignet(t, "capture-pdf")
	s, h, _ := captureServer(t, testConfig(t, sig), site())
	session := connect(t, h, "/mcp", writeToken)
	pdf := bigPDF(5 << 20)
	encoded := base64.StdEncoding.EncodeToString(pdf)
	measure := measureMemory()
	r := okResult(t, session, "chaincode_capture", map[string]any{"request_id": "capture-pdf-00001", "content": encoded, "media_type": "application/pdf", "filename": "grafting.pdf"})
	growth, rss := measure()
	// Acceptance 9 rechecked for capture: the same bound as attachments.
	t.Logf("a 5 MiB PDF capture: peak Go heap %.0f MiB above the start; peak resident size of the test process %.0f MiB", growth, rss)
	if growth > 320 {
		t.Fatalf("a 5 MiB capture took %.0f MiB of heap, over 320", growth)
	}
	if r["kind"] != "pdf" || r["size"].(float64) != float64(len(pdf)) || r["text_bytes"].(float64) == 0 {
		t.Fatalf("receipt %v", r)
	}
	before, _ := s.signets["/mcp"].memory.ChaincodeStorage()
	if code := failCode(t, session, "chaincode_capture", map[string]any{"request_id": "capture-pdf-00002", "content": base64.StdEncoding.EncodeToString(pdfPages(5001)), "media_type": "application/pdf"}); code != "limit.exceeded" {
		t.Fatalf("a PDF over the page cap: %s", code)
	}
	if after, _ := s.signets["/mcp"].memory.ChaincodeStorage(); after != before {
		t.Fatalf("a refused capture stored something: %d → %d", before, after)
	}
}

// A retry with identical input and the same request_id returns the first
// receipt, its headings included, though the second call finds the bytes
// stored and the page is fetched no more.
func TestChaincodeCaptureRetries(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "capture-retry")
	var fetched int
	var mu sync.Mutex
	_, h, _ := captureServer(t, testConfig(t, sig), http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		mu.Lock()
		fetched++
		mu.Unlock()
		site().ServeHTTP(rw, r)
	}))
	session := connect(t, h, "/mcp", writeToken)
	args := map[string]any{"request_id": "capture-retry-0001", "url": "http://site.example/hedges"}
	first := okResult(t, session, "chaincode_capture", args)
	again := okResult(t, session, "chaincode_capture", args)
	if again["chaincode_id"] != first["chaincode_id"] || again["title"] != "Hedge laying" || len(again["headings"].([]any)) != 2 {
		t.Fatalf("retry %v", again)
	}
	if fetched != 1 {
		t.Fatalf("fetched %d times", fetched)
	}
	args["url"] = "http://site.example/other"
	if code := failCode(t, session, "chaincode_capture", args); code != "request.conflict" {
		t.Fatalf("other input under the key: %s", code)
	}
}

// Concurrent captures can't pass the storage cap together, and the hourly
// limit is the tool's.
func TestChaincodeCaptureCapAndRateUnderLoad(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "capture-cap")
	c := testConfig(t, sig)
	c.ChainCodes = &ChainCodeConfig{MaxStorageBytes: 1000}
	s, h, _ := captureServer(t, c, site())
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			session := connect(t, h, "/mcp", writeToken)
			body := base64.StdEncoding.EncodeToString([]byte(strings.Repeat(fmt.Sprint(i), 600)))
			call(t, session, "chaincode_capture", map[string]any{"request_id": fmt.Sprintf("capture-cap-%06d", i), "content": body, "media_type": "text/plain"})
		}()
	}
	wg.Wait()
	if n, err := s.signets["/mcp"].memory.ChaincodeStorage(); err != nil || n > 1000 {
		t.Fatalf("storage %d past the 1000-byte cap: %v", n, err)
	}
	s.captures = newCaptureLimiter()
	session := connect(t, h, "/mcp", writeToken)
	var last string
	for i := 0; i <= capturesPerHour; i++ {
		_, text := call(t, session, "chaincode_capture", map[string]any{"request_id": fmt.Sprintf("capture-rate-%06d", i), "url": "http://site.example/missing"})
		_, _, last = envelope(t, text)
	}
	if last != "limit.exceeded" {
		t.Fatalf("capture %d: %s", capturesPerHour+1, last)
	}
}

// The production fetcher dials with the socket check and takes the
// operator's settings; bad settings are refused at start.
func TestFetcherConfigFromChainCodes(t *testing.T) {
	c := Config{ChainCodes: &ChainCodeConfig{ExtraPorts: []int{8443}, RefusedNetworks: []string{"203.0.113.7", "198.51.100.0/24"}}}
	fc, err := fetcherConfig(c)
	if err != nil || fc.Dial != nil || len(fc.Ports) != 1 || len(fc.Refused) != 2 || fc.Refused[0].String() != "203.0.113.7/32" {
		t.Fatalf("%+v %v", fc, err)
	}
	for _, bad := range []*ChainCodeConfig{{RefusedNetworks: []string{"::ffff:203.0.113.7"}}, {RefusedNetworks: []string{"not a network"}}, {ExtraPorts: []int{443}}, {MaxStorageBytes: -1}} {
		if err := bad.validate(); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}

// No refusal or failure an agent sees names what a host resolved to, the
// address dialled, or the networks the server refuses: a prompt-injected
// page could otherwise map the inside network through the tool. The
// server's log keeps the detail (#339 review M1).
func TestCaptureRefusalsRevealNoAddresses(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "capture-quiet")
	s, h, w := captureServer(t, testConfig(t, sig), site())
	var logged strings.Builder
	s.log = log.New(&logged, "", 0)
	secrets := map[string]string{
		"printer.example": "10.20.30.40",
		"router.example":  "fd12:3456::1",
		"mixed.example":   "192.168.7.9",
		// Public addresses, so these reach the operator's refused
		// networks and the dial, not the non-public check (#339 review).
		"refused.example": "93.184.216.50",
		"closed.example":  "93.184.216.60",
	}
	for name, a := range secrets {
		w.names[name] = []netip.Addr{netip.MustParseAddr(a)}
	}
	w.names["mixed.example"] = append([]netip.Addr{netip.MustParseAddr("93.184.216.34")}, w.names["mixed.example"]...)
	// A public address whose connection fails: the dial error names it,
	// and the local port it was routed to.
	w.routes[netip.MustParseAddr("93.184.216.60")] = "127.0.0.1:1"
	s.fetcher = fetch.New(fetch.Config{Resolver: w, Dial: w.dial, Refused: []netip.Prefix{netip.MustParsePrefix("93.184.216.50/32")}})
	session := connect(t, h, "/mcp", writeToken)
	i := 0
	for name, a := range secrets {
		i++
		_, text := call(t, session, "chaincode_capture", map[string]any{"request_id": fmt.Sprintf("capture-quiet-%04d", i), "url": "http://" + name + "/"})
		for _, leak := range []string{a, "/32", "127.0.0.1", "networks", "resolves"} {
			if strings.Contains(text, leak) {
				t.Errorf("%s: the agent saw %q: %s", name, leak, text)
			}
		}
		if !strings.Contains(logged.String(), name) {
			t.Errorf("%s: nothing logged", name)
		}
	}
	// Each row reached its own path: the log names it.
	for _, want := range []string{"printer.example resolves to 10.20.30.40, which isn't a public address",
		"refused.example resolves to 93.184.216.50, which is on this machine's networks or one the operator refuses",
		"couldn't connect to closed.example", "127.0.0.1:1"} {
		if !strings.Contains(logged.String(), want) {
			t.Errorf("the log lacks %q: %s", want, logged.String())
		}
	}
}
