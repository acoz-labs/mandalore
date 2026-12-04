package main

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/acoz-labs/mandalore/internal/api"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func cli(t *testing.T, args []string, input string) (api.Envelope, int) {
	t.Helper()
	var out, errout bytes.Buffer
	code := run(context.Background(), args, strings.NewReader(input), &out, &errout)
	var v api.Envelope
	if err := json.Unmarshal(out.Bytes(), &v); err != nil {
		t.Fatalf("invalid output: %s / %s: %v", out.String(), errout.String(), err)
	}
	return v, code
}

// callConfig writes a server configuration naming one new signet, made
// with `mandalore signet create`, and returns the configuration's path and
// the signet's database.
func callConfig(t *testing.T) (string, string) {
	t.Helper()
	database := filepath.Join(t.TempDir(), "signets", "primary", "signet.db")
	out, code := cli(t, []string{"signet", "create", "--to", database, "--name", "Example", "--device-label", "Server"}, "")
	if code != 0 || !out.OK {
		t.Fatal(out, code)
	}
	id := out.Result.(map[string]any)["signet_id"].(string)
	raw, _ := json.Marshal(map[string]any{"listen": "127.0.0.1:8730", "public_url": "https://memory.example.com", "state_dir": filepath.Join(t.TempDir(), "state"), "owner": map[string]any{"name": "Example Owner"},
		"signets": []any{map[string]any{"slug": "primary", "database": database, "signet_id": id}}})
	config := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(config, raw, 0600); err != nil {
		t.Fatal(err)
	}
	return config, database
}

func TestCLICreateCallRememberRecallAndDiscovery(t *testing.T) {
	config, _ := callConfig(t)
	t.Chdir(t.TempDir())
	out, code := cli(t, []string{"call", "memory_remember", "--config", config}, `{"kind":"fact","summary":"Project","body":"Copper Finch","basis":"user-direction","reason":"Confirmed"}`)
	if code != 0 || !out.OK {
		t.Fatal(out, code)
	}
	out, code = cli(t, []string{"call", "memory_recall", "--config", config, "--signet", "primary"}, `{"query":"Copper"}`)
	if code != 0 || !out.OK {
		t.Fatal(out, code)
	}
	data, _ := json.Marshal(out.Result)
	if !strings.Contains(string(data), "Copper Finch") {
		t.Fatal(out)
	}
	if out, code := cli(t, []string{"operations"}, ""); code != 0 || !out.OK {
		t.Fatal(out, code)
	}
	out, code = cli(t, []string{"call", "memory_remember", "--config", config, "--read-only"}, `{}`)
	if code != 2 || out.Error.Code != "operation.read_only" {
		t.Fatal(out, code)
	}
}

func TestCLIUsageDoesNotFallThrough(t *testing.T) {
	config, _ := callConfig(t)
	for _, args := range [][]string{
		{"unknown"}, {"call"}, {"call", "mcp"}, {"call", "memory_recall"},
		{"call", "memory_recall", "--config", config, "--unknown"},
		{"call", "memory_recall", "--config", config, "extra"},
		{"call", "memory_recall", "--binding", config},
		{"call", "memory_remember", "--config", config, "--actor", "Someone"},
		{"call", "memory_remember", "--config", config, "--harness", "other"},
		{"call", "release_inspect", "--config", config},
		{"signet"}, {"signet", "unknown"},
	} {
		out, code := cli(t, args, `{}`)
		if code != 2 || out.OK {
			t.Fatal(args, out, code)
		}
	}
}

