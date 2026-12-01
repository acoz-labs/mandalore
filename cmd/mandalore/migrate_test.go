package main

import (
	"testing"

	"github.com/acoz-labs/mandalore/internal/testfixture"
)

func TestMigrateCommands(t *testing.T) {
	srv := testfixture.NewTwoXServer(t, false, "primary")
	to := t.TempDir()
	v, code := cli(t, []string{"migrate", "from-2x", "--config", srv.Config, "--slug", "primary", "--to", to}, "")
	if code != 0 || !v.OK {
		t.Fatalf("from-2x: %d %+v", code, v.Error)
	}
	if v, code = cli(t, []string{"migrate", "verify", to}, ""); code != 0 || !v.OK {
		t.Fatalf("verify: %d %+v", code, v.Error)
	}
	if v, code = cli(t, []string{"migrate", "from-2x", "--config", srv.Config, "--slug", "primary", "--to", to}, ""); v.OK || v.Error.Code != "migration.failed" || code == 0 {
		t.Fatalf("rerun over a verified migration: %d %+v", code, v)
	}
	if v, code = cli(t, []string{"migrate", "verify", t.TempDir()}, ""); v.OK || v.Error.Code != "migration.unreadable" || code == 0 {
		t.Fatalf("verify of an empty directory: %d %+v", code, v)
	}
	for _, args := range [][]string{{"migrate"}, {"migrate", "bogus"}, {"migrate", "from-2x", "--slug", "primary"}, {"migrate", "verify"}, {"migrate", "verify", "--help"}} {
		if v, code = cli(t, args, ""); v.OK || v.Error.Code != "input.invalid" || code != 2 {
			t.Fatalf("%v: %d %+v", args, code, v)
		}
	}
}
