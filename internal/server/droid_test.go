package server

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/droid"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/testfixture"
	"github.com/modelcontextprotocol/go-sdk/auth"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

const droidToken = "token-d1-droid-upkeep"

// droidConfig is testConfig with a droid test client, d1.
func droidConfig(t *testing.T, sig testfixture.ServerSignet) Config {
	c := testConfig(t, sig)
	c.TestClients = append(c.TestClients, TestClient{ID: "d1", Kind: "droid-harness", Scope: ScopeReadWrite, Token: droidToken, Signets: []string{"a"}, Role: RoleDroid})
	return c
}

// ordinaryWrites are the writes a droid is refused, with arguments that
// would succeed for an agent where that's easy to build.
func ordinaryWrites() []string {
	return []string{"memory_save", "memory_link", "memory_withdraw", "memory_restore", "memory_move", "journal_add", "bounty_save", "proposal_decide", "puck_save"}
}

// Acceptance 5, the tidy part, as 3.4 applies it (#415): a droid
// installation claims tidy, reads with get and search, and reports a
// revision and a withdrawal, both applied with the job's ID; no proposal
// is made, so a session start and bounty_prime raise none. A proposal
// left open from before 3.4 is still raised and decided with
// proposal_decide. Reverting the job undoes both changes.
func TestDroidTidyEndToEnd(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "tidy")
	nameBounties(t, sig, "garden")
	s, h, _ := startServer(t, droidConfig(t, sig))
	agent, robot := connect(t, h, "/mcp", writeToken), connect(t, h, "/mcp", droidToken)
	garden := map[string]any{"kind": "project", "id": "garden"}
	save := func(id, summary string) map[string]any {
		a := saveArgs(id, summary)
		a["record"].(map[string]any)["scope"] = garden
		a["record"].(map[string]any)["kind"] = "fact"
		a["record"].(map[string]any)["basis"] = "observation"
		return okResult(t, agent, "memory_save", a)
	}
	pine := save("tidy-request-0000001", "The beds are pine")
	cedar := save("tidy-request-0000002", "The beds were rebuilt in cedar")
	twin := save("tidy-request-0000003", "The beds were rebuilt in cedar, again")
	// The droid upkeep queues tidy for the bounty with new records.
	for _, g := range s.signets {
		// tidy for the bounty, the signet-wide audit and probe questions,
		// and link jobs for the unlinked records (#407): one, or more if
		// the scheduled run at start queued one between the saves.
		if r := s.droidUpkeep(context.Background(), g); r.State != "ok" {
			t.Fatalf("droid upkeep: %+v", r)
		}
		if b, err := droid.Queue(g.memory, s.now()); err != nil || b.Queued-b.OpenByType[droid.TypeLink].Open != 3 || b.OpenByType[droid.TypeLink].Open == 0 {
			t.Fatalf("queue: %+v, %v", b, err)
		}
	}
	claimed := okResult(t, robot, "droid_claim", map[string]any{"types": []string{"tidy"}})
	job := claimed["job"].(map[string]any)
	if job["type"] != "tidy" || job["scope"] != "project:garden" || claimed["instructions"] == "" || asJSON(job["allowed"]) != `["revise","withdraw","note","propose"]` {
		t.Fatalf("claim: %v", claimed)
	}
	jobID := job["job_id"].(string)
	// The droid reads as any agent.
	okResult(t, robot, "search", map[string]any{"query": "beds", "scope": garden})
	heads := func(rec string) (c, v []any) {
		st := okResult(t, robot, "get", map[string]any{"id": rec})["visibility"].(map[string]any)["visibility"].(map[string]any)
		return st["content_heads"].([]any), st["visibility_heads"].([]any)
	}
	pc, _ := heads(pine["record_id"].(string))
	tc, tv := heads(twin["record_id"].(string))
	report := okResult(t, robot, "droid_report", map[string]any{"job_id": jobID, "actions": []any{
		map[string]any{"kind": "revise", "record_id": pine["record_id"], "expected_content_heads": pc, "summary": "The beds were pine; replaced by cedar",
			"body": "Replaced by " + cedar["record_id"].(string) + ".", "reason": "superseded by a newer record"},
		map[string]any{"kind": "withdraw", "record_id": twin["record_id"], "expected_content_heads": tc, "expected_visibility_heads": tv, "reason": "duplicate of " + cedar["record_id"].(string)},
	}})
	if len(report["applied"].([]any)) != 2 || len(report["proposals"].([]any)) != 0 || report["converted"] != float64(0) {
		t.Fatalf("report: %v", report)
	}
	revision := okResult(t, agent, "get", map[string]any{"id": pine["record_id"]})["record"].(map[string]any)
	if !strings.Contains(asJSON(revision), "upkeep: tidy: superseded by a newer record") {
		t.Errorf("the fix isn't labelled: %v", revision)
	}
	store, _ := s.signets["/mcp"].memory.Store()
	for _, id := range report["applied"].([]any) {
		var writtenBy string
		store.DB().Reader().QueryRow(`SELECT w.job_id FROM writes w WHERE w.write_id IN (SELECT write_id FROM revisions WHERE revision_id = ?1
			UNION SELECT write_id FROM visibility_events WHERE event_id = ?1)`, id).Scan(&writtenBy)
		if writtenBy != jobID {
			t.Errorf("%s: writes.job_id %q, want %q", id, writtenBy, jobID)
		}
	}
	if _, v := heads(twin["record_id"].(string)); len(v) != 1 {
		t.Error("the withdrawal wasn't applied")
	}
	if r := okResult(t, agent, "search", map[string]any{"query": "cedar again", "scope": garden}); strings.Contains(asJSON(r["records"]), twin["record_id"].(string)) {
		t.Error("the withdrawn duplicate is still found")
	}
	// No proposal: the next session start and bounty_prime raise none.
	if _, start := call(t, agent, "memory_context", map[string]any{"event": "session-start", "shape": "text", "bounty": garden}); strings.Contains(start, "proposal") {
		t.Errorf("session start: %s", start)
	}
	if prime := okResult(t, agent, "bounty_prime", map[string]any{"scope": garden}); prime["proposals"] != nil {
		t.Errorf("bounty_prime proposals: %v", prime["proposals"])
	}
	// Proposals left open from before 3.4 are raised and decided.
	first := proposeWithdrawal(t, s.signets["/mcp"], cedar["record_id"].(string), memory.Scope{Kind: "project", ID: "garden"})
	_, start := call(t, agent, "memory_context", map[string]any{"event": "session-start", "shape": "text", "bounty": garden})
	if !strings.Contains(start, "1 upkeep proposals are open for this bounty") {
		t.Errorf("session start: %s", start)
	}
	prime := okResult(t, agent, "bounty_prime", map[string]any{"scope": garden})
	if proposals, _ := prime["proposals"].([]any); len(proposals) != 1 || proposals[0].(map[string]any)["proposal_id"] != first {
		t.Fatalf("bounty_prime proposals: %v", prime["proposals"])
	}
	if d := okResult(t, agent, "proposal_decide", map[string]any{"proposal_id": first, "decision": "decline"}); d["state"] != "declined" {
		t.Errorf("decline: %v", d)
	}
	if code := failCode(t, agent, "proposal_decide", map[string]any{"proposal_id": first, "decision": "accept"}); code != "proposal.decided" {
		t.Errorf("accepting a declined proposal: %s", code)
	}
	second := proposeWithdrawal(t, s.signets["/mcp"], cedar["record_id"].(string), memory.Scope{Kind: "project", ID: "garden"})
	if d := okResult(t, agent, "proposal_decide", map[string]any{"proposal_id": second, "decision": "accept"}); d["state"] != "accepted" || d["id"] == "" {
		t.Fatalf("accept: %v", d)
	}
	if _, v := heads(cedar["record_id"].(string)); len(v) != 1 {
		t.Error("the accepted withdrawal wasn't applied")
	}
	// Reverting the job undoes the revision and the withdrawal.
	reverted, err := RevertJob(s.config, "a", jobID)
	if err != nil || len(reverted) != 2 || reverted[0].By == "" || reverted[1].By == "" {
		t.Fatalf("revert: %+v %v", reverted, err)
	}
	if r := okResult(t, agent, "get", map[string]any{"id": pine["record_id"]}); !strings.Contains(asJSON(r), "revert upkeep job "+jobID) {
		t.Errorf("after revert: %v", r)
	}
	if r := okResult(t, agent, "search", map[string]any{"query": "cedar again", "scope": garden}); !strings.Contains(asJSON(r["records"]), twin["record_id"].(string)) {
		t.Error("the withdrawal wasn't reverted")
	}
}

