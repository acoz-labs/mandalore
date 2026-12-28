package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/adoption"
	"github.com/acoz-labs/mandalore/internal/creed"
	"github.com/acoz-labs/mandalore/internal/droid"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/testfixture"
	"github.com/modelcontextprotocol/go-sdk/auth"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

// Every tool the Creed names is served to a write grant, and every served
// tool is in the Creed except the foundling tools (build 5 folds them into
// search, get and signet_status).
func TestCreedToolsAreServed(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "creedtools")
	_, h, _ := startServer(t, testConfig(t, sig))
	served := toolNamesOf(t, connect(t, h, "/mcp", writeToken))
	for _, name := range creed.Tools() {
		if !slices.Contains(served, name) {
			t.Errorf("the Creed names %s, which isn't served", name)
		}
	}
	for _, name := range served {
		if !slices.Contains(creed.Tools(), name) {
			t.Errorf("%s is served but not in the Creed", name)
		}
	}
}

// creed_get and mandalore://creed serve the same Creed, and each read is
// recorded for the installation.
func TestCreedGetAndResource(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "creedget")
	s, h, _ := startServer(t, testConfig(t, sig))
	session := connect(t, h, "/mcp", readToken)
	if failCode(t, session, "creed_get", map[string]any{"version": 1}) != "input.invalid" {
		t.Error("creed_get took an input")
	}
	r := okResult(t, session, "creed_get", map[string]any{})
	if r["creed_version"] != float64(creed.Version) || r["revision"] != float64(creed.Revision) || r["text"] != creed.Text() || len(r["duties"].([]any)) != len(creed.Duties) {
		t.Fatalf("creed_get: %v", r)
	}
	res, err := session.ReadResource(context.Background(), &sdk.ReadResourceParams{URI: CreedURI})
	if err != nil || len(res.Contents) != 1 || res.Contents[0].Text != creed.Text() || res.Contents[0].MIMEType != "text/markdown" {
		t.Fatalf("resource: %v %+v", err, res)
	}
	if _, readAt := s.observations.fitted(context.Background(), s.state, "r1", "a"); readAt == nil {
		t.Fatal("the Creed read wasn't recorded")
	}
}

// The served Creed names Mandalore's themed terms with their tools (#381),
// and the initialize instructions point at them. A harness fitted to the
// current version is not told to refit, at session start or on its first
// prompt; one fitted to version 15 is, since version 16 changed the
// pre-compact duty's call (#489).
func TestCreedNamesServedWithoutRefit(t *testing.T) {
	if creed.Version != 16 || creed.Revision != 1 {
		t.Fatalf("Creed v%d revision %d: this test pins the Names section to revision 1 of version 16; update it with the Creed", creed.Version, creed.Revision)
	}
	sig := testfixture.NewServerSignet(t, "creednames")
	_, h, _ := startServer(t, testConfig(t, sig))
	session := connect(t, h, "/mcp", writeToken)
	if got := session.InitializeResult().Instructions; got != creed.Instructions(true) || !strings.Contains(got, "Themed names (signet, mission log, bounty, …) are defined in the Creed's Names section.") {
		t.Errorf("instructions: %s", got)
	}
	r := okResult(t, session, "creed_get", map[string]any{})
	if r["creed_version"] != float64(16) || r["revision"] != float64(1) {
		t.Fatalf("creed_get: version %v revision %v", r["creed_version"], r["revision"])
	}
	text := r["text"].(string)
	start, end := strings.Index(text, "\n## Names\n"), strings.Index(text, "\n## Capabilities\n")
	if what := strings.Index(text, "\n## What Mandalore is\n"); what < 0 || start < what || end < start {
		t.Fatalf("no Names section between \"What Mandalore is\" and \"Capabilities\":\n%s", text)
	}
	bullets := strings.Split(text[start:end], "\n- ")
	for _, n := range []struct {
		name  string
		tools []string
	}{
		{"**signet**", []string{"memory_save", "search", "get", "memory_compile", "signet_status"}},
		{"**mission log**", []string{"journal_add", "search"}},
		{"**bounty**", []string{"bounty_list", "bounty_prime", "bounty_save", "attachment_save"}},
		{"**chain code**", []string{"chaincode_capture"}},
		{"**foundling**", []string{"search", "get", "signet_status"}},
		{"**the droid**", nil},
		{"**the Creed** and **the Armorer**", []string{"creed_get"}},
	} {
		i := slices.IndexFunc(bullets, func(b string) bool { return strings.HasPrefix(b, n.name+":") })
		if i < 0 {
			t.Errorf("the Names section has no %s", n.name)
			continue
		}
		for _, tool := range n.tools {
			if !strings.Contains(bullets[i], "`"+tool+"`") {
				t.Errorf("%s doesn't name %s:\n%s", n.name, tool, bullets[i])
			}
		}
	}
	for _, want := range []string{`in: ["journal"]`, "Accept either name from the user, and answer in whichever the user uses."} {
		if !strings.Contains(text[start:end], want) {
			t.Errorf("the Names section lacks %s", want)
		}
	}
	fitted := map[string]any{"shape": "text", "creed_version": 16}
	for _, in := range []map[string]any{{"event": "session-start"}, {"event": "prompt", "prompt": "check the mission log", "session": "names-session-1"}} {
		for k, v := range fitted {
			in[k] = v
		}
		if _, got := call(t, session, "memory_context", in); strings.Contains(got, "Creed") {
			t.Errorf("%v: a harness fitted to version 16 was told about the Creed:\n%s", in["event"], got)
		}
	}
	if fit := okResult(t, session, "signet_status", map[string]any{})["installation"].(map[string]any); fit["fitted_to_current"] != true {
		t.Errorf("fit: %v", fit)
	}
	// The positive control: a harness fitted to version 15 refits on
	// upgrade (#489), as one fitted to 14 did on 4.0 (#441).
	if _, got := call(t, session, "memory_context", map[string]any{"event": "session-start", "shape": "text", "creed_version": 15}); !strings.Contains(got, "Mandalore's Creed changed (v15 → v16); refit this harness: call creed_get.") {
		t.Errorf("version 15 wasn't told to refit:\n%s", got)
	}
}

