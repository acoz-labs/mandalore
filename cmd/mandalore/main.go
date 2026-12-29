package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"unicode"

	"github.com/acoz-labs/mandalore/internal/extract"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/server"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
)

var version = "0.0.0-dev"
var sourceCommit = "" // Stamped only by the pinned exact-source release builder.

const help = `Mandalore — durable memory across tools

  mandalore serve --config FILE                  Single-writer MCP server for configured signets
  mandalore server status --config FILE          Per-signet backup stream, adoption sources and health
  mandalore server owner enroll --config FILE [--replace]
                                                 Print a one-time, 10-minute owner passkey enrollment link
  mandalore server clients list --config FILE [--format json|text]
                                                 Approved, expired and pending OAuth installations with their grants
  mandalore server clients label --config FILE --installation ID TEXT
                                                 Name an installation; an empty TEXT removes the label
  mandalore server clients prune --config FILE   Remove expired installations now
  mandalore server clients revoke --config FILE --client ID|--installation ID
  mandalore server clients set-scope --config FILE --client ID|--installation ID --scope read|read-write [--signet SLUG]
  mandalore server clients role --config FILE --installation ID --role agent|droid
  mandalore upkeep revert --config FILE [--signet SLUG] JOB
  mandalore upkeep revert --requeue --config FILE [--signet SLUG] JOB...
  mandalore upkeep changes --config FILE [--signet SLUG] --since TIME
  mandalore chaincode import-bookmarks --config FILE [--signet SLUG] --bounty KIND:ID FILE
                                                 Import a bookmark export (Netscape HTML) as bookmark chain codes
                                                 and one record citing them; nothing is fetched
  mandalore adopt add --config FILE [--signet SLUG] --id ID --name TEXT --description TEXT --adapter signet2|git|folder|push
                      [--mode canon|legacy] [--locator URL] [--branch NAME] [--expected-signet-id ID] [--pin VALUE] [--in-context on|off]
                                                 Register an adoption source; a push source's ingest token is printed once
  mandalore adopt repin --config FILE [--signet SLUG] [--pin VALUE | --clear-pin] [--resume] [--in-context on|off] ID
  mandalore adopt remove --config FILE [--signet SLUG] ID
                                                 Revoke a source's ingest tokens and delete all its items in one step
  mandalore adopt list --config FILE [--signet SLUG]
  mandalore server migrate preflight --clone PATH [--format json|text]
                                                 Read-only 1.x clone check: exit 0 clean, 1 blocked, 2 error
  mandalore server migrate retire --clone PATH --server URL [--native HARNESS=HOME,BINARY]...
                                                 Disable 1.x connections, write RETIRED.md, make the clone read-only
  mandalore server install-launchd --config FILE [--label LABEL] [--secrets-wrapper PATH]
                                                 macOS: print the KeepAlive agent plist, ask, then write and load it;
                                                 a backup's secrets come through the wrapper, never the plist
  mandalore server uninstall-launchd [--label LABEL]
                                                 macOS: ask, then unload the agent and remove its plist
  mandalore menu [--plain]                       Guided CLI installation, update and rollback
  mandalore operations                          JSON schemas and implemented operations
  mandalore version                             Runtime/protocol version
  mandalore release inspect [--version VERSION | --candidate DIR]
  mandalore release plan [--version VERSION | --candidate DIR | --retained SHA256] --prefix DIR
  mandalore release apply < reviewed-plan.json
  mandalore release apply < PREFIX/lib/mandalore/pending.json
  mandalore release install [--version VERSION | --candidate DIR | --retained SHA256] [--prefix DIR] [--plain]
  mandalore signet create --to FILE --name NAME --device-label LABEL
                                                 Create a 3.0 SQLite signet (signet.db) with its server device
  mandalore signet check FILE                    Check a SQLite signet without changing it
  mandalore signet export FILE --out ARCHIVE    Export a SQLite signet to a new portable archive (.tar.zst)
  mandalore signet import ARCHIVE --into DIR    Import an archive into a new DIR/signet.db; never merges
  mandalore migrate from-2x --config FILE --slug SLUG --to DIR [--no-remote-check REASON]
                                                 Migrate a stopped 2.x server's signet to signet.db; writes nothing in 2.x
  mandalore migrate verify DIR                   Re-check every migrated signet under DIR against its archived 2.x files
  mandalore backup restore --config FILE --stream NAME --to DIR [--at TIME] [--destination NAME] [--max-object BYTES]
                                                 Restore a 3.0 database from its encrypted backup, verifying every object
  mandalore backup drill --config FILE --stream NAME [--destination NAME] [--max-object BYTES]
                                                 Restore into a temporary directory, compare with the live database, record health
  mandalore eval --set FILE --out DIR [--corrections FILE] [--held-out] [--embedder FILE]
                                                 Run an evaluation set; write summary.json and questions.jsonl to a new DIR outside any Git repository
  mandalore eval replay --signet DATABASE --embedder FILE --prompt-file FILE [--given ID,...] [--out DIR]
                                                 Replay the meaning gate's answer to one prompt on a private copy of a signet
  mandalore call OPERATION --config FILE [--signet SLUG] [--read-only] < input.json
                                                 Run a catalog operation on a configured signet, as the owner
  mandalore call release_inspect|release_plan|release_apply < input.json

call reads its JSON input from stdin; mandalore operations lists each
operation's schema. It writes as the configuration's owner on the signet's
server device, and refuses a signet whose schema is older than this binary:
start the server on this binary first, which upgrades it.
The 2.x checkout commands (memory, foundling, signet bind, export preview,
retention review, the format upgrade) and the 1.x conversion (migration) were
removed in 3.0; use a 2.x binary for a 2.x checkout or 1.x data.
Release inspection/planning are read-only; apply changes only the selected CLI installation.
Release install/menu use default-No previews.
Publication uses separate maintainer acceptance/release gates; local builds are not releases.
`

