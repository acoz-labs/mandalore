package retrieval

import (
	"math"
	"testing"
)

func examples() []Example {
	var out []Example
	for i := 0; i < 20; i++ {
		x := float64(i) / 20
		// Answers have high cosine and coverage; answerless prompts low,
		// with a few overlapping.
		out = append(out, Example{Signals: Signals{BestCosine: 0.5 + x/2, Lead: 0.05, Coverage: 0.4 + x/2, Unfound: 0.1}, Answer: true})
		out = append(out, Example{Signals: Signals{BestCosine: 0.2 + x/2, Lead: 0.01, Coverage: 0.1 + x/4, Unfound: 0.6}, Answer: false})
	}
	return out
}

// The same examples always fit the same parameters, which separate them,
// and the threshold keeps false injections within the cap.
func TestFitIsDeterministicAndKeepsTheCap(t *testing.T) {
	ex := examples()
	a, err := Fit(ex, 2, 0.05)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := Fit(ex, 2, 0.05)
	if a != b {
		t.Fatalf("two fits differ: %+v %+v", a, b)
	}
	if a.Weights[0] <= 0 || a.Weights[2] <= 0 || a.Weights[3] >= 0 {
		t.Errorf("weights don't follow the signals: %+v", a.Weights)
	}
	falseInj, answered := 0, 0
	for _, e := range ex {
		if a.Score(e.Signals) >= a.Threshold {
			if e.Answer {
				answered++
			} else {
				falseInj++
			}
		}
	}
	if falseInj > 2 || answered < 15 {
		t.Errorf("at the threshold: %d answered, %d false", answered, falseInj)
	}
	for _, cap := range []int{0, 1, 5} {
		g, _ := Fit(ex, cap, 0)
		n := 0
		for _, e := range ex {
			if !e.Answer && g.Score(e.Signals) >= g.Threshold {
				n++
			}
		}
		if n > cap {
			t.Errorf("cap %d: %d false injections", cap, n)
		}
	}
	if _, err := Fit(nil, 0, 0); err == nil {
		t.Error("fitted no examples")
	}
}

// A score in the band is unsure; outside it the threshold decides.
func TestDecide(t *testing.T) {
	g := FittedGate{Threshold: 0.6, Band: 0.05}
	for score, want := range map[float64]Decision{0.2: Skip, 0.56: Unsure, 0.6: Unsure, 0.64: Unsure, 0.66: Inject, 0.9: Inject} {
		if got := g.Decide(score); got != want {
			t.Errorf("score %v: %v, want %v", score, got, want)
		}
	}
	if g.Band = 0; g.Decide(0.6) != Inject || g.Decide(0.5999) != Skip {
		t.Error("no band: the threshold alone decides")
	}
}

func TestValidate(t *testing.T) {
	good := FittedGate{Version: "fitted-test", ModelVersion: "m", Threshold: 0.5, Band: 0.05}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*FittedGate){
		"no version":    func(g *FittedGate) { g.Version = "" },
		"no model":      func(g *FittedGate) { g.ModelVersion = "" },
		"threshold 0":   func(g *FittedGate) { g.Threshold = 0 },
		"threshold 1":   func(g *FittedGate) { g.Threshold = 1 },
		"band too wide": func(g *FittedGate) { g.Band = 0.5 },
		"negative band": func(g *FittedGate) { g.Band = -0.1 },
		"NaN weight":    func(g *FittedGate) { g.Weights[1] = math.NaN() },
		"infinite bias": func(g *FittedGate) { g.Bias = math.Inf(1) },
	} {
		g := good
		change(&g)
		if g.Validate() == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

// The shipped fit parses, validates and names the model it was fitted for.
func TestShippedFit(t *testing.T) {
	g, err := Fitted()
	if err != nil {
		t.Fatal(err)
	}
	if g.ModelVersion == "none" || g.SetSHA256 == "" || g.MaxFalseInjections < 0 {
		t.Fatalf("shipped fit: %+v", g)
	}
}

// The curve runs from the highest threshold down, counts growing.
func TestCurve(t *testing.T) {
	ex := examples()
	g, _ := Fit(ex, 2, 0)
	c := Curve(g, ex)
	if len(c) == 0 || c[len(c)-1].Answered != 20 || c[len(c)-1].FalseInjections != 20 {
		t.Fatalf("curve end: %+v", c[len(c)-1])
	}
	for i := 1; i < len(c); i++ {
		if c[i].Threshold >= c[i-1].Threshold || c[i].Answered < c[i-1].Answered || c[i].FalseInjections < c[i-1].FalseInjections {
			t.Fatalf("curve not monotone at %d: %+v %+v", i, c[i-1], c[i])
		}
	}
}
