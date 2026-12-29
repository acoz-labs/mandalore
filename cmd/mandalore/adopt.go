package main

import (
	"errors"
	"flag"
	"io"
	"time"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/server"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
)

const adoptUsage = "Use adopt add|remove|repin|list --config FILE [--signet SLUG] …: register, remove, re-pin or list adoption sources (docs/server.md, Adoption)."

// runAdopt serves `mandalore adopt …`: the owner's commands for adoption
// sources, which no tool can reach.
func runAdopt(args []string, out, errout io.Writer) int {
	if len(args) == 0 {
		return bad(out, adoptUsage)
	}
	f := flag.NewFlagSet("adopt "+args[0], flag.ContinueOnError)
	f.SetOutput(io.Discard)
	config := f.String("config", "", "Server configuration file")
	signet := f.String("signet", "", "Signet slug")
	var add server.AdoptAddInput
	var repin server.AdoptRepinInput
	inContext := f.String("in-context", "", "on or off")
	switch args[0] {
	case "add":
		f.StringVar(&add.ID, "id", "", "Source ID")
		f.StringVar(&add.Name, "name", "", "Name")
		f.StringVar(&add.Description, "description", "", "Description")
		f.StringVar(&add.Adapter, "adapter", "", "signet2, git, folder or push")
		f.StringVar(&add.Mode, "mode", "", "canon or legacy")
		f.StringVar(&add.Locator, "locator", "", "Credential-free Git URL")
		f.StringVar(&add.Branch, "branch", "", "Branch (signet2)")
		f.StringVar(&add.ExpectedSignetID, "expected-signet-id", "", "The 2.x signet's ID (signet2)")
		f.StringVar(&add.Pin, "pin", "", "Commit (git) or digest (legacy folder)")
	case "repin":
		f.StringVar(&repin.Pin, "pin", "", "New commit or digest")
		f.BoolVar(&repin.ClearPin, "clear-pin", false, "A legacy folder takes its next digest")
		f.BoolVar(&repin.Resume, "resume", false, "Resume a paused source")
	case "remove", "list":
	default:
		return bad(out, adoptUsage)
	}
	var rest []string
	err := f.Parse(args[1:])
	for err == nil && f.NArg() > 0 {
		rest = append(rest, f.Arg(0))
		err = f.Parse(f.Args()[1:])
	}
	want := map[string]int{"add": 0, "list": 0, "remove": 1, "repin": 1}[args[0]]
	if err != nil || *config == "" || len(rest) != want {
		return bad(out, adoptUsage)
	}
	switch *inContext {
	case "":
	case "on", "off":
		v := *inContext == "on"
		if args[0] == "add" {
			add.InContext = &v
		} else if args[0] == "repin" {
			repin.InContext = &v
		} else {
			return bad(out, adoptUsage)
		}
	default:
		return bad(out, "--in-context is on or off")
	}
	c, err := server.LoadConfig(*config)
	if err != nil {
		return emit(out, api.Failure("input.invalid", err.Error(), false))
	}
	var result any
	var warnings sqlstore.Warnings
	switch args[0] {
	case "add":
		result, err = server.AdoptAdd(c, *signet, add, time.Now())
	case "remove":
		result, err = server.AdoptRemove(c, *signet, rest[0])
	case "repin":
		result, err = server.AdoptRepin(c, *signet, rest[0], repin)
	case "list":
		result, err = server.AdoptList(c, *signet, &warnings)
	}
	if err != nil {
		return report(out, errout, warnings, adoptFailure(err))
	}
	return report(out, errout, warnings, api.Success(result))
}

func adoptFailure(err error) api.Envelope {
	if errors.Is(err, memory.ErrWriterBusy) {
		out := api.Failure("store.busy", err.Error(), false)
		out.Error.Retryable = true
		return out
	}
	return api.Failure("adopt.failed", err.Error(), false)
}