// The tool description and the Creed's rule on memory_compile give one route
// in the same words (#472): pass a known scope, or search every scope first.
// Reword both together, with this test. Only the rule is read, as the
// Creed's other sections name the same tools.
func TestCompileRouteInDescriptionAndCreed(t *testing.T) {
	const route = "If you know the scope, pass it. " +
		"If you don't, run search with all_scopes first, then memory_compile with the scope it points to, or with the best record IDs as seeds. " +
		"With only a query, memory_compile finds fewer of the needed records than search with all_scopes."
	_, h, _ := startServer(t, testConfig(t, testfixture.NewServerSignet(t, "compileroute")))
	session := connect(t, h, "/mcp", writeToken)
	list, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	description := ""
	for _, tool := range list.Tools {
		if tool.Name == "memory_compile" {
			description = tool.Description
		}
	}
	// Some clients cut a longer description.
	if len(description) > 2048 {
		t.Errorf("memory_compile's description is %d bytes, over 2,048", len(description))
	}
	_, rules, _ := strings.Cut(okResult(t, session, "creed_get", map[string]any{})["text"].(string), "\n## Rules\n")
	rules, _, _ = strings.Cut(rules, "\n## ")
	rule := ""
	for _, r := range strings.Split(rules, "\n- ") {
		if strings.HasPrefix(r, "Use `memory_compile` for ") {
			rule = r
		}
	}
	for where, text := range map[string]string{"tool description": description, "Creed's rule": rule} {
		if plain := strings.Join(strings.Fields(strings.ReplaceAll(text, "`", "")), " "); !strings.Contains(plain, route) {
			t.Errorf("the %s lacks the route %q:\n%s", where, route, text)
		}
	}
}

// Calls are counted per installation, signet, day, tool and event, with
// errors, and flushed to server.db; nothing a client sent is stored, and an
// unknown tool name counts as "other".
func TestObservationsCountCallsNotContent(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "observe")
	s, h, _ := startServer(t, testConfig(t, sig))
	session := connect(t, h, "/mcp", writeToken)
	okResult(t, session, "memory_save", saveArgs("observe-request-0001", "Synthetic secret-free summary"))
	call(t, session, "memory_context", map[string]any{"event": "prompt", "prompt": "sentinel-prompt-7f3a", "creed_version": 1})
	call(t, session, "memory_context", map[string]any{"event": "prompt", "prompt": "again"})
	// An unknown event is client text: it counts as "invalid", and the
	// failed call's Creed version isn't kept.
	call(t, session, "memory_context", map[string]any{"event": "sentinel-event-9c2b", "creed_version": 7})
	failCode(t, session, "get", map[string]any{"id": "rec-nothing-like-this"})
	// The SDK refuses an unknown tool before dispatch; counted anyway, it
	// would be "other".
	s.signets["/mcp"].observe(Client{ID: "c1"}, "no_such_tool_xyz", nil, nil)
	if err := s.observations.flush(context.Background(), s.state); err != nil {
		t.Fatal(err)
	}
	rows, err := s.state.DB.Reader.Query("SELECT installation_id, signet_slug, day, tool, event, calls, errors FROM client_observations ORDER BY tool, event")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][2]int{}
	for rows.Next() {
		var inst, slug, day, tool, event string
		var calls, errs int
		if err := rows.Scan(&inst, &slug, &day, &tool, &event, &calls, &errs); err != nil {
			t.Fatal(err)
		}
		if inst != "c1" || slug != "a" || day != s.now().UTC().Format(time.DateOnly) {
			t.Errorf("row keys: %s %s %s", inst, slug, day)
		}
		got[tool+":"+event] = [2]int{calls, errs}
	}
	rows.Close()
	want := map[string][2]int{"memory_save:": {1, 0}, "memory_context:prompt": {2, 0}, "get:": {1, 1}, "other:": {1, 1}, "memory_context:invalid": {1, 1}}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %v, want %v (all %v)", k, got[k], v, got)
		}
	}
	if len(got) != len(want) {
		t.Errorf("rows %v", got)
	}
	if v, _ := s.observations.fitted(context.Background(), s.state, "c1", "a"); v == nil || *v != 1 {
		t.Errorf("reported version %v", v)
	}
	// Nothing the client sent reaches server.db: scan every column of
	// every table for the prompt, the unknown tool name and the summary.
	for _, table := range serverTables(t, s) {
		for _, sentinel := range []string{"sentinel-prompt-7f3a", "sentinel-event-9c2b", "no_such_tool_xyz", "Synthetic secret-free summary"} {
			if rowHas(t, s, table, sentinel) {
				t.Errorf("%s holds %q", table, sentinel)
			}
		}
	}
	// A failed flush keeps the counts for the next. Its own observations,
	// so the server's flush loop can't take the count first.
	o := newObservations()
	o.record("c1", "a", "search", "", false, s.now())
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if o.flush(cancelled, s.state) == nil {
		t.Fatal("a cancelled flush succeeded")
	}
	if err := o.flush(context.Background(), s.state); err != nil {
		t.Fatal(err)
	}
	var n int
	s.state.DB.Reader.QueryRow("SELECT calls FROM client_observations WHERE tool = 'search'").Scan(&n)
	if n != 1 {
		t.Errorf("search calls after a failed flush: %d", n)
	}
}

