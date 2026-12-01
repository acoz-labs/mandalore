package server

import (
	"crypto/ed25519"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"
	"github.com/acoz-labs/mandalore/internal/backup"
	"github.com/acoz-labs/mandalore/internal/memory"
)

// These helpers read a test signet's rows where the 2.x tests read its
// checkout's files.

// view opens a read-only view of a test signet.db, closed with the test.
func view(t *testing.T, database string) *memory.Service {
	t.Helper()
	m, err := memory.OpenReadOnlyServiceDB(database, memory.DBOptions{LocalDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	return m
}

// rows opens a test database read-only for direct queries.
func rows(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+"?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// clientDevices is a signet's client device registry from server.db.
func clientDevices(t *testing.T, c Config, slug string) map[string]string {
	t.Helper()
	r, err := rows(t, c.ServerDB()).Query("SELECT device_key, device_id FROM client_devices WHERE signet_slug = ?", slug)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	out := map[string]string{}
	for r.Next() {
		var k, v string
		if err := r.Scan(&k, &v); err != nil {
			t.Fatal(err)
		}
		out[k] = v
	}
	return out
}

// deviceLabel is an enrolled device's label in the signet.
func deviceLabel(t *testing.T, database, id string) string {
	t.Helper()
	var label string
	if err := rows(t, database).QueryRow("SELECT label FROM devices WHERE device_id = ?", id).Scan(&label); err != nil {
		t.Fatalf("device %s: %v", id, err)
	}
	return label
}

// containsText reports whether any revision or journal entry in a signet
// holds text.
func containsText(t *testing.T, database, text string) bool {
	t.Helper()
	var n int
	err := rows(t, database).QueryRow(`SELECT (SELECT count(*) FROM revisions WHERE instr(summary, ?1) > 0 OR instr(body, ?1) > 0)
		+ (SELECT count(*) FROM journal_entries WHERE instr(summary, ?1) > 0)`, text).Scan(&n)
	if err != nil {
		t.Fatal(err)
	}
	return n > 0
}

// count counts a table's rows in a test database.
func count(t *testing.T, path, table string) int {
	t.Helper()
	var n int
	if err := rows(t, path).QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// backupConfig is a backup to a directory destination under dir, with
// generated keys set in the test's environment.
func backupConfig(t *testing.T, dir string) *backup.Config {
	t.Helper()
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	offline, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_SERVER_BACKUP_IDENTITY", id.String())
	t.Setenv("TEST_SERVER_BACKUP_SIGNING", base64.StdEncoding.EncodeToString(priv.Seed()))
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return &backup.Config{SpoolDir: filepath.Join(dir, "spool"), SpoolCapBytes: 64 << 20,
		Recipients: []string{id.Recipient().String(), offline.Recipient().String()}, VerificationKeys: []string{base64.StdEncoding.EncodeToString(pub)},
		IdentityEnv: "TEST_SERVER_BACKUP_IDENTITY", SigningKeyEnv: "TEST_SERVER_BACKUP_SIGNING",
		Destinations: []backup.Destination{{Name: "local", Kind: "directory", Path: filepath.Join(dir, "dest")}}}
}

// authorship reads a history row's authorship from the write that made it,
// as the 2.x objects carry it.
func authorship(t *testing.T, database, table, idColumn, id string) memory.Authorship {
	t.Helper()
	var a memory.Authorship
	var actor, harness sql.NullString
	err := rows(t, database).QueryRow("SELECT w.device_id, w.actor, w.harness, w.model, w.transport_session FROM "+table+
		" x JOIN writes w USING (write_id) WHERE x."+idColumn+" = ?", id).Scan(&a.DeviceID, &actor, &harness, &a.Model, &a.SessionID)
	if err != nil {
		t.Fatalf("%s %s: %v", table, id, err)
	}
	a.Actor, a.Harness = actor.String, harness.String
	return a
}

// writeRow is the whole writes row behind a history row, to compare before
// and after later writes.
func writeRow(t *testing.T, database, table, idColumn, id string) string {
	t.Helper()
	var row string
	err := rows(t, database).QueryRow("SELECT json_array(w.write_id, w.at, w.device_id, w.actor, w.harness, w.model, w.agent_session, w.transport_session, w.via) FROM "+table+
		" x JOIN writes w USING (write_id) WHERE x."+idColumn+" = ?", id).Scan(&row)
	if err != nil {
		t.Fatalf("%s %s: %v", table, id, err)
	}
	return row
}

// import2xOAuth writes state as a 2.x server's oauth.json and imports it
// into c's server.db, as mandalore migrate from-2x does.
func import2xOAuth(t *testing.T, c Config, state any) {
	t.Helper()
	old := t.TempDir()
	if err := writeState(filepath.Join(old, oauthStateFile), state); err != nil {
		t.Fatal(err)
	}
	db, err := openServerDB(c)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.DB.Transact(bg, func(tx *sql.Tx) error {
		_, _, err := importMigrated2xOAuth(bg, tx, old)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// oauthTables dumps server.db's OAuth tables as text, to look for a secret
// stored in clear or to compare before and after.
func oauthTables(t *testing.T, c Config) string {
	t.Helper()
	db := rows(t, c.ServerDB())
	var out strings.Builder
	for _, table := range []string{"owner", "passkeys", "owner_enrollments", "owner_sessions", "oauth_clients", "installations", "grants", "tokens"} {
		r, err := db.Query("SELECT * FROM " + table + " ORDER BY 1")
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := r.Columns()
		for r.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := r.Scan(ptrs...); err != nil {
				r.Close()
				t.Fatal(err)
			}
			fmt.Fprintf(&out, "%s %q\n", table, vals)
		}
		r.Close()
	}
	return out.String()
}

// failOAuth makes the OAuth store's reads or saves fail until the returned
// function is called or the test ends.
func failOAuth(t *testing.T, stage string) func() {
	t.Helper()
	saved := oauthFault
	oauthFault = func(s string) error {
		if s == stage {
			return errors.New("synthetic " + stage + " failure")
		}
		return nil
	}
	restore := func() { oauthFault = saved }
	t.Cleanup(restore)
	return restore
}
