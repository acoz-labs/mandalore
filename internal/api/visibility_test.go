package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/memory"
)

func upgradedVisibilityAPI(t *testing.T) (*API, memory.Revision) {
	t.Helper()
	a := sqliteFixture(t)
	r, err := a.service.Remember(memory.Write{Kind: "fact", Summary: "Synthetic record", Body: "WITHDRAW_CANARY", Basis: "observation", Reason: "Fixture"})
	if err != nil {
		t.Fatal(err)
	}
	return a, r
}

func TestVisibilityAPIAuthorityAndTypedRoundTrip(t *testing.T) {
	for _, name := range []string{"memory_withdraw", "memory_restore"} {
		out := New(nil, true).Call(context.Background(), name, []byte("invalid"))
		if out.OK || out.Error.Code != "operation.read_only" || out.Error.WriteMayHaveOccurred {
			t.Fatal(out)
		}
	}
	a, r := upgradedVisibilityAPI(t)
	h := inlineCall(t, a, "memory_visibility_history", HistoryInput{RecordID: r.RecordID}).Result.(memory.VisibilityHistory)
	in := memory.VisibilityWrite{RecordID: r.RecordID, ContentHeads: h.State.ContentHeads, VisibilityHeads: h.State.VisibilityHeads, Reason: "Explicit withdrawal"}
	w := inlineCall(t, a, "memory_withdraw", in).Result.(memory.VisibilityReceipt)
	if !w.DurableLocally || w.State.State != "withdrawn" || w.Synchronization != "not-requested" || !strings.Contains(w.Notice, "no checkpoint or delivery requested") {
		t.Fatal(w)
	}
	discovered := inlineCall(t, New(a.service, true), "memory_withheld", WithheldInput{Query: "Synthetic record"}).Result.(memory.Page[memory.WithheldRecord])
	if len(discovered.Items) != 1 || discovered.Items[0].RecordID != r.RecordID || discovered.Items[0].State != "withdrawn" {
		t.Fatal(discovered)
	}
	data, _ := json.Marshal(in)
	stale := a.Call(context.Background(), "memory_restore", data)
	if stale.OK || stale.Error.Code != "memory.stale_heads" || stale.Error.WriteMayHaveOccurred || stale.Error.VisibilityResult == nil {
		t.Fatal(stale)
	}
	h = inlineCall(t, a, "memory_visibility_history", HistoryInput{RecordID: r.RecordID}).Result.(memory.VisibilityHistory)
	in.ContentHeads, in.VisibilityHeads = h.State.ContentHeads, h.State.VisibilityHeads
	restored := inlineCall(t, a, "memory_restore", in).Result.(memory.VisibilityReceipt)
	if !restored.DurableLocally || restored.State.State != "visible" {
		t.Fatal(restored)
	}
}

func TestVisibilityFailuresRetainReceiptsAndCancellation(t *testing.T) {
	r := memory.VisibilityReceipt{SignetID: "signet-test", RecordID: "record-test", EventID: "visibility-test", WriteMayHaveOccurred: true, Synchronization: "not-requested"}
	out := New(nil, false).failure(Operation{Name: "memory_withdraw"}, &visibilityFailure{err: context.Canceled, result: r})
	if out.OK || out.Error.Code != "operation.cancelled" || !out.Error.InspectBeforeRetry || !out.Error.WriteMayHaveOccurred || out.Error.VisibilityResult.EventID != r.EventID {
		t.Fatal(out)
	}
	a := fixture(t)
	data := []byte(`{"record_id":"record-test","expected_content_heads":["revision-test"],"expected_visibility_heads":[],"reason":"Explicit decision"}`)
	out = a.Call(context.Background(), "memory_withdraw", data)
	if out.OK || out.Error.Code != "memory.upgrade_required" || out.Error.WriteMayHaveOccurred {
		t.Fatal(out)
	}
}
