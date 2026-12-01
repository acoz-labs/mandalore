package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

func TestSignetCreateDBAndCheck(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "signet.db")
	v, code := cli(t, []string{"signet", "create-db", "--to", path, "--name", "Synthetic", "--device-label", "Laptop"}, "")
	if code != 0 || !v.OK {
		t.Fatalf("create-db: %d %+v", code, v.Error)
	}
	if v, code = cli(t, []string{"signet", "create-db", "--to", path, "--name", "Again", "--device-label", "Laptop"}, ""); code == 0 || v.OK {
		t.Fatal("create-db replaced an existing signet")
	}
	if v, code = cli(t, []string{"signet", "check", path}, ""); code != 0 || !v.OK {
		t.Fatalf("check: %d %+v", code, v.Error)
	}
	// A check changes nothing: no local state directory appears.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "signet.db" && e.Name() != "signet.db-wal" && e.Name() != "signet.db-shm" {
			t.Fatalf("check left %s", e.Name())
		}
	}
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("INSERT INTO item_ids (id, type) VALUES ('rec-stray', 'record')"); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	if v, code = cli(t, []string{"signet", "check", path}, ""); v.OK || v.Error.Code != "signet.check_failed" || code == 0 {
		t.Fatalf("check missed a damaged derived table: %d %+v", code, v)
	}
	for _, args := range [][]string{{"signet", "check"}, {"signet", "check", "--help"}, {"signet", "create-db", "--to", path}} {
		if v, code = cli(t, args, ""); v.OK || v.Error.Code != "input.invalid" || code != 2 {
			t.Fatalf("%v: %d %+v", args, code, v)
		}
	}
}
