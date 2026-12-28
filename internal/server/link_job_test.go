package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/droid"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/testfixture"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// seedLinkRecords saves n records in the garden before the server
// starts, sharing a small vocabulary so each has candidates.
func seedLinkRecords(t *testing.T, sig testfixture.ServerSignet, n int, body func(i int) string) []string {
	t.Helper()
	m, err := memory.OpenServiceDB(sig.Database, memory.Authorship{DeviceID: sig.DeviceID, Actor: "Example", Harness: "test"}, memory.DBOptions{Via: signetdb.ViaCLI})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	garden := memory.Scope{Kind: "project", ID: "garden"}
	words := strings.Fields("cedar beds oil spring shed door compost water frost gate pond soil")
	ids := make([]string, n)
	for i := range n {
		w := memory.Write{Kind: "fact", Summary: fmt.Sprintf("Garden note %d: %s %s %s", i, words[i%12], words[(i*5)%12], words[(i*7)%12]),
			Body: body(i), Basis: "observation", Reason: "Synthetic", Scope: &garden}
		r, err := m.Typed().Remember(w)
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = r.RecordID
	}
	return ids
}

func linkJobCount(t *testing.T, g *signet) int {
	t.Helper()
	store, err := g.memory.Store()
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := store.DB().Reader().QueryRow("SELECT count(*) FROM droid_jobs WHERE type = 'link'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// plainStatusCall is the runner's documented call (docs/server.md, the
// droid's link job): one POST of a JSON-RPC tools/call for signet_status
// with the droid's bearer token, nothing else.
func plainStatusCall(t *testing.T, url, token string) map[string]any {
	t.Helper()
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"signet_status","arguments":{}}}`
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := httpClient(t, token).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || len(out.Result.Content) != 1 {
		t.Fatalf("plain call: %d %s", resp.StatusCode, raw)
	}
	var env struct {
		OK     bool           `json:"ok"`
		Result map[string]any `json:"result"`
	}
	if err := json.Unmarshal([]byte(out.Result.Content[0].Text), &env); err != nil || !env.OK {
		t.Fatalf("plain call: %s", out.Result.Content[0].Text)
	}
	return env.Result
}

// Acceptance 2, 3 and 4 through the server (#407): a droid's claim queues
// and offers a link job; its report applies the valid links and rejects
// the rest; signet_status and the plain HTTP call show the backlog; an
// agent's withdraw_job withdraws the job's links, refusing an open job.
func TestLinkJobOverMCP(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "linkjob")
	nameBounties(t, sig, "garden")
	seeded := time.Now()
	seedLinkRecords(t, sig, 8, func(i int) string { return "The cedar beds by the shed." })
	// Not started: a start-time upkeep run building the same jobs would
	// leave the claim to find none yet, as designed.
	s, h := servedUnstarted(t, droidConfig(t, sig))
	// The server's clock runs two hours after the seeding, set before
	// any request.
	s.clock = func() time.Time { return seeded.Add(2 * time.Hour) }
	agent, robot := connect(t, h, "/mcp", writeToken), connect(t, h, "/mcp", droidToken)
	g := s.signets["/mcp"]

	// Before any link job: the runner's call reads 0, not a missing key
	// (code review L4).
	if open := plainStatusCall(t, h.URL+"/mcp", droidToken)["upkeep"].(map[string]any)["droid"].(map[string]any)["open_by_type"].(map[string]any)["link"].(map[string]any); open["open"] != float64(0) {
		t.Fatalf("open link jobs before any: %v", open)
	}
	claim := okResult(t, robot, "droid_claim", map[string]any{"types": []string{"link"}})
	job := claim["job"].(map[string]any)
	if job["type"] != "link" || asJSON(job["allowed"]) != `["link"]` || !strings.Contains(claim["instructions"].(string), "up to 5 link actions") {
		t.Fatalf("claim: %v", claim)
	}
	jobID := job["job_id"].(string)
	inputs := job["inputs"].(map[string]any)
	recs := inputs["records"].([]any)
	if len(recs) != 8 || len(inputs["link_types"].([]any)) != 5 {
		t.Fatalf("inputs: %v", inputs)
	}
	status := plainStatusCall(t, h.URL+"/mcp", droidToken)
	open := status["upkeep"].(map[string]any)["droid"].(map[string]any)["open_by_type"].(map[string]any)["link"].(map[string]any)
	if open["open"] != float64(1) {
		t.Fatalf("plain call's open link jobs: %v", open)
	}
	// withdraw_job refuses the job while it is open.
	_, text := call(t, agent, "memory_link", map[string]any{"request_id": "link-job-request-0001", "withdraw_job": jobID})
	if ok, _, code := envelope(t, text); ok || code != "input.invalid" || !strings.Contains(text, "hasn't reported yet") {
		t.Fatalf("withdraw_job on an open job: %s", text)
	}

	r0 := recs[0].(map[string]any)
	cands := r0["candidates"].([]any)
	report := okResult(t, robot, "droid_report", map[string]any{"job_id": jobID, "actions": []any{
		map[string]any{"kind": "link", "from": r0["record_id"], "to": cands[0], "type": "see-also", "note": "both about the cedar beds"},
		map[string]any{"kind": "link", "from": r0["record_id"], "to": cands[1], "type": "sideways", "note": "an unknown type"},
	}})
	links, _ := report["links"].([]any)
	rejected, _ := report["rejected"].([]any)
	if len(links) != 1 || len(rejected) != 1 || rejected[0].(map[string]any)["index"] != float64(1) || len(report["checked"].([]any)) != 7 {
		t.Fatalf("report: %v", report)
	}
	status = okResult(t, agent, "signet_status", map[string]any{})
	ls := status["links"].(map[string]any)
	age, _ := ls["oldest_unlinked_age_seconds"].(float64)
	if ls["current"] != float64(1) || ls["applied_by_droid_7_days"] != float64(1) || age > 7200 || age < 7140 {
		t.Fatalf("status links: %v", ls)
	}

	w := okResult(t, agent, "memory_link", map[string]any{"request_id": "link-job-request-0002", "withdraw_job": jobID, "reason": "a bad run"})
	if asJSON(w["withdrawn"]) != asJSON(links) || len(w["already_withdrawn"].([]any)) != 0 || w["job_id"] != jobID {
		t.Fatalf("withdraw_job: %v", w)
	}
	if again := okResult(t, agent, "memory_link", map[string]any{"request_id": "link-job-request-0002", "withdraw_job": jobID, "reason": "a bad run"}); asJSON(again["withdrawn"]) != asJSON(links) {
		t.Fatalf("replay: %v", again)
	}
	_, text = call(t, agent, "memory_link", map[string]any{"request_id": "link-job-request-0003", "withdraw_job": jobID, "withdraw": links[0]})
	if ok, _, code := envelope(t, text); ok || code != "input.invalid" {
		t.Fatalf("withdraw_job with withdraw: %s", text)
	}
	d1 := Client{ID: "d1", Kind: "droid-harness", Scope: ScopeReadWrite, Role: RoleDroid}
	if res := g.call(context.Background(), d1, "memory_link", []byte(`{"request_id":"link-job-request-0004","withdraw_job":"`+jobID+`"}`)); !strings.Contains(textOf(res), "access.denied") {
		t.Fatalf("a droid's withdraw_job: %s", textOf(res))
	}
	if n := linkJobCount(t, g); n != 1 {
		t.Fatalf("%d link jobs: the rolled-back and checked records rest", n)
	}
	// #410: requeue reaches the store with withdraw_job, under a new key
	// (the old key's digest has no requeue), and nowhere else. The rule
	// itself is tested in internal/droid; this server's clock runs ahead
	// of the requeue's write time.
	if _, text := call(t, agent, "memory_link", map[string]any{"request_id": "link-job-request-0002", "withdraw_job": jobID, "reason": "a bad run", "requeue": true}); !strings.Contains(text, "request.conflict") {
		t.Fatalf("requeue under the old key: %s", text)
	}
	rq := okResult(t, agent, "memory_link", map[string]any{"request_id": "link-job-request-0005", "withdraw_job": jobID, "requeue": true})
	if rq["requeued"] != true || len(rq["withdrawn"].([]any)) != 0 || asJSON(rq["already_withdrawn"]) != asJSON(links) {
		t.Fatalf("requeue: %v", rq)
	}
	for i, extra := range []map[string]any{{"withdraw": links[0], "requeue": true}, {"withdraw": links[0], "requeue": false}} {
		extra["request_id"] = fmt.Sprintf("link-job-request-%04d", 6+i)
		if _, text := call(t, agent, "memory_link", extra); !strings.Contains(text, "input.invalid") {
			t.Fatalf("requeue with withdraw: %s", text)
		}
	}
}

// L7 (plan review): the claim's pre-lock step queues link jobs only for a
// droid that may write. MCP lists droid_claim to no one else, so the call
// path is driven directly, as TestDroidRefusals does: an agent's and a
// read-only droid's claim are refused and queue nothing.
func TestClaimFromOtherClientsQueuesNothing(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "claimothers")
	nameBounties(t, sig, "garden")
	seedLinkRecords(t, sig, 3, func(int) string { return "The cedar beds." })
	// A server that isn't started runs no upkeep, so only the claims
	// below can queue.
	s, err := newServer(droidConfig(t, sig), &syncBuffer{}, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	g := s.signets["/mcp"]
	for _, c := range []Client{{ID: "c1", Kind: "claude-code", Scope: ScopeReadWrite}, {ID: "d2", Kind: "droid-harness", Scope: ScopeRead, Role: RoleDroid}} {
		if res := g.call(context.Background(), c, "droid_claim", []byte(`{}`)); !res.IsError || !strings.Contains(textOf(res), "access.denied") {
			t.Fatalf("%s's claim: %s", c.ID, textOf(res))
		}
		if n := linkJobCount(t, g); n != 0 {
			t.Fatalf("%d link jobs queued by %s's refused claim", n, c.ID)
		}
	}
	d1 := Client{ID: "d1", Kind: "droid-harness", Scope: ScopeReadWrite, Role: RoleDroid}
	if res := g.call(context.Background(), d1, "droid_claim", []byte(`{"types":["tidy"]}`)); res.IsError {
		t.Fatalf("a claim for tidy: %s", textOf(res))
	}
	if n := linkJobCount(t, g); n != 0 {
		t.Fatalf("%d link jobs queued by a claim for tidy only", n)
	}
	if res := g.call(context.Background(), d1, "droid_claim", []byte(`{}`)); res.IsError || !strings.Contains(textOf(res), `"type":"link"`) {
		t.Fatalf("a claim for every type: %s", textOf(res))
	}
	if n := linkJobCount(t, g); n != 1 {
		t.Fatalf("%d link jobs after a claim for every type", n)
	}
}

// Sizes (#407): a claim of 20 records whose bodies are all characters
// JSON escapes, with heavily linked candidates, returns at most 48 KiB of
// text; a report of 100 actions with 256-byte notes arrives over real
// HTTP and applies; one over 60 KiB is refused whole, nothing applied,
// and the job stays leased.
func TestLinkClaimAndReportSizes(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "linksizes")
	nameBounties(t, sig, "garden")
	ids := seedLinkRecords(t, sig, 50, func(i int) string {
		return "cedar beds " + strings.Repeat(`<"&>\`, 600)
	})
	// Not started: no upkeep queues the records before the hubs' links.
	s, h := servedUnstarted(t, droidConfig(t, sig))
	g := s.signets["/mcp"]
	// Ten hubs, each with many links, as candidates.
	agent := connect(t, h, "/mcp", writeToken)
	for i := range 10 {
		for j := range 12 {
			{
				okResult(t, agent, "memory_link", map[string]any{"request_id": fmt.Sprintf("size-link-%02d-%02d-000", i, j), "from": ids[10+j], "to": ids[i], "type": "see-also", "note": "a hub"})
			}
		}
	}
	robot := connect(t, h, "/mcp", droidToken)
	_, text := call(t, robot, "droid_claim", map[string]any{"types": []string{"link"}})
	if len(text) > droid.LinkClaimBytes {
		t.Fatalf("the claim returned %d bytes, over %d", len(text), droid.LinkClaimBytes)
	}
	var env struct {
		Result ClaimResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(text), &env); err != nil || env.Result.Job == nil {
		t.Fatalf("claim: %s", text)
	}
	var in droid.LinkInput
	if err := json.Unmarshal(env.Result.Job.Inputs, &in); err != nil {
		t.Fatal(err)
	}
	// The escaped bodies fill the claim: near the cap, and still within it.
	if len(in.Records) < 2 || len(in.Records) > droid.LinkBatch || len(text) < droid.LinkClaimBytes*3/4 {
		t.Fatalf("%d records in the job", len(in.Records))
	}
	t.Logf("claim: %d records, %d candidates, %d bytes returned", len(in.Records), len(in.Candidates), len(text))
	jobID := env.Result.Job.ID

	// 100 actions of 256-byte notes (from records that may repeat: the
	// per-record limit rejects some; the report still arrives whole).
	note := strings.Repeat("n", memory.MaxLinkNoteBytes)
	var actions []any
	for i := range droid.LinkActions {
		r := in.Records[i%len(in.Records)]
		to := r.RecordID
		if len(r.Candidates) > 0 {
			to = r.Candidates[(i/len(in.Records))%len(r.Candidates)]
		}
		actions = append(actions, map[string]any{"kind": "link", "from": r.RecordID, "to": to, "type": memory.LinkTypes[(i/len(in.Records))%5].Name, "note": note})
	}
	over := append(append([]any{}, actions...), actions[:30]...)
	links := func() int {
		store, err := g.memory.Store()
		if err != nil {
			t.Fatal(err)
		}
		var n int
		if err := store.DB().Reader().QueryRow("SELECT count(*) FROM record_links").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := links()
	big := rawCallAs(t, h, droidToken, "droid_report", map[string]any{"job_id": jobID, "actions": over}, nil)
	if ok, _, code := envelope(t, big); ok || code != "input.invalid" || !strings.Contains(big, "at most") || links() != before {
		t.Fatalf("a report over 60 KiB: %.300s", big)
	}
	body, _ := json.Marshal(map[string]any{"job_id": jobID, "actions": actions})
	if len(body) > maxReportBytes {
		t.Fatalf("the 100-action report is %d bytes, over %d", len(body), maxReportBytes)
	}
	full := rawCallAs(t, h, droidToken, "droid_report", map[string]any{"job_id": jobID, "actions": actions}, nil)
	ok, out, _ := envelope(t, full)
	applied, _ := out["links"].([]any)
	rejected, _ := out["rejected"].([]any)
	if !ok || len(applied) == 0 || len(applied)+len(rejected) != droid.LinkActions || links() != before+len(applied) {
		t.Fatalf("the 100-action report (%d bytes): %.300s", len(body), full)
	}
	if n := linkJobCount(t, g); n != 1 {
		t.Fatalf("%d link jobs for 28 unlinked records: a claim builds only the job it takes", n)
	}
}

