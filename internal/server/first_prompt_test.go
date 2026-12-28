package server

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/creed"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// The session-start block on a session's first prompt (#368).

// firstPromptServer is a started server with one signet, its upkeep
// settled and a failing check planted, so a session-start block has a
// line to show. The check's name is one no task writes.
func firstPromptServer(t *testing.T, name string) (*Server, *signet) {
	t.Helper()
	sig := testfixture.NewServerSignet(t, name)
	s, _, _ := startServer(t, testConfig(t, sig))
	upkeepSettled(t, s)
	s.upkeep.SetHealth(context.Background(), serverdb.HealthScopeServer, "synthetic check", serverdb.HealthFail, "synthetic failure", s.now().UnixNano())
	return s, s.signets["/mcp"]
}

const failingLine = "Mandalore: synthetic check failing since"

var writer = Client{ID: "w1", Kind: "claude.ai", Scope: ScopeReadWrite}

// contextText calls memory_context with in, as a client of the signet.
func contextText(t *testing.T, g *signet, c Client, in map[string]any) string {
	t.Helper()
	raw, _ := json.Marshal(in)
	r := g.call(context.Background(), c, "memory_context", raw)
	if r.IsError {
		t.Fatalf("memory_context %v: %s", in, textOf(r))
	}
	return textOf(r)
}

// A session that only sends prompts gets the session-start block on its
// first prompt, in the hook envelope or as text, and not on its second.
func TestFirstPromptCarriesTheStartBlock(t *testing.T) {
	s, g := firstPromptServer(t, "first-prompt")
	saved := textOf(g.call(context.Background(), writer, "memory_save", mustJSON(t, rememberArgs("first-prompt-request-01", "The zebrafinch build cache rotates on Tuesdays."))))
	if !strings.Contains(saved, `"ok":true`) {
		t.Fatalf("save: %s", saved)
	}
	prompt := "When does the zebrafinch cache rotate?"
	first := contextText(t, g, writer, map[string]any{"event": "prompt", "prompt": prompt, "session": "session-hook-0001"})
	var out struct {
		HookSpecificOutput struct{ HookEventName, AdditionalContext string }
	}
	if err := json.Unmarshal([]byte(first), &out); err != nil {
		t.Fatalf("not a hook envelope: %s", first)
	}
	got := out.HookSpecificOutput
	if got.HookEventName != "UserPromptSubmit" || !strings.HasPrefix(got.AdditionalContext, contextHeader+"\n"+failingLine) ||
		!strings.Contains(got.AdditionalContext, "rotates on Tuesdays") || strings.Count(got.AdditionalContext, "Scopes:") != 1 ||
		strings.Count(got.AdditionalContext, contextHeader) != 1 {
		t.Fatalf("first prompt: %+v", got)
	}
	second := contextText(t, g, writer, map[string]any{"event": "prompt", "prompt": "Anything else about the zebrafinch cache?", "session": "session-hook-0001"})
	if strings.Contains(second, "Mandalore:") || strings.Contains(second, "Scopes:") {
		t.Fatalf("second prompt: %s", second)
	}
	// The text shape, and a prompt with nothing relevant: the block alone.
	text := contextText(t, g, writer, map[string]any{"event": "prompt", "prompt": "ok thanks", "session": "session-text-0001", "shape": "text"})
	if !strings.HasPrefix(text, contextHeader+"\n"+failingLine) || !strings.Contains(text, "Scopes:") {
		t.Fatalf("text shape: %s", text)
	}
	if again := contextText(t, g, writer, map[string]any{"event": "prompt", "prompt": "ok thanks", "session": "session-text-0001", "shape": "text"}); again != "" {
		t.Fatalf("second text prompt: %q", again)
	}
	_ = s
}