func main() {
	// The extraction child (internal/extract) is this binary started by
	// the server; it reads its request from stdin and nothing else.
	if len(os.Args) == 2 && os.Args[1] == "extract" {
		os.Exit(extract.Child(os.Stdin, os.Stdout, extractBuild()))
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	go func() { <-ctx.Done(); _ = os.Stdin.Close() }()
	code := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func emit(out io.Writer, v api.Envelope) int {
	if err := json.NewEncoder(out).Encode(v); err != nil {
		return 1
	}
	return api.ExitCode(v)
}

// report emits a reporting command's envelope with its warnings, which also
// go to errout, for someone who reads only the result.
func report(out, errout io.Writer, warnings sqlstore.Warnings, v api.Envelope) int {
	warn(errout, warnings)
	v.Warnings = warnings
	return emit(out, v)
}

func warn(errout io.Writer, warnings sqlstore.Warnings) {
	for _, w := range warnings {
		// It can name a file or folder, so nothing that moves a terminal's
		// cursor or reorders its text gets through.
		fmt.Fprintln(errout, "warning: "+strings.Map(func(r rune) rune {
			if unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) {
				return '?'
			}
			return r
		}, w))
	}
}

func bad(out io.Writer, message string) int {
	return emit(out, api.Failure("input.invalid", message, false))
}

func run(ctx context.Context, args []string, input io.Reader, out, errout io.Writer) int {
	if len(args) > 0 && args[0] == "serve" {
		return runServe(ctx, args[1:], out, errout)
	}
	if len(args) > 0 && args[0] == "server" {
		return runServer(ctx, args[1:], input, out, errout)
	}
	if len(args) > 0 && args[0] == "release" {
		return runRelease(ctx, args[1:], input, out)
	}
	if len(args) > 0 && args[0] == "backup" {
		return runBackup(ctx, args[1:], out, errout)
	}
	if len(args) > 0 && args[0] == "eval" {
		return runEval(args[1:], out, errout)
	}
	if len(args) > 0 && args[0] == "upkeep" {
		return runUpkeep(args[1:], out, errout)
	}
	if len(args) > 0 && args[0] == "chaincode" {
		return runChaincode(args[1:], out)
	}
	if len(args) > 0 && args[0] == "adopt" {
		return runAdopt(args[1:], out, errout)
	}
	if len(args) > 0 && args[0] == "migrate" {
		return runMigrate3(ctx, args[1:], out, errout)
	}
	if len(args) > 0 && args[0] == "signet" {
		return runSignet(args[1:], out, errout)
	}
	if len(args) > 0 && removedCommands[args[0]] {
		return emit(out, api.Failure("operation.unknown", "mandalore "+args[0]+" was removed in 3.0; use a 2.x binary.", false))
	}
	if len(args) > 0 && args[0] == "call" {
		return runCall(ctx, args[1:], input, out, errout)
	}
	if len(args) > 0 && args[0] == "menu" {
		return runMenu(ctx, args[1:], input, out)
	}
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		_, err := io.WriteString(out, help)
		if err != nil {
			return 1
		}
		return 0
	}
	if args[0] == "version" || args[0] == "--version" {
		if len(args) != 1 {
			return bad(out, "version takes no arguments")
		}
		info, err := runtimeMetadata()
		if err != nil {
			return emit(out, api.Failure("runtime.invalid", "Cannot inspect embedded runtime metadata.", false))
		}
		return emit(out, api.Success(info))
	}
	if args[0] == "operations" {
		if len(args) != 1 {
			return bad(out, "operations takes no arguments")
		}
		return emit(out, api.Success(map[string]any{"operations": api.Catalog(), "max_input_bytes": api.MaxInputBytes, "max_output_bytes": api.MaxOutputBytes, "notice": "Result schemas describe the semantic result within the common protocol envelope; setup operations are CLI-only. Mutations are not exactly-once; inspect ambiguous outcomes before retrying."}))
	}
	return emit(out, api.Failure("operation.unknown", "Unknown command; use --help.", false))
}

