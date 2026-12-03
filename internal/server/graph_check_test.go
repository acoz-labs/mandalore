package server

import (
	"context"
	"database/sql"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// A save validates only its own record (#301), so a graph fault elsewhere
// is found by the whole-graph check that runs at every server start, and
// reaches the next session start even though that start's own read fails.
// The order is the real one: inject while stopped, start, the start-time
// check, then a session.
func TestGraphFaultReachesTheNextSessionStart(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "graph-fault")
	c := testConfig(t, sig)

	// A first run saves two records and checks clean.
	first, err := newServer(c, io.Discard, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	first.Start(ctx)
	h := httptest.NewServer(first.Handler())
	session := connect(t, h, "/mcp", writeToken)
	a := okResult(t, session, "memory_save", saveArgs("fault-request-000001", "Synthetic first decision"))
	b := okResult(t, session, "memory_save", saveArgs("fault-request-000002", "Synthetic second decision"))
	upkeepSettled(t, first)
	if row := healthRow(t, first, "a", taskDatabaseCheck); row.State != serverdb.HealthOK {
		t.Fatalf("the clean signet's check: %+v", row)
	}
	h.Close()
	stop()
	first.wait()
	first.Close()

	// While stopped: a revision whose parent is in another record. The
	// foreign keys hold, so only graph validation sees it.
	revA, revB := savedRevision(t, a), savedRevision(t, b)
	raw, err := sql.Open("sqlite", "file:"+sig.Database+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO revisions (revision_id, record_id, summary, body, sensitivity, volatility, basis, confidence, effective_from, last_verified_at, change_reason, extensions, origin_schema, write_id)
			SELECT 'rev-crossparent', record_id, 'Synthetic fault', body, sensitivity, volatility, basis, confidence, effective_from, last_verified_at, change_reason, extensions, origin_schema, write_id FROM revisions WHERE revision_id = '` + revA + `'`,
		`INSERT INTO revision_sources (revision_id, source_ref) SELECT 'rev-crossparent', source_ref FROM revision_sources WHERE revision_id = '` + revA + `'`,
		`INSERT INTO revision_visibility_refs (revision_id, event_id) SELECT 'rev-crossparent', event_id FROM revision_visibility_refs WHERE revision_id = '` + revA + `'`,
		`INSERT INTO revision_parents (revision_id, parent_id) VALUES ('rev-crossparent', '` + revB + `')`,
	} {
		if _, err := raw.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	raw.Close()

	// The restart checks the graph at once, without waiting a day.
	s, h2, _ := startServer(t, c)
	eventually(t, 30*time.Second, "the start-time database check", func() bool {
		return healthRow(t, s, "a", taskDatabaseCheck).State == serverdb.HealthFail
	})
	row := healthRow(t, s, "a", taskDatabaseCheck)
	if !strings.Contains(row.Message, "graph validation failures: 1") || strings.Contains(row.Message, "Synthetic") {
		t.Fatalf("the failing check's message: %q", row.Message)
	}
	session = connect(t, h2, "/mcp", writeToken)
	_, start := call(t, session, "memory_context", map[string]any{"event": "session-start", "shape": "text"})
	for _, want := range []string{"Mandalore: database check failing since", "graph validation failures: 1", unreadableLine} {
		if !strings.Contains(start, want) {
			t.Errorf("the session start lacks %q:\n%s", want, start)
		}
	}
	if strings.Contains(start, "Synthetic") || strings.Contains(start, "rev-crossparent") {
		t.Errorf("the session start shows signet content:\n%s", start)
	}
	// A prompt-only session hears the same on its first prompt, and again
	// on the next: nothing counts as its session start (#368).
	for i := range 2 {
		_, prompt := call(t, session, "memory_context", map[string]any{"event": "prompt", "prompt": "Synthetic first decision?", "session": "unreadable-session-0001", "shape": "text"})
		if !strings.Contains(prompt, unreadableLine) || !strings.Contains(prompt, "Mandalore: database check failing since") || strings.Contains(prompt, "Synthetic") {
			t.Errorf("prompt %d on an unreadable signet:\n%s", i+1, prompt)
		}
	}
	// Invalid input is still an error, not the fallback.
	if _, text := call(t, session, "memory_context", map[string]any{"event": "session-start", "shape": "text", "budget_bytes": 1}); !strings.Contains(text, "input.invalid") {
		t.Errorf("a bad budget at start: %s", text)
	}
	status := okResult(t, session, "signet_status", map[string]any{})
	if !strings.Contains(asJSON(status), `"database check"`) || status["overall"] != string(serverdb.HealthFail) {
		t.Errorf("signet_status doesn't show the failing check: %v", asJSON(status))
	}
	// A save into a valid record still succeeds.
	okResult(t, session, "memory_save", saveArgs("fault-request-000003", "Synthetic third decision"))
}

func healthRow(t *testing.T, s *Server, scope, check string) serverdb.HealthRow {
	t.Helper()
	rows, err := s.upkeep.Health(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Scope == scope && r.Check == check {
			return r
		}
	}
	return serverdb.HealthRow{}
}

// savedRevision is a memory_save result's revision ID.
func savedRevision(t *testing.T, result map[string]any) string {
	t.Helper()
	for _, key := range []string{"revision_id", "id"} {
		if id, ok := result[key].(string); ok && id != "" {
			return id
		}
	}
	t.Fatalf("no revision ID in %v", asJSON(result))
	return ""
}
