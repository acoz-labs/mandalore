package main

import (
	"context"
	"flag"
	"io"
	"path/filepath"
	"time"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/backup"
	"github.com/acoz-labs/mandalore/internal/serverdb"
)

// runBackup is `mandalore backup`: restore a stream by hand, or run the
// restore drill (docs/design/3.0/03-history-and-portability.md). Until the
// server serves signet.db, the backup's configuration is its own file.
func runBackup(ctx context.Context, args []string, out io.Writer) int {
	if len(args) == 0 {
		return bad(out, "backup requires restore or drill")
	}
	f := flag.NewFlagSet("backup "+args[0], flag.ContinueOnError)
	f.SetOutput(io.Discard)
	config := f.String("config", "", "Backup configuration")
	stream := f.String("stream", "", "Stream: a signet slug, or server")
	dest := f.String("destination", "", "Destination name; the first when omitted")
	// load returns the configuration and destination, or the exit code of
	// the failure it has already reported.
	load := func() (backup.Config, backup.Destination, int) {
		cfg, err := backup.LoadConfig(*config)
		if err != nil {
			return cfg, backup.Destination{}, emit(out, api.Failure("backup.config_invalid", err.Error(), false))
		}
		for _, d := range cfg.Destinations {
			if *dest == "" || d.Name == *dest {
				return cfg, d, -1
			}
		}
		return cfg, backup.Destination{}, bad(out, "no destination by that name")
	}
	switch args[0] {
	case "restore":
		to := f.String("to", "", "New directory for the restored database")
		at := f.String("at", "", "Restore to the last point sealed at or before this RFC 3339 time")
		if err := f.Parse(args[1:]); err != nil || f.NArg() != 0 || *config == "" || *stream == "" || *to == "" {
			return bad(out, "backup restore requires --config FILE --stream NAME --to DIR [--at TIME] [--destination NAME]")
		}
		var target backup.Target
		if *at != "" {
			t, err := time.Parse(time.RFC3339Nano, *at)
			if err != nil {
				return bad(out, "--at requires an RFC 3339 time")
			}
			target.At = t
		}
		cfg, d, code := load()
		if code >= 0 {
			return code
		}
		keys, err := cfg.LoadKeys(false)
		if err != nil {
			return emit(out, api.Failure("backup.keys_unavailable", err.Error(), false))
		}
		store, err := d.Open()
		if err != nil {
			return emit(out, api.Failure("backup.destination_unavailable", err.Error(), false))
		}
		file := filepath.Join(*to, *stream+".db")
		p, err := backup.Restore(ctx, store, *stream, keys, target, file)
		if err != nil {
			failed := api.Failure("backup.restore_failed", err.Error(), false)
			failed.Result = map[string]any{"last_verified": p}
			return emit(out, failed)
		}
		return emit(out, api.Success(map[string]any{"path": file, "point": p}))
	case "drill":
		serverDB := f.String("server-db", "", "server.db holding backup state")
		live := f.String("database", "", "The live database to compare with")
		if err := f.Parse(args[1:]); err != nil || f.NArg() != 0 || *config == "" || *stream == "" || *serverDB == "" || *live == "" {
			return bad(out, "backup drill requires --config FILE --server-db FILE --stream NAME --database FILE [--destination NAME]")
		}
		cfg, d, code := load()
		if code >= 0 {
			return code
		}
		keys, err := cfg.LoadKeys(false)
		if err != nil {
			return emit(out, api.Failure("backup.keys_unavailable", err.Error(), false))
		}
		state, err := serverdb.Open(ctx, *serverDB)
		if err != nil {
			return emit(out, api.Failure("backup.state_unavailable", err.Error(), false))
		}
		defer state.Close()
		r := backup.Drill(ctx, cfg, keys, state, d, *stream, *live, *stream != "server")
		if !r.OK {
			failed := api.Failure("backup.drill_failed", "The restore drill failed; see result.", false)
			failed.Result = r
			return emit(out, failed)
		}
		return emit(out, api.Success(r))
	}
	return bad(out, "unknown backup subcommand; use restore or drill")
}
