package main

import (
	"encoding/json"
	"testing"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/sqlstore/locktest"
)

func TestLockChild(t *testing.T) { locktest.Child(t) }

// A withdrawal or restore behind another program's lock can be retried, as
// the command's other writes can (#511).
func TestCallVisibilityLockTimeoutIsRetryable(t *testing.T) {
	config, database := callConfig(t)
	call := func(name, input string) (api.Envelope, int) {
		return cli(t, []string{"call", name, "--config", config}, input)
	}
	var saved struct {
		ID       string `json:"id"`
		RecordID string `json:"record_id"`
	}
	out, _ := call("memory_remember", `{"kind":"fact","summary":"Orchard","body":"Prune in winter","basis":"user-direction","reason":"Confirmed"}`)
	decodeResult(t, out, &saved)
	heads := []string{}
	for _, name := range []string{"memory_withdraw", "memory_restore"} {
		in, _ := json.Marshal(map[string]any{"record_id": saved.RecordID, "expected_content_heads": []string{saved.ID}, "expected_visibility_heads": heads, "reason": "Synthetic"})
		release := locktest.HoldWriteLock(t, database)
		out, code := call(name, string(in))
		release()
		if code != 3 || out.OK || out.Error.Code != "store.busy" || !out.Error.Retryable || out.Error.WriteMayHaveOccurred {
			t.Fatalf("%s behind a lock: %d %+v", name, code, out.Error)
		}
		if out, code = call(name, string(in)); code != 0 || !out.OK {
			t.Fatalf("%s after it: %d %+v", name, code, out.Error)
		}
		var history struct {
			State struct {
				VisibilityHeads []string `json:"visibility_heads"`
			} `json:"visibility"`
		}
		out, _ = call("memory_visibility_history", `{"record_id":"`+saved.RecordID+`"}`)
		decodeResult(t, out, &history)
		heads = history.State.VisibilityHeads
	}
}