// A session that called session-start never gets the block on a prompt.
func TestSessionStartFirstMeansNoBlock(t *testing.T) {
	_, g := firstPromptServer(t, "start-first")
	start := contextText(t, g, writer, map[string]any{"event": "session-start", "session": "session-start-0001", "shape": "text", "creed_version": creed.Version})
	if !strings.Contains(start, failingLine) {
		t.Fatalf("session start: %s", start)
	}
	if text := contextText(t, g, writer, map[string]any{"event": "prompt", "prompt": "ok thanks", "session": "session-start-0001", "shape": "text"}); text != "" {
		t.Fatalf("first prompt after session-start: %q", text)
	}
	// 2.x's start counts the same.
	contextText(t, g, writer, map[string]any{"event": "start", "session": "session-start-0002"})
	if text := contextText(t, g, writer, map[string]any{"event": "prompt", "prompt": "ok thanks", "session": "session-start-0002", "shape": "text"}); text != "" {
		t.Fatalf("first prompt after 2.x start: %q", text)
	}
}

// A prompt without a session ID, or with one too long to be one, gets no
// block.
func TestNoSessionNoBlock(t *testing.T) {
	_, g := firstPromptServer(t, "no-session")
	for _, in := range []map[string]any{
		{"event": "prompt", "prompt": "ok thanks", "shape": "text"},
		{"event": "prompt", "prompt": "ok thanks", "shape": "text", "session": strings.Repeat("s", contextSessionBytes+1)},
	} {
		if text := contextText(t, g, writer, in); text != "" {
			t.Fatalf("%v: %q", in, text)
		}
	}
}

// signet_status says when each duty was last seen, and that the first
// prompt covered session-start, until a real session-start does; it
// survives a flush and a read back from server.db.
func TestFirstPromptFlaggedInStatus(t *testing.T) {
	s, g := firstPromptServer(t, "status-flag")
	status := func() map[string]any {
		t.Helper()
		var env struct {
			Result SignetStatusResult `json:"result"`
		}
		if err := json.Unmarshal([]byte(textOf(g.call(context.Background(), writer, "signet_status", []byte(`{}`)))), &env); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(env.Result.Installation)
		var fit map[string]any
		json.Unmarshal(raw, &fit)
		return fit
	}
	contextText(t, g, writer, map[string]any{"event": "prompt", "prompt": "ok thanks", "session": "status-session-0001"})
	fit := status()
	seen := fit["duties_last_seen"].(map[string]any)
	start, ok := seen["session-start"].(map[string]any)
	if !ok || start["via_first_prompt"] != true || seen["prompt"].(map[string]any)["via_first_prompt"] != false {
		t.Fatalf("duties_last_seen: %v", seen)
	}
	if !strings.Contains(asJSON(fit["duties_observed"]), `"session-start"`) {
		t.Fatalf("observed: %v", fit["duties_observed"])
	}
	// Flushed, and forgotten in memory: read back from server.db.
	if err := s.observations.flush(context.Background(), s.state); err != nil {
		t.Fatal(err)
	}
	s.observations.mu.Lock()
	s.observations.duties = map[dutyKey]*dutyState{}
	s.observations.mu.Unlock()
	if again := status()["duties_last_seen"].(map[string]any)["session-start"]; asJSON(again) != asJSON(start) {
		t.Fatalf("read back %v, want %v", again, start)
	}
	contextText(t, g, writer, map[string]any{"event": "session-start", "session": "status-session-0002"})
	after := status()["duties_last_seen"].(map[string]any)["session-start"].(map[string]any)
	if after["via_first_prompt"] != false || after["seen_at"].(float64) < start["seen_at"].(float64) {
		t.Fatalf("after a real session-start: %v (before %v)", after, start)
	}
	// Another installation saw nothing.
	other := Client{ID: "w2", Kind: "claude.ai", Scope: ScopeReadWrite}
	var env struct {
		Result SignetStatusResult `json:"result"`
	}
	json.Unmarshal([]byte(textOf(g.call(context.Background(), other, "signet_status", []byte(`{}`)))), &env)
	if len(env.Result.Installation.DutiesLastSeen) != 0 {
		t.Fatalf("another installation: %v", env.Result.Installation.DutiesLastSeen)
	}
}

