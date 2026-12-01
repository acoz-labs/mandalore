package main

import (
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"sort"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/evaluation"
	"github.com/acoz-labs/mandalore/internal/server"
)

const evalUsage = "eval requires --set FILE and --out DIR, and takes [--corrections FILE] [--held-out]"

// runEval is `mandalore eval`: load a set into a temporary signet, run it
// through the server's retrieval, and write the report to a new directory
// outside any Git repository (docs/design/3.0/02-retrieval.md). The output
// carries no prompt text, and stdout only where it went and which sets ran.
func runEval(args []string, out io.Writer) int {
	f := flag.NewFlagSet("eval", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	setPath := f.String("set", "", "Evaluation set file")
	dir := f.String("out", "", "New output directory, outside any Git repository")
	corrections := f.String("corrections", "", "Corrections log, one JSON object per line")
	heldOut := f.Bool("held-out", false, "Also run the held-out split (once per release, on frozen code)")
	if err := f.Parse(args); err != nil || f.NArg() != 0 || *setPath == "" || *dir == "" {
		return bad(out, evalUsage)
	}
	// Refuse the output directory before any work.
	if err := evaluation.CheckOutputDir(*dir); err != nil {
		return emit(out, api.Failure("eval.output_refused", err.Error(), false))
	}
	var log []evaluation.Correction
	if *corrections != "" {
		var err error
		if log, err = evaluation.ReadCorrections(*corrections); err != nil {
			return emit(out, api.Failure("input.invalid", err.Error(), false))
		}
	}
	set, err := evaluation.Load(*setPath)
	if err != nil {
		return emit(out, api.Failure("input.invalid", "Cannot read the set: "+err.Error(), false))
	}
	work, err := os.MkdirTemp("", "mandalore-eval-")
	if err != nil {
		return emit(out, api.Failure("eval.failed", "Cannot create a working directory: "+err.Error(), false))
	}
	defer os.RemoveAll(work)
	m, err := evaluation.Build(&set, filepath.Join(work, "signet.db"))
	if err != nil {
		return emit(out, api.Failure("eval.failed", "Cannot load the set: "+err.Error(), false))
	}
	defer m.Close()
	m.CacheReads() // as the server does
	questions, applied, err := evaluation.ApplyCorrections(evaluation.Questions(&set, *heldOut), evaluation.Questions(&set, true), set.RecordIDs(), set.SHA256, log)
	if err != nil {
		return emit(out, api.Failure("input.invalid", err.Error(), false))
	}
	results, err := evaluation.Run(server.EvaluationEngine(m), questions)
	if err != nil {
		return emit(out, api.Failure("eval.failed", err.Error(), false))
	}
	sets := evaluation.Summarize(results)
	summary := evaluation.Summary{SetSHA256: set.SHA256, ModelVersion: server.EvaluationModelVersion, GateVersion: server.EvaluationGateVersion,
		HeldOut: *heldOut, Sets: sets, Curve: evaluation.Curve(sets), Corrections: applied}
	if err := evaluation.Write(*dir, summary, results); err != nil {
		code := "eval.failed"
		if errors.Is(err, evaluation.ErrInsideRepository) {
			code = "eval.output_refused"
		}
		return emit(out, api.Failure(code, err.Error(), false))
	}
	// The figures and correction notes stay in the files: stdout tends to
	// be pasted into logs and pull requests.
	names := make([]string, 0, len(sets))
	for name := range sets {
		names = append(names, name)
	}
	sort.Strings(names)
	return emit(out, api.Success(map[string]any{"out": *dir, "questions": len(results), "sets": names, "corrections": len(applied)}))
}