// A droid is refused every ordinary write and proposal_decide: a raw
// tools/call fails (they aren't listed), and the call path refuses them
// with access.denied whatever the listing, leased or not. An agent neither
// sees nor can call the droid tools; a read-only droid can't claim.
func TestDroidRefusals(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "droidrefusals")
	nameBounties(t, sig, "refusals")
	s, h, _ := startServer(t, droidConfig(t, sig))
	robot, agent := connect(t, h, "/mcp", droidToken), connect(t, h, "/mcp", writeToken)
	listed := toolNamesOf(t, robot)
	for _, name := range ordinaryWrites() {
		if slices.Contains(listed, name) {
			t.Errorf("the droid is listed %s", name)
		}
	}
	if !slices.Contains(listed, "droid_claim") || !slices.Contains(listed, "droid_report") || !slices.Contains(listed, "get") {
		t.Errorf("droid tools: %v", listed)
	}
	if agentTools := toolNamesOf(t, agent); slices.Contains(agentTools, "droid_claim") || slices.Contains(agentTools, "droid_report") || !slices.Contains(agentTools, "proposal_decide") {
		t.Errorf("agent tools: %v", agentTools)
	}
	g := s.signets["/mcp"]
	d1 := Client{ID: "d1", Kind: "droid-harness", Scope: ScopeReadWrite, Role: RoleDroid}
	rec := okResult(t, agent, "memory_save", saveArgs("refusal-request-0001", "A record"))["record_id"].(string)
	own := proposeWithdrawal(t, g, rec, memory.Scope{Kind: "signet", ID: sig.SignetID})
	// memory_save on a fact and on a decision; the other writes with a
	// save's arguments, refused before they're read.
	fact := saveArgs("refused-request-00002", "Must not save a fact")
	fact["record"].(map[string]any)["kind"] = "fact"
	refused := func(when string) {
		t.Helper()
		for _, name := range append(ordinaryWrites(), "memory_save (fact)") {
			args := map[string]any{"proposal_id": own, "decision": "accept"}
			switch name {
			case "memory_save (fact)":
				name, args = "memory_save", fact
			case "proposal_decide":
			default:
				args = saveArgs("refused-request-00001", "Must not save")
			}
			if text := rawCallAs(t, h, droidToken, name, args, nil); !strings.Contains(text, "unknown tool") {
				t.Errorf("%s, raw %s: %s", when, name, text)
			}
			raw, _ := json.Marshal(args)
			if res := g.call(context.Background(), d1, name, raw); !res.IsError || !strings.Contains(textOf(res), "access.denied") {
				t.Errorf("%s, call path %s: %s", when, name, textOf(res))
			}
		}
	}
	refused("not leased")
	okResult(t, agent, "memory_save", func() map[string]any {
		a := saveArgs("refusal-request-0002", "A bounty record")
		a["record"].(map[string]any)["scope"] = map[string]any{"kind": "project", "id": "refusals"}
		return a
	}())
	g.mu.Lock()
	_, err := droid.Enqueue(g.memory, droid.TypeTidy, "project:refusals", nil, s.now())
	g.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if c := okResult(t, robot, "droid_claim", map[string]any{}); c["job"] == nil {
		t.Fatalf("claim: %v", c)
	}
	refused("leased")
	if v, _ := g.memory.VisibilityHistory(rec, 0, 1); len(v.State.VisibilityHeads) != 0 {
		t.Error("the droid's own proposal was applied")
	}
	// Only a droid claims; only with a read-write grant.
	for _, c := range []Client{{ID: "c1", Kind: "claude-code", Scope: ScopeReadWrite}, {ID: "d2", Kind: "droid-harness", Scope: ScopeRead, Role: RoleDroid}} {
		for _, name := range droidTools {
			if res := g.call(context.Background(), c, name, []byte(`{}`)); !res.IsError || !strings.Contains(textOf(res), "access.denied") {
				t.Errorf("%s %s: %s", c.ID, name, textOf(res))
			}
		}
	}
	if text := rawCallAs(t, h, writeToken, "droid_claim", map[string]any{}, nil); !strings.Contains(text, "unknown tool") {
		t.Errorf("an agent's raw droid_claim: %s", text)
	}
}

// The owner's role change applies on the installation's next request,
// through the cached handler: agent to droid loses every ordinary write,
// and back regains them.
func TestRoleChangeAppliesOnTheNextRequest(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "rolechange")
	e := startOAuth(t, sig)
	e.enrollOwner(t)
	h, err := auth.NewAuthorizationCodeHandler(&auth.AuthorizationCodeHandlerConfig{
		DynamicClientRegistrationConfig: &auth.DynamicClientRegistrationConfig{Metadata: &oauthex.ClientRegistrationMetadata{
			ClientName: "Synthetic Upkeep", RedirectURIs: []string{"http://127.0.0.1:43124/callback"}, GrantTypes: []string{"authorization_code", "refresh_token"}}},
		AuthorizationCodeFetcher: e.fetcher(t, ScopeReadWrite), RequestRefreshToken: true, Client: e.agent,
	})
	if err != nil {
		t.Fatal(err)
	}
	session := e.connect(t, "/mcp", h)
	if !slices.Contains(toolNamesOf(t, session), "memory_save") {
		t.Fatal("an agent without memory_save")
	}
	okResult(t, session, "memory_save", saveArgs("role-request-0000001", "Saved as an agent"))
	clients, err := Clients(e.config)
	if err != nil || len(clients) != 1 || clients[0].Role != RoleAgent {
		t.Fatalf("clients: %+v %v", clients, err)
	}
	installation := clients[0].Installation
	if err := SetInstallationRole(e.config, installation, RoleDroid); err != nil {
		t.Fatal(err)
	}
	tools := toolNamesOf(t, session)
	if slices.Contains(tools, "memory_save") || !slices.Contains(tools, "droid_claim") {
		t.Errorf("as the droid: %v", tools)
	}
	if _, err := session.CallTool(context.Background(), &sdk.CallToolParams{Name: "memory_save", Arguments: saveArgs("role-request-0000002", "Must not save")}); err == nil || !strings.Contains(err.Error(), "unknown tool") {
		t.Errorf("the droid saved: %v", err)
	}
	if clients, _ := Clients(e.config); clients[0].Role != RoleDroid {
		t.Errorf("listed role %s", clients[0].Role)
	}
	if err := SetInstallationRole(e.config, installation, RoleAgent); err != nil {
		t.Fatal(err)
	}
	// The SDK client closes a session after an unknown tool; the same
	// installation connects again with its token.
	session = e.connect(t, "/mcp", h)
	okResult(t, session, "memory_save", saveArgs("role-request-0000003", "Saved as an agent again"))
	if err := SetInstallationRole(e.config, installation, "robot"); err == nil {
		t.Error("an unknown role accepted")
	}
	if err := SetInstallationRole(e.config, "installation-unknown", RoleDroid); err == nil {
		t.Error("an unknown installation accepted")
	}
}

// Droid limits not set take the design's; set ones are checked against
// the maximums.
func TestDroidLimitsConfig(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "droidlimits")
	c := testConfig(t, sig)
	c.Droid = &DroidConfig{Limits: droid.Limits{Revisions: 5}}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if l := c.Droid.limits(); l.Revisions != 5 || l.Proposals != droid.DefaultLimits.Proposals || l.OpenProposals != droid.DefaultLimits.OpenProposals {
		t.Errorf("limits %+v", l)
	}
	c.Droid.Limits.Proposals = droid.MaxLimits.Proposals + 1
	if err := c.Validate(); err == nil {
		t.Error("a limit over its maximum accepted")
	}
}

// Acceptance 5, the other three jobs: a droid installation claims each of
// bounty-upkeep, organisation-audit and probe-questions over MCP, does it
// with the read tools and reports it; the audit applies nothing.
func TestDroidJobsEndToEnd(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "jobs")
	// The garden holds a record and journal entries but has no name, as a
	// scope written before 3.1.0 can (#389): the droid names it.
	gardenScope := memory.Scope{Kind: "project", ID: "garden"}
	m, err := memory.OpenServiceDB(sig.Database, memory.Authorship{DeviceID: sig.DeviceID, Actor: "Example", Harness: "test"}, memory.DBOptions{Via: signetdb.ViaCLI})
	if err != nil {
		t.Fatal(err)
	}
	planted, err := m.Typed().Remember(memory.Write{Kind: "fact", Summary: "The beds are cedar", Body: "Synthetic.", Basis: "observation", Reason: "Planted", Scope: &gardenScope})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if _, err := m.AppendJournal("outcome", fmt.Sprintf("Oiled bed %d", i), &gardenScope); err != nil {
			t.Fatal(err)
		}
	}
	m.Close()
	beds := planted.RecordID
	s, h, _ := startServer(t, droidConfig(t, sig))
	agent, robot := connect(t, h, "/mcp", writeToken), connect(t, h, "/mcp", droidToken)
	garden := map[string]any{"kind": "project", "id": "garden"}
	saved := func(id, summary string, scope map[string]any) string {
		a := saveArgs(id, summary)
		a["record"].(map[string]any)["kind"], a["record"].(map[string]any)["basis"] = "fact", "observation"
		if scope != nil {
			a["record"].(map[string]any)["scope"] = scope
		}
		return okResult(t, agent, "memory_save", a)["record_id"].(string)
	}
	loose := saved("jobs-request-0000002", "Cedar oil comes from the timber yard", nil)
	g := s.signets["/mcp"]
	// The four jobs as before, and link jobs for the unlinked records
	// (#407): one or two, as the scheduled run at start may have queued
	// one before the second save.
	if r := s.droidUpkeep(context.Background(), g); r.State != "ok" {
		t.Fatalf("droid upkeep: %+v", r)
	}
	if b, err := droid.Queue(g.memory, s.now()); err != nil || b.Queued-b.OpenByType[droid.TypeLink].Open != 4 || b.OpenByType[droid.TypeLink].Open == 0 {
		t.Fatalf("queue: %+v, %v", b, err)
	}
	claim := func(jobType string) (string, map[string]any) {
		t.Helper()
		c := okResult(t, robot, "droid_claim", map[string]any{"types": []string{jobType}})
		job, _ := c["job"].(map[string]any)
		if job == nil || job["type"] != jobType || c["instructions"] == "" {
			t.Fatalf("claim %s: %v", jobType, c)
		}
		return job["job_id"].(string), job
	}
	heads := func(rec string) []any {
		r := okResult(t, robot, "get", map[string]any{"id": rec})
		return r["visibility"].(map[string]any)["visibility"].(map[string]any)["content_heads"].([]any)
	}

	// bounty-upkeep: the state record from the journal, the loose record
	// filed, the bounty named.
	jobID, _ := claim("bounty-upkeep")
	okResult(t, robot, "bounty_prime", map[string]any{"scope": garden})
	out := okResult(t, robot, "droid_report", map[string]any{"job_id": jobID, "actions": []any{
		map[string]any{"kind": "state", "summary": "Garden: beds oiled", "body": "All five beds are oiled.", "reason": "five journal entries"},
		map[string]any{"kind": "file", "record_id": loose, "expected_content_heads": heads(loose), "expected_move_heads": []string{}, "reason": "about the beds"},
		map[string]any{"kind": "describe", "name": "Garden", "description": "The vegetable garden.", "reason": "unnamed"},
	}})
	if len(out["applied"].([]any)) != 3 {
		t.Fatalf("bounty-upkeep: %v", out)
	}
	if r := okResult(t, agent, "search", map[string]any{"query": "timber yard", "scope": garden}); !strings.Contains(asJSON(r["records"]), loose) {
		t.Errorf("the filed record isn't in the bounty: %v", r)
	}
	if r := okResult(t, agent, "bounty_prime", map[string]any{"scope": garden}); !strings.Contains(asJSON(r), "All five beds are oiled.") || !strings.Contains(asJSON(r), "The vegetable garden.") {
		t.Errorf("prime after upkeep: %v", r)
	}

	// organisation-audit: a note, direct, and one wrapped as 3.3 sent it,
	// both journal entries of kind droid-note (#415).
	jobID, _ = claim("organisation-audit")
	okResult(t, robot, "bounty_list", map[string]any{})
	out = okResult(t, robot, "droid_report", map[string]any{"job_id": jobID, "actions": []any{
		map[string]any{"kind": "note", "reason": "project:garden holds unrelated shed notes"},
		map[string]any{"kind": "propose", "proposal": map[string]any{"kind": "note", "reason": "the shed has no bounty"}, "rationale": "a 3.3 runner"},
	}})
	if len(out["applied"].([]any)) != 2 || len(out["proposals"].([]any)) != 0 {
		t.Fatalf("audit: %v", out)
	}
	for _, id := range out["applied"].([]any) {
		if e := okResult(t, agent, "get", map[string]any{"id": id}); !strings.Contains(asJSON(e), `"droid-note"`) {
			t.Errorf("note %v: %v", id, e)
		}
	}
	if code := failCode(t, robot, "droid_report", map[string]any{"job_id": jobID, "actions": []any{}}); code != "droid.not_leased" {
		t.Errorf("reporting a done job: %s", code)
	}

	// probe-questions: questions for the inputs' records.
	jobID, job := claim("probe-questions")
	items := job["inputs"].(map[string]any)["items"].([]any)
	if !slices.Contains(items, any(beds)) {
		t.Fatalf("probe inputs %v lack %s", items, beds)
	}
	out = okResult(t, robot, "droid_report", map[string]any{"job_id": jobID, "actions": []any{
		map[string]any{"kind": "probe", "record_id": beds, "questions": []string{"What wood are the beds?"}},
		map[string]any{"kind": "probe", "questions": []string{"What colour is the shed door?"}},
	}})
	if len(out["probes"].([]any)) != 2 {
		t.Fatalf("probes: %v", out)
	}
	if b := okResult(t, agent, "signet_status", map[string]any{})["upkeep"].(map[string]any)["droid"].(map[string]any); b["open_proposals"] != float64(0) {
		t.Errorf("backlog %v", b)
	}
}

