package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// dumpSignet is every row of a signet.db.
func dumpSignet(t *testing.T, database string) string {
	t.Helper()
	store, err := memory.OpenDB(database, memory.DBOptions{Via: signetdb.ViaCLI, ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	return testfixture.Dump(t, store.DB().Reader())
}

// #389: the CLI's scoped writes refuse a scope no bounty names, as the
// server's tools do, with nothing written; once named, they succeed.
func TestCallRefusesAnUnnamedScope(t *testing.T) {
	config, database := callConfig(t)
	call := func(name, input string) (bool, string) {
		t.Helper()
		out, _ := cli(t, []string{"call", name, "--config", config}, input)
		if out.OK {
			return true, ""
		}
		return false, out.Error.Code + ": " + out.Error.Message
	}
	if ok, e := call("memory_name_scope", `{"scope":{"kind":"project","id":"orchard"},"name":"Orchard","description":"Fruit trees","reason":"Named"}`); !ok {
		t.Fatal(e)
	}
	out, _ := cli(t, []string{"call", "memory_remember", "--config", config}, `{"kind":"fact","summary":"Loose","body":"No bounty.","basis":"user-direction","reason":"Confirmed"}`)
	var loose struct {
		ID       string `json:"id"`
		RecordID string `json:"record_id"`
	}
	raw, _ := json.Marshal(out.Result)
	if err := json.Unmarshal(raw, &loose); err != nil || loose.RecordID == "" {
		t.Fatal(out)
	}
	move, _ := json.Marshal(map[string]any{"record_id": loose.RecordID, "scope": map[string]string{"kind": "project", "id": "orchards"},
		"expected_content_heads": []string{loose.ID}, "expected_move_heads": []string{}, "reason": "Misfiled"})
	writes := map[string]string{
		"memory_remember":       `{"kind":"fact","summary":"Prune","body":"In winter.","basis":"user-direction","reason":"Confirmed","scope":{"kind":"project","id":"orchards"}}`,
		"memory_journal_append": `{"kind":"work","summary":"Pruned","scope":{"kind":"project","id":"orchards"}}`,
		"memory_move":           string(move),
	}
	for _, name := range []string{"memory_remember", "memory_journal_append", "memory_move"} {
		before := dumpSignet(t, database)
		ok, e := call(name, writes[name])
		if ok || !strings.HasPrefix(e, "input.invalid: scope project/orchards has no bounty name") || !strings.Contains(e, "nearest bounties: project/orchard") {
			t.Fatalf("%s: %v %s", name, ok, e)
		}
		if dumpSignet(t, database) != before {
			t.Fatalf("a refused %s wrote", name)
		}
	}
	if ok, e := call("memory_name_scope", `{"scope":{"kind":"project","id":"orchards"},"name":"Orchards","description":"More trees","reason":"Named"}`); !ok {
		t.Fatal(e)
	}
	for _, name := range []string{"memory_remember", "memory_journal_append", "memory_move"} {
		if ok, e := call(name, writes[name]); !ok {
			t.Fatalf("%s once named: %s", name, e)
		}
	}
}
