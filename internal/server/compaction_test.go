package server

import (
	"context"
	"encoding/json"
	"maps"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/creed"
)

const (
	compactionPrompt = "When does the zebrafinch cache rotate?"
	compactionClaim  = "rotates on Tuesdays"
)

// givenRecord reports whether the prompt gives c's session the record.
func givenRecord(t *testing.T, g *signet, c Client, session string) bool {
	t.Helper()
	text := contextText(t, g, c, map[string]any{"event": "prompt", "prompt": compactionPrompt, "session": session, "shape": "text"})
	return strings.Contains(text, compactionClaim)
}

// A compaction drops what the session was given from the model's context,
// so after a pre-compact event its records can be given again, once until
// the next one (#474).
func TestPreCompactLetsRecordsBeGivenAgain(t *testing.T) {
	g, _ := contextStoreServer(t)
	for round := range 3 {
		if !givenRecord(t, g, writer, "compacted-0001") {
			t.Fatalf("after %d compactions the prompt lacks the record", round)
		}
		if givenRecord(t, g, writer, "compacted-0001") {
			t.Fatalf("after %d compactions the record was given twice", round)
		}
		contextText(t, g, writer, map[string]any{"event": "pre-compact", "session": "compacted-0001"})
	}
}

// Only the compacted session forgets: not another session, nor the same
// session ID under another client, installation or scope. A pre-compact
// without a usable session ID, and a session start, clear nothing.
func TestPreCompactClearsOnlyItsSession(t *testing.T) {
	g, _ := contextStoreServer(t)
	compacted := Client{ID: "c1", Installation: "inst-0000000000000001", Scope: ScopeReadWrite}
	client, installation, scope := compacted, compacted, compacted
	client.ID, installation.Installation, scope.Scope = "c2", "inst-0000000000000002", ScopeRead
	others := []struct {
		name, session string
		client        Client
	}{
		{"another session", "shared-0002", compacted},
		{"another client", "shared-0001", client},
		{"another installation", "shared-0001", installation},
		{"another scope", "shared-0001", scope},
	}
	for _, o := range others {
		if !givenRecord(t, g, o.client, o.session) {
			t.Fatalf("%s: the first prompt lacks the record", o.name)
		}
	}
	if !givenRecord(t, g, compacted, "shared-0001") {
		t.Fatal("the first prompt lacks the record")
	}
	contextText(t, g, compacted, map[string]any{"event": "pre-compact"})
	contextText(t, g, compacted, map[string]any{"event": "pre-compact", "session": strings.Repeat("s", contextSessionBytes+1)})
	contextText(t, g, compacted, map[string]any{"event": "session-start", "session": "shared-0001"})
	if givenRecord(t, g, compacted, "shared-0001") {
		t.Fatal("given again without a pre-compact of its own")
	}
	contextText(t, g, compacted, map[string]any{"event": "pre-compact", "session": "shared-0001"})
	for _, o := range others {
		if givenRecord(t, g, o.client, o.session) {
			t.Errorf("%s: given again after a compaction that wasn't its own", o.name)
		}
	}
	if !givenRecord(t, g, compacted, "shared-0001") {
		t.Error("the compacted session isn't given the record again")
	}
}

// The harness compacts even when its pre-compact call is cancelled, on
// arrival or midway, or refused, so the session forgets then too.
func TestFailedPreCompactStillClears(t *testing.T) {
	g, _ := contextStoreServer(t)
	raw := mustJSON(t, map[string]any{"event": "pre-compact", "session": "failed-0001"})
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	rename := func(from, to string) {
		t.Helper()
		if _, err := signetStore(t, g).DB().Writer().Exec("ALTER TABLE " + from + " RENAME TO " + to); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name, code string
		ctx        context.Context
	}{
		{"cancelled on arrival", "operation.cancelled", cancelled},
		{"cancelled midway", "operation.cancelled", &onceLive{Context: context.Background()}},
		{"refused", "store.unavailable", context.Background()},
	} {
		t.Run(c.name, func(t *testing.T) {
			if !givenRecord(t, g, writer, "failed-0001") {
				t.Fatal("the prompt before it lacks the record")
			}
			if c.name == "refused" {
				// The cached graph's freshness check reads this table, so the
				// scopes can't be answered from memory.
				rename("writes", "writes_gone")
			}
			text := textOf(g.call(c.ctx, writer, "memory_context", raw))
			if c.name == "refused" {
				rename("writes_gone", "writes")
			}
			if !strings.Contains(text, c.code) {
				t.Fatalf("want %s, got %s", c.code, text)
			}
			if !givenRecord(t, g, writer, "failed-0001") {
				t.Error("the prompt after it lacks the record")
			}
			contextText(t, g, writer, map[string]any{"event": "pre-compact", "session": "failed-0001"})
		})
	}
}

