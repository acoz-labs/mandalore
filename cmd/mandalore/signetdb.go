package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/portable"
)

// signetCommands are the SQLite signet commands.
var signetCommands = map[string]func([]string, io.Writer) int{
	"create": runSignetCreate,
	"check":  runSignetCheck,
	"export": runSignetExport,
	"import": runSignetImport,
}

// signetRemoved answers a 2.x signet command 3.0 removed or renamed.
var signetRemoved = map[string]string{
	"create-db": "signet create-db was renamed to signet create in 3.0.",
	"bind":      "signet bind (a 2.x checkout's binding) was removed in 3.0; use a 2.x binary.",
}

// runSignet serves `mandalore signet`.
func runSignet(args []string, out io.Writer) int {
	if len(args) == 0 {
		return bad(out, "missing signet command; use --help")
	}
	if args[0] == "--help" || args[0] == "-h" || args[0] == "help" {
		if _, err := io.WriteString(out, help); err != nil {
			return 1
		}
		return 0
	}
	if args[0] == "create" {
		for _, arg := range args[1:] {
			if name, _, _ := strings.Cut(strings.TrimLeft(arg, "-"), "="); strings.HasPrefix(arg, "-") && name == "repository" {
				return emit(out, api.Failure("operation.unknown", "signet create --repository (a 2.x checkout) was removed in 3.0: signet create now makes a signet.db with --to FILE; use a 2.x binary for a checkout.", false))
			}
		}
	}
	if command, ok := signetCommands[args[0]]; ok {
		return command(args[1:], out)
	}
	if message, ok := signetRemoved[args[0]]; ok {
		return emit(out, api.Failure("operation.unknown", message, false))
	}
	if strings.HasPrefix(args[0], "upgrade") {
		return emit(out, api.Failure("operation.unknown", "The 2.x format upgrade was removed in 3.0; use a 2.x binary.", false))
	}
	return emit(out, api.Failure("operation.unknown", "Unknown signet command; use --help.", false))
}

// runSignetExport writes a SQLite signet to a new archive. It reads one
// consistent snapshot, so it can run beside the server.
func runSignetExport(args []string, out io.Writer) int {
	usage := "signet export requires a signet.db path and --out FILE (a new file)"
	if len(args) < 1 || args[0] == "" || args[0][0] == '-' {
		return bad(out, usage)
	}
	f := flag.NewFlagSet("signet export", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	to := f.String("out", "", "New archive file")
	if err := f.Parse(args[1:]); err != nil || f.NArg() != 0 || *to == "" {
		return bad(out, usage)
	}
	file, err := os.OpenFile(*to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return emit(out, api.Failure("signet.export_failed", "Cannot create the archive; it must be a new file.", false))
	}
	// The whole-graph check runs first, but never stops the export: an
	// export is the owner's way out of a damaged signet, and import refuses
	// an invalid graph (#301). Its error can quote content, so the result
	// only says whether it passed.
	validation := "clean"
	if check, err := memory.CheckDB(args[0]); err != nil || !check.OK() {
		validation = "failed; run mandalore signet check on the signet"
	}
	// Entries are staged beside the archive, which this command owns.
	m, err := portable.Export(context.Background(), args[0], file, filepath.Dir(*to))
	if err = errors.Join(err, file.Sync(), file.Close()); err != nil {
		os.Remove(*to) // only the file this command created
		return emit(out, api.Failure("signet.export_failed", "The export failed and its file was removed: "+err.Error(), false))
	}
	result := summary(m, *to)
	result["validation"] = validation
	return emit(out, api.Success(result))
}

// runSignetImport loads an archive into DIR/signet.db, which must not exist.
func runSignetImport(args []string, out io.Writer) int {
	usage := "signet import requires an archive path and --into DIR (with no signet.db in it)"
	if len(args) < 1 || args[0] == "" || args[0][0] == '-' {
		return bad(out, usage)
	}
	f := flag.NewFlagSet("signet import", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	into := f.String("into", "", "Directory for the new signet.db")
	if err := f.Parse(args[1:]); err != nil || f.NArg() != 0 || *into == "" {
		return bad(out, usage)
	}
	archive, err := os.Open(args[0])
	if err != nil {
		return emit(out, api.Failure("signet.import_failed", "Cannot read the archive.", false))
	}
	defer archive.Close()
	path := filepath.Join(*into, "signet.db")
	m, err := portable.Import(context.Background(), archive, path)
	if err != nil {
		return emit(out, api.Failure("signet.import_failed", "Nothing was imported: "+err.Error(), false))
	}
	return emit(out, api.Success(summary(m, path)))
}

func summary(m portable.Manifest, path string) map[string]any {
	rows := map[string]int{}
	for name, t := range m.Tables {
		rows[name] = t.Rows
	}
	return map[string]any{"path": path, "signet_id": m.SignetID, "name": m.Name, "format_version": m.FormatVersion, "rows": rows, "blobs": m.Blobs}
}

// runSignetCreate creates an empty SQLite signet (signet.db) with a new
// server device.
func runSignetCreate(args []string, out io.Writer) int {
	f := flag.NewFlagSet("signet create", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	to := f.String("to", "", "New signet.db path")
	name := f.String("name", "", "Signet name")
	label := f.String("device-label", "", "Label for the server's device")
	if err := f.Parse(args); err != nil || f.NArg() != 0 || *to == "" || *name == "" || *label == "" {
		return bad(out, "signet create requires --to FILE, --name NAME and --device-label LABEL")
	}
	if err := os.MkdirAll(filepath.Dir(*to), 0700); err != nil {
		return emit(out, api.Failure("signet.create_failed", "Cannot create the signet's folder: "+err.Error(), false))
	}
	device := memory.NewID("device")
	s, err := memory.CreateDB(*to, memory.CreateDBInput{Name: *name, DeviceID: device, DeviceLabel: *label})
	if err != nil {
		return emit(out, api.Failure("signet.create_failed", "Cannot create the signet: "+err.Error(), false))
	}
	defer s.Close()
	return emit(out, api.Success(map[string]string{"signet_id": s.Signet.ID, "name": s.Signet.Name, "device_id": device, "path": s.Root}))
}

// runSignetCheck checks a SQLite signet without changing it.
func runSignetCheck(args []string, out io.Writer) int {
	if len(args) != 1 || args[0] == "" || args[0][0] == '-' {
		return bad(out, "signet check requires one signet.db path")
	}
	report, err := memory.CheckDB(args[0])
	if err != nil {
		return emit(out, api.Failure("signet.unreadable", "Cannot check the signet: "+err.Error(), false))
	}
	if !report.OK() {
		failed := api.Failure("signet.check_failed", "The signet failed its checks; see result.", false)
		failed.Result = report
		return emit(out, failed)
	}
	return emit(out, api.Success(report))
}
