package evaluation

import (
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/memory"
)

// contentWords is a prompt's set of lowercase words, function words left out.
func contentWords(prompt string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.FieldsFunc(strings.ToLower(prompt), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '.' || r == '/')
	}) {
		w = strings.Trim(w, ".-/")
		if w != "" && !memory.IsFunctionWord(w) {
			out[w] = true
		}
	}
	return out
}

// overlap is the Jaccard index of two prompts' content words.
func overlap(a, b string) float64 {
	x, y := contentWords(a), contentWords(b)
	inter := 0
	for w := range x {
		if y[w] {
			inter++
		}
	}
	union := len(x) + len(y) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

// maxHeldOutOverlap is the most a tuning prompt's content words may
// overlap (Jaccard index, function words left out) a held-out variant of a
// case that expects the same record. Tuning on a close rewording of a
// held-out question would partly tune on the held-out split (#302 review
// round 1). Five of #296's first either_or_choice prompts scored 0.50–0.71
// on this measure and one 0.50; every other group's prompts scored 0.40
// or less, but for the two pairs below.
const maxHeldOutOverlap = 0.40

// knownCloseToHeldOut are tuning prompts written before the guard (#232)
// that come closer than maxHeldOutOverlap; they are kept as reviewed then.
// Add nothing here: reword a new prompt instead.
var knownCloseToHeldOut = map[string]bool{
	"Phone number in my signature?":    true, // short, 0.60
	"Which VLAN is the thermostat on?": true, // filler_short, 0.50
}

func TestTuningPromptsStayAwayFromHeldOut(t *testing.T) {
	s, err := Load("../server/testdata/context-eval.json")
	if err != nil {
		t.Fatal(err)
	}
	variants := map[string][]string{}
	for _, c := range s.Cases {
		variants[c.Expect] = append(variants[c.Expect], c.Variant)
	}
	groups := map[string][]Prompt{SetShort: s.Short.Tune, SetFillerShort: s.FillerShort.Tune, SetGenericGuard: s.GenericGuard.Tune,
		SetNamedGuard: s.NamedGuard.Tune, SetEitherOrLimit: s.EitherOrLimit.Tune, SetEitherOrChoice: s.EitherOrChoice.Tune, SetOlderOnly: s.NewerDecisions.OlderOnly}
	for _, p := range s.NewerDecisions.Tune {
		groups[SetNewerDecisions] = append(groups[SetNewerDecisions], Prompt{p.Prompt, p.Expect})
	}
	checked := 0
	for name, prompts := range groups {
		for _, p := range prompts {
			for _, v := range variants[p.Expect] {
				checked++
				if o := overlap(p.Prompt, v); o > maxHeldOutOverlap && !knownCloseToHeldOut[p.Prompt] {
					t.Errorf("%s prompt %q overlaps the held-out %q by %.2f, over %.2f; reword it", name, p.Prompt, v, o, maxHeldOutOverlap)
				}
			}
		}
	}
	if checked < 50 {
		t.Fatalf("only %d pairs checked", checked)
	}
	// The guard catches the prompts it was written for.
	if o := overlap("Should my mail signature be a single line or include my phone number?", "Should my mail signature include a phone number?"); o <= maxHeldOutOverlap {
		t.Errorf("the guard misses a known close rewording (%.2f)", o)
	}
}
