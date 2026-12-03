package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/creed"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// A lookup that finds the store unreadable, other than a session start or a
// session's first prompt, refuses with a generic reason; the store's error
// goes only to the server log (#371). The cases break different reads: a
// prompt's own recall (a prompt without a session, so no session start has
// filled the graph cache), what a started session's prompt reads after it,
// and pre-compact's scopes.
func TestContextStoreErrorStaysInTheLog(t *testing.T) {
	for _, c := range []struct {
		name, table, event, session string
	}{
		{"recall", "records", "prompt", ""},
		{"started-search", "search_fts", "prompt", "store-error-0001"},
		{"started-adopted", "adoption_sources", "prompt", "store-error-0002"},
		{"pre-compact", "records", "pre-compact", "store-error-0003"},
	} {
		t.Run(c.name, func(t *testing.T) {
			g, logs := contextStoreServer(t)
			ctx := context.Background()
			if c.event == "prompt" && c.session != "" {
				contextText(t, g, writer, map[string]any{"event": "session-start", "session": c.session, "shape": "text", "creed_version": creed.Version})
			}
			if _, err := signetStore(t, g).DB().Writer().Exec("ALTER TABLE " + c.table + " RENAME TO " + c.table + "_gone"); err != nil {
				t.Fatal(err)
			}
			in := map[string]any{"event": c.event, "prompt": "When does the zebrafinch cache rotate?", "shape": "text"}
			if c.session != "" {
				in["session"] = c.session
			}
			raw, _ := json.Marshal(in)
			r := g.call(ctx, writer, "memory_context", raw)
			text := textOf(r)
			if !r.IsError || !strings.Contains(text, `"code":"store.unavailable"`) || !strings.Contains(text, `"retryable":true,"write_may_have_occurred":false`) || !strings.Contains(text, contextStoreReason) {
				t.Fatalf("want the generic refusal: %s", text)
			}
			for _, leak := range []string{c.table, "no such", "SQL", "sqlite"} {
				if strings.Contains(text, leak) {
					t.Fatalf("store error %q reached the client: %s", leak, text)
				}
			}
			// The detail is logged before the call returns.
			if log := logs.String(); !strings.Contains(log, "memory_context "+g.config.Slug+": ") || !strings.Contains(log, c.table) {
				t.Fatalf("store error not logged:\n%s", log)
			}
		})
	}
}

// A recall refused for its input stays input.invalid, not an unreadable
// signet: a 2048-byte prompt whose letters grow when lowercased (Ⱥ is 2
// bytes, ⱥ 3) gives recall a query past its limit (#371 attacker review).
func TestContextRecallInputErrorIsNotAStoreError(t *testing.T) {
	g, logs := contextStoreServer(t)
	prompt := strings.Repeat("Ⱥ", 1024)
	for _, session := range []string{"", "input-error-0001"} {
		in := map[string]any{"event": "prompt", "prompt": prompt, "shape": "text"}
		if session != "" {
			in["session"] = session
		}
		raw, _ := json.Marshal(in)
		text := textOf(g.call(context.Background(), writer, "memory_context", raw))
		if !strings.Contains(text, `"code":"input.invalid"`) || strings.Contains(text, unreadableLine) {
			t.Fatalf("session %q: %s", session, text)
		}
	}
	if strings.Contains(logs.String(), "memory_context") {
		t.Fatalf("an input error was logged as a store error:\n%s", logs.String())
	}
}

// contextStoreServer starts a server whose signet holds one record.
func contextStoreServer(t *testing.T) (*signet, *syncBuffer) {
	t.Helper()
	sig := testfixture.NewServerSignet(t, "store-error")
	s, _, logs := startServer(t, testConfig(t, sig))
	upkeepSettled(t, s)
	g := s.signets["/mcp"]
	textOf(g.call(context.Background(), writer, "memory_save", mustJSON(t, rememberArgs("store-error-request-01", "The zebrafinch build cache rotates on Tuesdays."))))
	return g, logs
}