// removedCommands are the 2.x checkout and 1.x commands 3.0 removed.
var removedCommands = map[string]bool{"memory": true, "foundling": true, "migration": true, "export": true}

// runCall serves `mandalore call`: one catalog operation, on a configured
// signet when the operation needs one.
func runCall(ctx context.Context, args []string, input io.Reader, out, errout io.Writer) int {
	if len(args) == 0 || args[0] == "" || args[0][0] == '-' {
		if len(args) > 0 && (args[0] == "--help" || args[0] == "-h") {
			_, err := io.WriteString(out, help)
			if err != nil {
				return 1
			}
			return 0
		}
		return bad(out, "missing operation; use --help")
	}
	name := args[0]
	var selected *api.Operation
	for _, op := range api.Catalog() {
		if op.Name == name {
			selected = &op
			break
		}
	}
	if selected == nil {
		return emit(out, api.Failure("operation.unknown", "Unknown operation; inspect the operation catalog (mandalore operations). The 2.x checkout and 1.x operations were removed in 3.0; use a 2.x binary.", false))
	}
	for _, arg := range args[1:] {
		if name, _, _ := strings.Cut(strings.TrimLeft(arg, "-"), "="); strings.HasPrefix(arg, "-") && (name == "binding" || name == "binding-sha256" || name == "signet-id") {
			return emit(out, api.Failure("operation.unknown", "call --"+name+" (a 2.x checkout's binding) was removed in 3.0; give --config FILE, or use a 2.x binary for a checkout.", false))
		}
	}
	f := flag.NewFlagSet("call", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	config := f.String("config", "", "Server configuration file")
	slug := f.String("signet", "", "Signet slug")
	readOnly := f.Bool("read-only", false, "Reject mutations")
	if err := f.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, err := io.WriteString(out, help)
			if err != nil {
				return 1
			}
			return 0
		}
		return bad(out, "Invalid flags or missing values; use --help.")
	}
	if f.NArg() != 0 {
		return bad(out, "Unexpected positional arguments.")
	}
	if !selected.RequiresBinding && (*config != "" || *slug != "") {
		return bad(out, name+" needs no signet; drop --config and --signet.")
	}
	if selected.RequiresBinding && *config == "" {
		return bad(out, name+" needs a signet: give --config FILE, and --signet SLUG when the configuration has several.")
	}
	if ctx.Err() != nil {
		return emit(out, api.Failure("operation.cancelled", "Operation cancelled before execution.", false))
	}
	if *readOnly && !selected.ReadOnly {
		return emit(out, api.Failure("operation.read_only", "Mutations are disabled for this connection.", false))
	}
	var service *memory.Service
	var warnings sqlstore.Warnings
	if selected.RequiresBinding {
		c, err := server.LoadConfig(*config)
		if err != nil {
			return bad(out, err.Error())
		}
		if selected.ReadOnly {
			service, err = server.OpenCLIReport(c, *slug, name == "memory_compile", &warnings)
		} else {
			service, err = server.OpenCLISignet(c, *slug)
		}
		if errors.Is(err, server.ErrSchemaNotUpgraded) || errors.Is(err, sqlstore.ErrOlderSchema) {
			return report(out, errout, warnings, api.Failure("signet.schema_older", err.Error(), false))
		}
		if err != nil {
			return report(out, errout, warnings, api.Failure("signet.unavailable", err.Error(), false))
		}
		defer service.Close()
	}
	raw, err := io.ReadAll(io.LimitReader(input, api.MaxInputBytes+1))
	if ctx.Err() != nil {
		return emit(out, api.Failure("operation.cancelled", "Input cancelled before execution.", false))
	}
	if err != nil {
		return bad(out, "Could not read structured input.")
	}
	return report(out, errout, warnings, api.New(service, *readOnly).Call(ctx, name, raw))
}
