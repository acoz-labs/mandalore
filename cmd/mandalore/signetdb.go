package main

import (
	"flag"
	"io"
	"os"
	"path/filepath"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/memory"
)

// signetDBCommands are the 3.0 SQLite signet commands. They take names that
// don't clash with the 2.x checkout commands under "signet" until the 3.0.0
// release retires those.
var signetDBCommands = map[string]func([]string, io.Writer) int{
	"create-db": runSignetCreateDB,
	"check":     runSignetCheck,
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