// The 2.x checkout and 1.x commands answer operation.unknown with a pointer
// to a 2.x binary, or to the new name (#376).
func TestRemovedCommandsSayWhere(t *testing.T) {
	for _, c := range []struct {
		args []string
		says string
	}{
		{[]string{"signet", "create-db", "--to", "x"}, "renamed to signet create"},
		{[]string{"signet", "bind", "--repository", "x"}, "use a 2.x binary"},
		{[]string{"signet", "upgrade-preview"}, "use a 2.x binary"},
		{[]string{"memory", "recall", "--binding", "x"}, "use a 2.x binary"},
		{[]string{"foundling", "list"}, "use a 2.x binary"},
		{[]string{"migration", "preflight"}, "use a 2.x binary"},
		{[]string{"export", "preview"}, "use a 2.x binary"},
		{[]string{"call", "memory_git_init"}, "removed in 3.0"},
		{[]string{"call", "signet_create"}, "removed in 3.0"},
		{[]string{"call", "foundling_list"}, "removed in 3.0"},
		{[]string{"call", "export_preview"}, "removed in 3.0"},
		{[]string{"call", "retention_preview"}, "removed in 3.0"},
		{[]string{"call", "signet_upgrade_apply"}, "removed in 3.0"},
		{[]string{"call", "migration_apply"}, "removed in 3.0"},
		{[]string{"call", "memory_recall", "--binding", "x"}, "use a 2.x binary"},
		{[]string{"call", "memory_recall", "--binding-sha256=x"}, "use a 2.x binary"},
		{[]string{"call", "memory_recall", "--signet-id", "x"}, "use a 2.x binary"},
		{[]string{"signet", "create", "--repository", "x", "--name", "N", "--device-label", "L"}, "use a 2.x binary"},
		{[]string{"signet", "create", "--name", "N", "--repository=x"}, "use a 2.x binary"},
	} {
		out, code := cli(t, c.args, `{}`)
		if code != 2 || out.OK || out.Error.Code != "operation.unknown" || !strings.Contains(out.Error.Message, c.says) {
			t.Fatal(c.args, out.Error, code)
		}
	}
}

func TestSignetHelp(t *testing.T) {
	for _, flag := range []string{"--help", "-h"} {
		var out bytes.Buffer
		if code := run(context.Background(), []string{"signet", flag}, strings.NewReader(""), &out, io.Discard); code != 0 || !strings.Contains(out.String(), "mandalore signet create --to FILE") {
			t.Fatal(flag, code, out.String())
		}
	}
}

func TestCLIVisibilityReadOnlyBeforeInput(t *testing.T) {
	config, _ := callConfig(t)
	for _, name := range []string{"memory_withdraw", "memory_restore"} {
		out, code := cli(t, []string{"call", name, "--config", config, "--read-only"}, "invalid")
		if code != 2 || out.OK || out.Error.Code != "operation.read_only" || out.Error.WriteMayHaveOccurred {
			t.Fatal(name, out, code)
		}
	}
}

func TestVersionDeclaresMachineCompatibility(t *testing.T) {
	v, code := cli(t, []string{"version"}, "")
	if code != 0 || !v.OK {
		t.Fatal(v, code)
	}
	r, ok := v.Result.(map[string]any)
	if !ok || r["os"] != runtime.GOOS || r["arch"] != runtime.GOARCH {
		t.Fatal("missing machine compatibility", r)
	}
}

// 2.0 serves agents only through `mandalore serve`; the 1.x stdio server,
// lifecycle hooks and Razor Crest are gone from the build.
func TestOneXAgentCommandsAreRemoved(t *testing.T) {
	for _, command := range []string{"mcp", "codex-memory-hook", "claude-code-memory-hook", "razor-crest"} {
		var out, errout bytes.Buffer
		code := run(context.Background(), []string{command, "--binding", filepath.Join(t.TempDir(), "missing.json")}, strings.NewReader(""), &out, &errout)
		var failure api.Envelope
		if code != 2 || json.Unmarshal(out.Bytes(), &failure) != nil || failure.Error == nil || failure.Error.Code != "operation.unknown" {
			t.Fatalf("%s: %d %s %s", command, code, out.String(), errout.String())
		}
	}
}

type forbiddenRead struct{ t *testing.T }

func (r forbiddenRead) Read([]byte) (int, error) { r.t.Fatal("unexpected stdin read"); return 0, nil }
func TestReadOnlyMutationDoesNotWaitForInput(t *testing.T) {
	var out, errout bytes.Buffer
	config, _ := callConfig(t)
	if code := run(context.Background(), []string{"call", "memory_remember", "--config", config, "--read-only"}, forbiddenRead{t}, &out, &errout); code != 2 {
		t.Fatal(code)
	}
}

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }
func TestBrokenOutputIsNotSuccess(t *testing.T) {
	if code := run(context.Background(), []string{"version"}, strings.NewReader(""), brokenWriter{}, io.Discard); code == 0 {
		t.Fatal("broken stdout reported success")
	}
}
