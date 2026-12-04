package memory_test

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/server"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// schemaState is what an upgrade would change: the schema version, the
// indexes and the file's bytes.
func schemaState(t *testing.T, path string) (int, string, []byte) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT name FROM sqlite_master WHERE type = 'index' ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	rows.Close()
	db.Close()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return version, strings.Join(names, ","), raw
}

// `mandalore call` never upgrades a signet (#376 plan review): on a signet
// rolled back to the step before the latest it refuses, pointing at the
// server, and leaves the schema version, the indexes and the file as they
// were. The server's own open upgrades the same file.
func TestCLIOpenRefusesAnOlderSchema(t *testing.T) {
	s := testfixture.NewServerSignet(t, "cli")
	raw, _ := json.Marshal(map[string]any{"listen": "127.0.0.1:8730", "public_url": "https://memory.example.com", "state_dir": filepath.Join(t.TempDir(), "state"), "owner": map[string]any{"name": "Example"},
		"signets": []any{map[string]any{"slug": "primary", "database": s.Database, "signet_id": s.SignetID}}})
	file := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(file, raw, 0600); err != nil {
		t.Fatal(err)
	}
	c, err := server.LoadConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	m, err := server.OpenCLISignet(c, "")
	if err != nil {
		t.Fatal("latest schema:", err)
	}
	m.Close()
	latest := len(signetdb.Kind.Steps)
	memory.RollBack(t, s.Database, latest-1)
	version, indexes, before := schemaState(t, s.Database)
	if version != latest-1 {
		t.Fatalf("rolled back to %d, want %d", version, latest-1)
	}
	for range 2 { // a second try finds it unchanged too
		_, err := server.OpenCLISignet(c, "")
		if !errors.Is(err, server.ErrSchemaNotUpgraded) || !strings.Contains(err.Error(), "start the server on this binary first") {
			t.Fatalf("older schema: %v", err)
		}
		v, i, after := schemaState(t, s.Database)
		if v != version || i != indexes || !bytes.Equal(after, before) {
			t.Fatalf("the refused open changed the signet: version %d→%d, indexes %q→%q, bytes equal %v", version, v, indexes, i, bytes.Equal(after, before))
		}
	}
	// The writable open call uses refuses it too, so a file swapped in
	// after the probe isn't upgraded either.
	if _, err := memory.OpenDB(s.Database, memory.DBOptions{Via: signetdb.ViaCLI, NoUpgrade: true}); !errors.Is(err, sqlstore.ErrOlderSchema) {
		t.Fatalf("a no-upgrade open of an older schema: %v", err)
	}
	if v, i, after := schemaState(t, s.Database); v != version || i != indexes || !bytes.Equal(after, before) {
		t.Fatal("the no-upgrade open changed the signet")
	}
	// The control: a writable open (the server's) upgrades it.
	store, err := memory.OpenDB(s.Database, memory.DBOptions{Via: signetdb.ViaMCP})
	if err != nil {
		t.Fatal(err)
	}
	store.Close()
	if v, _, _ := schemaState(t, s.Database); v != latest {
		t.Fatalf("the server's open left schema %d", v)
	}
	if m, err := server.OpenCLISignet(c, ""); err != nil {
		t.Fatal("after the upgrade:", err)
	} else {
		m.Close()
	}
}
