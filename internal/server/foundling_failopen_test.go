package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/foundlings"
	"github.com/acoz-labs/mandalore/internal/memory"
)

// recallWithoutNotes is memory_recall's JSON with foundling_notes removed.
func recallWithoutNotes(t *testing.T, v recallEnvelope) string {
	t.Helper()
	v.Result.FoundlingNotes = nil
	out, err := json.Marshal(v.Result)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// #276 acceptance 5: a canon reference with no snapshot and a legacy
// reference whose root is missing are skipped. memory_recall returns the
// primary items exactly, plus one note per reference; the hook returns its
// output without foundlings exactly; neither errors.
func TestUnavailableFoundlingsFailOpen(t *testing.T) {
	fs := newFoundlingServer(t)
	saved := canonTransport
	canonTransport = func(string) string { return fs.canon.Remote + ".missing" }
	t.Cleanup(func() { canonTransport = saved })
	fs.config.Signets[0].Legacy[fs.legacyID] = fs.legacyRoot + "-missing"
	_, url := startCanonServer(t, fs.config, time.Hour)
	reader := connect(t, url, "/mcp", readToken)
	primary, err := memory.OpenReadOnlyService(fs.primary.Root)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"Where is the garden hose coiled?", "Which paging tool does Kestrel use after hours?", "Where is the dinghy Wren moored?"} {
		got := recallTool(t, reader, map[string]any{"query": q})
		base, err := primary.Recall(q, nil, 5, 8192)
		if err != nil {
			t.Fatal(err)
		}
		want, _ := json.Marshal(base)
		if recallWithoutNotes(t, got) != string(want) {
			t.Fatalf("%q: memory_recall differs from the primary signet's beyond the notes:\n%s\n%s", q, recallWithoutNotes(t, got), want)
		}
		notes := strings.Join(got.Result.FoundlingNotes, "\n")
		if len(got.Result.FoundlingNotes) != 2 || !strings.Contains(notes, "Foundling Synthetic canon ("+fs.canonID+") was skipped: unavailable.") || !strings.Contains(notes, "Foundling Synthetic notes ("+fs.legacyID+") was skipped: unavailable.") {
			t.Fatalf("%q: notes %q", q, got.Result.FoundlingNotes)
		}
		if text := prompt(reader, t, q); text != contextFor(t, primary, "prompt", q) {
			t.Fatalf("%q: the hook differs from the primary signet's:\n%s", q, text)
		}
	}
}

// A stale canon reference still serves its last verified snapshot, labelled
// with its age.
func TestStaleCanonIsLabelledWithItsAge(t *testing.T) {
	fs := newFoundlingServer(t)
	_, url := startCanonServer(t, fs.config, time.Hour)
	reader := connect(t, url, "/mcp", readToken)
	ask := "Which paging tool does Kestrel use after hours?"
	eventually(t, 10*time.Second, "the refreshed canon answers", func() bool { return strings.Contains(prompt(reader, t, ask), "- Foundling (canon ") })
	moved := fs.canon.RemoteDir + ".offline"
	if err := os.Rename(fs.canon.RemoteDir, moved); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Rename(moved, fs.canon.RemoteDir); err != nil {
			t.Fatal(err)
		}
	})
	if refreshed, err := RefreshCanon(context.Background(), fs.config, ""); err != nil || refreshed[0].Canon[0].State != "stale" {
		t.Fatalf("refresh: %+v %v", refreshed, err)
	}
	if text := prompt(reader, t, ask); !strings.Contains(text, ", stale 0m]") {
		t.Fatalf("stale canon line lacks its age:\n%s", text)
	}
	got := recallTool(t, reader, map[string]any{"query": ask})
	for _, h := range got.Result.Current {
		if h.RecordID == fs.answer.RecordID && (h.Foundling.State != "stale" || h.Foundling.AgeSeconds == nil) {
			t.Fatalf("stale canon entry: %+v", h.Foundling)
		}
	}
}

