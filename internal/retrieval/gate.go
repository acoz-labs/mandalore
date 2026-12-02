package retrieval

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
)

// The fitted gate (02-retrieval.md, the no-answer gate): a logistic score
// over a few signals of one prompt decides whether it gets any memory. It
// is fitted on the public tuning split only, for one embedding model, and
// stays off unless configured; the rules gate is the default.

// Signals are one prompt's inputs to the fitted gate.
type Signals struct {
	// BestCosine is meaning search's best record's cosine similarity.
	BestCosine float64 `json:"best_cosine"`
	// Lead is BestCosine less the second record's (BestCosine with one).
	Lead float64 `json:"lead"`
	// Coverage is keyword search's best record's strength: its match as a
	// share of the most a record could score on the prompt.
	Coverage float64 `json:"coverage"`
	// Unfound is the share of the prompt's topical terms in no record.
	Unfound float64 `json:"unfound"`
}

func (s Signals) vector() [4]float64 {
	return [4]float64{s.BestCosine, s.Lead, s.Coverage, s.Unfound}
}

// Decision is the fitted gate's verdict on one prompt.
type Decision int

const (
	// Skip gives the prompt no memory.
	Skip Decision = iota
	// Inject gives it memory.
	Inject
	// Unsure is a score within the band around the threshold: the second
	// stage decides, when one is configured; otherwise the threshold does.
	Unsure
)

// FittedGate is a fitted gate's parameters, stored in the binary.
type FittedGate struct {
	// Version names this fit in reports.
	Version string `json:"version"`
	// ModelVersion is the embedding model the fit is for; any other needs a
	// refit.
	ModelVersion string     `json:"model_version"`
	Weights      [4]float64 `json:"weights"`
	Bias         float64    `json:"bias"`
	// Threshold is the score at or above which a prompt gets memory.
	Threshold float64 `json:"threshold"`
	// Band is the half-width around Threshold where the second stage is
	// asked.
	Band float64 `json:"band"`
	// SetSHA256 is the public evaluation file the fit used, and
	// MaxFalseInjections the tuning split's cap the threshold kept to.
	SetSHA256          string `json:"set_sha256"`
	MaxFalseInjections int    `json:"max_false_injections"`
}

// Score is the gate's logistic score for s, from 0 to 1.
func (g FittedGate) Score(s Signals) float64 {
	z := g.Bias
	for i, x := range s.vector() {
		// The conversion rounds the product, so no platform fuses it into
		// a multiply-add: the same parameters score the same everywhere.
		z += float64(g.Weights[i] * x)
	}
	return 1 / (1 + math.Exp(-z))
}

// Decide is the verdict for a score.
func (g FittedGate) Decide(score float64) Decision {
	switch {
	case math.Abs(score-g.Threshold) < g.Band:
		return Unsure
	case score >= g.Threshold:
		return Inject
	}
	return Skip
}

// Validate refuses parameters the gate can't use.
func (g FittedGate) Validate() error {
	for _, w := range append(g.Weights[:], g.Bias, g.Threshold, g.Band) {
		if math.IsNaN(w) || math.IsInf(w, 0) {
			return errors.New("the fitted gate's parameters aren't finite")
		}
	}
	switch {
	case g.Version == "" || g.ModelVersion == "":
		return errors.New("the fitted gate needs a version and a model version")
	case g.Threshold <= 0 || g.Threshold >= 1 || g.Band < 0 || g.Band >= 0.5:
		return errors.New("the fitted gate's threshold must be in (0, 1) and its band in [0, 0.5)")
	}
	return nil
}

//go:embed fitted-gate.json
var fittedJSON []byte

// Fitted is the fit this build ships, from the opt-in fitting run
// (docs/development.md). Its adoption as the default is decided at 3.0.0
// acceptance; until then it runs only where configured.
func Fitted() (FittedGate, error) {
	var g FittedGate
	if err := json.Unmarshal(fittedJSON, &g); err != nil {
		return g, fmt.Errorf("the fitted gate's parameters don't parse: %w", err)
	}
	return g, g.Validate()
}

// Example is one tuning-split prompt for fitting: its signals and whether
// it should get memory.
type Example struct {
	Signals Signals
	Answer  bool
}

// Fit fits a logistic regression to examples by batch gradient descent
// from zero weights, with a small L2 penalty, for a fixed number of steps:
// the same examples always give the same parameters. The threshold is the
// lowest score that keeps false injections (answerless examples at or
// above it) within maxFalse, so it catches as many answers as that cap
// allows. band is stored as given.
func Fit(examples []Example, maxFalse int, band float64) (FittedGate, error) {
	if len(examples) == 0 {
		return FittedGate{}, errors.New("no examples to fit")
	}
	var w [4]float64
	var b float64
	const steps, rate, l2 = 20000, 0.5, 1e-3
	n := float64(len(examples))
	for step := 0; step < steps; step++ {
		var gw [4]float64
		var gb float64
		for _, e := range examples {
			x := e.Signals.vector()
			z := b
			for i := range x {
				z += float64(w[i] * x[i])
			}
			y := 0.0
			if e.Answer {
				y = 1
			}
			d := 1/(1+math.Exp(-z)) - y
			for i := range x {
				gw[i] += float64(d * x[i])
			}
			gb += d
		}
		for i := range w {
			w[i] -= float64(rate * (gw[i]/n + float64(l2*w[i])))
		}
		b -= rate * gb / n
	}
	g := FittedGate{Weights: w, Bias: b, Band: band, MaxFalseInjections: maxFalse}
	g.Threshold = Threshold(g, examples, maxFalse)
	return g, nil
}

// Threshold is the lowest score, among the examples' own, at which no more
// than maxFalse answerless examples score at or above it; 1 - 1e-9 when
// every answerless example must be kept out and one scores at the top.
func Threshold(g FittedGate, examples []Example, maxFalse int) float64 {
	var negatives []float64
	for _, e := range examples {
		if !e.Answer {
			negatives = append(negatives, g.Score(e.Signals))
		}
	}
	sort.Sort(sort.Reverse(sort.Float64Slice(negatives)))
	if maxFalse >= len(negatives) {
		return math.Nextafter(0, 1)
	}
	// Just above the (maxFalse+1)-th highest answerless score.
	return math.Min(math.Nextafter(negatives[maxFalse], 2), 1-1e-9)
}

// Point is one threshold's outcome on the examples.
type Point struct {
	Threshold       float64 `json:"threshold"`
	Answered        int     `json:"answered"`
	FalseInjections int     `json:"false_injections"`
}

// Curve is the hit-against-false-injection curve over thresholds: for each
// distinct example score, how many answered and answerless examples score
// at or above it.
func Curve(g FittedGate, examples []Example) []Point {
	type scored struct {
		s      float64
		answer bool
	}
	var all []scored
	for _, e := range examples {
		all = append(all, scored{g.Score(e.Signals), e.Answer})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].s > all[j].s })
	var out []Point
	answered, falseInj := 0, 0
	for i, e := range all {
		if e.answer {
			answered++
		} else {
			falseInj++
		}
		if i == len(all)-1 || all[i+1].s != e.s {
			out = append(out, Point{Threshold: e.s, Answered: answered, FalseInjections: falseInj})
		}
	}
	return out
}