// A harness that sends only prompts gets the scopes again with its next
// record after a compaction, but not the session-start block; a prompt that
// finds nothing stays empty.
func TestPreCompactKeepsTheSessionStarted(t *testing.T) {
	_, g := firstPromptServer(t, "compacted-start")
	textOf(g.call(context.Background(), writer, "memory_save", mustJSON(t, rememberArgs("compacted-start-01", "The zebrafinch build cache rotates on Tuesdays."))))
	ask := func(prompt string) string {
		t.Helper()
		return contextText(t, g, writer, map[string]any{"event": "prompt", "prompt": prompt, "session": "started-0001", "shape": "text"})
	}
	if text := ask(compactionPrompt); !strings.Contains(text, failingLine) || !strings.Contains(text, "Scopes:") {
		t.Fatalf("the first prompt had no block: %q", text)
	}
	contextText(t, g, writer, map[string]any{"event": "pre-compact", "session": "started-0001"})
	if text := ask("ok thanks"); text != "" {
		t.Errorf("a prompt that finds nothing, after pre-compact: %q", text)
	}
	if text := ask(compactionPrompt); !strings.Contains(text, compactionClaim) || !strings.Contains(text, "Scopes:") || strings.Contains(text, failingLine) {
		t.Errorf("a prompt that finds the record, after pre-compact: %q", text)
	}
}

// Two sessions of one client: a pre-compact naming the first resets only the
// first.
func TestPreCompactLeavesTheClientsOtherSession(t *testing.T) {
	g, _ := contextStoreServer(t)
	for _, session := range []string{"first-0001", "second-0001"} {
		if !givenRecord(t, g, writer, session) {
			t.Fatalf("%s: the first prompt lacks the record", session)
		}
	}
	contextText(t, g, writer, map[string]any{"event": "pre-compact", "session": "first-0001"})
	if givenRecord(t, g, writer, "second-0001") {
		t.Error("the second session was given the record again")
	}
	if !givenRecord(t, g, writer, "first-0001") {
		t.Error("the first session wasn't given the record again")
	}
}

// The scopes are lost in a compaction as records are: the pre-compact answer
// lists them, and so does the next session start or record-giving prompt,
// once, however the session first had them.
func TestPreCompactListsTheScopesAgain(t *testing.T) {
	g, _ := contextStoreServer(t)
	for _, first := range []string{"session-start", "prompt"} {
		for _, next := range []string{"session-start", "prompt"} {
			t.Run(first+" then "+next, func(t *testing.T) {
				listed := func(event string) bool {
					t.Helper()
					text := contextText(t, g, writer, map[string]any{"event": event, "prompt": compactionPrompt, "session": first + "-" + next, "shape": "text"})
					return strings.Contains(text, "Scopes:")
				}
				if !listed(first) {
					t.Fatal("the session never had the scopes")
				}
				if listed("session-start") {
					t.Fatal("listed twice without a compaction")
				}
				if !listed("pre-compact") {
					t.Error("pre-compact doesn't list the scopes")
				}
				if !listed(next) {
					t.Error("not listed after the compaction")
				}
				if listed("session-start") {
					t.Error("listed twice after the compaction")
				}
			})
		}
	}
}

// A harness that sends only what the Creed's prompt and pre-compact duties
// say is given a record again after a compaction (#489). A call gets the
// session's ID only because its duty's text says to pass it, so this fails
// if the pre-compact duty stops saying so. The control is a harness with no
// session ID at the compaction: its call succeeds and resets nothing.
func TestCompactionAsTheCreedSays(t *testing.T) {
	g, _ := contextStoreServer(t)
	var fitted struct {
		Result struct {
			Duties []creed.Duty `json:"duties"`
		} `json:"result"`
	}
	served := textOf(g.call(context.Background(), writer, "creed_get", json.RawMessage(`{}`)))
	if err := json.Unmarshal([]byte(served), &fitted); err != nil {
		t.Fatal(err)
	}
	const session = "creed-only-0001"
	send := func(id, session string, event map[string]any) string {
		t.Helper()
		for _, d := range fitted.Result.Duties {
			if d.ID != id {
				continue
			}
			args := maps.Clone(d.Args)
			maps.Copy(args, event)
			if session != "" && strings.Contains(d.Why, "Pass the session's ID as session") {
				args["session"] = session
			}
			return contextText(t, g, writer, args)
		}
		t.Fatalf("the Creed has no %s duty", id)
		return ""
	}
	prompt := map[string]any{"prompt": compactionPrompt}
	if text := send("prompt", session, prompt); !strings.Contains(text, compactionClaim) {
		t.Fatalf("the first prompt lacks the record: %s", text)
	}
	if text := send("prompt", session, prompt); strings.Contains(text, compactionClaim) {
		t.Fatalf("the record was given twice before the compaction: %s", text)
	}
	if text := send("pre-compact", "", nil); !strings.Contains(text, preCompactLine) {
		t.Fatalf("pre-compact without a session ID: %s", text)
	}
	if text := send("prompt", session, prompt); strings.Contains(text, compactionClaim) {
		t.Fatalf("a pre-compact without a session ID reset the session: %s", text)
	}
	send("pre-compact", session, nil)
	if text := send("prompt", session, prompt); !strings.Contains(text, compactionClaim) {
		t.Fatalf("after the compaction the prompt lacks the record: %s", text)
	}
}