// The flush loop writes counts within its interval, and once more when the
// server stops.
func TestObservationsFlushOnTheirOwn(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "flush")
	s, h, _ := startServer(t, testConfig(t, sig))
	session := connect(t, h, "/mcp", readToken)
	okResult(t, session, "creed_get", map[string]any{})
	eventually(t, 5*time.Second, "a flushed count", func() bool {
		var n int
		s.state.DB.Reader.QueryRow("SELECT count(*) FROM client_observations WHERE tool = 'creed_get'").Scan(&n)
		return n == 1
	})
}

// upkeepSettled waits until every upkeep task has recorded its check once,
// so a test's own health rows aren't overwritten by a first run.
func upkeepSettled(t *testing.T, s *Server) {
	t.Helper()
	want := len(s.checks(s.tasks()))
	eventually(t, 10*time.Second, "every check's first run", func() bool {
		rows, err := s.upkeep.Health(context.Background())
		return err == nil && len(rows) >= want
	})
}

// signet_status reports this signet's checks and the server's, the
// embedder (off without one), the queue, and the caller's fit: duties seen
// and missing, the Creed version it reported, and calls and errors.
func TestSignetStatus(t *testing.T) {
	a, b := testfixture.NewServerSignet(t, "status-a"), testfixture.NewServerSignet(t, "status-b")
	s, h, _ := startServer(t, testConfig(t, a, b))
	upkeepSettled(t, s)
	ctx, now := context.Background(), s.now().UnixNano()
	s.upkeep.SetHealth(ctx, "a", "blob sweep", serverdb.HealthWarn, "synthetic warning", now)
	s.upkeep.SetHealth(ctx, "b", "blob sweep", serverdb.HealthFail, "the other signet's failure", now)
	session := connect(t, h, "/s/a/mcp", writeToken)
	if failCode(t, session, "signet_status", map[string]any{"verbose": true}) != "input.invalid" {
		t.Error("signet_status took an input")
	}
	okResult(t, session, "memory_save", saveArgs("status-request-00001", "A decision to count"))
	call(t, session, "memory_context", map[string]any{"event": "session-start", "creed_version": creed.Version})
	r := okResult(t, session, "signet_status", map[string]any{})
	if r["signet_id"] != a.SignetID || r["backup"] != backupOff || r["embedder"].(map[string]any)["state"] != "off" {
		t.Errorf("status: %v", r)
	}
	health := asJSON(r["health"])
	if !strings.Contains(health, "synthetic warning") || strings.Contains(health, "the other signet's failure") {
		t.Errorf("health: %s", health)
	}
	if r["overall"] != serverdb.HealthWarn {
		t.Errorf("overall %v", r["overall"])
	}
	fit := r["installation"].(map[string]any)
	if fit["creed_version"] != float64(creed.Version) || fit["fitted_to_current"] != true {
		t.Errorf("fit: %v", fit)
	}
	if got := asJSON(fit["duties_observed"]); got != `["session-start","decision"]` {
		t.Errorf("observed %s", got)
	}
	if got := asJSON(fit["duties_missing"]); got != `["prompt","pre-compact","work-outcome","derive","cite"]` {
		t.Errorf("missing %s", got)
	}
	if fit["calls"].(map[string]any)["memory_save"] != float64(1) {
		t.Errorf("calls %v", fit["calls"])
	}
	// Another installation's calls aren't this one's.
	other := okResult(t, connect(t, h, "/s/a/mcp", readToken), "signet_status", map[string]any{})["installation"].(map[string]any)
	if other["calls"].(map[string]any)["memory_save"] != nil || other["fitted_to_current"] != false {
		t.Errorf("the read client sees %v", other)
	}
}