// A first prompt whose answer comes past the deadline spends nothing: no
// recovered line, no Creed pointer, no block. The next prompt gets them.
func TestDroppedFirstPromptSpendsNothing(t *testing.T) {
	s, g := firstPromptServer(t, "dropped")
	ctx := context.Background()
	// The installation hears of the failure (no Creed pointer spent: it
	// reports a version), then the check recovers.
	contextText(t, g, writer, map[string]any{"event": "session-start", "session": "told-session-0001", "creed_version": creed.Version})
	s.upkeep.SetHealth(ctx, serverdb.HealthScopeServer, "synthetic check", serverdb.HealthOK, "clean", s.now().UnixNano())

	old, oldDone := contextDeadline, contextAnswered
	finished := make(chan struct{}, 8)
	contextDeadline, contextAnswered = 100*time.Millisecond, func() { finished <- struct{}{} }
	t.Cleanup(func() { contextDeadline, contextAnswered = old, oldDone })
	in := map[string]any{"event": "prompt", "prompt": "ok thanks", "session": "late-session-0001", "shape": "text"}
	g.mu.Lock()
	late := contextText(t, g, writer, in)
	g.mu.Unlock()
	if late != "" {
		t.Fatalf("a held-up first prompt answered %q", late)
	}
	<-finished // the call got the lock and ended, too late to look anything up
	next := contextText(t, g, writer, in)
	for _, want := range []string{"Mandalore: synthetic check has recovered.", "Mandalore has a Creed"} {
		if !strings.Contains(next, want) {
			t.Errorf("the next prompt lacks %q:\n%s", want, next)
		}
	}
}

