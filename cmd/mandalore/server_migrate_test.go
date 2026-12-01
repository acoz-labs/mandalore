package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/cutover"
	"github.com/acoz-labs/mandalore/internal/memory"
	signetsync "github.com/acoz-labs/mandalore/internal/sync"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// migrateCLI runs a migrate command and returns its exit code and stdout.
func migrateCLI(t *testing.T, args ...string) (int, string) {
	t.Helper()
	var out, errout bytes.Buffer
	code := run(context.Background(), append([]string{"server", "migrate"}, args...), strings.NewReader(""), &out, &errout)
	return code, out.String()
}

// preflight runs preflight as the clone's device and saves the receipt.
func preflight(t *testing.T, c testfixture.LegacyClone) (int, string) {
	t.Helper()
	t.Setenv("MANDALORE_BINDING", c.Binding)
	code, out := migrateCLI(t, "preflight", "--clone", c.Root)
	path := filepath.Join(t.TempDir(), "receipt.json")
	if err := os.WriteFile(path, []byte(out), 0600); err != nil {
		t.Fatal(err)
	}
	return code, path
}

// treeHash covers every path, mode and byte under root except RETIRED.md.
func treeHash(t *testing.T, root string) string {
	t.Helper()
	h := sha256.New()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == filepath.Join(root, "RETIRED.md") {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		h.Write([]byte(rel + "\x00"))
		if d.Type().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			h.Write(data)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// writable lists paths outside .git that keep a write bit.
func writable(t *testing.T, root string) []string {
	t.Helper()
	found := []string{}
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if path == filepath.Join(root, ".git") {
			return filepath.SkipDir
		}
		if info, err := d.Info(); err == nil && info.Mode().Perm()&0222 != 0 {
			found = append(found, path)
		}
		return nil
	})
	return found
}

// restoreWrite lets t.TempDir remove retired clones afterwards.
func restoreWrite(t *testing.T, root string) {
	t.Cleanup(func() {
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err == nil {
				_ = os.Chmod(path, 0700)
			}
			return nil
		})
	})
}

func result(t *testing.T, out string) map[string]any {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		t.Fatalf("not JSON: %s", out)
	}
	if r, ok := v["result"].(map[string]any); ok {
		return r
	}
	return v
}

// Preflight and retire on devices A, B and C, where B starts with an
// unpushed commit. (Init and verify stay on the 2.x branch.)
func TestMigrateCutoverAcceptance(t *testing.T) {
	ctx := context.Background()
	l := testfixture.NewLegacySignet(t, "device-a", "device-b", "device-c")
	a, b, c := l.Clones["device-a"], l.Clones["device-b"], l.Clones["device-c"]
	if _, err := b.Service(t).Remember(memory.Write{Kind: "fact", Summary: "Unpushed on B", Body: "Only device B has this.", Basis: "observation", Reason: "Fixture"}); err != nil {
		t.Fatal(err)
	}
	gb, err := signetsync.Open(b.Root, l.SignetID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gb.Checkpoint(ctx); err != nil {
		t.Fatal(err)
	}

	// Acceptance 1: A clean, B blocked, C clean.
	codeA, _ := preflight(t, a)
	codeB, receiptB := preflight(t, b)
	codeC, _ := preflight(t, c)
	if codeA != 0 || codeB != 1 || codeC != 0 {
		t.Fatalf("preflight exit codes A=%d B=%d C=%d, want 0 1 0", codeA, codeB, codeC)
	}
	raw, _ := os.ReadFile(receiptB)
	if r := result(t, string(raw)); r["clean"] != false || r["device_id"] != "device-b" || r["unpushed_commits"] != float64(1) {
		t.Fatalf("B receipt: %v", r)
	}

	// B is clean once it pushes. (Moving clones onto a Git-backed 2.x
	// server, init and verify, stays on the 2.x branch.)
	if s, err := gb.Sync(ctx, 30*time.Second); err != nil || !s.Delivered {
		t.Fatal(s, err)
	}
	if codeB, _ = preflight(t, b); codeB != 0 {
		t.Fatalf("B still blocked after pushing: %d", codeB)
	}

	for _, clone := range []testfixture.LegacyClone{a, b, c} {
		restoreWrite(t, clone.Root)
		hash := treeHash(t, clone.Root)
		if code, out := migrateCLI(t, "retire", "--clone", clone.Root, "--server", "https://memory.example.com"); code != 0 {
			t.Fatalf("retire: %d %s", code, out)
		}
		if treeHash(t, clone.Root) != hash {
			t.Fatal("retire changed clone content")
		}
		if w := writable(t, clone.Root); len(w) > 0 {
			t.Fatalf("retire left writable paths: %v", w)
		}
		note, err := os.ReadFile(filepath.Join(clone.Root, "RETIRED.md"))
		if err != nil || !strings.Contains(string(note), "https://memory.example.com") || !strings.Contains(string(note), time.Now().UTC().Format("2006-01-02")) {
			t.Fatalf("RETIRED.md: %s %v", note, err)
		}
	}

	// A 1.x write in a retired clone fails with a permission error.
	if os.Geteuid() == 0 {
		t.Log("running as root, which ignores file modes: the permission error is not observable here")
		return
	}
	_, err = a.Service(t).Remember(memory.Write{Kind: "fact", Summary: "Late 1.x write", Body: "Must fail.", Basis: "observation", Reason: "Fixture"})
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("1.x write in a retired clone: %v, want a permission error", err)
	}
}

