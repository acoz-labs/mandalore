package board

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestFrameMembers(t *testing.T) {
	els := []json.RawMessage{
		json.RawMessage(`{"id":"f1","type":"frame","name":"Beds"}`),
		json.RawMessage(`{"id":"r1","type":"rectangle","frameId":"f1"}`),
		json.RawMessage(`{"id":"t1","type":"text","containerId":"r1","frameId":null}`),
		json.RawMessage(`{"id":"r2","type":"rectangle","frameId":null}`),
		json.RawMessage(`{"id":"t2","type":"text","containerId":"r2"}`),
		json.RawMessage(`{"id":"f2","type":"frame"}`),
		json.RawMessage(`{"id":"r3","type":"rectangle","frameId":"f2"}`),
		json.RawMessage(`{"id":"gone","type":"frame","isDeleted":true}`),
		json.RawMessage(`{"id":"r4","type":"rectangle","frameId":"gone"}`),
		// A label whose own frameId disagrees with its container's goes
		// with the container; one whose container is missing goes by its
		// own frameId.
		json.RawMessage(`{"id":"t3","type":"text","containerId":"r3","frameId":"f1"}`),
		json.RawMessage(`{"id":"t4","type":"text","containerId":"lost","frameId":"f1"}`),
	}
	keep, found := FrameMembers(els, "f1")
	if !found || !slices.Equal(keep, []bool{true, true, true, false, false, false, false, false, false, false, true}) {
		t.Errorf("f1: %v %v", keep, found)
	}
	if keep, _ := FrameMembers(els, "f2"); !slices.Equal(keep, []bool{false, false, false, false, false, true, true, false, false, true, false}) {
		t.Errorf("f2: %v", keep)
	}
	for _, id := range []string{"gone", "r1", "nowhere"} {
		if keep, found := FrameMembers(els, id); found || slices.Contains(keep, true) {
			t.Errorf("%s isn't a live frame: %v %v", id, keep, found)
		}
	}
}