// Notices come first in the start block's 4,096 bytes: with a 4,096-byte
// budget and many scopes, every failing check stays, and the scopes list
// takes the room left.
func TestStartNoticesBeforeScopes(t *testing.T) {
	s, g := firstPromptServer(t, "notices-first")
	ctx := context.Background()
	for i := range 150 {
		args := rememberArgs(fmt.Sprintf("scope-request-%05d", i), fmt.Sprintf("Synthetic fact number %d.", i))
		args["record"].(map[string]any)["scope"] = map[string]any{"kind": "project", "id": fmt.Sprintf("synthetic-project-%03d", i)}
		nameScope(t, g, fmt.Sprintf("scope-label-%05d", i), fmt.Sprintf("synthetic-project-%03d", i))
		if r := textOf(g.call(ctx, writer, "memory_save", mustJSON(t, args))); !strings.Contains(r, `"ok":true`) {
			t.Fatalf("save %d: %s", i, r)
		}
	}
	for i := range 6 {
		s.upkeep.SetHealth(ctx, serverdb.HealthScopeServer, fmt.Sprintf("synthetic check %d", i), serverdb.HealthFail, "synthetic failure with a longer message", s.now().UnixNano())
	}
	text := contextText(t, g, writer, map[string]any{"event": "session-start", "shape": "text", "budget_bytes": 4096})
	if len(text) > contextStartMaxBytes || strings.Count(text, "failing since") != 7 || !strings.Contains(text, "Mandalore has a Creed") || !strings.Contains(text, "Scopes:") {
		t.Fatalf("%d bytes:\n%s", len(text), text)
	}
	// A start that fits is as before: the notices after the header, then
	// the scopes list as the budget allows.
	withVersion := map[string]any{"event": "session-start", "shape": "text", "creed_version": creed.Version}
	small := contextText(t, g, writer, withVersion)
	base, err := memoryContext(g.memory, ContextInput{Event: "start"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	notices, _ := g.startNotices(ctx, writer, ContextInput{CreedVersion: new(creed.Version)})
	if want := withNotices(base.text, notices); small != want {
		t.Fatalf("a start that fits changed:\n%s\nwant:\n%s", small, want)
	}
}

// Past the cap, health lines give way: the Creed line stays, the cut
// lines become one pointer with their count, and a recovered line the cap
// left out isn't spent.
func TestStartNoticesOverflow(t *testing.T) {
	s, g := firstPromptServer(t, "overflow")
	ctx := context.Background()
	// Told of a failure that then recovers: its recovered line is due.
	s.upkeep.SetHealth(ctx, serverdb.HealthScopeServer, "recovering check", serverdb.HealthFail, "synthetic", s.now().UnixNano())
	contextText(t, g, writer, map[string]any{"event": "session-start", "creed_version": creed.Version})
	s.upkeep.SetHealth(ctx, serverdb.HealthScopeServer, "recovering check", serverdb.HealthOK, "clean", s.now().UnixNano())
	long := strings.Repeat("x", 200)
	for i := range 40 {
		s.upkeep.SetHealth(ctx, serverdb.HealthScopeServer, fmt.Sprintf("synthetic check %02d", i), serverdb.HealthFail, long, s.now().UnixNano())
	}
	text := contextText(t, g, writer, map[string]any{"event": "session-start", "shape": "text"})
	kept := strings.Count(text, "failing since")
	cut := 41 - kept // 40 planted, and the fixture's own
	want := fmt.Sprintf("Mandalore: %d more health notices didn't fit; signet_status has details.", cut+1)
	if len(text) > contextStartMaxBytes || kept == 0 || cut == 0 || !strings.Contains(text, want) || !strings.Contains(text, "Mandalore has a Creed") || strings.Contains(text, "recovered") {
		t.Fatalf("%d bytes, %d failing lines kept:\n%s", len(text), kept, text)
	}
	key := installationKey(writer) + "\x00" + g.config.Slug + "\x00" + serverdb.HealthScopeServer + "\x00recovering check"
	s.observations.mu.Lock()
	unspent := s.observations.unhealthy[key]
	s.observations.mu.Unlock()
	if !unspent {
		t.Fatal("a recovered line the cap left out was spent")
	}
}

// The cap's cut order: the warnings line, then recovered lines, then
// failing checks from the last; other lines always stay, and the pointer's
// room is reserved.
func TestFitNoticesOrder(t *testing.T) {
	line := func(text string, rank int) notice { return notice{text: text, health: true, rank: rank} }
	all := []notice{
		line(strings.Repeat("f", 100), rankFailing), line(strings.Repeat("g", 100), rankFailing),
		line(strings.Repeat("r", 100), rankRecovered), line(strings.Repeat("w", 100), rankWarnings),
		{text: strings.Repeat("c", 100)},
	}
	texts := func(ns []notice) string {
		var out []string
		for _, n := range ns {
			out = append(out, n.text[:1])
		}
		return strings.Join(out, "")
	}
	for _, tc := range []struct {
		room int
		want string
	}{
		{noticeBytes(all), "fgrwc"},
		{noticeBytes(all) - 1, "fgrMc"},
		{noticeBytes(all) - 101, "fgMc"},
		{noticeBytes(all) - 202, "fMc"},
		{0, "Mc"},
	} {
		got := fitNotices(all, tc.room)
		if g := texts(got); g != tc.want {
			t.Errorf("room %d: %s, want %s", tc.room, g, tc.want)
		}
		if tc.room > 0 && noticeBytes(got) > tc.room {
			t.Errorf("room %d: %d bytes", tc.room, noticeBytes(got))
		}
	}
}

// On a signet that can't be read, a first prompt answers as a direct start
// does, and the next prompt tries again.
// (TestGraphFaultReachesTheNextSessionStart makes the signet unreadable.)

// The session table is bounded: many session IDs leave at most
// contextSessionsMax, the least recently used goes first, and its next
// prompt gets the block again, whichever installation sent the flood.
func TestSessionTrackingBound(t *testing.T) {
	_, g := firstPromptServer(t, "bound")
	victim := Client{ID: "b1", Kind: "claude.ai", Scope: ScopeReadWrite}
	in := func(session string) map[string]any {
		return map[string]any{"event": "prompt", "prompt": "ok thanks", "session": session, "shape": "text"}
	}
	if !strings.Contains(contextText(t, g, victim, in("victim-session-0001")), failingLine) {
		t.Fatal("the victim's first prompt had no block")
	}
	// Another installation floods the table with fresh session IDs.
	for i := range contextSessionsMax {
		contextText(t, g, writer, in(fmt.Sprintf("flood-session-%05d", i)))
	}
	if !strings.Contains(contextText(t, g, victim, in("victim-session-0001")), failingLine) {
		t.Fatal("the evicted session's next prompt had no block")
	}
	if text := contextText(t, g, writer, in(fmt.Sprintf("flood-session-%05d", contextSessionsMax-1))); text != "" {
		t.Fatalf("a recent session got a second block: %q", text)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for i := range 5000 {
		g.contexts.session(writer, fmt.Sprintf("many-session-%05d", i))
	}
	if n := len(g.contexts.sessions); n != contextSessionsMax {
		t.Fatalf("%d sessions kept", n)
	}
}

// Old duty sightings are pruned with the observations.
func TestPruneDuties(t *testing.T) {
	s, _ := firstPromptServer(t, "prune")
	ctx := context.Background()
	now := s.now()
	s.observations.sawDuty("old", "a", "prompt", false, now.AddDate(0, 0, -observationDays-1))
	s.observations.sawDuty("new", "a", "prompt", false, now)
	if err := s.observations.flush(ctx, s.state); err != nil {
		t.Fatal(err)
	}
	if err := s.observations.pruneDuties(ctx, s.state, now.AddDate(0, 0, -observationDays).UnixNano()); err != nil {
		t.Fatal(err)
	}
	for who, want := range map[string]int{"old": 0, "new": 1} {
		seen, err := s.observations.dutiesSeen(ctx, s.state, who, "a")
		if err != nil || len(seen) != want {
			t.Errorf("%s: %v %v", who, seen, err)
		}
	}
}

// The block takes the default budget whatever the prompt's, and the
// prompt's lines keep theirs: a first prompt's answer is a default session
// start's text followed by what the same prompt gets in a started session.
func TestFirstPromptBudgetsStaySeparate(t *testing.T) {
	_, g := firstPromptServer(t, "budgets")
	ctx := context.Background()
	// Records in several scopes, so the scopes list outgrows a small budget.
	for i := range 6 {
		args := rememberArgs(fmt.Sprintf("budget-request-%05d", i),
			fmt.Sprintf("The zebrafinch build cache number %d rotates on Tuesdays and keeps a long synthetic explanation of why that is.", i))
		args["record"].(map[string]any)["scope"] = map[string]any{"kind": "project", "id": fmt.Sprintf("synthetic-project-with-a-long-name-%02d", i)}
		nameScope(t, g, fmt.Sprintf("budget-label-%05d", i), fmt.Sprintf("synthetic-project-with-a-long-name-%02d", i))
		if r := textOf(g.call(ctx, writer, "memory_save", mustJSON(t, args))); !strings.Contains(r, `"ok":true`) {
			t.Fatalf("save %d: %s", i, r)
		}
	}
	prompt := "When does the zebrafinch cache rotate?"
	for _, budget := range []int{contextMinBytes, contextMaxBytes} {
		in := func(session string) map[string]any {
			return map[string]any{"event": "prompt", "prompt": prompt, "session": session, "shape": "text", "budget_bytes": budget, "creed_version": creed.Version}
		}
		first := fmt.Sprintf("first-%d", budget)
		got := contextText(t, g, writer, in(first))
		started := fmt.Sprintf("started-%d", budget)
		start := contextText(t, g, writer, map[string]any{"event": "session-start", "session": started, "shape": "text", "creed_version": creed.Version})
		rest := contextText(t, g, writer, in(started))
		if want := joinContext(start, rest); got != want || !strings.Contains(rest, "zebrafinch") {
			t.Fatalf("budget %d:\n%s\nwant:\n%s", budget, got, want)
		}
	}
}

// When only the prompt's own lookup finds the signet unreadable (here, the
// adopted items' search), the first prompt still answers as a direct start
// does, with no store error, and the next prompt tries again.
func TestFirstPromptUnreadablePromptPart(t *testing.T) {
	_, g := firstPromptServer(t, "unreadable-prompt")
	ctx := context.Background()
	textOf(g.call(ctx, writer, "memory_save", mustJSON(t, rememberArgs("unreadable-request-01", "The zebrafinch build cache rotates on Tuesdays."))))
	if _, err := signetStore(t, g).DB().Writer().Exec("ALTER TABLE adoption_sources RENAME TO adoption_sources_gone"); err != nil {
		t.Fatal(err)
	}
	in := map[string]any{"event": "prompt", "prompt": "When does the zebrafinch cache rotate?", "session": "unreadable-part-0001", "shape": "text"}
	for i := range 2 {
		raw, _ := json.Marshal(in)
		text := textOf(g.call(ctx, writer, "memory_context", raw))
		if !strings.Contains(text, unreadableLine) || !strings.Contains(text, failingLine) || strings.Contains(text, "adoption_sources") || strings.Contains(text, "zebrafinch") {
			t.Fatalf("prompt %d:\n%s", i+1, text)
		}
	}
}

// A first prompt whose health checks couldn't be read delivers the block
// without them and doesn't count as the session's start: the next prompt
// gets the block again, with the failing check.
func TestFirstPromptWithoutHealthTriesAgain(t *testing.T) {
	s, g := firstPromptServer(t, "no-health")
	if _, err := s.upkeep.DB.Writer.Exec("ALTER TABLE health RENAME TO health_gone"); err != nil {
		t.Fatal(err)
	}
	in := map[string]any{"event": "prompt", "prompt": "ok thanks", "session": "no-health-0001", "shape": "text"}
	if text := contextText(t, g, writer, in); strings.Contains(text, failingLine) {
		t.Fatalf("health lines without health: %s", text)
	}
	if _, err := s.upkeep.DB.Writer.Exec("ALTER TABLE health_gone RENAME TO health"); err != nil {
		t.Fatal(err)
	}
	if text := contextText(t, g, writer, in); !strings.Contains(text, failingLine) {
		t.Fatalf("the next prompt: %q", text)
	}
}

// onceLive is a context whose first Err is nil and every later one
// Canceled: a call cancelled after its lookup began.
type onceLive struct {
	context.Context
	calls atomic.Int32
}

func (c *onceLive) Err() error {
	if c.calls.Add(1) == 1 {
		return nil
	}
	return context.Canceled
}

// A call cancelled while its answer is worked out delivers nothing: the
// session isn't started and no session-start is recorded.
func TestCancelledFirstPromptDeliversNothing(t *testing.T) {
	s, g := firstPromptServer(t, "cancelled")
	c := Client{ID: "cancel-1", Kind: "claude.ai", Scope: ScopeReadWrite}
	raw := mustJSON(t, map[string]any{"event": "prompt", "prompt": "ok thanks", "session": "cancelled-0001", "shape": "text"})
	if r := g.call(&onceLive{Context: context.Background()}, c, "memory_context", raw); !strings.Contains(textOf(r), "operation.cancelled") {
		t.Fatalf("a cancelled call answered %s", textOf(r))
	}
	s.observations.mu.Lock()
	_, recorded := s.observations.duties[dutyKey{installationKey(c), g.config.Slug, "session-start"}]
	s.observations.mu.Unlock()
	if recorded {
		t.Fatal("a cancelled call recorded session-start")
	}
	if text := contextText(t, g, c, map[string]any{"event": "prompt", "prompt": "ok thanks", "session": "cancelled-0001", "shape": "text"}); !strings.Contains(text, failingLine) {
		t.Fatalf("the next prompt: %q", text)
	}
}

// duties_observed counts a last-seen time only within the 14-day window;
// duties_last_seen still shows an older one.
func TestDutiesObservedWindow(t *testing.T) {
	s, g := firstPromptServer(t, "window")
	c := Client{ID: "window-1", Kind: "claude.ai", Scope: ScopeReadWrite}
	s.observations.sawDuty(installationKey(c), g.config.Slug, "pre-compact", false, s.now().Add(-observeWindow-24*time.Hour))
	s.observations.sawDuty(installationKey(c), g.config.Slug, "cite", false, s.now())
	var env struct {
		Result SignetStatusResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(textOf(g.call(context.Background(), c, "signet_status", []byte(`{}`)))), &env); err != nil {
		t.Fatal(err)
	}
	fit := env.Result.Installation
	if _, ok := fit.DutiesLastSeen["pre-compact"]; !ok || slices.Contains(fit.DutiesObserved, "pre-compact") || !slices.Contains(fit.DutiesObserved, "cite") {
		t.Fatalf("observed %v, last seen %v", fit.DutiesObserved, fit.DutiesLastSeen)
	}
}

// nameScope names a project scope through bounty_save, as a writer does
// before its first write there (#389).
func nameScope(t *testing.T, g *signet, request, id string) {
	t.Helper()
	label := map[string]any{"request_id": request + "-name", "label": map[string]any{"scope": map[string]any{"kind": "project", "id": id}, "name": id,
		"description": "A synthetic bounty.", "reason": "Named in a synthetic test"}}
	if r := textOf(g.call(context.Background(), writer, "bounty_save", mustJSON(t, label))); !strings.Contains(r, `"ok":true`) {
		t.Fatalf("name %s: %s", id, r)
	}
}
