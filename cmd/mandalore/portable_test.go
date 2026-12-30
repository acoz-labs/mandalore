package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// signet export and signet import round-trip a signet through the CLI;
// export refuses an existing file and import an existing signet, and a
// refused command leaves nothing behind.
func TestSignetExportAndImportCommands(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "signet.db")
	if v, code := cli(t, []string{"signet", "create", "--to", src, "--name", "Synthetic", "--device-label", "Synthetic server"}, ""); code != 0 || !v.OK {
		t.Fatalf("create: %d %+v", code, v)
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

// A refused archive path says what is wrong: the name is taken, or the folder
// can't hold a new file.
func TestSignetExportSaysWhyItCantCreateTheArchive(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "signet.db")
	if v, code := cli(t, []string{"signet", "create", "--to", src, "--name", "Synthetic", "--device-label", "Synthetic server"}, ""); code != 0 || !v.OK {
		t.Fatalf("create: %d %+v", code, v)
	}
	taken := filepath.Join(dir, "taken")
	if err := os.WriteFile(taken, []byte("someone else's"), 0600); err != nil {
		t.Fatal(err)
	}
	readOnly := filepath.Join(dir, "read-only")
	if err := os.Mkdir(readOnly, 0500); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ name, to, message string }{
		{"a taken name", taken, "Cannot create the archive; it must be a new file."},
		{"a missing folder", filepath.Join(dir, "missing", "archive.tar.zst"), "Cannot create the archive: its folder doesn't exist."},
		{"a file as the folder", filepath.Join(taken, "archive.tar.zst"), "Cannot create the archive: a file can't be made in its folder: not a directory."},
		{"a read-only folder", filepath.Join(readOnly, "archive.tar.zst"), "Cannot create the archive: a file can't be made in its folder: permission denied."},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.name == "a read-only folder" && os.Geteuid() == 0 {
				t.Skip("root can write there")
			}
			v, code := cli(t, []string{"signet", "export", src, "--out", c.to}, "")
			if code != 1 || v.OK || v.Error.Code != "signet.export_failed" || v.Error.Message != c.message {
				t.Errorf("%d %+v", code, v.Error)
			}
		})
	}
	if got, err := os.ReadFile(taken); err != nil || string(got) != "someone else's" {
		t.Errorf("the file with the taken name: %q %v", got, err)
	}
}

// Export of a signet with a graph fault still writes the archive and says
// the check failed; import refuses that archive, so the fault never becomes
// a live signet (#301).
func TestSignetExportReportsAndImportRefusesAGraphFault(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "signet.db")
	if v, code := cli(t, []string{"signet", "create", "--to", src, "--name", "Synthetic", "--device-label", "Synthetic server"}, ""); code != 0 || !v.OK {
		t.Fatalf("create: %d %+v", code, v)
	}
	raw, err := sql.Open("sqlite", "file:"+src)
	if err != nil {
		t.Fatal(err)
	}
	var device string
	if err := raw.QueryRow("SELECT value FROM signet_meta WHERE key = 'server_device_id'").Scan(&device); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	m, err := memory.OpenServiceDB(src, memory.Authorship{DeviceID: device, Actor: "Synthetic", Harness: "test"}, memory.DBOptions{Via: signetdb.ViaCLI})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, summary := range []string{"Synthetic first fact", "Synthetic second fact"} {
		r, err := m.Remember(memory.Write{Kind: "fact", Summary: summary, Body: summary + ".", Basis: "observation", Reason: "Synthetic"})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, r.ID)
	}
	m.Close()
	archive := filepath.Join(dir, "clean.tar.zst")
	if v, code := cli(t, []string{"signet", "export", src, "--out", archive}, ""); code != 0 || !v.OK || validationOf(v) != "clean" {
		t.Fatalf("export of a valid signet: %d %+v", code, v)
	}
	// A correction with an empty summary: the foreign keys hold and the
	// state derives, so only graph validation sees it.
	raw, err = sql.Open("sqlite", "file:"+src)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO revisions (revision_id, record_id, summary, body, sensitivity, volatility, basis, confidence, effective_from, last_verified_at, change_reason, extensions, origin_schema, write_id)
			SELECT 'rev-emptysummary', record_id, '', body, sensitivity, volatility, basis, confidence, effective_from, last_verified_at, change_reason, extensions, origin_schema, write_id FROM revisions WHERE revision_id = ?1`,
		"INSERT INTO revision_sources (revision_id, source_ref) SELECT 'rev-emptysummary', source_ref FROM revision_sources WHERE revision_id = ?1",
		"INSERT INTO revision_visibility_refs (revision_id, event_id) SELECT 'rev-emptysummary', event_id FROM revision_visibility_refs WHERE revision_id = ?1",
		"INSERT INTO revision_parents (revision_id, parent_id) VALUES ('rev-emptysummary', ?1)",
	} {
		if _, err := raw.Exec(q, ids[0]); err != nil {
			t.Fatal(err)
		}
	}
	raw.Close()
	archive = filepath.Join(dir, "faulty.tar.zst")
	v, code := cli(t, []string{"signet", "export", src, "--out", archive}, "")
	if code != 0 || !v.OK || !strings.HasPrefix(validationOf(v), "failed") {
		t.Fatalf("export of a faulty signet: %d %+v", code, v)
	}
	if _, err := os.Stat(archive); err != nil {
		t.Fatal("the faulty signet's archive wasn't written")
	}
	into := filepath.Join(dir, "copy")
	if v, code = cli(t, []string{"signet", "import", archive, "--into", into}, ""); code == 0 || v.OK || v.Error.Code != "signet.import_failed" || !strings.Contains(v.Error.Message, "graph validation") {
		t.Fatalf("import of a faulty archive: %d %+v %+v", code, v, v.Error)
	}
	if _, err := os.Lstat(filepath.Join(into, "signet.db")); !os.IsNotExist(err) {
		t.Fatal("a refused import left a signet")
	}
}

func validationOf(v api.Envelope) string {
	m, _ := v.Result.(map[string]any)
	s, _ := m["validation"].(string)
	return s
}
