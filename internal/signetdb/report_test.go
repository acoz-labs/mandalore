package signetdb

import (
	"database/sql"
	"encoding/binary"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// ruleSignet is a closed signet with a saved record, and the file's path.
func ruleSignet(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "signet.db")
	s, err := Create(ctx, path, CreateInput{Name: "Synthetic", DeviceID: "device-server", DeviceLabel: "Server"}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	change(t, path, saved("w1", "r1", "v1", ""))
	return path
}

func written(id, via string) string {
	return "INSERT INTO writes(write_id, at, device_id, actor, harness, via) VALUES ('" + id + "', 1, 'device-server', 'owner', 'test', '" + via + "');"
}

// saved is a record's first version, or with a parent a correction.
func saved(write, record, revision, parent string) string {
	q := written(write, "mcp")
	if parent == "" {
		q += "INSERT INTO records SELECT '" + record + "', 'fact', scope, '" + write + "' FROM scopes LIMIT 1;"
	}
	q += "INSERT INTO revisions VALUES ('" + revision + "', '" + record + "', 'Synthetic', 'Synthetic', 'private', 'stable', 'observation', 'high', 1, NULL, 'test', NULL, 2, '" + write + "');"
	if parent != "" {
		q += "INSERT INTO revision_parents VALUES ('" + revision + "', '" + parent + "');"
	}
	return q
}

// change edits the file as damage or another copy's history would: without
// the store's rules.
func change(t *testing.T, path, statements string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=rw&_pragma=foreign_keys(0)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	rows, err := db.Query("SELECT 'DROP TRIGGER \"' || name || '\"' FROM sqlite_schema WHERE type = 'trigger'")
	if err != nil {
		t.Fatal(err)
	}
	var drops []string
	for rows.Next() {
		var q string
		if err := rows.Scan(&q); err != nil {
			t.Fatal(err)
		}
		drops = append(drops, q)
	}
	rows.Close()
	if _, err := db.Exec(strings.Join(drops, ";") + ";" + statements); err != nil {
		t.Fatalf("%v: %s", err, statements)
	}
}

// A checkpoint that a kill stops part way leaves the file with only some of
// the log's pages, which can make it unreadable alone. With its log it is
// whole, and never refused.
func TestAKillDuringACheckpoint(t *testing.T) {
	path := ruleSignet(t)
	db, err := sql.Open("sqlite", "file:"+path+"?mode=rw&_pragma=wal_autocheckpoint(0)&_pragma=foreign_keys(0)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for i := range 200 {
		n := strconv.Itoa(i)
		if _, err := db.Exec(saved("w-"+n, "r-"+n, "v-"+n, "")); err != nil {
			t.Fatal(err)
		}
	}
	file, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	wal, err := os.ReadFile(path + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	// SQLite copies each page's last version, in the order of the pages.
	size := int(binary.BigEndian.Uint32(wal[8:]))
	pages := map[int][]byte{}
	for at := 32; at+24+size <= len(wal); at += 24 + size {
		pages[int(binary.BigEndian.Uint32(wal[at:]))] = wal[at+24 : at+24+size]
	}
	if len(pages) < 10 {
		t.Fatalf("the log holds only %d pages", len(pages))
	}
	dir := t.TempDir()
	for k, page := range slices.Sorted(maps.Keys(pages)) {
		end := page * size
		if len(file) < end {
			file = append(file, make([]byte, end-len(file))...)
		}
		copy(file[end-size:], pages[page])
		at := filepath.Join(dir, strconv.Itoa(k)+".db")
		if err := errors.Join(os.WriteFile(at, file, 0600), os.WriteFile(at+"-wal", wal, 0600)); err != nil {
			t.Fatal(err)
		}
		s, _, err := OpenReport(ctx, at, "signet.db", "", Options{})
		if err != nil {
			t.Errorf("after %d of %d pages: %v", k+1, len(pages), err)
			continue
		}
		var n int
		if err := s.Reader().QueryRow("SELECT count(*) FROM writes WHERE write_id LIKE 'w-%'").Scan(&n); err != nil || n != 200 {
			t.Errorf("after %d pages: %d writes, %v", k+1, n, err)
		}
		s.Close()
	}
}

// Two copies of one signet stand for the file alone and for the file read
// with its -wal.
func TestKeepsWrites(t *testing.T) {
	for name, c := range map[string]struct {
		alone, pair string
		want        bool
	}{
		"nothing new":                      {want: true},
		"a new record":                     {pair: saved("w2", "r2", "v2", ""), want: true},
		"a correction":                     {pair: saved("w2", "r1", "v2", "v1"), want: true},
		"another signet":                   {pair: "UPDATE signet_meta SET value = 'signet_other' WHERE key = 'signet_id'"},
		"a write missing":                  {alone: saved("w2", "r2", "v2", "")},
		"a write in another's place":       {alone: saved("w2", "r2", "v2", ""), pair: saved("w3", "r3", "v3", "")},
		"a write that lost its rows":       {pair: written("w2", "mcp")},
		"a page's write without rows":      {pair: written("w2", "page")},
		"a command's write without rows":   {pair: written("w2", "cli")},
		"a migration's write without rows": {pair: written("w2", "migration")},
		"adoption's write without rows":    {pair: written("w2", "adoption"), want: true},
		"the system's write without rows":  {pair: written("w2", "system"), want: true},
		"no rows in the file alone either": {alone: written("w2", "mcp"), pair: written("w2", "mcp"), want: true},
		"one more without rows":            {alone: written("w2", "mcp"), pair: written("w2", "mcp") + written("w3", "mcp")},
		"an upgrade in the log":            {alone: "PRAGMA user_version = 12", pair: written("w2", "mcp"), want: true},
		"a write missing after an upgrade": {alone: "PRAGMA user_version = 12;" + written("w2", "mcp")},
		"a correction that lost its link":  {pair: saved("w2", "r1", "v2", "v1") + "DELETE FROM revision_parents"},
		"a record that lost every version": {pair: "DELETE FROM revisions"},
		"the link was missing before": {alone: saved("w2", "r1", "v2", "v1") + "DELETE FROM revision_parents",
			pair: saved("w2", "r1", "v2", "v1") + "DELETE FROM revision_parents;" + saved("w3", "r3", "v3", ""), want: true},
	} {
		t.Run(name, func(t *testing.T) {
			first := ruleSignet(t)
			raw, err := os.ReadFile(first)
			if err != nil {
				t.Fatal(err)
			}
			second := filepath.Join(t.TempDir(), "signet.db")
			if err := os.WriteFile(second, raw, 0600); err != nil {
				t.Fatal(err)
			}
			var conns []*sql.Conn
			for path, q := range map[string]string{first: c.alone, second: c.pair} {
				if q != "" {
					change(t, path, q)
				}
			}
			for _, path := range []string{first, second} {
				db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { db.Close() })
				conn, err := db.Conn(ctx)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { conn.Close() })
				conns = append(conns, conn)
			}
			if got, err := keepsWrites(ctx, conns[0], conns[1]); err != nil || got != c.want {
				t.Errorf("%v, %v; want %v", got, err, c.want)
			}
		})
	}
}
