package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/backup"
)

// documentedKeyCommands is the backup-keys block of docs/server.md.
func documentedKeyCommands(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "server.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, after, ok := strings.Cut(string(raw), "<!-- backup-keys -->\n```sh\n")
	block, _, closed := strings.Cut(after, "\n```")
	if !ok || !closed {
		t.Fatal("docs/server.md has no backup-keys block")
	}
	return block
}

// The key commands docs/server.md documents make keys the server accepts:
// the block runs as written, with age-keygen built from this module's age
// and an OpenSSL 3 on PATH, and its output loads as a backup configuration
// and its secrets. age's default post-quantum recipient is refused, which is
// why the block passes -pq=false.
func TestDocumentedBackupKeysAreAccepted(t *testing.T) {
	openssl, err := exec.LookPath("openssl")
	if err != nil {
		t.Skip("no openssl on PATH")
	}
	if v, err := exec.Command(openssl, "version").Output(); err != nil || !regexp.MustCompile(`^OpenSSL ([3-9]|[1-9][0-9])\.`).Match(v) {
		t.Skipf("openssl isn't OpenSSL 3 or later: %s", v)
	}
	bin := t.TempDir()
	if out, err := exec.Command("go", "build", "-o", filepath.Join(bin, "age-keygen"), "filippo.io/age/cmd/age-keygen").CombinedOutput(); err != nil {
		t.Fatalf("build age-keygen: %v %s", err, out)
	}
	work := t.TempDir()
	run := exec.Command("sh", "-c", "umask 077\n"+documentedKeyCommands(t))
	run.Dir = work
	run.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	var stdout, stderr bytes.Buffer
	run.Stdout, run.Stderr = &stdout, &stderr
	if err := run.Run(); err != nil {
		t.Fatalf("the documented commands failed: %v %s", err, stderr.String())
	}
	lines := strings.Fields(stdout.String())
	if len(lines) != 4 {
		t.Fatalf("the documented commands printed %d values, want 4: %q", len(lines), stdout.String())
	}
	identity := ""
	raw, err := os.ReadFile(filepath.Join(work, "server-identity.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(l, "AGE-SECRET-KEY-") {
			identity = l
		}
	}
	cfg := backup.Config{SpoolDir: filepath.Join(work, "spool"), Recipients: lines[:2], VerificationKeys: lines[3:4],
		IdentityEnv: "DOC_BACKUP_IDENTITY", SigningKeyEnv: "DOC_BACKUP_SIGNING",
		Destinations: []backup.Destination{{Name: "local", Kind: "directory", Path: filepath.Join(work, "dest")}}}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("the documented recipients and key: %v", err)
	}
	t.Setenv("DOC_BACKUP_IDENTITY", identity)
	t.Setenv("DOC_BACKUP_SIGNING", lines[2])
	keys, err := cfg.LoadKeys(true)
	if err != nil || keys.OnlyServer {
		t.Fatalf("the documented identity and seed: %v (only server: %v)", err, keys.OnlyServer)
	}

	pq, err := exec.Command("sh", "-c", "'"+filepath.Join(bin, "age-keygen")+"' 2>/dev/null | '"+filepath.Join(bin, "age-keygen")+"' -y").Output()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Recipients = []string{strings.TrimSpace(string(pq))}
	if err := cfg.Validate(); err == nil {
		t.Fatal("a default (post-quantum) age recipient was accepted")
	}
}
