package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/portable"
)

// signetDBCommands are the 3.0 SQLite signet commands. They take names that
// don't clash with the 2.x checkout commands under "signet" until the 3.0.0
// release retires those.
var signetDBCommands = map[string]func([]string, io.Writer) int{
	"create-db": runSignetCreateDB,
	"check":     runSignetCheck,
	"export":    runSignetExport,
	"import":    runSignetImport,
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

// runSignetCreateDB creates an empty SQLite signet (signet.db) with a new
// server device.
func runSignetCreateDB(args []string, out io.Writer) int {
	f := flag.NewFlagSet("signet create-db", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	to := f.String("to", "", "New signet.db path")
	name := f.String("name", "", "Signet name")
	label := f.String("device-label", "", "Label for the server's device")
	if err := f.Parse(args); err != nil || f.NArg() != 0 || *to == "" || *name == "" || *label == "" {
		return bad(out, "signet create-db requires --to FILE, --name NAME and --device-label LABEL")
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
