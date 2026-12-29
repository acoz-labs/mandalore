package main

import (
	"context"
	"flag"
	"io"
	"os"
	"strings"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/migrate2x"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
)

// runMigrate3 is `mandalore migrate`: the 2.x → 3.0 migration
// (docs/design/3.0/09-migration.md). An unknown subcommand is invalid
// input, as under the 2.x command groups.
func runMigrate3(ctx context.Context, args []string, out, errout io.Writer) int {
	if len(args) == 0 {
		return bad(out, "migrate requires from-2x or verify")
	}
	switch args[0] {
	case "from-2x":
		f := flag.NewFlagSet("migrate from-2x", flag.ContinueOnError)
		f.SetOutput(io.Discard)
		var o migrate2x.Options
		f.StringVar(&o.Config, "config", "", "2.x server configuration")
		f.StringVar(&o.Slug, "slug", "", "Signet slug")
		f.StringVar(&o.To, "to", "", "Target directory")
		f.StringVar(&o.NoRemoteCheck, "no-remote-check", "", "Reason to skip comparing the remote's main")
		if err := f.Parse(args[1:]); err != nil || f.NArg() != 0 || o.Config == "" || o.Slug == "" || o.To == "" {
			return bad(out, "migrate from-2x requires --config FILE --slug SLUG --to DIR [--no-remote-check REASON]")
		}
		r, err := migrate2x.FromTwoX(ctx, o)
		if err != nil {
			// Once signet.db exists the migration has written, recorded or not.
			_, statErr := os.Lstat(migrate2x.SignetPath(o.To, o.Slug))
			wrote := r.MigrationID != "" || statErr == nil && !strings.Contains(err.Error(), "already migrated") && !strings.Contains(err.Error(), "rerun")
			failed := api.Failure("migration.failed", err.Error(), wrote)
			if r.MigrationID != "" {
				failed.Result = r
			}
			return emit(out, failed)
		}
		return emit(out, api.Success(r))
	case "verify":
		if len(args) != 2 || args[1] == "" || args[1][0] == '-' {
			return bad(out, "migrate verify requires one target directory")
		}
		var warnings sqlstore.Warnings
		results, ok, err := migrate2x.Verify(ctx, args[1], &warnings)
		if err != nil {
			return report(out, errout, warnings, api.Failure("migration.unreadable", err.Error(), false))
		}
		if !ok {
			failed := api.Failure("migration.verify_failed", "A migrated signet failed verification; see result.", false)
			failed.Result = results
			return report(out, errout, warnings, failed)
		}
		return report(out, errout, warnings, api.Success(results))
	}
	return bad(out, "unknown migrate subcommand; use from-2x or verify")
}
