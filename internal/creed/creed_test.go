package creed

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// The Creed names every tool it lists, each duty calls a tool it lists, the
// duties JSON round-trips with the version, and the instructions stay under
// 600 bytes and point at creed_get.
func TestCreed(t *testing.T) {
	text := Text()
	if !strings.Contains(text, fmt.Sprintf("version %d", Version)) || strings.Contains(text, "{{") {
		t.Fatalf("version not filled: %.80s", text)
	}
	for _, tool := range Tools() {
		if !strings.Contains(text, "`"+tool+"`") {
			t.Errorf("the Creed text never names %s", tool)
		}
	}
	for _, d := range Duties {
		if !slices.Contains(Tools(), d.Call) {
			t.Errorf("duty %s calls %s, which the Creed doesn't list", d.ID, d.Call)
		}
		if !strings.Contains(text, "`"+d.ID+"`") {
			t.Errorf("duty %s missing from the table", d.ID)
		}
	}
	var block struct {
		CreedVersion int    `json:"creed_version"`
		Revision     int    `json:"revision"`
		Duties       []Duty `json:"duties"`
	}
	if err := json.Unmarshal([]byte(DutiesJSON()), &block); err != nil || block.CreedVersion != Version || block.Revision != Revision || len(block.Duties) != len(Duties) {
		t.Fatalf("duties JSON: %v %+v", err, block)
	}
	if !strings.Contains(text, DutiesJSON()) {
		t.Fatal("the text lacks the duties JSON")
	}
	for _, write := range []bool{false, true} {
		if s := Instructions(write); len(s) >= 600 || !strings.Contains(s, "creed_get") {
			t.Errorf("instructions (%v): %d bytes: %s", write, len(s), s)
		}
	}
}
