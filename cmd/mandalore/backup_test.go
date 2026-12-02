package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"
	"github.com/acoz-labs/mandalore/internal/backup"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

func TestBackupCommands(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	id, _ := age.GenerateX25519Identity()
	pub, priv, _ := ed25519.GenerateKey(nil)
	t.Setenv("CLI_BACKUP_IDENTITY", id.String())
	t.Setenv("CLI_BACKUP_SIGNING", base64.StdEncoding.EncodeToString(priv.Seed()))
	cfg := backup.Config{SpoolDir: filepath.Join(dir, "spool"), Recipients: []string{id.Recipient().String()},
		VerificationKeys: []string{base64.StdEncoding.EncodeToString(pub)}, IdentityEnv: "CLI_BACKUP_IDENTITY", SigningKeyEnv: "CLI_BACKUP_SIGNING",
		Destinations: []backup.Destination{{Name: "local", Kind: "directory", Path: filepath.Join(dir, "dest")}}}
	if err := os.MkdirAll(filepath.Join(dir, "dest"), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "signet.db")
	s, err := signetdb.Create(ctx, path, signetdb.CreateInput{SignetID: "signet-synthetic", Name: "Synthetic", DeviceID: "device-server", DeviceLabel: "Server"}, signetdb.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	raw, _ := json.Marshal(map[string]any{"listen": "127.0.0.1:8730", "public_url": "http://127.0.0.1:8730", "state_dir": dir, "owner": map[string]any{"name": "Example"},
		"auth": "loopback-trust", "local_scope": "read", "signets": []any{map[string]any{"slug": "primary", "database": path, "signet_id": "signet-synthetic"}}, "backup": cfg})
	config := filepath.Join(dir, "server.json")
	if err := os.WriteFile(config, raw, 0600); err != nil {
		t.Fatal(err)
	}
	keys, err := cfg.LoadKeys(true)
	if err != nil {
		t.Fatal(err)
	}
	state, err := serverdb.Create(ctx, filepath.Join(dir, "upkeep.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	ship, err := backup.NewShipper(cfg, keys, state, backup.Source{Stream: "primary", Path: path, Writer: s.Writer()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ship.Close()
	if err := ship.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := ship.Upload(ctx); err != nil {
		t.Fatal(err)
	}
	to := filepath.Join(dir, "restored")
	v, code := cli(t, []string{"backup", "restore", "--config", config, "--stream", "primary", "--to", to}, "")
	if code != 0 || !v.OK {
		t.Fatalf("restore: %d %+v", code, v.Error)
	}
	if _, err := os.Stat(filepath.Join(to, "primary.db")); err != nil {
		t.Fatal(err)
	}
	if v, code = cli(t, []string{"backup", "restore", "--config", config, "--stream", "primary", "--to", to}, ""); v.OK || v.Error.Code != "backup.restore_failed" || code == 0 {
		t.Fatalf("restore over an existing file: %d %+v", code, v)
	}
	// An object above the cap is refused unless --max-object raises it; a
	// flag below the live bound doesn't lower it.
	if v, code = cli(t, []string{"backup", "restore", "--config", config, "--stream", "primary", "--to", t.TempDir(), "--max-object", "1"}, ""); code != 0 || !v.OK {
		t.Fatalf("restore with a flag below the live bound: %d %+v", code, v.Error)
	}
	objectLimit = func(string) int64 { return 1 << 10 }
	t.Cleanup(func() { objectLimit = backup.ObjectLimit })
	if v, code = cli(t, []string{"backup", "restore", "--config", config, "--stream", "primary", "--to", t.TempDir()}, ""); v.OK || code == 0 || v.Error.Code != "backup.restore_failed" || !strings.Contains(v.Error.Message, "larger than") {
		t.Fatalf("restore above the cap: %d %+v", code, v)
	}
	if v, code = cli(t, []string{"backup", "restore", "--config", config, "--stream", "primary", "--to", t.TempDir(), "--max-object", "1073741824"}, ""); code != 0 || !v.OK {
		t.Fatalf("restore above the cap with --max-object: %d %+v", code, v.Error)
	}
	if v, code = cli(t, []string{"backup", "drill", "--config", config, "--stream", "primary"}, ""); v.OK || code == 0 || v.Error.Code != "backup.drill_failed" || !strings.Contains(fmt.Sprint(v.Result.(map[string]any)["error"]), "larger than") {
		t.Fatalf("drill above the cap: %d %+v", code, v)
	}
	if v, code = cli(t, []string{"backup", "drill", "--config", config, "--stream", "primary", "--max-object", "1073741824"}, ""); code != 0 || !v.OK {
		t.Fatalf("drill above the cap with --max-object: %d %+v", code, v)
	}
	// The largest int64 is a valid flag, not an overflow that fails to
	// decrypt a good backup (#300).
	if v, code = cli(t, []string{"backup", "restore", "--config", config, "--stream", "primary", "--to", t.TempDir(), "--max-object", "9223372036854775807"}, ""); code != 0 || !v.OK {
		t.Fatalf("restore with the largest --max-object: %d %+v", code, v.Error)
	}
	if v, code = cli(t, []string{"backup", "drill", "--config", config, "--stream", "primary", "--max-object", "9223372036854775807"}, ""); code != 0 || !v.OK {
		t.Fatalf("drill with the largest --max-object: %d %+v", code, v)
	}
	objectLimit = backup.ObjectLimit
	if v, code = cli(t, []string{"backup", "drill", "--config", config, "--stream", "primary", "--max-object", "1"}, ""); code != 0 || !v.OK {
		t.Fatalf("drill with a flag below the live bound: %d %+v", code, v)
	}
	os.Unsetenv("CLI_BACKUP_IDENTITY")
	if v, code = cli(t, []string{"backup", "restore", "--config", config, "--stream", "primary", "--to", t.TempDir()}, ""); v.OK || v.Error.Code != "backup.keys_unavailable" {
		t.Fatalf("restore without the identity: %d %+v", code, v)
	}
	for _, args := range [][]string{{"backup"}, {"backup", "bogus"}, {"backup", "restore", "--stream", "primary"}, {"backup", "drill", "--config", config}, {"backup", "drill", "--config", config, "--stream", "unknown"}, {"backup", "restore", "--config", config, "--stream", "x", "--to", dir, "--at", "yesterday"}, {"backup", "restore", "--config", config, "--stream", "x", "--to", dir, "--max-object", "-1"}, {"backup", "drill", "--config", config, "--stream", "primary", "--max-object", "-1"}} {
		if v, code = cli(t, args, ""); v.OK || v.Error.Code != "input.invalid" || code != 2 {
			t.Fatalf("%v: %d %+v", args, code, v)
		}
	}
}