// Session start carries one line per failing check, one line for all
// warnings, a recovered line once, the Creed-change line while the harness
// reports an older Creed, and for a harness that reports none, a pointer to
// the Creed once a day.
func TestSessionStartNotices(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "notices")
	// The clock is set before the server starts, so no loop reads it as
	// it changes.
	s, err := newServer(testConfig(t, sig), io.Discard, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	// 23:50, so the advance below reaches a new UTC day without an hourly
	// task coming due and changing the planted checks.
	clk := &clock{t: time.Date(2026, 12, 2, 23, 50, 0, 0, time.UTC)}
	s.clock = clk.now
	startUntilCleanup(t, context.Background(), s)
	h := httptest.NewServer(s.Handler())
	t.Cleanup(h.Close)
	upkeepSettled(t, s)
	session := connect(t, h, "/mcp", writeToken)
	start := func(version any) string {
		in := map[string]any{"event": "session-start", "shape": "text"}
		if version != nil {
			in["creed_version"] = version
		}
		_, text := call(t, session, "memory_context", in)
		return text
	}
	ctx := context.Background()
	s.upkeep.SetHealth(ctx, "a", "database check", serverdb.HealthFail, "integrity errors: 1", clk.now().UnixNano())
	s.upkeep.SetHealth(ctx, "a", "blob sweep", serverdb.HealthWarn, "w", clk.now().UnixNano())
	s.upkeep.SetHealth(ctx, serverdb.HealthScopeServer, "disk space", serverdb.HealthWarn, "w", clk.now().UnixNano())
	first := start(nil)
	for _, want := range []string{
		"Mandalore: database check failing since 2026-12-02 (integrity errors: 1). Tell the user.",
		"Mandalore: 2 checks warn (blob sweep, disk space); signet_status has details.",
		fmt.Sprintf("Mandalore has a Creed (v%d)", creed.Version),
	} {
		if !strings.Contains(first, want) {
			t.Errorf("first start lacks %q:\n%s", want, first)
		}
	}
	if !strings.HasPrefix(first, contextHeader+"\nMandalore: ") {
		t.Errorf("notices aren't after the header:\n%s", first)
	}
	if strings.Contains(start(nil), "Mandalore has a Creed") {
		t.Error("the Creed pointer came twice in a day")
	}
	clk.advance(20 * time.Minute)
	if !strings.Contains(start(nil), "Mandalore has a Creed") {
		t.Error("no Creed pointer the next day")
	}
	if text := start(0); !strings.Contains(text, "input.invalid") {
		t.Errorf("creed_version 0: %s", text)
	}
	if text := start(creed.Version); strings.Contains(text, "Creed") {
		t.Errorf("a fitted harness was told about the Creed:\n%s", text)
	}
	s.upkeep.SetHealth(ctx, "a", "database check", serverdb.HealthOK, "clean", clk.now().UnixNano())
	// Another installation was never told it failed, so isn't told it
	// recovered, and doesn't spend this one's line.
	if _, text := call(t, connect(t, h, "/mcp", readToken), "memory_context", map[string]any{"event": "session-start", "shape": "text", "creed_version": creed.Version}); strings.Contains(text, "recovered") {
		t.Errorf("another installation: %s", text)
	}
	recovered := start(creed.Version)
	if !strings.Contains(recovered, "Mandalore: database check has recovered.") || strings.Contains(recovered, "failing") {
		t.Errorf("recovery:\n%s", recovered)
	}
	if strings.Contains(start(creed.Version), "recovered") {
		t.Error("the recovered line came twice")
	}
	// Prompts carry no notices.
	if _, text := call(t, session, "memory_context", map[string]any{"event": "prompt", "prompt": "anything", "shape": "text"}); strings.Contains(text, "Mandalore:") {
		t.Errorf("prompt notices: %s", text)
	}
}

// An older Creed version gets the change line.
func TestSessionStartCreedChange(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "creedchange")
	s, _, _ := startServer(t, testConfig(t, sig))
	old := creed.Version - 1
	lines, _ := s.signets["/mcp"].startNotices(context.Background(), Client{ID: "c1"}, ContextInput{CreedVersion: &old})
	want := fmt.Sprintf("Mandalore's Creed changed (v%d → v%d); refit this harness: call creed_get.", old, creed.Version)
	if !slices.ContainsFunc(lines, func(n notice) bool { return n.text == want }) {
		t.Fatalf("lines %v", lines)
	}
}

