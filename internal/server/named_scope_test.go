package server

import (
	"context"
	"encoding/base64"
	"slices"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/creed"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/testfixture"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// typo is a scope no bounty names, a letter off the named atlas-launch.
var typo = map[string]any{"kind": "project", "id": "atlas-lanch"}

// nearTypo is the refusal's near matches for typo: atlas, which its ID
// contains, then atlas-launch by ID and p-42 by its name, "Atlas lunch",
// each one edit away. Orchard isn't near.
const nearTypo = "nearest bounties: project/atlas, project/atlas-launch, project/p-42"

func label(id, scope, name string) map[string]any {
	return map[string]any{"request_id": id, "label": map[string]any{"scope": map[string]any{"kind": "project", "id": scope}, "name": name,
		"description": "A synthetic bounty.", "reason": "Named in a synthetic test"}}
}

// refusedUnnamed calls a write into an unnamed scope and checks it was
// refused as #389 says: input.invalid, not retryable, nothing written,
// the scope named and the near matches listed.
func refusedUnnamed(t *testing.T, session *sdk.ClientSession, database, name string, args map[string]any, scope, near string) {
	t.Helper()
	before := testfixture.Dump(t, rows(t, database))
	r, text := call(t, session, name, args)
	e := failure(t, text)
	if !r.IsError || e.Code != "input.invalid" || e.Retryable || e.WriteMayHaveOccurred || e.InspectBeforeRetry ||
		!strings.Contains(e.Message, "scope "+scope+" has no bounty name; name it with bounty_save first") || !strings.Contains(e.Message, near) ||
		!strings.HasSuffix(e.Message, "; nothing was saved.") {
		t.Fatalf("%s into %s: %s", name, scope, text)
	}
	if after := testfixture.Dump(t, rows(t, database)); after != before {
		t.Fatalf("%s into %s changed the store", name, scope)
	}
}

func scopedWrites(scope map[string]any, record memory.Revision, suffix string) map[string]map[string]any {
	content := base64.StdEncoding.EncodeToString([]byte("Synthetic notes."))
	return map[string]map[string]any{
		"journal_add": {"request_id": "named-scope-journal-" + suffix, "entry": map[string]any{"kind": "outcome", "summary": "Drafted the checklist", "scope": scope}},
		"memory_save": {"request_id": "named-scope-save-" + suffix, "record": map[string]any{"kind": "fact", "summary": "Checklist has ten items", "body": "Synthetic.",
			"basis": "observation", "reason": "Observed in a synthetic test", "scope": scope}},
		"memory_move": {"request_id": "named-scope-move-" + suffix, "move": map[string]any{"record_id": record.RecordID, "scope": scope,
			"expected_content_heads": []string{record.ID}, "expected_move_heads": []string{}, "reason": "Misfiled"}},
		"puck_save": {"request_id": "named-scope-puck-" + suffix, "puck": map[string]any{"scope": scope, "title": "Checklist"}},
		"attachment_save": {"request_id": "named-scope-attach-" + suffix, "attachment": map[string]any{"scope": scope, "name": "notes.md",
			"media_type": "text/markdown", "content": content}},
	}
}

// #389: every write that names a scope refuses one no bounty names, with
// the scope and its near bounties in the message and the store unchanged;
// once bounty_save names it, the same requests succeed.
func TestWritesIntoAnUnnamedScopeAreRefused(t *testing.T) {
	a := testfixture.NewServerSignet(t, "alpha")
	_, h, _ := startServer(t, testConfig(t, a))
	writer := connect(t, h, "/mcp", writeToken)
	for i, l := range [][2]string{{"atlas", "Atlas"}, {"atlas-launch", "Atlas launch"}, {"p-42", "Atlas lunch"}, {"orchard", "Orchard"}} {
		receipt(t, mustCall(t, writer, "bounty_save", label("named-label-000"+string(rune('a'+i)), l[0], l[1])))
	}
	loose := receipt(t, mustCall(t, writer, "memory_save", rememberArgs("named-loose-00001", "A record with no bounty.")))
	record := memory.Revision{RecordID: loose.RecordID, ID: loose.ID}

	writes := scopedWrites(typo, record, "1")
	for _, name := range []string{"journal_add", "memory_save", "memory_move", "puck_save", "attachment_save"} {
		refusedUnnamed(t, writer, a.Database, name, writes[name], "project/atlas-lanch", nearTypo)
	}
	// A scope nothing is near says so.
	far := map[string]any{"kind": "task", "id": "zzzz-unrelated"}
	refusedUnnamed(t, writer, a.Database, "journal_add", scopedWrites(far, record, "2")["journal_add"], "task/zzzz-unrelated", "no bounty is close (bounty_list lists them)")

	// Named, the same requests, request_ids and all, succeed: a refusal
	// leaves no request behind.
	receipt(t, mustCall(t, writer, "bounty_save", label("named-label-typo1", "atlas-lanch", "Atlas lanch")))
	for _, name := range []string{"journal_add", "memory_save", "memory_move", "puck_save", "attachment_save"} {
		if r, text := call(t, writer, name, writes[name]); r.IsError {
			t.Fatalf("%s after naming: %s", name, text)
		}
	}
	// Signet-wide writes are unchanged.
	receipt(t, mustCall(t, writer, "journal_add", map[string]any{"request_id": "named-journal-wide1", "entry": map[string]any{"kind": "outcome", "summary": "Signet-wide"}}))
}

// #389: a scope that already holds records but has no name stays readable,
// and its records can be withdrawn, restored or moved out; a correction
// there names the scope, so it is refused until the scope is named.
func TestAnUnnamedScopeWithRecords(t *testing.T) {
	a := testfixture.NewServerSignet(t, "alpha")
	planted := plantInUnnamedScope(t, a, memory.Scope{Kind: "project", ID: "project-mandalore"}, "Stray fact about pruning")
	_, h, _ := startServer(t, testConfig(t, a))
	writer := connect(t, h, "/mcp", writeToken)
	receipt(t, mustCall(t, writer, "bounty_save", label("stray-label-00001", "mandalore", "Mandalore")))
	scope := map[string]any{"kind": "project", "id": "project-mandalore"}

	// Readable.
	if hits := okResult(t, writer, "search", map[string]any{"query": "pruning", "scope": scope})["records"].([]any); len(hits) != 1 {
		t.Fatalf("search: %v", hits)
	}
	okResult(t, writer, "get", map[string]any{"id": planted.RecordID})
	okResult(t, writer, "bounty_prime", map[string]any{"scope": scope})
	if !strings.Contains(mustCall(t, writer, "bounty_list", map[string]any{}), "project-mandalore") {
		t.Fatal("bounty_list lacks the unnamed scope")
	}

	// A correction names the scope: refused, with the bounty it was meant for.
	correction := map[string]any{"request_id": "stray-correct-0001", "record": map[string]any{"record_id": planted.RecordID, "supersedes": []string{planted.ID},
		"kind": "fact", "summary": "Stray fact, corrected", "body": "Synthetic.", "basis": "observation", "reason": "Corrected", "scope": scope}}
	refusedUnnamed(t, writer, a.Database, "memory_save", correction, "project/project-mandalore", "nearest bounties: project/mandalore")

	// Withdraw, restore and a move out still work.
	withdrawn := okResult(t, writer, "memory_withdraw", map[string]any{"request_id": "stray-withdraw-001", "record_id": planted.RecordID,
		"expected_content_heads": []string{planted.ID}, "expected_visibility_heads": []string{}, "reason": "Checking"})
	okResult(t, writer, "memory_restore", map[string]any{"request_id": "stray-restore-0001", "record_id": planted.RecordID,
		"expected_content_heads": []string{planted.ID}, "expected_visibility_heads": []string{withdrawn["event_id"].(string)}, "reason": "Checked"})
	moved := okResult(t, writer, "memory_move", map[string]any{"request_id": "stray-move-000001", "move": map[string]any{"record_id": planted.RecordID,
		"scope": map[string]any{"kind": "project", "id": "mandalore"}, "expected_content_heads": []string{planted.ID}, "expected_move_heads": []string{}, "reason": "Misfiled"}})
	if moved["moved"] != true {
		t.Fatalf("move out: %v", moved)
	}
}

// nameBounties names project scopes in a signet that have no name yet,
// before its server starts, as a test's setup does before writing into
// them (#389).
func nameBounties(t *testing.T, sig testfixture.ServerSignet, ids ...string) {
	t.Helper()
	m, err := memory.OpenServiceDB(sig.Database, memory.Authorship{DeviceID: sig.DeviceID, Actor: "Example", Harness: "test"}, memory.DBOptions{Via: signetdb.ViaCLI})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	labels, err := m.Store()
	if err != nil {
		t.Fatal(err)
	}
	existing, err := labels.ScopeLabels()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if slices.ContainsFunc(existing, func(l memory.ScopeLabel) bool { return l.Scope.ID == id && l.Scope.Kind == "project" }) {
			continue
		}
		if _, err := m.NameScope(memory.ScopeLabelWrite{Scope: memory.Scope{Kind: "project", ID: id}, Name: id, Description: "A synthetic bounty.", Reason: "Named in a synthetic test"}); err != nil {
			t.Fatal(err)
		}
	}
}

