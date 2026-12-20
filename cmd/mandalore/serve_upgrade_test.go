package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A signet whose 4.0 upgrade refuses names the step and the puck that
// stopped it, so the owner can find it in their export (requester ruling
// 1 on #441), and still never shows the configured path: a step's error
// names rows and IDs only. Every other open error keeps the generic line.
func TestServeNamesThePuckAFailedUpgradeStoppedAt(t *testing.T) {
	gz, err := os.Open("../../internal/signetdb/testdata/v3.8.0-pucks/signet.db.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	zr, err := gzip.NewReader(gz)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "private-signet-folder")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "signet.db")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	var signetID string
	var pucks []string
	err = raw.QueryRow("SELECT value FROM signet_meta WHERE key = 'signet_id'").Scan(&signetID)
	if err == nil {
		// Every live board element stops being JSON, so the step refuses at
		// whichever puck it converts first.
		_, err = raw.Exec("UPDATE board_elements SET element = '{not json' WHERE is_deleted = 0")
	}
	if err == nil {
		var rows *sql.Rows
		if rows, err = raw.Query("SELECT puck_id FROM pucks"); err == nil {
			for rows.Next() {
				var id string
				if err = rows.Scan(&id); err != nil {
					break
				}
				pucks = append(pucks, id)
			}
			rows.Close()
		}
	}
	raw.Close()
	if err != nil || len(pucks) == 0 {
		t.Fatal(err, pucks)
	}
	body, _ := json.Marshal(map[string]any{"listen": "127.0.0.1:0", "public_url": "http://127.0.0.1:8730", "auth": "loopback-trust",
		"local_scope": "read-write", "state_dir": filepath.Join(t.TempDir(), "state"), "owner": map[string]any{"name": "Example"},
		"signets": []any{map[string]any{"slug": "primary", "database": path, "signet_id": signetID}}})
	config := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(config, body, 0o600); err != nil {
		t.Fatal(err)
	}
	// serve, and adopt, which opens the signet for writing before serve
	// ever has, both report the refusal.
	for _, args := range [][]string{{"serve", "--config", config}, {"adopt", "remove", "none", "--config", config}} {
		var out, errout bytes.Buffer
		if code := run(context.Background(), args, strings.NewReader(""), &out, &errout); code == 0 {
			t.Fatalf("%s: a refused upgrade succeeded", args[0])
		}
		var v struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(out.Bytes(), &v); err != nil {
			t.Fatalf("%s: error is not JSON: %s", args[0], out.String())
		}
		named := false
		for _, id := range pucks {
			named = named || strings.Contains(v.Error.Message, "schema step 13: puck "+id+": ")
		}
		if !named || !strings.HasPrefix(v.Error.Message, "signet primary: cannot upgrade its database: ") || !strings.Contains(v.Error.Message, "invalid character") {
			t.Fatalf("%s: message %q doesn't name the step, the puck and the reason", args[0], v.Error.Message)
		}
		for _, private := range []string{dir, "private-signet-folder", config} {
			if strings.Contains(out.String(), private) || strings.Contains(errout.String(), private) {
				t.Fatalf("%s: the configured path leaked: %s %s", args[0], out.String(), errout.String())
			}
		}
	}
	// The step's transaction rolled back: the signet is still 3.8.0's, with
	// its pucks, for the owner's export.
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version, n int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 12 {
		t.Fatalf("schema %d after a refused upgrade (%v)", version, err)
	}
	if err := db.QueryRow("SELECT count(*) FROM pucks").Scan(&n); err != nil || n != len(pucks) {
		t.Fatalf("%d pucks after a refused upgrade (%v)", n, err)
	}
}