// The owner's /creed page shows the Creed and each installation's counts
// to a signed-in owner only.
func TestCreedPage(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "creedpage")
	e := startOAuth(t, sig)
	anon, err := e.agent.Get(publicURL + "/creed")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(anon.Body)
	anon.Body.Close()
	if anon.StatusCode != http.StatusForbidden || strings.Contains(string(body), "Duties") {
		t.Fatalf("anonymous /creed: %d", anon.StatusCode)
	}
	e.enrollOwner(t)
	e.server.observations.record("inst-<script>", "a", "memory_save", "", false, e.server.now())
	e.server.observations.reportVersion("inst-<script>", "a", creed.Version)
	// An installation fitted through the first-prompt fallback (#368): its
	// calls show only prompts, its sightings session-start via the first
	// prompt; one fitted the other way shows it plainly.
	now := e.server.now()
	e.server.observations.record("inst-fallback", "a", "memory_context", "prompt", false, now)
	e.server.observations.sawDuty("inst-fallback", "a", "prompt", false, now)
	e.server.observations.sawDuty("inst-fallback", "a", "session-start", true, now)
	// A sighting older than the 14-day window doesn't show.
	e.server.observations.sawDuty("inst-fallback", "a", "cite", false, now.Add(-observeWindow-24*time.Hour))
	e.server.observations.record("inst-direct", "a", "memory_context", "session-start", false, now)
	e.server.observations.sawDuty("inst-direct", "a", "session-start", false, now)
	if err := e.server.observations.flush(context.Background(), e.server.state); err != nil {
		t.Fatal(err)
	}
	resp, err := e.browser.Get(publicURL + "/creed")
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	page := string(body)
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "default-src 'none'") {
		t.Fatalf("/creed: %d %v", resp.StatusCode, resp.Header)
	}
	for _, want := range []string{fmt.Sprintf("The Mandalore Creed, version %d", creed.Version), "inst-&lt;script&gt;", fmt.Sprintf("<td>v%d</td>", creed.Version), "<td>decision</td>",
		"<td>session-start (via first prompt), prompt</td>", "<td>session-start</td>"} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Contains(page, "inst-<script>") {
		t.Error("an installation name wasn't escaped")
	}
	if post, _ := e.browser.Post(publicURL+"/creed", "text/plain", nil); post.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /creed: %d", post.StatusCode)
	}
	// The page takes one read connection at a time: with all but one of
	// server.db's read pool held elsewhere, it still answers (#368 review).
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for range 3 {
		conn, err := e.server.state.DB.Reader.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, publicURL+"/creed", nil)
	held, err := e.browser.Do(req)
	if err != nil {
		t.Fatalf("/creed with the read pool nearly held: %v", err)
	}
	held.Body.Close()
	if held.StatusCode != http.StatusOK {
		t.Fatalf("/creed with the read pool nearly held: %d", held.StatusCode)
	}
}

