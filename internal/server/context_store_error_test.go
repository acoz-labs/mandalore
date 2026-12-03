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
// goes only to the server log (#371). Each table breaks a different read: a
// started session's prompt recall, the adopted items' search that follows a
// hit, and pre-compact's scopes (before a session start fills the graph
// cache they read).
func TestContextStoreErrorStaysInTheLog(t *testing.T) {
	for _, c := range []struct{ table, event string }{{"search_fts", "prompt"}, {"adoption_sources", "prompt"}, {"records", "pre-compact"}} {
		table := c.table
		t.Run(table, func(t *testing.T) {
			sig := testfixture.NewServerSignet(t, "store-error")
			s, _, logs := startServer(t, testConfig(t, sig))
			upkeepSettled(t, s)
			g := s.signets["/mcp"]
			ctx := context.Background()
			textOf(g.call(ctx, writer, "memory_save", mustJSON(t, rememberArgs("store-error-request-01", "The zebrafinch build cache rotates on Tuesdays."))))
			session := "store-error-0001"
			if c.event == "prompt" {
				contextText(t, g, writer, map[string]any{"event": "session-start", "session": session, "shape": "text", "creed_version": creed.Version})
			}
			gone := table + "_gone"
			if _, err := signetStore(t, g).DB().Writer().Exec("ALTER TABLE " + table + " RENAME TO " + gone); err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(map[string]any{"event": c.event, "prompt": "When does the zebrafinch cache rotate?", "session": session, "shape": "text"})
			r := g.call(ctx, writer, "memory_context", raw)
			text := textOf(r)
			if !r.IsError || !strings.Contains(text, `"code":"store.unavailable"`) || !strings.Contains(text, `"retryable":true,"write_may_have_occurred":false`) || !strings.Contains(text, contextStoreReason) {
				t.Fatalf("want the generic refusal: %s", text)
			}
			for _, leak := range []string{table, "no such", "SQL", "sqlite"} {
				if strings.Contains(text, leak) {
					t.Fatalf("store error %q reached the client: %s", leak, text)
				}
			}
			// The detail is logged before the call returns.
			if log := logs.String(); !strings.Contains(log, "memory_context "+g.config.Slug+": ") || !strings.Contains(log, table) {
				t.Fatalf("store error not logged:\n%s", log)
			}
		})
	}
}
