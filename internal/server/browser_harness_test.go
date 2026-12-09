package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/holotable"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// TestServeForBrowser serves the hostile-HTML table to a real browser for
// bin/holotable-browser-test (docs/development.md). It runs only with
// MANDALORE_BROWSER_HARNESS=1: it saves one puck per row of
// web/holotable/hostile.json, signs the owner in, prints the port, the
// session cookie and the pucks on a line starting BROWSER_HARNESS, records
// every request to /canary/…, answers /canary/report with them, and ends
// at /canary/done or after ten minutes.
//
// In "both" it also saves a board (#312 PR 6): an agent's rectangle, a text
// element holding hostile rows 1 and 6, and an image. POST /canary/mcp/<tool>
// calls that MCP tool as the agent with the body as its arguments and
// answers its result, so the browser test can act as an agent beside the
// page.
//
// MANDALORE_BROWSER_MODE picks the layers (the plan's layer-failure runs):
// "both" as shipped; "policy" stores and serves each row's raw HTML, the
// sanitizer bypassed, so the page policy stands alone; "sanitizer" serves
// pages with no policy header, so the sanitizer stands alone; "neither"
// turns both off, to calibrate which rows run script at all. The
// chain-code page follows the same modes: its escaping is its sanitizer.
// The hooks it sets exist for this and are set nowhere else.
func TestServeForBrowser(t *testing.T) {
	if os.Getenv("MANDALORE_BROWSER_HARNESS") == "" {
		t.Skip("set MANDALORE_BROWSER_HARNESS=1 (bin/holotable-browser-test runs it)")
	}
	mode := os.Getenv("MANDALORE_BROWSER_MODE")
	switch mode {
	case "both":
	case "policy":
		saved, savedRender := pageHTML, renderChaincode
		pageHTML = func(_ *signet, stored string) string { return stored }
		renderChaincode = unescapedChaincode
		t.Cleanup(func() { pageHTML, renderChaincode = saved, savedRender })
	case "sanitizer":
		saved, savedChain := pagePolicyFor, chaincodePolicyFor
		pagePolicyFor = func(string) string { return "" }
		chaincodePolicyFor = func() string { return "" }
		t.Cleanup(func() { pagePolicyFor, chaincodePolicyFor = saved, savedChain })
	case "neither":
		// The calibration: both layers off, so the test can show which
		// rows run script in this browser and that its canaries work.
		savedHTML, savedPolicy, savedRender, savedChain := pageHTML, pagePolicyFor, renderChaincode, chaincodePolicyFor
		pageHTML = func(_ *signet, stored string) string { return stored }
		pagePolicyFor = func(string) string { return "" }
		renderChaincode = unescapedChaincode
		chaincodePolicyFor = func() string { return "" }
		t.Cleanup(func() {
			pageHTML, pagePolicyFor, renderChaincode, chaincodePolicyFor = savedHTML, savedPolicy, savedRender, savedChain
		})
	default:
		t.Fatalf("MANDALORE_BROWSER_MODE is both, policy, sanitizer or neither, not %q", mode)
	}
	raw, err := os.ReadFile("../../web/holotable/hostile.json")
	if err != nil {
		t.Fatal(err)
	}
	var rows []struct {
		Row  int    `json:"row"`
		HTML string `json:"html"`
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatal(err)
	}
	sig := testfixture.NewServerSignet(t, "browser")
	e := startOAuth(t, sig)
	var mu sync.Mutex
	hits := map[string]int{}
	var snapshot map[string]string
	done := make(chan struct{})
	var once sync.Once
	inner := e.handler.Load().(http.Handler)
	edits := newEditControls(t, e)
	e.handler.Store(http.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/canary/edits/") && mode == "both":
			edits.control(w, r)
		case strings.HasSuffix(r.URL.Path, "/edits") && strings.HasPrefix(r.URL.Path, "/p/"):
			rec := &statusRecorder{ResponseWriter: w}
			inner.ServeHTTP(rec, r)
			if rec.code == http.StatusServiceUnavailable {
				edits.refused.Add(1)
			}
		case r.URL.Path == "/canary/plant" && r.Method == http.MethodPost && mode == "both":
			// An element written as a release before 3.5 stored it, past
			// the board rules (#419): a tombstone without an index, or an
			// orphaned label. It takes the puck's next sequence number and
			// wakes the open pages.
			raw, _ := io.ReadAll(r.Body)
			if err := plantElement(e.server.signets["/mcp"], r.URL.Query().Get("block"), raw); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/canary/report":
			mu.Lock()
			out, _ := json.Marshal(hits)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(out)
		case r.URL.Path == "/canary/done":
			once.Do(func() { close(done) })
		case strings.HasPrefix(r.URL.Path, "/canary/mcp/") && r.Method == http.MethodPost && mode == "both":
			args, _ := io.ReadAll(r.Body)
			res := e.server.signets["/mcp"].call(r.Context(), pageAgent, strings.TrimPrefix(r.URL.Path, "/canary/mcp/"), args)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, textOf(res))
		case r.URL.Path == "/canary/embed" && snapshot != nil:
			// A page on the server's origin that embeds the captured
			// snapshot every way a page can (acceptance 4): none may run it.
			link, poly := "/b/"+snapshot["sha256"], "/b/"+snapshot["polyglot"]
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprintf(w, `<!doctype html><title>embed</title><iframe src="%[1]s"></iframe><object data="%[1]s" type="text/html"></object><embed src="%[1]s" type="text/html"><iframe src="%[2]s"></iframe><object data="%[2]s" type="text/html"></object><img src="%[2]s"><a id="dl" href="%[1]s">snapshot</a>`, link, poly)
		case strings.HasPrefix(r.URL.Path, "/canary/"):
			mu.Lock()
			hits[r.URL.Path]++
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			inner.ServeHTTP(w, r)
		}
	})))
	g := e.server.signets["/mcp"]
	type built struct {
		Row  int    `json:"row"`
		Puck string `json:"puck"`
	}
	var pucks []built
	for _, row := range rows {
		// The label first: a row that leaves svg or math open drops the
		// rest of its block.
		html := fmt.Sprintf("<p>row %d</p>", row.Row) + row.HTML
		content := html
		if mode == "policy" || mode == "neither" {
			content = "<p>placeholder</p>"
		}
		r := tool(t, e, "puck_save", map[string]any{"request_id": fmt.Sprintf("browser-row-%08d", row.Row), "puck": map[string]any{"scope": orchardScope,
			"title": fmt.Sprintf("Row %d", row.Row), "blocks": []any{map[string]any{"type": "html", "html": content}}}})
		puck := r["puck_id"].(string)
		if mode == "policy" || mode == "neither" {
			// The raw row, stored past the sanitizer as a new version.
			block := r["blocks"].([]any)[0].(map[string]any)
			store, _ := g.memory.Store()
			actor := "Synthetic Owner"
			if _, err := store.DB().Write(context.Background(), signetdb.Provenance{DeviceID: g.device, Actor: &actor, Via: signetdb.ViaCLI}, func(w *signetdb.Tx) error {
				_, err := w.ExecContext(context.Background(), `INSERT INTO block_versions (version_id, block_id, parent_id, position, html, record_id, removed, seq, write_id)
					SELECT ?, block_id, version_id, position, ?, NULL, 0, seq, ? FROM block_versions WHERE version_id = ?`,
					signetdb.NewID("bv"), html, w.WriteID, block["version_id"])
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		pucks = append(pucks, built{row.Row, puck})
	}
	// A chain code whose extracted text is hostile HTML, cited by a record
	// so the page marks a range of it: in every mode but "neither" its
	// page must run nothing (#330 PR 6, acceptance 4 again).
	hostile := "Graft in spring. <script>fetch('/canary/c/9101')</script><img src=x onerror=\"fetch('/canary/c/9102')\"><iframe src=\"/canary/c/9103\"></iframe> Whip and tongue."
	chain := tool(t, e, "chaincode_capture", map[string]any{"request_id": "browser-chainpage-01", "content": base64.StdEncoding.EncodeToString([]byte(hostile)), "media_type": "text/plain", "url": "https://example.com/graft"})
	cited := tool(t, e, "memory_save", map[string]any{"request_id": "browser-chainpage-02", "record": map[string]any{"kind": "decision", "summary": "Whip and tongue",
		"body": "Graft in spring.", "basis": "user-direction", "reason": "Browser test", "scope": orchardScope},
		"cites": []any{map[string]any{"chaincode_id": chain["chaincode_id"], "quote": "<script>fetch('/canary/c/9101')</script>"}}})
	history := tool(t, e, "get", map[string]any{"id": cited["record_id"]})["citations"].(map[string]any)[cited["id"].(string)].(map[string]any)
	chainPage := "/c/" + chain["chaincode_id"].(string) + "?cit=" + history["citations"].([]any)[0].(map[string]any)["citation_id"].(string)
	// A block that cites it: the page links the cite, and the editor must
	// read it back without the link.
	citing := tool(t, e, "puck_save", map[string]any{"request_id": "browser-chainpage-03", "puck": map[string]any{"scope": orchardScope, "title": "Grafting", "blocks": []any{
		map[string]any{"type": "html", "html": `<p>Graft as <cite data-chaincode="` + chain["chaincode_id"].(string) + `">the guide</cite> says.</p>`,
			"cites": []any{map[string]any{"chaincode_id": chain["chaincode_id"]}}}}}})
	var board map[string]string
	if mode == "both" {
		// A captured HTML snapshot whose script would reach the canaries
		// if it ever ran on the server's origin (acceptance 4).
		snapshotHTML := `<!doctype html><html><body><p>snapshot</p><script>fetch("/canary/s/9001")</script><img src="x" onerror="fetch('/canary/s/9002')"><svg onload="fetch('/canary/s/9003')"></svg><iframe src="/canary/r/9004"></iframe></body></html>`
		captured := tool(t, e, "chaincode_capture", map[string]any{"request_id": "browser-snapshot-0001", "content": base64.StdEncoding.EncodeToString([]byte(snapshotHTML)), "media_type": "text/html", "url": "https://example.com/hostile"})
		// A polyglot: PNG magic, then HTML. /b/ serves it as an image.
		polyglot := tool(t, e, "chaincode_capture", map[string]any{"request_id": "browser-snapshot-0002", "content": base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\n<html><script>fetch('/canary/s/9005')</script></html>")), "media_type": "image/png"})
		snapshot = map[string]string{"chaincode": captured["chaincode_id"].(string), "sha256": captured["sha256"].(string), "polyglot": polyglot["sha256"].(string)}
		var img bytes.Buffer
		pic := image.NewRGBA(image.Rect(0, 0, 40, 30))
		for i := range pic.Pix {
			pic.Pix[i] = 0x80
		}
		_ = png.Encode(&img, pic)
		hostile := ""
		for _, row := range rows {
			if row.Row == 1 || row.Row == 6 {
				hostile += row.HTML + "\n"
			}
		}
		r := tool(t, e, "puck_save", map[string]any{"request_id": "browser-board-0000001", "puck": map[string]any{"scope": orchardScope, "title": "Board",
			"blocks": []any{map[string]any{"type": "board", "elements": []any{
				map[string]any{"id": "agent-1", "type": "rectangle", "x": 40, "y": 40, "width": 160, "height": 90, "strokeColor": "#1e1e1e"},
				map[string]any{"id": "hostile-text", "type": "text", "x": 40, "y": 180, "width": 400, "height": 50, "text": hostile, "originalText": hostile, "fontSize": 16, "fontFamily": 5},
				map[string]any{"id": "agent-image", "type": "image", "x": 300, "y": 40, "width": 80, "height": 60, "fileId": "agentpic1", "status": "saved"},
			}, "files": map[string]string{"agentpic1": base64.StdEncoding.EncodeToString(img.Bytes())}}}}})
		board = map[string]string{"puck": r["puck_id"].(string), "block": r["blocks"].([]any)[0].(map[string]any)["block_id"].(string)}
		// A page for the edit bounds' steps (#346): an html block and a
		// board with two elements an agent will change.
		r = tool(t, e, "puck_save", map[string]any{"request_id": "browser-edits-000001", "puck": map[string]any{"scope": orchardScope, "title": "Edits",
			"blocks": []any{map[string]any{"type": "html", "html": "<p>edit me</p>"}, map[string]any{"type": "board", "elements": []any{
				map[string]any{"id": "omit-1", "type": "rectangle", "x": 300, "y": 100, "width": 60, "height": 40},
				map[string]any{"id": "omit-2", "type": "rectangle", "x": 400, "y": 100, "width": 60, "height": 40},
			}}}}})
		board["edits_puck"] = r["puck_id"].(string)
		board["edits_html"] = r["blocks"].([]any)[0].(map[string]any)["block_id"].(string)
		board["edits_board"] = r["blocks"].([]any)[1].(map[string]any)["block_id"].(string)
	}
	e.enrollOwner(t)
	u, _ := url.Parse(publicURL)
	var cookie *http.Cookie
	for _, c := range e.browser.Jar.Cookies(u) {
		if c.Name == sessionCookie {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatal("no session cookie")
	}
	_, port, _ := strings.Cut(strings.TrimPrefix(e.tls.URL, "https://"), ":")
	line, _ := json.Marshal(map[string]any{"mode": mode, "origin": publicURL, "port": port, "cookie": map[string]string{"name": cookie.Name, "value": cookie.Value}, "rows": pucks, "board": board, "snapshot": snapshot, "chainpage": chainPage, "citingpuck": "/p/" + citing["puck_id"].(string)})
	fmt.Printf("BROWSER_HARNESS %s\n", line)
	select {
	case <-done:
	case <-time.After(10 * time.Minute):
		t.Fatal("the browser test never finished")
	}
}

// plantElement writes one element's JSON to a board as it stands, with
// no checks or rules, at the puck's next sequence number, and wakes the
// open pages: what a release before 3.5 left in a signet.
func plantElement(g *signet, blockID string, raw []byte) error {
	var head struct {
		ID           string `json:"id"`
		Version      int64  `json:"version"`
		VersionNonce int64  `json:"versionNonce"`
		IsDeleted    bool   `json:"isDeleted"`
	}
	if err := json.Unmarshal(raw, &head); err != nil || head.ID == "" {
		return fmt.Errorf("an element with an id: %v", err)
	}
	store, err := g.memory.Store()
	if err != nil {
		return err
	}
	actor := "Synthetic Owner"
	ctx := context.Background()
	if _, err := store.DB().Write(ctx, signetdb.Provenance{DeviceID: g.device, Actor: &actor, Via: signetdb.ViaCLI}, func(w *signetdb.Tx) error {
		var puckID string
		if err := w.QueryRowContext(ctx, "SELECT puck_id FROM puck_blocks WHERE block_id = ?", blockID).Scan(&puckID); err != nil {
			return err
		}
		var seq int64
		if err := w.QueryRowContext(ctx, "UPDATE puck_sequences SET seq = seq + 1 WHERE puck_id = ? RETURNING seq", puckID).Scan(&seq); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `INSERT INTO board_elements (block_id, element_id, version, version_nonce, is_deleted, element, seq)
			VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT (block_id, element_id) DO UPDATE SET version = excluded.version,
			version_nonce = excluded.version_nonce, is_deleted = excluded.is_deleted, element = excluded.element, seq = excluded.seq`,
			blockID, head.ID, head.Version, head.VersionNonce, head.IsDeleted, string(raw), seq); err != nil {
			return err
		}
		_, err := w.ExecContext(ctx, `INSERT INTO board_changes (block_id, seq, element_id, version, element, write_id) VALUES (?, ?, ?, ?, ?, ?)`,
			blockID, seq, head.ID, head.Version, string(raw), w.WriteID)
		return err
	}); err != nil {
		return err
	}
	g.wrote()
	return nil
}

// unescapedChaincode writes a chain code's text as HTML, for the
// layer-failure runs only.
func unescapedChaincode(w io.Writer, p holotable.ChaincodePage) error {
	_, err := io.WriteString(w, "<!doctype html><title>chain code</title><pre>"+p.Before+p.Marked+p.After+"</pre>")
	return err
}

// editControls are the browser test's handles on the edit bounds (#346),
// under /canary/edits/: hold or free every large edit slot, lower the
// answer caps, hold edit replies for a time or changed-element events
// until freed, and count the edits refused with 503, as the server sends
// them (a browser can see a refused upload as a reset).
type editControls struct {
	e        *oauthEnv
	refused  atomic.Int64
	replyMS  atomic.Int64
	mu       sync.Mutex
	slots    []func()
	events   sync.Mutex
	eventsOn bool
}

func newEditControls(t *testing.T, e *oauthEnv) *editControls {
	c := &editControls{e: e}
	editReplyHeld = func() { time.Sleep(time.Duration(c.replyMS.Load()) * time.Millisecond) }
	pageEventHeld = func() { c.events.Lock(); c.events.Unlock() }
	small, large := smallReplyCap, largeReplyCap
	t.Cleanup(func() { editReplyHeld, pageEventHeld, smallReplyCap, largeReplyCap = nil, nil, small, large })
	return c
}

func (c *editControls) control(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	c.mu.Lock()
	defer c.mu.Unlock()
	switch strings.TrimPrefix(r.URL.Path, "/canary/edits/") {
	case "report":
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"refused":%d,"large_free":%d}`, c.refused.Load(), maxLargeEdits-len(c.e.server.bodies.edits))
		return
	case "slots":
		for q.Get("hold") == "1" && len(c.slots) < maxLargeEdits {
			release, ok := c.e.server.bodies.takeEdit()
			if !ok {
				break
			}
			c.slots = append(c.slots, release)
		}
		if q.Get("hold") == "0" {
			for _, release := range c.slots {
				release()
			}
			c.slots = nil
		}
	case "cap":
		n, _ := strconv.Atoi(q.Get("bytes"))
		if n == 0 {
			n, smallReplyCap = maxEditBytes, maxMCPBodyBytes
		} else {
			smallReplyCap = n
		}
		largeReplyCap = n
	case "replies":
		ms, _ := strconv.ParseInt(q.Get("ms"), 10, 64)
		c.replyMS.Store(ms)
	case "events":
		if hold := q.Get("hold") == "1"; hold && !c.eventsOn {
			c.events.Lock()
			c.eventsOn = true
		} else if !hold && c.eventsOn {
			c.events.Unlock()
			c.eventsOn = false
		}
	default:
		http.Error(w, "unknown control", http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// statusRecorder notes a reply's status and passes everything through.
type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.code = code
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }
