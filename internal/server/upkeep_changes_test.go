package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/droid"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// #415 over MCP: the droid's upkeep applies a proposal left open from
// before 3.4 once, and upkeep_changes lists it beside a tidy job's
// revision, each with its job; a bad since or cursor is input.invalid.
func TestUpkeepChangesAndTheOneTimeStep(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "changes")
	nameBounties(t, sig, "garden")
	s, h, _ := startServer(t, droidConfig(t, sig))
	agent, robot := connect(t, h, "/mcp", writeToken), connect(t, h, "/mcp", droidToken)
	garden := map[string]any{"kind": "project", "id": "garden"}
	since := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)
	save := func(id, summary string) string {
		a := saveArgs(id, summary)
		r := a["record"].(map[string]any)
		r["scope"], r["kind"], r["basis"] = garden, "fact", "observation"
		return okResult(t, agent, "memory_save", a)["record_id"].(string)
	}
	pine, twin := save("changes-request-0001", "The beds are pine"), save("changes-request-0002", "The beds are pine, twice")
	g := s.signets["/mcp"]
	proposal := proposeWithdrawal(t, g, twin, memory.Scope{Kind: "project", ID: "garden"})
	if r := s.droidUpkeep(context.Background(), g); r.State != "ok" {
		t.Fatalf("droid upkeep: %+v", r)
	}
	store, _ := g.memory.Store()
	var state string
	store.DB().Reader().QueryRow("SELECT state FROM proposals WHERE proposal_id = ?", proposal).Scan(&state)
	if state != "accepted" {
		t.Fatalf("the open proposal is %q after upkeep", state)
	}
	if r := okResult(t, agent, "search", map[string]any{"query": "pine twice", "scope": garden}); strings.Contains(asJSON(r["records"]), twin) {
		t.Error("the step's withdrawal wasn't applied")
	}

	// The helper's tidy job spent the bounty's daily tidy: queue another.
	g.mu.Lock()
	_, err := droid.Enqueue(g.memory, droid.TypeTidy, "project:garden", map[string]any{}, time.Now())
	g.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	job := okResult(t, robot, "droid_claim", map[string]any{"types": []string{"tidy"}})["job"].(map[string]any)
	head := okResult(t, robot, "get", map[string]any{"id": pine})["visibility"].(map[string]any)["visibility"].(map[string]any)["content_heads"]
	okResult(t, robot, "droid_report", map[string]any{"job_id": job["job_id"], "actions": []any{
		map[string]any{"kind": "revise", "record_id": pine, "expected_content_heads": head, "summary": "The beds were pine", "body": "Rebuilt.", "reason": "rebuilt"},
	}})
	listed := okResult(t, agent, "upkeep_changes", map[string]any{"since": since})
	changes := listed["changes"].([]any)
	if len(changes) != 2 {
		t.Fatalf("changes: %v", listed)
	}
	step, revision := changes[0].(map[string]any), changes[1].(map[string]any)
	if step["kind"] != "withdraw" || step["record_id"] != twin || !strings.Contains(step["reason"].(string), "proposal "+proposal+" applied at upgrade") {
		t.Errorf("the step's change: %v", step)
	}
	if revision["kind"] != "revise" || revision["record_id"] != pine || revision["job_id"] != job["job_id"] || revision["after"] != "The beds were pine" {
		t.Errorf("the revision: %v", revision)
	}
	for _, bad := range []map[string]any{{"since": "yesterday"}, {"since": since, "cursor": "nonsense"}, {}} {
		if code := failCode(t, agent, "upkeep_changes", bad); code != "input.invalid" {
			t.Errorf("%v: %s", bad, code)
		}
	}
}

// Code review round 1, M2, through the server: a proposal from before
// 3.4 that fails every time leaves the droid check warning that it stays
// open, the jobs are still queued, and on the third pass it lapses.
func TestUpkeepGetsPastAFailingProposal(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "stuckstep")
	nameBounties(t, sig, "garden")
	s, h, _ := startServer(t, droidConfig(t, sig))
	agent := connect(t, h, "/mcp", writeToken)
	a := saveArgs("stuck-request-0001", "The beds are pine")
	r := a["record"].(map[string]any)
	r["scope"], r["kind"], r["basis"] = map[string]any{"kind": "project", "id": "garden"}, "fact", "observation"
	rec := okResult(t, agent, "memory_save", a)["record_id"].(string)
	g := s.signets["/mcp"]
	stuck := proposeWithdrawal(t, g, rec, memory.Scope{Kind: "project", ID: "garden"})
	store, _ := g.memory.Store()
	if _, err := store.DB().Writer().Exec(`CREATE TRIGGER stuck_proposal BEFORE UPDATE OF state ON proposals
		WHEN NEW.state = 'accepted' BEGIN SELECT RAISE(ABORT, 'synthetic failure'); END`); err != nil {
		t.Fatal(err)
	}
	for pass := 1; pass <= droid.MaxStepAttempts; pass++ {
		res := s.droidUpkeep(context.Background(), g)
		var state string
		store.DB().Reader().QueryRow("SELECT state FROM proposals WHERE proposal_id = ?", stuck).Scan(&state)
		switch {
		case pass < droid.MaxStepAttempts && (res.State != "warn" || !strings.Contains(res.Message, "1 proposals from before 3.4 failed to apply and stay open") || state != "open"):
			t.Fatalf("pass %d: %+v, %s", pass, res, state)
		case pass == droid.MaxStepAttempts && (res.State != "warn" || !strings.Contains(res.Message, "1 lapsed after 3 failed attempts") || state != "lapsed"):
			t.Fatalf("the last pass: %+v, %s", res, state)
		case !strings.Contains(res.Message, "jobs queued"):
			t.Fatalf("pass %d didn't queue: %+v", pass, res)
		}
	}
	if res := s.droidUpkeep(context.Background(), g); res.State != "ok" {
		t.Errorf("after: %+v", res)
	}
}
