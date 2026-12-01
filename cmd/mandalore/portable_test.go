package main

import (
	"os"
	"path/filepath"
	"testing"
)

// signet export and signet import round-trip a signet through the CLI;
// export refuses an existing file and import an existing signet, and a
// refused command leaves nothing behind.
func TestSignetExportAndImportCommands(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "signet.db")
	if v, code := cli(t, []string{"signet", "create-db", "--to", src, "--name", "Synthetic", "--device-label", "Synthetic server"}, ""); code != 0 || !v.OK {
		t.Fatalf("create-db: %d %+v", code, v)
	}
	archive := filepath.Join(dir, "synthetic.tar.zst")
	v, code := cli(t, []string{"signet", "export", src, "--out", archive}, "")
	if code != 0 || !v.OK {
		t.Fatalf("export: %d %+v", code, v)
	}
	if info, err := os.Stat(archive); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("archive: %v %v", info, err)
	}
	if v, code = cli(t, []string{"signet", "export", src, "--out", archive}, ""); code == 0 || v.OK || v.Error.Code != "signet.export_failed" {
		t.Fatalf("export over an existing file: %d %+v", code, v)
	}
	into := filepath.Join(dir, "copy")
	if v, code = cli(t, []string{"signet", "import", archive, "--into", into}, ""); code != 0 || !v.OK {
		t.Fatalf("import: %d %+v", code, v)
	}
	if v, code = cli(t, []string{"signet", "check", filepath.Join(into, "signet.db")}, ""); code != 0 || !v.OK {
		t.Fatalf("check the import: %d %+v", code, v)
	}
	if v, code = cli(t, []string{"signet", "import", archive, "--into", into}, ""); code == 0 || v.OK || v.Error.Code != "signet.import_failed" {
		t.Fatalf("import over an existing signet: %d %+v", code, v)
	}
	for _, args := range [][]string{{"signet", "export"}, {"signet", "export", src}, {"signet", "export", "--out", archive}, {"signet", "import", archive}, {"signet", "import", "--into", into}} {
		if v, code := cli(t, args, ""); code == 0 || v.OK || v.Error.Code != "input.invalid" {
			t.Errorf("%v: %d %+v", args, code, v)
		}
	}
	missing := filepath.Join(dir, "never.tar.zst")
	if v, code = cli(t, []string{"signet", "export", filepath.Join(dir, "missing.db"), "--out", missing}, ""); code == 0 || v.OK {
		t.Fatalf("export of a missing signet: %d %+v", code, v)
	}
	if _, err := os.Lstat(missing); !os.IsNotExist(err) {
		t.Fatal("a failed export left its file")
	}
}