// Acceptance 3: a harness configured only from the Creed (no plugin, no
// skill) passes a scripted session over Streamable HTTP with an OAuth
// installation. It reads the server instructions, follows them to
// creed_get, and from the duties alone primes a bounty, gets context on a
// prompt, saves a decision and reads it back; signet_status then shows it
// fitted with every duty seen.
func TestHarnessFittedFromTheCreedAlone(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "acceptance3")
	e := startOAuth(t, sig)
	e.enrollOwner(t)
	h, err := auth.NewAuthorizationCodeHandler(&auth.AuthorizationCodeHandlerConfig{
		DynamicClientRegistrationConfig: &auth.DynamicClientRegistrationConfig{Metadata: &oauthex.ClientRegistrationMetadata{
			ClientName: "Synthetic Harness", RedirectURIs: []string{"http://127.0.0.1:43123/callback"}, GrantTypes: []string{"authorization_code", "refresh_token"}}},
		AuthorizationCodeFetcher: e.fetcher(t, ScopeReadWrite), RequestRefreshToken: true, Client: e.agent,
	})
	if err != nil {
		t.Fatal(err)
	}
	session := e.connect(t, "/mcp", h)

	// What the harness knows: the instructions, then the Creed they point to.
	if !strings.Contains(session.InitializeResult().Instructions, "creed_get") {
		t.Fatalf("instructions: %s", session.InitializeResult().Instructions)
	}
	var fitted struct {
		CreedVersion int `json:"creed_version"`
		Duties       []struct {
			ID   string         `json:"id"`
			Call string         `json:"call"`
			Args map[string]any `json:"args"`
		} `json:"duties"`
	}
	raw, _ := json.Marshal(okResult(t, session, "creed_get", map[string]any{}))
	if err := json.Unmarshal(raw, &fitted); err != nil {
		t.Fatal(err)
	}
	duty := func(id string, extra map[string]any) (string, map[string]any) {
		for _, d := range fitted.Duties {
			if d.ID == id {
				args := map[string]any{}
				for k, v := range d.Args {
					args[k] = v
				}
				for k, v := range extra {
					args[k] = v
				}
				return d.Call, args
			}
		}
		t.Fatalf("the Creed has no %s duty", id)
		return "", nil
	}
	// Not the orchard, which startOAuth names (#389): this bounty is named
	// below.
	bounty := map[string]any{"kind": "project", "id": "fruit-trees"}

	// The harness's hooks, wired from the duties.
	name, args := duty("session-start", map[string]any{"shape": "text", "bounty": bounty})
	if _, text := call(t, session, name, args); strings.Contains(text, "Creed") || strings.Contains(text, "input.invalid") {
		t.Fatalf("session start: %s", text)
	}
	okResult(t, session, "bounty_save", map[string]any{"request_id": "acc3-request-0000001", "label": map[string]any{"scope": bounty, "name": "Orchard", "description": "Fruit trees.", "reason": "Named in a test"}})
	if r := okResult(t, session, "bounty_prime", map[string]any{"scope": bounty}); !strings.Contains(asJSON(r), "Fruit trees.") {
		t.Fatalf("bounty_prime: %v", r)
	}
	name, args = duty("decision", map[string]any{"request_id": "acc3-request-0000002", "record": map[string]any{"kind": "decision", "summary": "Prune the plum trees in summer",
		"body": "Prune the plum trees in summer, not winter.", "basis": "user-direction", "reason": "Confirmed by the user", "scope": bounty}})
	saved := okResult(t, session, name, args)
	name, args = duty("prompt", map[string]any{"prompt": "When should the plum trees be pruned?", "shape": "text"})
	if _, text := call(t, session, name, args); !strings.Contains(text, "Prune the plum trees in summer") {
		t.Fatalf("prompt context: %s", text)
	}
	if r := okResult(t, session, "get", map[string]any{"id": saved["record_id"]}); !strings.Contains(asJSON(r), "not winter") {
		t.Fatalf("read back: %v", r)
	}
	if r := okResult(t, session, "search", map[string]any{"query": "plum pruning", "scope": bounty}); !strings.Contains(asJSON(r["records"]), saved["record_id"].(string)) {
		t.Fatalf("search: %v", r)
	}
	name, args = duty("pre-compact", map[string]any{"shape": "text"})
	if _, text := call(t, session, name, args); !strings.Contains(text, "memory_save") {
		t.Fatalf("pre-compact: %s", text)
	}
	name, args = duty("work-outcome", map[string]any{"request_id": "acc3-request-0000003", "entry": map[string]any{"kind": "outcome", "summary": "Set the pruning plan", "scope": bounty}})
	okResult(t, session, name, args)
	name, args = duty("cite", map[string]any{"request_id": "acc3-request-0000005", "content": base64.StdEncoding.EncodeToString([]byte("Plums are pruned in summer to avoid silver leaf.")),
		"media_type": "text/plain", "url": "https://example.com/plums"})
	source := okResult(t, session, name, args)
	cited := okResult(t, session, "memory_save", map[string]any{"request_id": "acc3-request-0000006", "record": map[string]any{"kind": "decision", "summary": "Prune the plum trees in summer",
		"body": "Prune the plum trees in summer, not winter, against silver leaf.", "basis": "user-direction", "reason": "Cited", "scope": bounty,
		"record_id": saved["record_id"], "supersedes": []any{saved["id"]}}, "cites": []any{map[string]any{"chaincode_id": source["chaincode_id"], "quote": "to avoid silver leaf"}}})
	if r := okResult(t, session, "get", map[string]any{"id": saved["record_id"]}); !strings.Contains(asJSON(r["citations"]), "to avoid silver leaf") || !strings.Contains(asJSON(r["citations"]), cited["id"].(string)) {
		t.Fatalf("cite: %v", r["citations"])
	}

	// The owner adopted a source; search finds its item, labelled, and the
	// harness keeps a takeaway from it as derive says.
	g := e.server.signets["/mcp"]
	device, _ := signetStore(t, g).DB().Meta(context.Background(), "server_device_id")
	if err := signetStore(t, g).AddAdoptionSource(memory.AdoptionSource{ID: "orchard-guide", Name: "Orchard guide", Description: "Synthetic",
		Adapter: "push", Mode: "canon", State: "active", InContext: true}, memory.Authorship{DeviceID: device, Actor: "Synthetic Owner"}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.adoption.Batch(context.Background(), "orchard-guide", []adoption.Item{{ExternalID: "plums.md", Kind: "document",
		Title: "Plum care", Text: "Thin plum fruit in early summer."}}, nil); err != nil {
		t.Fatal(err)
	}
	found := okResult(t, session, "search", map[string]any{"query": "thin plum fruit"})["adopted"].([]any)[0].(map[string]any)
	name, args = duty("derive", map[string]any{"request_id": "acc3-request-0000007", "record": map[string]any{"kind": "procedure", "summary": "Thin the plums in early summer",
		"body": "Thin plum fruit in early summer.", "basis": "import", "reason": "From the orchard guide", "scope": bounty},
		"derived_from": map[string]any{"item_id": found["item_id"], "content_sha256": found["content_sha256"]}})
	okResult(t, session, name, args)

	// A proposal left open from before 3.4 (#415): the next session start
	// on the bounty still raises it, and proposal_decide records the
	// user's answer; no duty calls for it any more.
	proposal := proposeWithdrawal(t, e.server.signets["/mcp"], saved["record_id"].(string), memory.Scope{Kind: "project", ID: "fruit-trees"})
	name, args = duty("session-start", map[string]any{"shape": "text", "bounty": bounty})
	if _, text := call(t, session, name, args); !strings.Contains(text, "1 upkeep proposals are open for this bounty") {
		t.Fatalf("session start with a proposal: %s", text)
	}
	if r := okResult(t, session, "bounty_prime", map[string]any{"scope": bounty}); !strings.Contains(asJSON(r["proposals"]), proposal) {
		t.Fatalf("bounty_prime proposals: %v", r["proposals"])
	}
	if r := okResult(t, session, "proposal_decide", map[string]any{"proposal_id": proposal, "decision": "decline"}); r["state"] != "declined" {
		t.Fatalf("decision: %v", r)
	}

	fit := okResult(t, session, "signet_status", map[string]any{})["installation"].(map[string]any)
	if fit["fitted_to_current"] != true || asJSON(fit["duties_missing"]) != "[]" || len(fit["duties_observed"].([]any)) != len(creed.Duties) {
		t.Fatalf("fit: %v", fit)
	}
	if fit["creed_read_at"] == nil {
		t.Error("the Creed read wasn't recorded")
	}

	// A harness that can't call tools at session start wires only the
	// prompt duty (#368): its first prompt carries the session-start block,
	// its second doesn't, and signet_status says the first prompt covered
	// session-start.
	e.server.upkeep.SetHealth(context.Background(), serverdb.HealthScopeServer, "synthetic check", serverdb.HealthFail, "synthetic failure", e.server.now().UnixNano())
	prompt := map[string]any{"prompt": "When should the plum trees be pruned?", "shape": "text", "session": "prompt-only-session-0001"}
	name, args = duty("prompt", prompt)
	if _, text := call(t, session, name, args); !strings.Contains(text, "synthetic check failing") || !strings.Contains(text, "Prune the plum trees in summer") {
		t.Fatalf("a prompt-only session's first prompt: %s", text)
	}
	if _, text := call(t, session, name, args); strings.Contains(text, "Mandalore:") {
		t.Fatalf("a prompt-only session's second prompt: %s", text)
	}
	fit = okResult(t, session, "signet_status", map[string]any{})["installation"].(map[string]any)
	if start := fit["duties_last_seen"].(map[string]any)["session-start"].(map[string]any); start["via_first_prompt"] != true {
		t.Fatalf("session-start last seen: %v", start)
	}
}