// servedUnstarted serves the MCP handler of a server that isn't started,
// so no upkeep task runs: only what a test does queues link jobs.
func servedUnstarted(t *testing.T, c Config) (*Server, *httptest.Server) {
	t.Helper()
	s, err := newServer(c, &syncBuffer{}, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	h := httptest.NewServer(s.Handler())
	t.Cleanup(h.Close)
	return s, h
}

// overlap makes prompts meet the link queue's builder on purpose (#496).
// Before its first candidate search, and every so many after it, the
// builder calls for a prompt and stops until that prompt's lookup is in
// flight. The prompt is then held, before it takes the signet's lock, until
// the builder has waited for it twice, so a builder that waits only once is
// caught going on. From there the server's own code decides whether the
// prompt is answered.
type overlap struct {
	every    int
	turn     chan struct{} // the builder calls for a prompt
	inFlight chan struct{} // the prompt's lookup is counted
	stop     chan struct{} // closed once nobody may wait any more

	mu       sync.Mutex
	searches int
	due      bool          // the next lookup is the one called for (answering)
	held     chan struct{} // the held prompt; closed by the builder's second wait
	waits    int           // the builder's waits for it
	wentOn   int           // the search the builder went on to with a prompt held
	ended    bool
}

func newOverlap(every int) *overlap {
	return &overlap{every: every, turn: make(chan struct{}), inFlight: make(chan struct{}), stop: make(chan struct{})}
}

// end releases both sides.
func (o *overlap) end() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.endLocked()
}

