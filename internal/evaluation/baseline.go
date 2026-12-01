package evaluation

import (
	"encoding/json"
	"os"
)

// Baseline is a released version's results on the public set, which every
// later build must meet or beat set by set (Compare). bin/eval-baseline
// writes it; latency is left out, because it depends on the machine.
type Baseline struct {
	Tag           string                `json:"tag"`
	Commit        string                `json:"commit"`
	SetSHA256     string                `json:"set_sha256"`
	HarnessSHA256 string                `json:"harness_sha256"`
	Sets          map[string]SetSummary `json:"sets"`
	Questions     []Result              `json:"questions"`
}

// NewBaseline summarizes a released version's per-question results.
func NewBaseline(results []Result) Baseline {
	qs := make([]Result, len(results))
	for i, r := range results {
		r.LatencyMS = 0
		qs[i] = r
	}
	sets := Summarize(qs)
	for name, s := range sets {
		s.P95LatencyMS = 0
		sets[name] = s
	}
	return Baseline{Sets: sets, Questions: qs}
}

// ReadBaseline reads a baseline file.
func ReadBaseline(path string) (Baseline, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Baseline{}, err
	}
	return ReadBaselineBytes(data)
}

// ReadBaselineBytes parses a baseline.
func ReadBaselineBytes(data []byte) (Baseline, error) {
	var b Baseline
	err := json.Unmarshal(data, &b)
	return b, err
}

// Tuning keeps a summary's tuning sets, the ones bin/ci compares.
func Tuning(sets map[string]SetSummary) map[string]SetSummary {
	out := map[string]SetSummary{}
	for name, s := range sets {
		if !HeldOut(name) {
			out[name] = s
		}
	}
	return out
}
