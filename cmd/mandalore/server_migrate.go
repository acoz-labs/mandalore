package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/binding"
	"github.com/acoz-labs/mandalore/internal/cutover"
)

// The 1.x client steps stay. Moving 1.x clones onto a Git-backed 2.x server
// (init and verify) left with that server: a 1.x user reaches 3.0 through a
// 2.x release, then mandalore migrate from-2x.
const migrateUsage = "Use server migrate preflight --clone PATH [--format json|text] or retire --clone PATH --server URL [--native HARNESS=HOME,BINARY]..."

// disableLegacy is the retire step that runs native commands; tests stub it.
var disableLegacy cutover.Disabler = cutover.DisableLegacyConnection

func runMigrate(ctx context.Context, args []string, out io.Writer) int {
	if len(args) == 0 {
		return bad(out, migrateUsage)
	}
	f := flag.NewFlagSet("server migrate "+args[0], flag.ContinueOnError)
	f.SetOutput(io.Discard)
	clone := f.String("clone", "", "1.x clone")
	format := f.String("format", "json", "json or text")
	serverURL := f.String("server", "", "2.0 server URL")
	var profiles []cutover.NativeProfile
	f.Func("native", "HARNESS=HOME,BINARY", func(v string) error {
		harness, paths, _ := strings.Cut(v, "=")
		home, binary, _ := strings.Cut(paths, ",")
		if !slices.Contains(cutover.LegacyHarnesses, harness) || !filepath.IsAbs(home) || !filepath.IsAbs(binary) {
			return errors.New("--native takes HARNESS=HOME,BINARY with absolute paths")
		}
		profiles = append(profiles, cutover.NativeProfile{Harness: harness, Home: home, Binary: binary})
		return nil
	})
	allowed := map[string][]string{
		"preflight": {"clone", "format"},
		"retire":    {"clone", "server", "native"},
	}[args[0]]
	ok := allowed != nil && f.Parse(args[1:]) == nil && f.NArg() == 0
	f.Visit(func(fl *flag.Flag) { ok = ok && slices.Contains(allowed, fl.Name) })
	if !ok {
		return bad(out, migrateUsage)
	}
	switch args[0] {
	case "preflight":
		if *clone == "" || (*format != "json" && *format != "text") {
			return bad(out, migrateUsage)
		}
		return runPreflight(ctx, *clone, *format, out)
	case "retire":
		if *clone == "" || *serverURL == "" {
			return bad(out, "Use server migrate retire --clone PATH --server URL [--native HARNESS=HOME,BINARY]...")
		}
		r, err := cutover.Retire(ctx, *clone, *serverURL, profiles, disableLegacy)
		if err != nil {
			return migrateFailure(out, "Retire", err)
		}
		return emit(out, api.Success(r))
	}
	return bad(out, migrateUsage)
}

// migrateFailure reports a refusal, which wrote nothing, or a stop after a
// write, which says what was written and asks for inspection before retrying.
func migrateFailure(out io.Writer, command string, err error) int {
	var partial *cutover.PartialError
	if errors.As(err, &partial) {
		return emit(out, api.Failure("migrate.incomplete", command+" stopped after writing: "+err.Error()+".", true))
	}
	return emit(out, api.Failure("migrate.refused", command+" refused; no signet, remote, configuration or native profile was changed: "+err.Error()+".", false))
}

// runPreflight exits 0 when the clone is clean, 1 when blocked and 2 when it
// cannot be inspected.
func runPreflight(ctx context.Context, clone, format string, out io.Writer) int {
	path, err := binding.DefaultPath()
	if err != nil {
		path = ""
	}
	r, err := cutover.Preflight(ctx, clone, path)
	if err != nil {
		if format == "text" {
			fmt.Fprintf(out, "Preflight error: %s.\n", err)
		} else {
			_ = json.NewEncoder(out).Encode(api.Failure("preflight.error", "Preflight could not inspect the clone: "+err.Error()+".", false))
		}
		return 2
	}
	if format == "text" {
		device := r.DeviceID
		if device == "" {
			device = "unknown (no binding names this clone)"
		}
		verdict := "clean: safe to retire"
		if !r.Clean {
			verdict = "blocked"
		}
		fmt.Fprintf(out, "Signet %s, device %s: %s\n", r.SignetID, device, verdict)
		for _, b := range r.Blockers {
			fmt.Fprintf(out, "  - %s\n", b)
		}
	} else if err := json.NewEncoder(out).Encode(api.Success(r)); err != nil {
		return 2
	}
	if !r.Clean {
		return 1
	}
	return 0
}