func (o *overlap) endLocked() {
	if o.ended {
		return
	}
	o.ended = true
	if o.held != nil {
		o.wentOn = o.searches
	}
	close(o.stop)
}

// yielding is the builder about to check for lookups.
func (o *overlap) yielding() {
	o.mu.Lock()
	o.searches++
	if o.held != nil {
		o.endLocked()
	}
	if o.ended || (o.searches-1)%o.every != 0 {
		o.mu.Unlock()
		return
	}
	o.mu.Unlock()
	for _, wait := range []chan struct{}{o.turn, o.inFlight} {
		select {
		case <-wait:
		case <-o.stop:
			return
		}
	}
}

// answering says the next prompt is the one the builder called for.
func (o *overlap) answering() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.due = true
}

// looking is a prompt lookup now in flight.
func (o *overlap) looking() {
	o.mu.Lock()
	if !o.due || o.ended {
		o.mu.Unlock()
		return
	}
	held := make(chan struct{})
	o.due, o.held, o.waits = false, held, 0
	o.mu.Unlock()
	select {
	case o.inFlight <- struct{}{}:
	case <-o.stop:
		return
	}
	select {
	case <-held:
	case <-o.stop:
	}
}

// yielded is the builder waiting for a lookup.
func (o *overlap) yielded() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.held == nil {
		return
	}
	if o.waits++; o.waits == 2 {
		close(o.held)
		o.held = nil
	}
}

