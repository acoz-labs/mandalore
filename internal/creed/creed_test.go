package creed

import (
	"encoding/json"
	"fmt"
	"regexp"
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
		if s := Instructions(write); len(s) >= 600 || !strings.Contains(s, "creed_get") || !strings.Contains(s, "the Creed's Names section") {
			t.Errorf("instructions (%v): %d bytes: %s", write, len(s), s)
		}
	}
}

// Each Creed version's duties, as ID and call. Changing the duties without
// raising Version, or raising it without recording the new duties here,
// fails: a harness compares creed_version to know when to refit.
var dutiesByVersion = map[int][]string{
	6: {"session-start:memory_context", "prompt:memory_context", "decision:memory_save", "pre-compact:memory_context", "work-outcome:journal_add",
		"proposals:proposal_decide", "show:puck_save", "cite:chaincode_capture"},
	7: {"session-start:memory_context", "prompt:memory_context", "decision:memory_save", "pre-compact:memory_context", "work-outcome:journal_add",
		"proposals:proposal_decide", "show:puck_save", "derive:memory_save", "cite:chaincode_capture"},
	8: {"session-start:memory_context", "prompt:memory_context", "decision:memory_save", "pre-compact:memory_context", "work-outcome:journal_add",
		"proposals:proposal_decide", "show:puck_save", "derive:memory_save", "cite:chaincode_capture"},
	9: {"session-start:memory_context", "prompt:memory_context", "decision:memory_save", "pre-compact:memory_context", "work-outcome:journal_add",
		"proposals:proposal_decide", "show:puck_save", "derive:memory_save", "cite:chaincode_capture"},
	// Version 10 (#393) changes the rules, not the duties.
	10: {"session-start:memory_context", "prompt:memory_context", "decision:memory_save", "pre-compact:memory_context", "work-outcome:journal_add",
		"proposals:proposal_decide", "show:puck_save", "derive:memory_save", "cite:chaincode_capture"},
	// Version 11 (#415): the droid applies its changes; no proposals duty.
	11: {"session-start:memory_context", "prompt:memory_context", "decision:memory_save", "pre-compact:memory_context", "work-outcome:journal_add",
		"show:puck_save", "derive:memory_save", "cite:chaincode_capture"},
	// Version 12 (#419): the show duty's call is the same; its guidance
	// changes to one canvas a bounty, frames and element references.
	12: {"session-start:memory_context", "prompt:memory_context", "decision:memory_save", "pre-compact:memory_context", "work-outcome:journal_add",
		"show:puck_save", "derive:memory_save", "cite:chaincode_capture"},
	// Version 13 (#425): the show duty's call is the same; its guidance
	// adds the drawing rules (bound labels, bound arrows, captions).
	13: {"session-start:memory_context", "prompt:memory_context", "decision:memory_save", "pre-compact:memory_context", "work-outcome:journal_add",
		"show:puck_save", "derive:memory_save", "cite:chaincode_capture"},
	// Version 14 (#428): the show duty's call is the same; it passes on a
	// result's link_note.
	14: {"session-start:memory_context", "prompt:memory_context", "decision:memory_save", "pre-compact:memory_context", "work-outcome:journal_add",
		"show:puck_save", "derive:memory_save", "cite:chaincode_capture"},
	// Version 15 (#441): the show duty goes with the tools it called.
	15: {"session-start:memory_context", "prompt:memory_context", "decision:memory_save", "pre-compact:memory_context", "work-outcome:journal_add",
		"derive:memory_save", "cite:chaincode_capture"},
}

func TestDutiesPinnedToVersion(t *testing.T) {
	want, ok := dutiesByVersion[Version]
	if !ok {
		t.Fatalf("version %d has no recorded duties; add them to dutiesByVersion", Version)
	}
	var got []string
	for _, d := range Duties {
		got = append(got, d.ID+":"+d.Call)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("version %d's duties are %v; recorded %v. A duty change needs a new version.", Version, got, want)
	}
}

// namesSection is the text of the Creed's Names section, without its
// heading, or "" when the Names section isn't directly between "What
// Mandalore is" and "Capabilities".
func namesSection(text string) string {
	headings := regexp.MustCompile(`(?m)^## (.+)$`).FindAllStringSubmatchIndex(text, -1)
	for i, h := range headings {
		if text[h[2]:h[3]] == "Names" && i > 0 && i+1 < len(headings) &&
			text[headings[i-1][2]:headings[i-1][3]] == "What Mandalore is" && text[headings[i+1][2]:headings[i+1][3]] == "Capabilities" {
			return text[h[1]:headings[i+1][0]]
		}
	}
	return ""
}

// unknownTools lists the backticked bare identifiers in a Names section
// that aren't tools the Creed lists. Argument examples such as `in:
// ["journal"]` aren't bare identifiers, so they neither fail the check nor
// hide a misspelt tool.
func unknownTools(section string) (unknown []string, seen int) {
	for _, m := range regexp.MustCompile("`([a-z]+(?:_[a-z]+)*)`").FindAllStringSubmatch(section, -1) {
		seen++
		if !slices.Contains(Tools(), m[1]) {
			unknown = append(unknown, m[1])
		}
	}
	return unknown, seen
}

// The Names section (#381) stands between "What Mandalore is" and
// "Capabilities", and every tool it names is one the Creed lists.
func TestNamesSection(t *testing.T) {
	section := namesSection(Text())
	if section == "" {
		t.Fatal("the Creed has no Names section between \"What Mandalore is\" and \"Capabilities\"")
	}
	unknown, seen := unknownTools(section)
	if len(unknown) > 0 || seen < 16 {
		t.Errorf("the Names section names %d tools, unknown: %v", seen, unknown)
	}
	if !strings.Contains(section, `in: ["journal"]`) || !strings.Contains(section, "Accept either name from the user, and answer in whichever the user uses.") {
		t.Errorf("Names section:\n%s", section)
	}
	// A misspelt tool fails the check.
	if unknown, _ := unknownTools(strings.Replace(section, "`journal_add`", "`journal_ad`", 1)); !slices.Equal(unknown, []string{"journal_ad"}) {
		t.Errorf("a misspelt tool passed: %v", unknown)
	}
}