// toolCall is one served tool called with arguments that succeed.
type toolCall struct {
	name string
	args func() map[string]any
	text bool // memory_context answers hook output, not an envelope
}

// everyToolCall is a call of every tool a write client is served, in an
// order where each succeeds, on the garden bounty; callers check that it
// covers what the server lists.
// everyToolCall needs the garden bounty named before it is called (#389).
func everyToolCall(t *testing.T, srv *Server, session *sdk.ClientSession) []toolCall {
	t.Helper()
	garden := map[string]any{"kind": "project", "id": "garden"}
	save := saveArgs("acc4-request-0000001", "Garden beds are cedar")
	save["record"].(map[string]any)["scope"] = garden
	rec := okResult(t, session, "memory_save", save)["record_id"].(string)
	heads := func() (c, v, m []any) {
		r := okResult(t, session, "get", map[string]any{"id": rec})
		st := r["visibility"].(map[string]any)["visibility"].(map[string]any)
		return st["content_heads"].([]any), st["visibility_heads"].([]any), r["record"].(map[string]any)["move_heads"].([]any)
	}
	label := func(id, project string) map[string]any {
		return map[string]any{"request_id": id, "label": map[string]any{"scope": map[string]any{"kind": "project", "id": project}, "name": "Allotment", "description": "The allotment.", "reason": "Named in a test"}}
	}
	return []toolCall{
		{"creed_get", func() map[string]any { return map[string]any{} }, false},
		{"signet_status", func() map[string]any { return map[string]any{} }, false},
		{"memory_context", func() map[string]any {
			return map[string]any{"event": "prompt", "prompt": "Which beds are cedar?", "shape": "text"}
		}, true},
		{"search", func() map[string]any { return map[string]any{"query": "cedar beds"} }, false},
		{"get", func() map[string]any { return map[string]any{"id": rec} }, false},
		// The move below needs its destination named (#389); the caller
		// named the garden.
		{"bounty_save", func() map[string]any { return label("acc4-request-0000003", "allotment") }, false},
		{"bounty_list", func() map[string]any { return map[string]any{"query": "garden"} }, false},
		{"bounty_prime", func() map[string]any { return map[string]any{"scope": garden} }, false},
		{"memory_save", func() map[string]any { return saveArgs("acc4-request-0000004", "A second record") }, false},
		{"journal_add", func() map[string]any {
			return map[string]any{"request_id": "acc4-request-0000005", "entry": map[string]any{"kind": "note", "summary": "Built the beds", "scope": garden}}
		}, false},
		{"memory_move", func() map[string]any {
			c, _, m := heads()
			return map[string]any{"request_id": "acc4-request-0000006", "move": map[string]any{"record_id": rec, "scope": map[string]any{"kind": "project", "id": "allotment"}, "expected_content_heads": c, "expected_move_heads": m, "reason": "Moved in a test"}}
		}, false},
		{"memory_withdraw", func() map[string]any {
			c, v, _ := heads()
			return map[string]any{"request_id": "acc4-request-0000009", "record_id": rec, "expected_content_heads": c, "expected_visibility_heads": v, "reason": "Withdrawn in a test"}
		}, false},
		{"memory_restore", func() map[string]any {
			c, v, _ := heads()
			return map[string]any{"request_id": "acc4-request-0000010", "record_id": rec, "expected_content_heads": c, "expected_visibility_heads": v, "reason": "Restored in a test"}
		}, false},
		{"proposal_decide", func() map[string]any {
			return map[string]any{"proposal_id": proposeWithdrawal(t, srv.signets["/mcp"], rec, memory.Scope{Kind: "project", ID: "allotment"}), "decision": "decline"}
		}, false},
		{"attachment_save", func() map[string]any {
			return map[string]any{"request_id": "acc4-request-0000014", "attachment": map[string]any{"scope": garden, "name": "beds.md", "media_type": "text/markdown", "content": "IyBCZWRz"}}
		}, false},
		{"chaincode_capture", func() map[string]any {
			return map[string]any{"request_id": "acc4-request-0000015", "content": "IyBCZWRz", "media_type": "text/markdown", "filename": "beds.md"}
		}, false},
		{"upkeep_changes", func() map[string]any { return map[string]any{"since": "2026-01-01T00:00:00Z"} }, false},
		// Last, so no earlier answer shows the link.
		{"memory_link", func() map[string]any {
			to := okResult(t, session, "memory_save", saveArgs("acc4-request-0000016", "Cedar lasts ten years"))["record_id"]
			return map[string]any{"request_id": "acc4-request-0000017", "from": rec, "to": to, "type": "because"}
		}, false},
		// After memory_link, so the compile follows the link (#393).
		{"memory_compile", func() map[string]any { return map[string]any{"seeds": []any{rec}} }, false},
	}
}