// promptsDuring runs queue and sends a prompt memory_context call each time
// the builder calls for one (overlap): before its first candidate search
// and every so many after it. At least want of those must be answered with
// the queueing still unfinished. Between them it sends one about each 20 ms,
// as sessions do, which may land anywhere, the insert included; those don't
// count as overlap. Every prompt must answer with its record within the
// deadline. It returns how many link jobs were queued.
func promptsDuring(t *testing.T, s *Server, h *httptest.Server, every, want int, queue func(context.Context) error) int {
	t.Helper()
	o := newOverlap(every)
	s.yielding, s.yielded, s.looking = o.yielding, o.yielded, o.looking
	agent := connect(t, h, "/mcp", writeToken)
	save := saveArgs("claim-prompts-000001", "The cedar beds are oiled with linseed every April")
	save["record"].(map[string]any)["scope"] = map[string]any{"kind": "project", "id": "garden"}
	okResult(t, agent, "memory_save", save)
	prompt := map[string]any{"event": "prompt", "prompt": "When do we oil the cedar beds with linseed?", "shape": "text"}
	if _, text := call(t, agent, "memory_context", prompt); !strings.Contains(text, "linseed") {
		t.Fatalf("no answer before the queueing: %q", text)
	}
	g := s.signets["/mcp"]
	if n := linkJobCount(t, g); n != 0 {
		t.Fatalf("%d link jobs before the queueing", n)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	var queueErr error
	var took time.Duration
	go func() {
		defer close(done)
		defer o.end() // a prompt still held now was never waited for twice
		began := time.Now()
		queueErr = queue(ctx)
		took = time.Since(began)
	}()

	// ask sends one prompt and says what is wrong with its answer.
	var slowest time.Duration
	ask := func() string {
		ctx, cancel := context.WithTimeout(ctx, lockFailsafe)
		defer cancel()
		began := time.Now()
		r, err := agent.CallTool(ctx, &sdk.CallToolParams{Name: "memory_context", Arguments: prompt})
		d := time.Since(began)
		slowest = max(slowest, d)
		if err != nil {
			return fmt.Sprintf("a prompt failed after %v while link jobs queued: %v", d, err)
		}
		switch text := textOf(r); {
		case !strings.Contains(text, "linseed"):
			return fmt.Sprintf("an answer without the record after %v while link jobs queued: %q", d, text)
		case d >= contextDeadline:
			return fmt.Sprintf("a prompt took %v, past the %v deadline", d, contextDeadline)
		}
		return ""
	}
	var problem string
	answered, during, others := 0, 0, 0
	moved := time.Now()
	for running := true; running && problem == ""; {
		select {
		case <-done:
			running = false
		case o.turn <- struct{}{}:
			moved = time.Now()
			o.answering()
			if problem = ask(); problem != "" {
				break
			}
			answered++
			select {
			case <-done:
			default:
				during++
			}
		case <-time.After(20 * time.Millisecond):
			if time.Since(moved) > lockFailsafe {
				problem = fmt.Sprintf("the queueing neither called for a prompt nor finished in %v", lockFailsafe)
				break
			}
			problem = ask()
			others++
		}
	}
	o.end() // nobody waits at a hook from here, so a failed run ends too
	select {
	case <-done:
	case <-time.After(lockFailsafe):
		// Closing h would wait for a claim stuck on a lock until the package
		// timeout, and a panic here runs that cleanup first, so panic on a
		// goroutine of its own, with every goroutine's stack.
		debug.SetTraceback("all")
		go panic(fmt.Sprintf("the queueing didn't end within %v of the last prompt; %s", lockFailsafe, problem))
		select {}
	}
	o.mu.Lock()
	searches, wentOn := o.searches, o.wentOn
	o.mu.Unlock()
	n := linkJobCount(t, g)
	t.Logf("load %s; queueing %d jobs took %v; %d candidate searches; %d overlapping prompts answered, %d before it finished, and %d others, slowest %v", loadAverage(), n, took, searches, answered, during, others, slowest)
	switch {
	case wentOn > 0:
		t.Fatalf("the builder went on with a prompt in flight, at candidate search %d; prompt: %q, queueing: %v", wentOn, problem, queueErr)
	case problem != "":
		t.Fatal(problem)
	case queueErr != nil:
		t.Fatalf("the queueing: %v", queueErr)
	case during < want:
		t.Fatalf("the prompts didn't overlap the queueing: %d answered while it was unfinished, want at least %d", during, want)
	}
	return n
}

func promptSignet(t *testing.T, name string) testfixture.ServerSignet {
	t.Helper()
	sig := testfixture.NewServerSignet(t, name)
	nameBounties(t, sig, "garden")
	seedLinkRecords(t, sig, 300, func(i int) string {
		return strings.Repeat("cedar beds oil spring shed door compost water frost gate pond soil ", 20)
	})
	return sig
}

// Code review L3: droid_report's byte limit, at its edge over real HTTP,
// with 100 actions: notes of quote characters (two bytes each, escaped)
// one character short of the limit arrive and apply; one more is refused
// whole, nothing applied, and the job stays leased.
func TestLinkReportByteEdge(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "reportedge")
	nameBounties(t, sig, "garden")
	seedLinkRecords(t, sig, 8, func(int) string { return "The cedar beds by the shed." })
	s, h := servedUnstarted(t, droidConfig(t, sig))
	g := s.signets["/mcp"]
	robot := connect(t, h, "/mcp", droidToken)
	var env struct {
		Result ClaimResult `json:"result"`
	}
	_, text := call(t, robot, "droid_claim", map[string]any{"types": []string{"link"}})
	if err := json.Unmarshal([]byte(text), &env); err != nil || env.Result.Job == nil {
		t.Fatalf("claim: %s", text)
	}
	var in droid.LinkInput
	if err := json.Unmarshal(env.Result.Job.Inputs, &in); err != nil {
		t.Fatal(err)
	}
	args := func(n int) map[string]any {
		var actions []any
		for i := range droid.LinkActions {
			r := in.Records[i%len(in.Records)]
			actions = append(actions, map[string]any{"kind": "link", "from": r.RecordID, "to": r.Candidates[(i/len(in.Records))%len(r.Candidates)], "type": memory.LinkTypes[(i/len(in.Records))%5].Name, "note": strings.Repeat(`"`, n)})
		}
		return map[string]any{"job_id": env.Result.Job.ID, "actions": actions}
	}
	size := func(n int) int { raw, _ := json.Marshal(args(n)); return len(raw) }
	n := memory.MaxLinkNoteBytes
	for size(n) > maxReportBytes {
		n--
	}
	if n == memory.MaxLinkNoteBytes || n < 1 {
		t.Fatalf("no edge within note lengths: %d", n)
	}
	t.Logf("notes of %d quotes: %d bytes; of %d: %d bytes; the limit %d", n, size(n), n+1, size(n+1), maxReportBytes)
	links := func() int {
		store, err := g.memory.Store()
		if err != nil {
			t.Fatal(err)
		}
		var c int
		if err := store.DB().Reader().QueryRow("SELECT count(*) FROM record_links").Scan(&c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	over := rawCallAs(t, h, droidToken, "droid_report", args(n+1), nil)
	if ok, _, code := envelope(t, over); ok || code != "input.invalid" || !strings.Contains(over, fmt.Sprintf("at most %d bytes", maxReportBytes)) || links() != 0 {
		t.Fatalf("a report of %d bytes: %.300s", size(n+1), over)
	}
	at := rawCallAs(t, h, droidToken, "droid_report", args(n), nil)
	ok, out, _ := envelope(t, at)
	if applied, _ := out["links"].([]any); !ok || len(applied) == 0 || links() != len(applied) {
		t.Fatalf("a report of %d bytes: %.300s", size(n), at)
	}
}

// H1 (plan review): a droid_claim that queues a backfill builds the inputs
// outside the signet's lock and waits for prompt lookups, so every prompt
// memory_context sent meanwhile answers with its record within the
// deadline. Timed, so a plain build only.
func TestClaimQueueingLeavesPromptsAnswered(t *testing.T) {
	plainBuildOnly(t)
	s, h := servedUnstarted(t, droidConfig(t, promptSignet(t, "claimprompts")))
	robot := connect(t, h, "/mcp", droidToken)
	// A claim's one job is 20 candidate searches: 4 prompts, the last of which
	// may be answered as the queueing finishes.
	n := promptsDuring(t, s, h, 5, 3, func(ctx context.Context) error {
		r, err := robot.CallTool(ctx, &sdk.CallToolParams{Name: "droid_claim", Arguments: map[string]any{"types": []string{"link"}}})
		if err != nil {
			return err
		}
		var env struct {
			Result ClaimResult `json:"result"`
		}
		if text := textOf(r); json.Unmarshal([]byte(text), &env) != nil || env.Result.Job == nil {
			return fmt.Errorf("claim: %s", text)
		}
		return nil
	})
	if n != 1 {
		t.Fatalf("%d link jobs from one claim: a claim builds only the job it takes", n)
	}
}

// The same through the hourly droid upkeep task.
func TestUpkeepQueueingLeavesPromptsAnswered(t *testing.T) {
	plainBuildOnly(t)
	s, h := servedUnstarted(t, droidConfig(t, promptSignet(t, "upkeepprompts")))
	g := s.signets["/mcp"]
	// 301 candidate searches, about 19 a job: 16 prompts, about one a job.
	n := promptsDuring(t, s, h, 19, 15, func(ctx context.Context) error {
		if r := s.droidUpkeep(ctx, g); r.State != "ok" {
			return fmt.Errorf("upkeep: %+v", r)
		}
		return nil
	})
	if n != 16 {
		t.Fatalf("%d link jobs for 301 records", n)
	}
}

// Decision 7: the droid health check names the records held back after
// two failed link jobs; a stopped context ends a link build.
func TestHeldBackRecordsInHealth(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "heldback")
	nameBounties(t, sig, "garden")
	seedLinkRecords(t, sig, 4, func(int) string { return "The cedar beds." })
	s, _ := servedUnstarted(t, droidConfig(t, sig))
	g := s.signets["/mcp"]
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	s.clock = func() time.Time { return now }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if r := s.droidUpkeep(ctx, g); r.State != "warn" || linkJobCount(t, g) != 0 {
		t.Fatalf("upkeep with a stopped context: %+v, %d jobs", r, linkJobCount(t, g))
	}
	for range 2 {
		// The second run warns of the first failed job, but holds none back.
		if r := s.droidUpkeep(context.Background(), g); strings.Contains(r.Message, "held back") || strings.Contains(r.Message, "could not") {
			t.Fatalf("upkeep: %+v", r)
		}
		for i := range droid.MaxLeases {
			if job, err := droid.Claim(g.memory, fmt.Sprintf("droid-%d", i), []string{droid.TypeLink}, droid.DefaultLimits, now); err != nil || job == nil {
				t.Fatalf("claim: %v, %v", job, err)
			}
			now = now.Add(droid.Lease + time.Minute)
			if err := droid.Expire(g.memory, now); err != nil {
				t.Fatal(err)
			}
		}
	}
	r := s.droidUpkeep(context.Background(), g)
	if !strings.Contains(r.Message, ", 4 records held back from link jobs after two failed jobs") || linkJobCount(t, g) != 2 {
		t.Fatalf("upkeep after two failed jobs: %+v, %d jobs", r, linkJobCount(t, g))
	}
}

// loadAverage is the machine's load average, for the log beside a timing.
func loadAverage() string {
	if data, err := os.ReadFile("/proc/loadavg"); err == nil {
		return strings.Join(strings.Fields(string(data))[:3], " ")
	}
	if out, err := exec.Command("sysctl", "-n", "vm.loadavg").Output(); err == nil {
		return strings.Trim(strings.TrimSpace(string(out)), "{ }")
	}
	return "unknown"
}
