package serverdb

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
)

var ctx = context.Background()

func hash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestServerDatabaseStoresOnlyHashes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.db")
	s, err := Create(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	w := s.DB.Writer
	if _, err := w.Exec(`INSERT INTO oauth_clients (client_id, name, kind, redirect_uris, metadata_document, registered_at) VALUES ('client-a', 'A', 'claude', '[]', 0, 1)`); err != nil {
		t.Fatal(err)
	}
	insert := map[string]string{
		"tokens":            "INSERT INTO tokens (token_hash, kind, client_id, signet_slug, family, scope, expires_at, used) VALUES (?, 'access', 'client-a', 'primary', 'f', 'read', 1, 0)",
		"ingest_tokens":     "INSERT INTO ingest_tokens (token_hash, signet_slug, source_id, created_at) VALUES (?, 'primary', 'src', 1)",
		"owner_enrollments": "INSERT INTO owner_enrollments (link_hash, expires_at, replaces) VALUES (?, 1, 0)",
	}
	for table, q := range insert {
		// The CHECK tells a raw secret from a hash only by shape: 2.x secrets
		// are 32 random bytes in unpadded base64url (43 characters, see
		// secret() in internal/server/oauth_store.go). A hex secret format of
		// 64 characters would pass it, so this case pins that dependency.
		for _, raw := range []string{base64.RawURLEncoding.EncodeToString(make([]byte, 32)), "mcp-token-not-a-hash", strings.ToUpper(hash("x")), hash("x")[:63]} {
			if _, err := w.Exec(q, raw); err == nil || !strings.Contains(err.Error(), "CHECK constraint failed") {
				t.Errorf("%s accepted %q: %v", table, raw, err)
			}
		}
		if _, err := w.Exec(q, hash(table)); err != nil {
			t.Errorf("%s refused a SHA-256: %v", table, err)
		}
	}
	session := "INSERT INTO owner_sessions (session_hash, csrf_hash, created_at, expires_at) VALUES (?, ?, 1, 2)"
	if _, err := w.Exec(session, hash("cookie"), "raw-csrf"); err == nil {
		t.Error("owner_sessions accepted a raw CSRF value")
	}
	if _, err := w.Exec(session, hash("cookie"), hash("csrf")); err != nil {
		t.Error(err)
	}
	s.Close()
	if s, err = Open(ctx, path); err != nil {
		t.Fatal(err)
	}
}

func TestServerAndSignetDatabasesDontOpenAsEachOther(t *testing.T) {
	dir := t.TempDir()
	server, err := Create(ctx, filepath.Join(dir, "server.db"))
	if err != nil {
		t.Fatal(err)
	}
	server.Close()
	signet, err := signetdb.Create(ctx, filepath.Join(dir, "signet.db"), signetdb.CreateInput{Name: "S", DeviceID: "device-server", DeviceLabel: "Server"}, signetdb.Options{})
	if err != nil {
		t.Fatal(err)
	}
	signet.Close()
	if _, err := Open(ctx, filepath.Join(dir, "signet.db")); !errors.Is(err, sqlstore.ErrNotDatabase) {
		t.Fatalf("signet.db opened as server state: %v", err)
	}
	if _, err := signetdb.Open(ctx, filepath.Join(dir, "server.db"), signetdb.Options{}); !errors.Is(err, sqlstore.ErrNotDatabase) {
		t.Fatalf("server.db opened as a signet: %v", err)
	}
}

// A schema-4 server.db (before #368) upgrades to step 5's duty table,
// keeping a snapshot of the old file beside it.
func TestUpgradeAddsInstallationDuties(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "server.db")
	old := Kind
	old.Steps = Kind.Steps[:4]
	db, err := sqlstore.Create(ctx, path, old, nil)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var version int
	if err := s.DB.Reader.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != 5 {
		t.Fatalf("version %d, %v", version, err)
	}
	if _, err := s.DB.Writer.ExecContext(ctx, "INSERT INTO installation_duties (installation_id, signet_slug, duty, seen_at, via_first_prompt) VALUES ('i', 'a', 'prompt', 1, 1)"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Writer.ExecContext(ctx, "INSERT INTO installation_duties (installation_id, signet_slug, duty, seen_at, via_first_prompt) VALUES ('i', 'a', 'decision', 1, 2)"); err == nil {
		t.Fatal("via_first_prompt took 2")
	}
	if snapshots, _ := filepath.Glob(path + ".pre-v5-*"); len(snapshots) != 1 {
		t.Fatalf("snapshots %v", snapshots)
	}
}