// Acceptance 4: with the embedder stopped, every served tool answers and
// signet_status says search is keyword-only.
func TestEveryToolAnswersWithTheEmbedderDown(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "acceptance4")
	nameBounties(t, sig, "garden")
	f := newFakeEndpoint(t)
	f.down.Store(true)
	srv, h, _ := startServer(t, embedConfig(t, f, "synthetic-v1", sig))
	session := connect(t, h, "/mcp", writeToken)
	calls := everyToolCall(t, srv, session)
	served := toolNamesOf(t, session)
	covered := map[string]bool{}
	for _, c := range calls {
		covered[c.name] = true
		res, text := call(t, session, c.name, c.args())
		if res.IsError {
			t.Errorf("%s: %s", c.name, text)
			continue
		}
		if c.text {
			if !strings.Contains(text, "Garden beds are cedar") {
				t.Errorf("%s: %s", c.name, text)
			}
			continue
		}
		if ok, _, code := envelope(t, text); !ok {
			t.Errorf("%s: %s", c.name, code)
		}
	}
	for _, name := range served {
		if !covered[name] {
			t.Errorf("%s is served but not called with the embedder down", name)
		}
	}
	emb := okResult(t, session, "signet_status", map[string]any{})["embedder"].(map[string]any)
	if emb["state"] != "down" || !strings.Contains(emb["message"].(string), "keyword-only") {
		t.Errorf("embedder: %v", emb)
	}
}

func serverTables(t *testing.T, s *Server) []string {
	t.Helper()
	rows, err := s.state.DB.Reader.Query("SELECT name FROM sqlite_schema WHERE type = 'table'")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		rows.Scan(&name)
		out = append(out, name)
	}
	return out
}

// rowHas reports whether any column of any row of table contains text.
func rowHas(t *testing.T, s *Server, table, text string) bool {
	t.Helper()
	rows, err := s.state.DB.Reader.Query(`SELECT * FROM "` + table + `"`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		rows.Scan(ptrs...)
		for _, v := range vals {
			if strings.Contains(fmt.Sprint(v), text) {
				return true
			}
			if b, ok := v.([]byte); ok && strings.Contains(string(b), text) {
				return true
			}
		}
	}
	return false
}

// proposeWithdrawal makes a droid's tidy job propose withdrawing a record
// in scope, and returns the proposal's ID.
func proposeWithdrawal(t *testing.T, g *signet, recordID string, scope memory.Scope) string {
	t.Helper()
	// From 3.4 (#415) the droid makes no proposals; one open from before
	// is written here as 3.3.2's report wrote it: a proposals row on the
	// write of a finished tidy job, carrying its ID. As a tool call
	// writes: under the signet's lock, beside its upkeep.
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	if _, err := droid.Enqueue(g.memory, droid.TypeTidy, memory.ScopeKey(scope), map[string]any{}, now); err != nil {
		t.Fatal(err)
	}
	job, err := droid.Claim(g.memory, "test-droid", []string{droid.TypeTidy}, droid.DefaultLimits, now)
	if err != nil || job == nil {
		t.Fatalf("claim: %v %v", job, err)
	}
	if _, err := droid.Report(g.memory, "test-droid", job.ID, nil, droid.DefaultLimits, now); err != nil {
		t.Fatal(err)
	}
	h, err := g.memory.VisibilityHistory(recordID, 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	page, err := g.memory.HistoryPage(recordID, 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	// 3.3.2 stored the target's every head, its moves too.
	action, _ := json.Marshal(droid.Action{Kind: droid.KindWithdraw, RecordID: recordID, ContentHeads: h.State.ContentHeads,
		VisibilityHeads: h.State.VisibilityHeads, MoveHeads: page.MoveHeads, Reason: "a synthetic duplicate"})
	device, _ := signetStore(t, g).DB().Meta(context.Background(), "server_device_id")
	as, err := g.memory.As(memory.Authorship{DeviceID: device, Actor: "Synthetic droid", Harness: "droid", JobID: job.ID})
	if err != nil {
		t.Fatal(err)
	}
	id := memory.NewID("proposal")
	if err := as.Batch(func(b *memory.Batch) error {
		write, err := b.WriteID()
		if err != nil {
			return err
		}
		_, err = b.Exec("INSERT INTO proposals (proposal_id, job_id, scope, action, rationale, state, created_write) VALUES (?, ?, ?, ?, 'a synthetic duplicate', 'open', ?)",
			id, job.ID, memory.ScopeKey(scope), string(action), write)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return id
}
