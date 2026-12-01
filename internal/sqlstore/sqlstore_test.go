package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var ctx = context.Background()

func kind(steps ...Step) Kind {
	return Kind{Name: "test", ApplicationID: 0x54455354, Steps: steps}
}

var v1 = Exec("CREATE TABLE a (x INTEGER) STRICT")

func create(t *testing.T, k Kind) (*DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	d, err := Create(ctx, path, k, nil)
	if err != nil {
		t.Fatal(err)
	}
	return d, path
}

func TestSettings(t *testing.T) {
	d, _ := create(t, kind(v1))
	defer d.Close()
	for name, pool := range map[string]*sql.DB{"writer": d.Writer, "reader": d.Reader} {
		for pragma, want := range map[string]string{"journal_mode": "wal", "synchronous": "2", "foreign_keys": "1", "busy_timeout": "5000"} {
			var got string
			if err := pool.QueryRow("PRAGMA " + pragma).Scan(&got); err != nil || got != want {
				t.Errorf("%s %s = %q, %v; want %q", name, pragma, got, err, want)
			}
		}
	}
	if _, err := d.Reader.Exec("INSERT INTO a VALUES (1)"); err == nil {
		t.Fatal("reader pool wrote")
	}
}

func TestCreateRefusesExistingAndLeavesNothingOnFailure(t *testing.T) {
	d, path := create(t, kind(v1))
	d.Close()
	if _, err := Create(ctx, path, kind(v1), nil); !errors.Is(err, ErrExists) {
		t.Fatalf("existing path: %v", err)
	}
	dir := t.TempDir()
	failing := filepath.Join(dir, "fail.db")
	if _, err := Create(ctx, failing, kind(v1), func(context.Context, *sql.Tx) error { return errors.New("init failed") }); err == nil {
		t.Fatal("failed init created a database")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("failed create left %v", entries)
	}
}

func TestOpenRefusesOtherKindsAndLinks(t *testing.T) {
	d, path := create(t, kind(v1))
	d.Close()
	other := Kind{Name: "other", ApplicationID: 1, Steps: []Step{v1}}
	if _, err := Open(ctx, path, other); !errors.Is(err, ErrNotDatabase) {
		t.Fatalf("other kind: %v", err)
	}
	plain := filepath.Join(t.TempDir(), "plain.db")
	raw, err := sql.Open("sqlite", plain)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("CREATE TABLE t (x)"); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	if _, err := Open(ctx, plain, kind(v1)); !errors.Is(err, ErrNotDatabase) {
		t.Fatalf("plain SQLite file: %v", err)
	}
	link := filepath.Join(t.TempDir(), "link.db")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, link, kind(v1)); err == nil {
		t.Fatal("opened through a symlink")
	}
}

func TestNewerSchemaRefused(t *testing.T) {
	d, path := create(t, kind(v1, Exec("CREATE TABLE b (x INTEGER) STRICT")))
	d.Close()
	if _, err := Open(ctx, path, kind(v1)); !errors.Is(err, ErrNewerSchema) {
		t.Fatalf("newer schema: %v", err)
	}
}

func snapshots(t *testing.T, path string) []string {
	t.Helper()
	found, err := filepath.Glob(path + ".pre-v*")
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func TestUpgradeSnapshotsThenAppliesForward(t *testing.T) {
	d, path := create(t, kind(v1))
	if _, err := d.Writer.Exec("INSERT INTO a VALUES (7)"); err != nil {
		t.Fatal(err)
	}
	d.Close()
	d, err := Open(ctx, path, kind(v1, Exec("CREATE TABLE b (x INTEGER) STRICT")))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var version int
	if err := d.Reader.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 2 {
		t.Fatalf("version %d, %v", version, err)
	}
	if _, err := d.Writer.Exec("INSERT INTO b VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	snaps := snapshots(t, path)
	if len(snaps) != 1 || !strings.Contains(snaps[0], ".pre-v2-") {
		t.Fatalf("snapshots %v", snaps)
	}
	info, err := os.Stat(snaps[0])
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("snapshot mode %v, %v", info, err)
	}
	old, err := Open(ctx, snaps[0], kind(v1))
	if err != nil {
		t.Fatalf("snapshot isn't the old database: %v", err)
	}
	defer old.Close()
	var x int
	if err := old.Reader.QueryRow("SELECT x FROM a").Scan(&x); err != nil || x != 7 {
		t.Fatalf("snapshot content %d, %v", x, err)
	}
}

func TestFailedUpgradeChangesNothing(t *testing.T) {
	d, path := create(t, kind(v1))
	d.Close()
	broken := kind(v1, Exec("CREATE TABLE b (x INTEGER) STRICT"), Exec("THIS IS NOT SQL"))
	if _, err := Open(ctx, path, broken); err == nil {
		t.Fatal("broken upgrade succeeded")
	}
	d, err := Open(ctx, path, kind(v1))
	if err != nil {
		t.Fatalf("database no longer opens at its old version: %v", err)
	}
	defer d.Close()
	var n int
	if err := d.Reader.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name = 'b'").Scan(&n); err != nil || n != 0 {
		t.Fatalf("partial upgrade left table b: %d, %v", n, err)
	}
}
