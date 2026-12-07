package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// #392 through `mandalore call`: memory_remember's links and memory_link's
// add and withdraw run the service's rules, and each refusal is
// input.invalid and saves nothing.
func TestLinksThroughTheCLI(t *testing.T) {
	a := sqliteFixture(t)
	ctx := context.Background()
	call := func(name string, in any) Envelope {
		raw, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		return a.Call(ctx, name, raw)
	}
	save := func(summary string, links ...any) Envelope {
		in := map[string]any{"kind": "fact", "summary": summary, "body": summary + ".", "basis": "observation", "reason": "Seen"}
		if links != nil {
			in["links"] = links
		}
		return call("memory_remember", in)
	}
	first := save("Cedar lasts ten years").Result.(Receipt)
	second := save("Beds were built in May").Result.(Receipt)
	linked := save("Keep the cedar beds", map[string]any{"to": first.RecordID, "type": "because", "note": "It lasts"})
	if !linked.OK || len(linked.Result.(Receipt).LinkIDs) != 1 {
		t.Fatalf("save with a link: %+v", linked)
	}
	from := linked.Result.(Receipt).RecordID
	add := call("memory_link", map[string]any{"from": second.RecordID, "to": first.RecordID, "type": "see-also"})
	if !add.OK {
		t.Fatalf("add: %+v", add.Error)
	}
	raw, _ := json.Marshal(add.Result)
	var receipt struct {
		LinkID string `json:"link_id"`
		State  string `json:"state"`
	}
	if json.Unmarshal(raw, &receipt) != nil || receipt.State != "current" {
		t.Fatalf("add receipt: %s", raw)
	}
	if w := call("memory_link", map[string]any{"withdraw": receipt.LinkID, "reason": "Wrong"}); !w.OK {
		t.Fatalf("withdraw: %+v", w.Error)
	}
	for name, env := range map[string]Envelope{
		"save: missing target":      save("Bad", map[string]any{"to": "rec-missing0000000000000000000", "type": "because"}),
		"save: unknown type":        save("Bad", map[string]any{"to": first.RecordID, "type": "supports"}),
		"save: note with a newline": save("Bad", map[string]any{"to": first.RecordID, "type": "because", "note": "a\nb"}),
		"link: self-link":           call("memory_link", map[string]any{"from": from, "to": from, "type": "refines"}),
		"link: duplicate":           call("memory_link", map[string]any{"from": from, "to": first.RecordID, "type": "because"}),
		"link: add and withdraw":    call("memory_link", map[string]any{"from": from, "to": first.RecordID, "type": "refines", "withdraw": receipt.LinkID}),
		"link: withdrawn again":     call("memory_link", map[string]any{"withdraw": receipt.LinkID}),
		// #410: requeue goes with withdraw_job only, even as false.
		"link: requeue with withdraw":       call("memory_link", map[string]any{"withdraw": receipt.LinkID, "requeue": true}),
		"link: requeue false with withdraw": call("memory_link", map[string]any{"withdraw": receipt.LinkID, "requeue": false}),
		"link: requeue with an add":         call("memory_link", map[string]any{"from": second.RecordID, "to": from, "type": "refines", "requeue": true}),
		"link: requeue alone":               call("memory_link", map[string]any{"requeue": true}),
		"link: requeue an unknown job":      call("memory_link", map[string]any{"withdraw_job": "job-00000000000000000000000000", "requeue": true}),
		"link: request_id not taken":        call("memory_link", map[string]any{"request_id": "cli-request-00000001", "withdraw": receipt.LinkID}),
	} {
		if env.OK || env.Error.Code != "input.invalid" {
			t.Errorf("%s: %+v", name, env)
		}
	}
	if r := call("memory_recall", map[string]any{"query": "Bad"}); !r.OK || strings.Contains(string(must(json.Marshal(r.Result))), `"summary":"Bad"`) {
		t.Fatalf("a refused save was stored: %+v", r)
	}
}

func must(b []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return b
}