// proposal_decide refuses a droid on its own, whatever the call path does.
func TestProposalDecideRefusesADroidItself(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "decideself")
	s, _, _ := startServer(t, droidConfig(t, sig))
	g := s.signets["/mcp"]
	v := g.proposalDecide(context.Background(), Client{ID: "d1", Kind: "droid-harness", Scope: ScopeReadWrite, Role: RoleDroid}, []byte(`{"proposal_id":"proposal-x","decision":"accept"}`))
	if v.OK || v.Error.Code != "access.denied" {
		t.Errorf("a droid deciding: %+v", v)
	}
}

// An installation's role: an agent without a row, the droid when it can't
// be read.
func TestRoleReadFailsClosed(t *testing.T) {
	st, err := serverdb.Create(context.Background(), filepath.Join(t.TempDir(), "server.db"))
	if err != nil {
		t.Fatal(err)
	}
	a := &authServer{state: st}
	if r := a.role("installation-unknown"); r != RoleAgent {
		t.Errorf("no row: %s", r)
	}
	st.Close()
	if r := a.role("installation-unknown"); r != RoleDroid {
		t.Errorf("a failed read: %s", r)
	}
}

// The droid check warns about a job unclaimed for 3 days only once an
// installation is the droid: until then, queued jobs waiting is expected.
func TestUnclaimedJobsWarnOnlyWithADroid(t *testing.T) {
	for _, withDroid := range []bool{false, true} {
		sig := testfixture.NewServerSignet(t, "unclaimed")
		c := testConfig(t, sig)
		if withDroid {
			c = droidConfig(t, sig)
		}
		s, _, _ := startServer(t, c)
		g := s.signets["/mcp"]
		old := s.now().Add(-4 * 24 * time.Hour)
		g.mu.Lock()
		_, err := droid.Enqueue(g.memory, droid.TypeOrganisationAudit, "", nil, old)
		g.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		r := s.droidUpkeep(context.Background(), g)
		warned := r.State == "warn" && strings.Contains(r.Message, "unclaimed for 3 days")
		if warned != withDroid {
			t.Errorf("with a droid %v: %+v", withDroid, r)
		}
	}
}