// The 500 ms deadline cancels a stalled legacy walk, and the walk holds no
// signet lock: another call completes while it stalls.
func TestFoundlingDeadlineCancelsTheWalk(t *testing.T) {
	fs := newFoundlingServer(t)
	fs.config.Signets[0].FoundlingRecall = map[string]string{fs.canonID: RecallConsult}
	// More files, so a walk that kept going after the deadline would call
	// the hook again.
	for i := range 50 {
		if err := os.WriteFile(filepath.Join(fs.legacyRoot, fmt.Sprintf("note-%02d.md", i)), []byte("Synthetic note.\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	stalled := make(chan struct{}, 1)
	var calls atomic.Int64
	saved := foundlingWalkHook
	foundlingWalkHook = func(ctx context.Context) {
		if calls.Add(1) > 1 {
			return
		}
		stalled <- struct{}{}
		<-ctx.Done()
	}
	t.Cleanup(func() { foundlingWalkHook = saved })
	_, url := startCanonServer(t, fs.config, time.Hour)
	reader, other := connect(t, url, "/mcp", readToken), connect(t, url, "/mcp", writeToken)
	var wg sync.WaitGroup
	var took time.Duration
	var got recallEnvelope
	wg.Add(1)
	go func() {
		defer wg.Done()
		start := time.Now()
		got = recallTool(t, reader, map[string]any{"query": "Where is the dinghy Wren moored?"})
		took = time.Since(start)
	}()
	<-stalled
	start := time.Now()
	if r, text := call(t, other, "memory_scopes", map[string]any{}); r.IsError {
		t.Fatal(text)
	}
	if beside := time.Since(start); beside >= foundlings.RecallDeadline/2 {
		t.Fatalf("another call waited %s on the stalled walk", beside)
	}
	wg.Wait()
	if took < foundlings.RecallDeadline || took > foundlings.RecallDeadline+time.Second {
		t.Fatalf("the stalled recall took %s", took)
	}
	if calls.Load() != 1 {
		t.Fatalf("the walk read %d more files after its deadline", calls.Load()-1)
	}
	if len(got.Result.FoundlingExcerpts) != 0 || len(got.Result.FoundlingNotes) != 1 || !strings.HasSuffix(got.Result.FoundlingNotes[0], "was skipped: timed out.") {
		t.Fatalf("the stalled reference was not skipped: %+v", got.Result)
	}
}

// A canon record promoted into the primary signet shows once, as the
// primary record.
func TestPromotedCanonShowsOnce(t *testing.T) {
	fs := newFoundlingServer(t)
	_, url := startCanonServer(t, fs.config, time.Hour)
	writer := connect(t, url, "/mcp", writeToken)
	ask := "Which paging tool does Kestrel use after hours?"
	eventually(t, 10*time.Second, "the refreshed canon answers", func() bool { return strings.Contains(prompt(writer, t, ask), "- Foundling (canon ") })
	_, text := call(t, writer, "foundling_canon_heads", map[string]any{"foundling_id": fs.canonID, "record_id": fs.answer.RecordID})
	var heads struct {
		OK     bool                 `json:"ok"`
		Result api.CanonHeadsResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(text), &heads); err != nil || !heads.OK || len(heads.Result.Heads) != 1 {
		t.Fatal(text, err)
	}
	h := heads.Result.Heads[0]
	_, text = call(t, writer, "foundling_canon_promote", map[string]any{"foundling_id": fs.canonID, "registration_revision_id": heads.Result.Reference.RegistrationID, "record_id": fs.answer.RecordID, "revision_id": h.Revision.ID, "content_sha256": h.ContentSHA256,
		"write": map[string]any{"kind": "decision", "summary": "Kestrel paging tool", "body": "Kestrel pages through Heronbell after hours.", "basis": "import", "reason": "Adopt the team's paging tool"}})
	if !strings.Contains(text, `"ok":true`) {
		t.Fatal(text)
	}
	text = prompt(writer, t, ask)
	if strings.Contains(text, "- Foundling (canon ") || !strings.Contains(text, "Kestrel pages through Heronbell after hours. [decision") {
		t.Fatalf("the promoted record should show once, as the primary's:\n%s", text)
	}
}

// qualify drops a canon revision the primary signet holds as a promotion,
// and keeps a newer revision of the same record.
func TestQualifyDropsOnlyThePromotedRevision(t *testing.T) {
	canon := []foundlings.CanonSource{{Receipt: foundlings.CanonReceipt{FoundlingID: "foundling-c"}}}
	old := canonCandidate{revision: memory.Revision{ID: "revision-a", RecordID: "record-x"}, rel: 2}
	newer := canonCandidate{revision: memory.Revision{ID: "revision-b", RecordID: "record-x"}, rel: 2}
	promoted := map[string]bool{"foundling-c\x00memory/records/record-x/revision-a.json": true}
	got := qualify([]canonCandidate{old, newer}, 1, nil, canon, promoted, nil)
	if len(got) != 1 || got[0].revision.ID != "revision-b" {
		t.Fatalf("%+v", got)
	}
}

// Within a session, a foundling item is injected once, as a primary
// record is.
func TestFoundlingInjectedOncePerSession(t *testing.T) {
	canon := []memory.Write{{Kind: "decision", Summary: "Kestrel paging tool", Body: "Kestrel pages through Heronbell after hours."}}
	notes := map[string]string{"sailing.md": "The dinghy Wren is moored at pontoon C. Keys are kept in the blue lockbox.\n"}
	fx := newRuleFixture(t, nil, canon, notes)
	sessions := contextSessions{now: time.Now}
	session := sessions.session(Client{ID: "c1"}, "session-one")
	for _, q := range []string{"Which paging tool does Kestrel use?", "Where is the dinghy Wren moored?"} {
		in := ContextInput{Event: "prompt", Prompt: q}
		for i := range 2 {
			r, err := memoryContextWith(fx.m, in, session, fx.prepared(t, "memory_context", in))
			if err != nil {
				t.Fatal(err)
			}
			session.delivered(r)
			if has := strings.Contains(r.text, "- Foundling "); has != (i == 0) {
				t.Fatalf("%q call %d:\n%s", q, i+1, r.text)
			}
		}
	}
}

// Many scopes: the scopes list, which grows to fill the budget, may shorten
// to a prefix for a canon line, with no session and on a session's first
// prompt; a later prompt lists the scopes the first left out.
func TestFoundlingContextWithManyScopes(t *testing.T) {
	primary := []memory.Write{{Kind: "fact", Scope: &memory.Scope{Kind: "project", ID: "kestrel"}, Summary: "Kestrel pager rotation", Body: "The pager rotation changes hands on Mondays."}}
	for i := range 40 {
		primary = append(primary, memory.Write{Kind: "fact", Scope: &memory.Scope{Kind: "project", ID: fmt.Sprintf("scope-%02d", i)}, Summary: fmt.Sprintf("Project note %d", i), Body: "Synthetic project note."})
	}
	canon := []memory.Write{{Kind: "decision", Summary: "Kestrel paging tool for the pager rotation", Body: "Heronbell is the paging tool that runs the Kestrel pager rotation."}}
	fx := newRuleFixture(t, primary, canon, nil)
	q := "Which paging tool runs the Kestrel pager rotation?"
	f := fx.prepared(t, "memory_context", ContextInput{Event: "prompt", Prompt: q})
	rc := newRuleCase(t, fx.m, q, f)
	shown, shortened := 0, 0
	for budget := contextMinBytes; budget <= contextMaxBytes; budget++ {
		base, with := rc.at(budget)
		checkRule(t, "many scopes", budget, base, with, rc.primaryRel, rc.canonRel, rc.unscored, rc.full)
		if strings.Contains(with, "- Foundling (canon ") {
			shown++
			shortened += b2i(len(scopeEntries(with)) < len(scopeEntries(base)))
		}
		// A session's first prompt gets the same output as no session.
		session := (&contextSessions{now: time.Now}).session(Client{ID: "c1"}, "s")
		in := ContextInput{Event: "prompt", Prompt: q, BudgetBytes: &budget}
		r, err := memoryContextWith(fx.m, in, session, f)
		if err != nil || r.text != with {
			t.Fatalf("budget %d: a session's first prompt differs: %v\n%s\n%s", budget, err, r.text, with)
		}
		if strings.Contains(with, "- Foundling (canon ") && scopeEntries(with) == nil {
			session.delivered(r)
			next, _ := memoryContextWith(fx.m, ContextInput{Event: "prompt", Prompt: "Where is project note 7?", BudgetBytes: &budget}, session, foundlings.Prepared{})
			if next.text != "" && !strings.Contains(next.text, "Scopes:") {
				t.Fatalf("budget %d: the next prompt doesn't list the scopes the first left out:\n%s", budget, next.text)
			}
		}
	}
	if shown == 0 || shortened == 0 {
		t.Fatalf("canon line shown at %d budgets, scopes shortened at %d", shown, shortened)
	}
}

// More strong canon matches than the hook's recall limit of 10: every base
// item still has a shared relevance, and the rule holds at every budget.
func TestFoundlingMoreCanonMatchesThanTheLimit(t *testing.T) {
	project := &memory.Scope{Kind: "project", ID: "kestrel"}
	primary := []memory.Write{
		{Kind: "fact", Scope: project, Summary: "Kestrel standup", Body: "Weekdays at nine."},
		{Kind: "fact", Scope: project, Summary: "Kestrel standup room", Body: "The standup meets in the small room."},
		{Kind: "fact", Scope: project, Summary: "Kestrel standup notes", Body: "Standup notes go in the team channel."},
	}
	var canon []memory.Write
	for i := range 14 {
		canon = append(canon, memory.Write{Kind: "decision", Scope: project, Summary: fmt.Sprintf("Kestrel standup rule %d", i), Body: "The Kestrel standup runs at nine on weekdays, cameras optional, notes in the channel."})
	}
	fx := newRuleFixture(t, primary, canon, nil)
	q := "When and where is the Kestrel standup on weekdays?"
	rc := newRuleCase(t, fx.m, q, fx.prepared(t, "memory_context", ContextInput{Event: "prompt", Prompt: q}))
	if len(rc.with.candidates) < 14 {
		t.Fatalf("%d canon candidates", len(rc.with.candidates))
	}
	base := rc.without.pack(contextMaxBytes).text
	for _, l := range strings.Split(base, "\n") {
		if strings.HasPrefix(l, "- ") {
			if _, ok := rc.primaryRel[lineRecord(l)]; !ok {
				t.Fatalf("base item without a shared relevance: %s", l)
			}
		}
	}
	for budget := contextMinBytes; budget <= contextMaxBytes; budget++ {
		base, with := rc.at(budget)
		checkRule(t, "many canon matches", budget, base, with, rc.primaryRel, rc.canonRel, rc.unscored, rc.full)
	}
}

// A skipped reference is logged, at most once per skipLogEvery for each
// reference and reason (code review round 1, medium 2).
func TestSkippedReferencesAreLogged(t *testing.T) {
	var buf strings.Builder
	s := &signet{config: SignetConfig{Slug: "a"}, log: log.New(&buf, "", 0)}
	for range 3 {
		s.logSkip(foundlings.Skip{FoundlingID: "foundling-notes", Name: "Notes", Reason: "timed out"})
	}
	s.logSkip(foundlings.Skip{FoundlingID: "foundling-notes", Name: "Notes", Reason: "unavailable"})
	want := "signet a: foundling foundling-notes skipped in recall: timed out\nsignet a: foundling foundling-notes skipped in recall: unavailable\n"
	if buf.String() != want {
		t.Fatalf("%q", buf.String())
	}
	s.skipLogged["foundling-notes\x00timed out"] = time.Now().Add(-skipLogEvery)
	s.logSkip(foundlings.Skip{FoundlingID: "foundling-notes", Name: "Notes", Reason: "timed out"})
	if strings.Count(buf.String(), "timed out") != 2 {
		t.Fatalf("not logged again after skipLogEvery: %q", buf.String())
	}
}