func TestMigrateFailureEnvelopeSaysWhetherItWrote(t *testing.T) {
	var out bytes.Buffer
	migrateFailure(&out, "Retire", &cutover.PartialError{Err: errors.New("cannot write the server configuration"), Written: "the checkout at ROOT"})
	var v api.Envelope
	if json.Unmarshal(out.Bytes(), &v) != nil || v.Error.Code != "migrate.incomplete" || !v.Error.WriteMayHaveOccurred || !v.Error.InspectBeforeRetry ||
		!strings.Contains(v.Error.Message, "stopped after writing") || !strings.Contains(v.Error.Message, "ROOT") {
		t.Fatalf("partial failure: %s", out.String())
	}
	out.Reset()
	migrateFailure(&out, "Retire", errors.New("device device-b is blocked"))
	if json.Unmarshal(out.Bytes(), &v) != nil || v.Error.Code != "migrate.refused" || v.Error.WriteMayHaveOccurred {
		t.Fatalf("refusal: %s", out.String())
	}
}

// Acceptance 5: a clone with a pending .mandalore intent is blocked.
func TestMigratePreflightBlocksPendingIntents(t *testing.T) {
	l := testfixture.NewLegacySignet(t, "device-a", "device-b")
	a, b := l.Clones["device-a"], l.Clones["device-b"]
	if code, _ := preflight(t, a); code != 0 {
		t.Fatalf("clean clone blocked: %d", code)
	}
	// B writes an intent; copying it to A without its event leaves A with an
	// intent whose publication never happened.
	if _, err := b.Service(t).AppendJournalIdempotent("request-synthetic", "note", "Interrupted write", nil); err != nil {
		t.Fatal(err)
	}
	intents, _ := filepath.Glob(filepath.Join(b.Root, ".mandalore", "operation-*.json"))
	if len(intents) != 1 {
		t.Fatal(intents)
	}
	data, _ := os.ReadFile(intents[0])
	if err := os.WriteFile(filepath.Join(a.Root, ".mandalore", filepath.Base(intents[0])), data, 0600); err != nil {
		t.Fatal(err)
	}
	code, path := preflight(t, a)
	raw, _ := os.ReadFile(path)
	r := result(t, string(raw))
	if code != 1 || r["clean"] != false || len(r["pending_intents"].([]any)) != 1 || len(r["uncommitted"].([]any)) != 0 {
		t.Fatalf("pending intent not blocked: %d %v", code, r)
	}
}

func TestMigratePreflightOutputAndErrors(t *testing.T) {
	l := testfixture.NewLegacySignet(t, "device-a")
	a := l.Clones["device-a"]
	t.Setenv("MANDALORE_BINDING", a.Binding)
	code, out := migrateCLI(t, "preflight", "--clone", a.Root, "--format", "text")
	if code != 0 || !strings.Contains(out, "device device-a: clean") {
		t.Fatalf("text preflight: %d %s", code, out)
	}
	t.Setenv("MANDALORE_BINDING", filepath.Join(t.TempDir(), "missing.json"))
	// A receipt that names no device is one init refuses, so it is not clean.
	if code, out := migrateCLI(t, "preflight", "--clone", a.Root); code != 1 || result(t, out)["device_id"] != nil || result(t, out)["clean"] != false || !strings.Contains(out, "MANDALORE_BINDING") {
		t.Fatalf("preflight without a binding: %d %s", code, out)
	}
	if code, out := migrateCLI(t, "preflight", "--clone", a.Root, "--format", "text"); code != 1 || !strings.Contains(out, "device unknown (no binding names this clone): blocked") || !strings.Contains(out, "MANDALORE_BINDING") {
		t.Fatalf("text preflight without a binding: %d %s", code, out)
	}
	if code, out := migrateCLI(t, "preflight", "--clone", t.TempDir()); code != 2 || !json.Valid([]byte(out)) {
		t.Fatalf("preflight of a non-signet: %d %s", code, out)
	}
	if err := os.MkdirAll(filepath.Join(a.Root, "memory/records/record-broken"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.Root, "memory/records/record-broken/revision-broken.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if code, _ := migrateCLI(t, "preflight", "--clone", a.Root); code != 2 {
		t.Fatalf("preflight of an invalid signet: exit %d, want 2", code)
	}
	for _, args := range [][]string{{}, {"preflight"}, {"preflight", "--clone", a.Root, "--format", "yaml"}, {"preflight", "--clone", a.Root, "--config", "x"},
		{"retire", "--clone", a.Root}, {"retire", "--clone", a.Root, "--server", "https://memory.example.com", "--native", "codex=relative,/bin/false"},
		{"verify", "--slug", "primary"}, {"rollback"}} {
		if code, out := migrateCLI(t, args...); code != 2 || !json.Valid([]byte(out)) {
			t.Errorf("%v: %d %s", args, code, out)
		}
	}
}