// findability end to end (#312 PR 8): an agent saves a puck; the droid
// upkeep queues findability with the puck's pieces; a droid installation
// claims it, reads the pieces' text from the claim, and reports a label;
// an agent's search finds the piece by a word only the label has; the
// upkeep's line and signet_status count what still waits.
func TestDroidFindabilityEndToEnd(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "findability")
	nameBounties(t, sig, "garden")
	s, h, _ := startServer(t, droidConfig(t, sig))
	agent, robot := connect(t, h, "/mcp", writeToken), connect(t, h, "/mcp", droidToken)
	saved := okResult(t, agent, "puck_save", map[string]any{"request_id": "findability-e2e-000001", "puck": map[string]any{
		"scope": map[string]any{"kind": "project", "id": "garden"}, "title": "Watering",
		"blocks": []any{map[string]any{"type": "html", "html": "<p>Run the drip line for twenty minutes at dawn.</p>"}}}})
	block := saved["blocks"].([]any)[0].(map[string]any)["block_id"].(string)
	for _, g := range s.signets {
		if r := s.droidUpkeep(context.Background(), g); r.State != "ok" || !strings.Contains(r.Message, "1 puck pieces unlabelled") {
			t.Fatalf("droid upkeep: %+v", r)
		}
	}
	claimed := okResult(t, robot, "droid_claim", map[string]any{"types": []string{"findability"}})
	job := claimed["job"].(map[string]any)
	items := job["inputs"].(map[string]any)["items"].([]any)
	if job["type"] != "findability" || asJSON(job["allowed"]) != `["label"]` || !strings.Contains(claimed["instructions"].(string), "label action") || len(items) != 1 {
		t.Fatalf("claim: %v", claimed)
	}
	piece := items[0].(map[string]any)
	if piece["item_id"] != block+"#0" || piece["title"] != "Watering" || !strings.Contains(piece["text"].(string), "drip line") {
		t.Fatalf("the piece: %v", piece)
	}
	// A label that isn't one line refuses the report.
	_, failText := call(t, robot, "droid_report", map[string]any{"job_id": job["job_id"], "actions": []any{map[string]any{"kind": "label", "item_id": block + "#0", "label": "Irrigation\nschedule"}}})
	if ok, _, code := envelope(t, failText); ok || code != "input.invalid" {
		t.Fatalf("a two-line label: %s", failText)
	}
	report := okResult(t, robot, "droid_report", map[string]any{"job_id": job["job_id"], "actions": []any{
		map[string]any{"kind": "label", "item_id": block + "#0", "label": "Irrigation schedule for the vegetable beds"}}})
	if asJSON(report["labels"]) != `["`+block+`#0"]` || len(report["applied"].([]any)) != 0 {
		t.Fatalf("report: %v", report)
	}
	found := okResult(t, agent, "search", map[string]any{"query": "irrigation schedule", "in": []string{"puck"}})
	if pucks, _ := found["pucks"].([]any); len(pucks) != 1 || pucks[0].(map[string]any)["block_id"] != block {
		t.Fatalf("search by label: %v", found)
	}
	status := okResult(t, agent, "signet_status", map[string]any{})
	if d := status["upkeep"].(map[string]any)["droid"].(map[string]any); d["unlabelled_puck_pieces"] != float64(0) {
		t.Errorf("signet_status: %v", d)
	}
}
