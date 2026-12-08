package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/droid"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// #413 through the call path, on a server that isn't started (so no
// upkeep queues anything): the incident (a droid holding an
// organisation-audit lease claims link jobs, and the claim's own
// pre-claim build makes the link job it gets), and droid_report's
// release with its refusals. Single-goroutine, so bin/ci's plain step
// runs it.
func TestDroidReleaseThroughTheCallPath(t *testing.T) {
	plainBuildOnly(t)
	sig := testfixture.NewServerSignet(t, "droidrelease")
	s, err := newServer(droidConfig(t, sig), &syncBuffer{}, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	g := s.signets["/mcp"]
	ctx := context.Background()
	agent := Client{ID: "c1", Kind: "claude-code", Scope: ScopeReadWrite}
	d1 := Client{ID: "d1", Kind: "droid-harness", Scope: ScopeReadWrite, Role: RoleDroid}
	d2 := Client{ID: "d2", Kind: "droid-harness", Scope: ScopeReadWrite, Role: RoleDroid}
	readOnly := Client{ID: "d3", Kind: "droid-harness", Scope: ScopeRead, Role: RoleDroid}
	call := func(c Client, name string, args any) (bool, map[string]any, string) {
		t.Helper()
		raw, _ := json.Marshal(args)
		text := textOf(g.call(ctx, c, name, raw))
		var env struct {
			OK     bool           `json:"ok"`
			Result map[string]any `json:"result"`
			Error  struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(text), &env); err != nil {
			t.Fatalf("%s: %s", name, text)
		}
		return env.OK, env.Result, env.Error.Code
	}
	for i, summary := range []string{"The cedar beds are oiled with linseed", "Linseed oil keeps the cedar beds dry", "The cedar beds were built in May"} {
		if ok, _, code := call(agent, "memory_save", saveArgs(fmt.Sprintf("release-request-%04d", i), summary)); !ok {
			t.Fatalf("save: %s", code)
		}
	}
	g.mu.Lock()
	_, err = droid.Enqueue(g.memory, droid.TypeOrganisationAudit, "", nil, s.now())
	g.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	jobOf := func(r map[string]any) (string, string) {
		t.Helper()
		j, _ := r["job"].(map[string]any)
		if j == nil {
			return "", ""
		}
		return j["job_id"].(string), j["type"].(string)
	}
	_, r, _ := call(d1, "droid_claim", map[string]any{"types": []string{droid.TypeOrganisationAudit}})
	audit, typ := jobOf(r)
	if typ != droid.TypeOrganisationAudit {
		t.Fatalf("the audit claim: %v", r)
	}
	if n := linkJobCount(t, g); n != 0 {
		t.Fatalf("%d link jobs before the link claim", n)
	}
	_, r, _ = call(d1, "droid_claim", map[string]any{"types": []string{droid.TypeLink}})
	link, typ := jobOf(r)
	if typ != droid.TypeLink || link == audit {
		t.Fatalf("the link claim while holding the audit: %v", r)
	}
	if n := linkJobCount(t, g); n != 1 {
		t.Fatalf("%d link jobs: the claim's own build should have made one", n)
	}
	// A 3.3.1 runner naming no types gets a held job back.
	if _, r, _ = call(d1, "droid_claim", map[string]any{}); func() bool { id, _ := jobOf(r); return id != audit }() {
		t.Fatalf("a claim naming no types: %v", r)
	}
	if ok, _, code := call(d1, "droid_claim", map[string]any{"types": []string{"no-such-type"}}); ok || code != "input.invalid" {
		t.Fatalf("an unknown type while holding leases: %v %s", ok, code)
	}
	release := map[string]any{"job_id": audit, "actions": []any{}, "release": true}
	for _, c := range []struct {
		who  Client
		args map[string]any
		code string
	}{
		{agent, release, "access.denied"},
		{readOnly, release, "access.denied"},
		{d2, release, "droid.not_leased"},
		{d1, map[string]any{"job_id": audit, "actions": []any{map[string]any{"kind": "propose"}}, "release": true}, "input.invalid"},
		{d1, map[string]any{"job_id": "job-unknown", "actions": []any{}, "release": true}, "droid.not_leased"},
	} {
		if ok, _, code := call(c.who, "droid_report", c.args); ok || code != c.code {
			t.Errorf("%s releasing: %v %s, want %s", c.who.ID, ok, code, c.code)
		}
	}
	ok, r, code := call(d1, "droid_report", release)
	if !ok || r["released"] != true || r["state"] != "queued" || r["job_id"] != audit {
		t.Fatalf("the release: %v %v %s", ok, r, code)
	}
	if ok, _, code := call(d1, "droid_report", release); ok || code != "droid.not_leased" {
		t.Fatalf("a repeated release: %v %s", ok, code)
	}
	// Released, it can be claimed at once by another droid.
	if _, r, _ = call(d2, "droid_claim", map[string]any{"types": []string{droid.TypeOrganisationAudit}}); func() bool { id, _ := jobOf(r); return id != audit }() {
		t.Fatalf("the released job claimed again: %v", r)
	}
	// The link lease was untouched throughout.
	if _, r, _ = call(d1, "droid_claim", map[string]any{"types": []string{droid.TypeLink}}); func() bool { id, _ := jobOf(r); return id != link }() {
		t.Fatalf("the link job back: %v", r)
	}
	if !strings.Contains(descriptions["droid_report"], "release") || !strings.Contains(descriptions["droid_claim"], "installation") {
		t.Error("the tool descriptions don't describe release and held leases")
	}
}
