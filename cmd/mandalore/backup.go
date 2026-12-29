package main

import (
	"context"
	"flag"
	"io"
	"path/filepath"
	"time"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/backup"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/server"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
)

// objectLimit is the live bound on a restored object; tests shrink it to
// stand for the default cap without writing gigabytes.
var objectLimit = backup.ObjectLimit

// runBackup is `mandalore backup`: restore a stream by hand, or run the
// restore drill (docs/design/3.0/03-history-and-portability.md). Both read
// the backup section of the server's configuration.
func runBackup(ctx context.Context, args []string, out, errout io.Writer) int {
	if len(args) == 0 {
		return bad(out, "backup requires restore or drill")
	}
	f := flag.NewFlagSet("backup "+args[0], flag.ContinueOnError)
	f.SetOutput(io.Discard)
	config := f.String("config", "", "Server configuration with a backup section")
	stream := f.String("stream", "", "Stream: a signet slug, or server")
	dest := f.String("destination", "", "Destination name; the first when omitted")
	// load returns the configuration and destination, or the exit code of
	// the failure it has already reported.
	var sc server.Config
	load := func() (backup.Config, backup.Destination, int) {
		c, err := server.LoadConfig(*config)
		if err != nil {
			return backup.Config{}, backup.Destination{}, emit(out, api.Failure("backup.config_invalid", err.Error(), false))
		}
		if c.Backup == nil {
			return backup.Config{}, backup.Destination{}, emit(out, api.Failure("backup.config_invalid", "the server configuration has no backup section", false))
		}
		sc = c
		for _, d := range c.Backup.Destinations {
			if *dest == "" || d.Name == *dest {
				return *c.Backup, d, -1
			}
		}
		return *c.Backup, backup.Destination{}, bad(out, "no destination by that name")
	}
	switch args[0] {
	case "restore":
		to := f.String("to", "", "New directory for the restored database")
		at := f.String("at", "", "Restore to the last point sealed at or before this RFC 3339 time")
		maxObject := f.Int64("max-object", 0, "Largest object to read, in bytes; raises the live bound, never lowers it")
		if err := f.Parse(args[1:]); err != nil || f.NArg() != 0 || *config == "" || *stream == "" || *to == "" || *maxObject < 0 {
			return bad(out, "backup restore requires --config FILE --stream NAME --to DIR [--at TIME] [--destination NAME] [--max-object BYTES]")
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
		// Objects are bounded by the stream's live database when it is
		// still there, else by the default; --max-object only raises that.
		target.MaxObject = max(*maxObject, objectLimit(liveDatabase(sc, *stream)))
		keys, err := cfg.LoadKeys(false)
		if err != nil {
			return emit(out, api.Failure("backup.keys_unavailable", err.Error(), false))
		}
		store, err := d.OpenWith(keys.Lookup)
		if err != nil {
			return emit(out, api.Failure("backup.destination_unavailable", err.Error(), false))
		}
		defer store.Close()
		file := filepath.Join(*to, *stream+".db")
		p, err := backup.Restore(ctx, store, *stream, keys, target, file)
		if err != nil {
			failed := api.Failure("backup.restore_failed", err.Error(), false)
			failed.Result = map[string]any{"last_verified": p}
			return emit(out, failed)
		}
		return emit(out, api.Success(map[string]any{"path": file, "point": p}))
	case "drill":
		maxObject := f.Int64("max-object", 0, "Largest object to read, in bytes; raises the live bound, never lowers it")
		if err := f.Parse(args[1:]); err != nil || f.NArg() != 0 || *config == "" || *stream == "" || *maxObject < 0 {
			return bad(out, "backup drill requires --config FILE --stream NAME [--destination NAME] [--max-object BYTES]")
		}
		cfg, d, code := load()
		if code >= 0 {
			return code
		}
		live := liveDatabase(sc, *stream)
		if live == "" {
			return bad(out, "no signet by that stream name")
		}
		keys, err := cfg.LoadKeys(false)
		if err != nil {
			return emit(out, api.Failure("backup.keys_unavailable", err.Error(), false))
		}
		// The live signet is checked before anything is written (#514).
		var warnings sqlstore.Warnings
		var signet *memory.Store
		if *stream != "server" {
			if signet, err = server.OpenLiveSignet(sc, *stream, &warnings); err != nil {
				return emit(out, api.Failure("backup.live_unreadable", err.Error(), false))
			}
			defer signet.Close()
		}
		// The shipped point and health live in the backup's bookkeeping.
		state, err := serverdb.OpenWithoutUpgrade(ctx, sc.UpkeepDB())
		if err != nil {
			return report(out, errout, warnings, api.Failure("backup.state_unavailable", sqlstore.ReportOlderSchema("upkeep.db", err).Error(), false))
		}
		defer state.Close()
		// The same bound as restore: --max-object only raises the live one.
		bound := max(*maxObject, objectLimit(live))
		var r backup.DrillResult
		if signet == nil {
			r = backup.Drill(ctx, cfg, keys, state, d, *stream, live, false, bound)
		} else {
			r = backup.DrillSignet(ctx, cfg, keys, state, d, *stream, signet.DB().Reader(), bound)
		}
		if !r.OK {
			failed := api.Failure("backup.drill_failed", "The restore drill failed; see result.", false)
			failed.Result = r
			return report(out, errout, warnings, failed)
		}
		return report(out, errout, warnings, api.Success(r))
	}
	return bad(out, "unknown backup subcommand; use restore or drill")
}

// liveDatabase is a stream's database in the server configuration: server
// for server.db, else the signet with that slug; "" when there is none.
func liveDatabase(sc server.Config, stream string) string {
	if stream == "server" {
		return sc.ServerDB()
	}
	for _, signet := range sc.Signets {
		if signet.Slug == stream {
			return signet.Database
		}
	}
	return ""
}
