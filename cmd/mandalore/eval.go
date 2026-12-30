package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"syscall"
	"time"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/embedder"
	"github.com/acoz-labs/mandalore/internal/evaluation"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/retrieval"
	"github.com/acoz-labs/mandalore/internal/server"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
	"github.com/acoz-labs/mandalore/internal/strictjson"
)

const evalUsage = "eval requires --set FILE or --signet DATABASE, and --out DIR; it takes [--embedder FILE] [--gate rules|fitted] [--second-stage FILE], and with --set [--corrections FILE] [--held-out]"

// runEval is `mandalore eval`: load a set into a temporary signet, run it
// through the server's retrieval, and write the report to a new directory
// outside any Git repository (docs/design/3.0/02-retrieval.md). The output
// carries no prompt text, and stdout only where it went and which sets ran.
func runEval(args []string, out, errout io.Writer) int {
	if len(args) > 0 && args[0] == "replay" {
		return runReplay(args[1:], out, errout)
	}
	f := flag.NewFlagSet("eval", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	setPath := f.String("set", "", "Evaluation set file")
	dir := f.String("out", "", "New output directory, outside any Git repository")
	corrections := f.String("corrections", "", "Corrections log, one JSON object per line")
	heldOut := f.Bool("held-out", false, "Also run the held-out split (once per release, on frozen code)")
	embedderFile := f.String("embedder", "", "JSON file holding a server configuration's \"embedder\" object; ranks hybrid instead of keyword-only")
	gate := f.String("gate", "rules", "The per-prompt gate: rules (2.x's) or fitted (needs --embedder)")
	secondStage := f.String("second-stage", "", "JSON file holding the fitted gate's \"second_stage\" object")
	signetPath := f.String("signet", "", "A signet.db whose own probe questions to run, read-only, instead of the public set")
	if err := f.Parse(args); err != nil || f.NArg() != 0 || (*setPath == "") == (*signetPath == "") || *dir == "" ||
		*signetPath != "" && (*heldOut || *corrections != "") ||
		(*gate != "rules" && *gate != "fitted") || (*gate == "fitted" && *embedderFile == "") || (*secondStage != "" && *gate != "fitted") {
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
	work, err := os.MkdirTemp("", "mandalore-eval-")
	if err != nil {
		return emit(out, api.Failure("eval.failed", "Cannot create a working directory: "+err.Error(), false))
	}
	defer os.RemoveAll(work)
	var set evaluation.Set
	var m *memory.Service
	var probes []evaluation.Question
	var warnings sqlstore.Warnings
	if *signetPath != "" {
		// The signet's own gate test: its probes, read-only; nothing in it
		// changes, and only IDs and figures reach the report.
		if m, err = openEvalSignet(*signetPath, &warnings); err != nil {
			return emit(out, api.Failure("input.invalid", "Cannot open the signet read-only: "+err.Error(), false))
		}
		if probes, set.SHA256, err = server.SignetProbes(m); err != nil {
			m.Close()
			return report(out, errout, warnings, api.Failure("eval.failed", "Cannot read the signet's probes: "+err.Error(), false))
		}
		if len(probes) == 0 {
			m.Close()
			return report(out, errout, warnings, api.Failure("input.invalid", "The signet has no probe questions yet: the droid's probe-questions job writes them.", false))
		}
	} else {
		if set, err = evaluation.Load(*setPath); err != nil {
			return report(out, errout, warnings, api.Failure("input.invalid", "Cannot read the set: "+err.Error(), false))
		}
		if m, err = evaluation.Build(&set, filepath.Join(work, "signet.db")); err != nil {
			return report(out, errout, warnings, api.Failure("eval.failed", "Cannot load the set: "+err.Error(), false))
		}
	}
	defer m.Close()
	m.CacheReads() // as the server does
	engine, model := server.EvaluationEngine(m), server.EvaluationModelVersion
	if *embedderFile != "" {
		var stop func()
		engine, model, stop, err = hybridEngine(m, *embedderFile, *gate == "fitted", *secondStage, work)
		if err != nil {
			if long := (*embedder.SocketTooLong)(nil); errors.As(err, &long) {
				whose := "its"
				if long.Model != "embedder" {
					whose = "the " + long.Model + "'s"
				}
				err = fmt.Errorf("%s socket path is %d bytes, over the %d a Unix socket allows; set TMPDIR to a shorter folder, such as /tmp", whose, long.Bytes, embedder.MaxSocketPath)
			}
			return report(out, errout, warnings, api.Failure("eval.failed", "Cannot run the embedder: "+err.Error(), false))
		}
		defer stop()
		// Interrupted, the run still stops its llama-server (macOS has no
		// parent-death signal) and removes its working directory.
		interrupted, finished := make(chan os.Signal, 1), make(chan struct{})
		signal.Notify(interrupted, os.Interrupt, syscall.SIGTERM)
		defer func() { signal.Stop(interrupted); close(finished) }()
		go func() {
			select {
			case <-interrupted:
				stop()
				m.Close()
				os.RemoveAll(work)
				os.Exit(130)
			case <-finished:
			}
		}()
	}
	questions, applied := probes, []evaluation.Correction(nil)
	if *signetPath == "" {
		if questions, applied, err = evaluation.ApplyCorrections(evaluation.Questions(&set, *heldOut), evaluation.Questions(&set, true), set.RecordIDs(), set.SHA256, log); err != nil {
			return report(out, errout, warnings, api.Failure("input.invalid", err.Error(), false))
		}
	}
	results, err := evaluation.Run(engine, questions)
	if err != nil {
		return report(out, errout, warnings, api.Failure("eval.failed", err.Error(), false))
	}
	sets := evaluation.Summarize(results)
	fallbacks := 0
	if f, ok := engine.(interface{ Fallbacks() int }); ok {
		fallbacks = f.Fallbacks()
	}
	gateVersion := server.EvaluationGateVersion
	if g, ok := engine.(interface{ GateVersion() string }); ok {
		gateVersion = g.GateVersion()
	}
	summary := evaluation.Summary{SetSHA256: set.SHA256, ModelVersion: model, MeaningFallbacks: fallbacks, GateVersion: gateVersion,
		HeldOut: *heldOut, Sets: sets, Curve: evaluation.Curve(sets), Corrections: applied}
	if err := evaluation.Write(*dir, summary, results); err != nil {
		code := "eval.failed"
		if errors.Is(err, evaluation.ErrInsideRepository) {
			code = "eval.output_refused"
		}
		return report(out, errout, warnings, api.Failure(code, err.Error(), false))
	}
	// The figures and correction notes stay in the files: stdout tends to
	// be pasted into logs and pull requests.
	names := make([]string, 0, len(sets))
	for name := range sets {
		names = append(names, name)
	}
	sort.Strings(names)
	return report(out, errout, warnings, api.Success(map[string]any{"out": *dir, "questions": len(results), "sets": names, "corrections": len(applied)}))
}

// openEvalSignet opens a signet given by path to rank its own records. A
// stale search index would make the figures too low without a word.
func openEvalSignet(path string, warnings *sqlstore.Warnings) (*memory.Service, error) {
	store, log, err := memory.OpenReportDB(path, filepath.Base(path), "")
	if err != nil {
		return nil, err
	}
	m := memory.ReportService(store, memory.Authorship{})
	stale, err := m.IndexStale()
	if err != nil {
		m.Close()
		return nil, err
	}
	warnings.Add(log)
	if stale {
		warnings.Say(log.StaleIndex())
	}
	return m, nil
}

// hybridEngine starts the embedder file configures (a supervised
// llama-server with its state in work, or a loopback endpoint), waits for
// it, embeds the set's signet and returns the hybrid engine, the model
// version and a stop function. With fitted, the shipped fitted gate decides
// the per-prompt context, asking the second stage judgeFile configures, if
// any.
func hybridEngine(m *memory.Service, file string, fitted bool, judgeFile, work string) (evaluation.Engine, string, func(), error) {
	state := filepath.Join(work, "state")
	if err := os.Mkdir(state, 0700); err != nil {
		return nil, "", nil, err
	}
	sup, err := startModel(file, "embedder", state, embedder.NewSupervisor)
	if err != nil {
		return nil, "", nil, err
	}
	if !fitted {
		engine, err := server.EvaluationEngineHybrid(context.Background(), m, sup.Client())
		if err != nil {
			sup.Stop()
			return nil, "", nil, err
		}
		return engine, sup.Version(), sup.Stop, nil
	}
	// The fit is for one model; any other makes its scores meaningless.
	fit, err := retrieval.Fitted()
	if err != nil {
		sup.Stop()
		return nil, "", nil, err
	}
	if sup.Version() != fit.ModelVersion {
		sup.Stop()
		return nil, "", nil, fmt.Errorf("the fitted gate was fitted for %s, not this embedder's %s", fit.ModelVersion, sup.Version())
	}
	stop := sup.Stop
	var judge *embedder.Client
	judgeVersion := ""
	if judgeFile != "" {
		j, err := startModel(judgeFile, "second_stage", state, embedder.NewJudgeSupervisor)
		if err != nil {
			sup.Stop()
			return nil, "", nil, err
		}
		judge, judgeVersion, stop = j.Client(), j.Version(), func() { j.Stop(); sup.Stop() }
	}
	// The evaluation's second-stage deadline is generous, as its embedding
	// deadline is, so a slow machine measures the same gate as a fast one.
	engine, err := server.EvaluationEngineFitted(context.Background(), m, sup.Client(), judge, judgeVersion, 30*time.Second)
	if err != nil {
		stop()
		return nil, "", nil, err
	}
	return engine, sup.Version(), stop, nil
}

// unwrapObject returns the value of raw's only key when raw is an object
// with exactly that one key, object, once; anything else (another key, a
// second key, the key twice) is left to the strict decode, which refuses
// it.
func unwrapObject(raw []byte, object string) ([]byte, bool) {
	d := json.NewDecoder(bytes.NewReader(raw))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return nil, false
	}
	if t, err := d.Token(); err != nil || t != object {
		return nil, false
	}
	var inner json.RawMessage
	if err := d.Decode(&inner); err != nil {
		return nil, false
	}
	if t, err := d.Token(); err != nil || t != json.Delim('}') {
		return nil, false
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, false
	}
	return inner, true
}

// startModel starts the model a file's object configures and waits until
// it is up.
func startModel(file, object, state string, supervise func(*embedder.Config, string) (*embedder.Supervisor, error)) (*embedder.Supervisor, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	// The object itself, or wrapped as {"embedder": {...}}, the form
	// bin/fetch-embedder prints and the server's configuration holds.
	if inner, ok := unwrapObject(raw, object); ok {
		raw = inner
	}
	var cfg embedder.Config
	if err := strictjson.Decode(raw, &cfg, 1<<16); err != nil {
		article := "a"
		if object == "embedder" {
			article = "an"
		}
		return nil, fmt.Errorf("the %s file isn't %s %s object", object, article, object)
	}
	sup, err := supervise(&cfg, state)
	if err != nil {
		return nil, err
	}
	sup.Start()
	deadline := time.Now().Add(3 * time.Minute)
	for !sup.Status().Up {
		if st := sup.Status(); st.Refused || time.Now().After(deadline) {
			sup.Stop()
			return nil, fmt.Errorf("not up: %s", st.Message)
		}
		time.Sleep(100 * time.Millisecond)
	}
	return sup, nil
}