// plantInUnnamedScope saves a record into a scope with no name before the
// server starts, as 3.0.1 accepted it (#389).
func plantInUnnamedScope(t *testing.T, sig testfixture.ServerSignet, scope memory.Scope, summary string) memory.Revision {
	t.Helper()
	m, err := memory.OpenServiceDB(sig.Database, memory.Authorship{DeviceID: sig.DeviceID, Actor: "Example", Harness: "test"}, memory.DBOptions{Via: signetdb.ViaCLI})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	r, err := m.Typed().Remember(memory.Write{Kind: "fact", Summary: summary, Body: "Synthetic body for " + summary, Basis: "observation", Reason: "Observed in a synthetic test", Scope: &scope})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// #389 acceptance 4: the Creed and the scoped writes' descriptions tell
// an agent to name a new bounty with bounty_save before writing into it.
func TestAgentsAreToldToNameABountyFirst(t *testing.T) {
	if text := creed.Text(); !strings.Contains(text, "A new bounty starts with\n  `bounty_save`: name it before writing into it") {
		t.Error("the Creed's Work on a bounty capability lacks the naming sentence")
	}
	a := testfixture.NewServerSignet(t, "alpha")
	_, h, _ := startServer(t, testConfig(t, a))
	list, err := connect(t, h, "/mcp", writeToken).ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"memory_save":     "needs that bounty named first (bounty_save)",
		"journal_add":     "a new bounty is named first with bounty_save",
		"memory_move":     "must be a named bounty (bounty_save)",
		"puck_save":       "a page for a named bounty",
		"attachment_save": "a named bounty",
		"bounty_save":     "which is how a new scope starts: writes into an unnamed scope are refused",
	}
	for _, tool := range list.Tools {
		if phrase, ok := want[tool.Name]; ok {
			if !strings.Contains(tool.Description, phrase) {
				t.Errorf("%s: %q lacks %q", tool.Name, tool.Description, phrase)
			}
			delete(want, tool.Name)
		}
	}
	if len(want) > 0 {
		t.Errorf("not listed: %v", want)
	}
}
