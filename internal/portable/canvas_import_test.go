package portable

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// The 3.x fixtures (#441): signets with pucks in every shape 3.4 and 3.8
// allowed, each with its own export, made by those releases' own code.
var canvasFixtures = map[string]string{
	"3.4.0": "../memory/testdata/v3.4.0-pucks",
	"3.8.0": "../signetdb/testdata/v3.8.0-pucks",
}

// canvasTables are the tables 4.0 drops (step 13), and none of which a 4.0
// export carries.
var canvasTables = []string{"board_text_dirty", "puck_ref_elements", "puck_refs", "board_files", "board_changes", "board_elements",
	"puck_sequences", "block_versions", "puck_blocks", "puck_versions", "pucks"}

// upgradedFixture opens a copy of a 3.x fixture's signet with this build,
// which upgrades it in place, and returns its path.
func upgradedFixture(t *testing.T, dir string) string {
	t.Helper()
	gz, err := os.Open(filepath.Join(dir, "signet.db.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	zr, err := gzip.NewReader(gz)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "signet.db")
	raw, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	var device string
	if err := ro(t, path).QueryRow("SELECT device_id FROM devices ORDER BY enrolled_at LIMIT 1").Scan(&device); err != nil {
		t.Fatal(err)
	}
	m, err := memory.OpenServiceDB(path, memory.Authorship{DeviceID: device, Actor: "Example", Harness: "test"}, memory.DBOptions{Via: signetdb.ViaCLI})
	if err != nil {
		t.Fatalf("upgrading the fixture: %v", err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// generatedID matches the IDs a conversion generates, which differ
// between two conversions of the same pucks: step 13's, and the board
// blocks step 11 makes for a 3.4 signet.
var generatedID = regexp.MustCompile(`\b(att|av|jrn|wr|entry|blk)-[0-9a-z]{26}\b`)

// converted is what step 13 made in a signet: each attachment as its
// scope, name, media type and content, and each journal entry as its
// scope, kind and summary, with generated IDs masked, sorted.
func converted(t *testing.T, path string) (attachments, entries []string) {
	t.Helper()
	db := ro(t, path)
	rows, err := db.Query(`SELECT a.scope, v.name, v.media_type, coalesce(b.data, x'') FROM attachments a
		JOIN attachment_versions v ON v.attachment_id = a.attachment_id
		LEFT JOIN blobs b ON b.sha256 = v.blob_sha256
		JOIN writes w ON w.write_id = v.write_id WHERE w.actor = ?`, signetdb.SystemActor)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var scope, name, media string
		var data []byte
		if err := rows.Scan(&scope, &name, &media, &data); err != nil {
			t.Fatal(err)
		}
		attachments = append(attachments, fmt.Sprintf("%s %s %s %s", scope, name, media, generatedID.ReplaceAll(data, []byte("$1-ID"))))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	rows, err = db.Query(`SELECT coalesce(j.scope, ''), j.kind, j.summary FROM journal_entries j
		JOIN writes w ON w.write_id = j.write_id WHERE w.actor = ?`, signetdb.SystemActor)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var scope, kind, summary string
		if err := rows.Scan(&scope, &kind, &summary); err != nil {
			t.Fatal(err)
		}
		entries = append(entries, scope+" "+kind+" "+generatedID.ReplaceAllString(summary, "$1-ID"))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(attachments)
	slices.Sort(entries)
	return attachments, entries
}

// Criterion 4: importing a 3.x export converts its pucks exactly as the
// in-place upgrade of the same signet does, with the database check
// clean; and an export of the result carries no canvas table and
// imports again unchanged.
func TestImportConvertsA3xArchive(t *testing.T) {
	for release, dir := range canvasFixtures {
		t.Run(release, func(t *testing.T) {
			archive, err := os.ReadFile(filepath.Join(dir, "signet.tar.zst"))
			if err != nil {
				t.Fatal(err)
			}
			imported, m, err := importInto(t, archive)
			if err != nil {
				t.Fatalf("importing the %s export: %v", release, err)
			}
			if m.SchemaVersion >= len(signetdb.Kind.Steps) {
				t.Fatalf("the %s export is at schema %d", release, m.SchemaVersion)
			}
			upgraded := upgradedFixture(t, dir)
			wantAtt, wantEntries := converted(t, upgraded)
			gotAtt, gotEntries := converted(t, imported)
			if len(wantAtt) == 0 || len(wantEntries) == 0 {
				t.Fatalf("the upgrade converted %d attachments and %d journal entries; the test proves nothing", len(wantAtt), len(wantEntries))
			}
			if !slices.Equal(gotAtt, wantAtt) {
				t.Errorf("the import's attachments differ from the upgrade's:\n%s\nwant\n%s", strings.Join(gotAtt, "\n"), strings.Join(wantAtt, "\n"))
			}
			if !slices.Equal(gotEntries, wantEntries) {
				t.Errorf("the import's journal entries differ from the upgrade's:\n%s\nwant\n%s", strings.Join(gotEntries, "\n"), strings.Join(wantEntries, "\n"))
			}
			for _, path := range []string{imported, upgraded} {
				if check, err := memory.CheckDB(path); err != nil || !check.OK() {
					t.Errorf("check: %+v %v", check, err)
				}
			}
			again, exported := export(t, imported)
			for _, table := range canvasTables {
				if _, ok := exported.Tables[table]; ok {
					t.Errorf("a 4.0 export carries %s", table)
				}
			}
			if exported.SchemaVersion != len(signetdb.Kind.Steps) {
				t.Errorf("a 4.0 export is at schema %d", exported.SchemaVersion)
			}
			reimported, _, err := importInto(t, again)
			if err != nil {
				t.Fatalf("importing a 4.0 export: %v", err)
			}
			if att, entries := converted(t, reimported); !slices.Equal(att, gotAtt) || !slices.Equal(entries, gotEntries) {
				t.Error("importing the 4.0 export changed what the conversion made")
			}
		})
	}
}

// A schema 12 archive with a live todos block, planted in this test as
// 3.x's puck_save wrote one (no 3.x write path made it after 3.0, #366):
// the import's step 13 retires it into the puck's Markdown file, and no
// to-do search row appears.
func TestImportRetiresAPlantedTodosBlock(t *testing.T) {
	archive, _ := export(t, migrated(t))
	old := atSchema(t, archive, 12)
	f := entries(t, old)
	m := manifestOf(t, f)
	first := func(table, column string) any {
		line, _, _ := bytes.Cut(f[m.Tables[table].File], []byte("\n"))
		var row map[string]any
		if err := json.Unmarshal(line, &row); err != nil {
			t.Fatalf("%s: %v", table, err)
		}
		return row[column]
	}
	write := first("writes", "write_id")
	var scope any
	for _, line := range bytes.Split(f[m.Tables["scopes"].File], []byte("\n")) {
		var row map[string]any
		if json.Unmarshal(line, &row) == nil && row["kind"] == "project" {
			scope = row["scope"] // 3.x kept a puck in a bounty
			break
		}
	}
	if scope == nil {
		t.Fatal("the archive has no bounty to plant a puck in")
	}
	plant := func(table string, row map[string]any) {
		table0 := m.Tables[table]
		full := map[string]any{}
		for _, c := range table0.Columns {
			full[c.Name] = row[c.Name]
		}
		raw, err := json.Marshal(full)
		if err != nil {
			t.Fatal(err)
		}
		f[table0.File] = append(f[table0.File], append(raw, '\n')...)
		table0.Rows++
		m.Tables[table] = table0
		for i := range m.Files {
			if m.Files[i].Name == table0.File {
				m.Files[i].Size, m.Files[i].SHA256 = int64(len(f[table0.File])), sum(f[table0.File])
			}
		}
	}
	plant("pucks", map[string]any{"puck_id": "puck-planted", "scope": scope, "created_write": write})
	plant("puck_versions", map[string]any{"version_id": "pv-planted", "puck_id": "puck-planted", "title": "Planted list", "archived": 0, "write_id": write})
	plant("puck_sequences", map[string]any{"puck_id": "puck-planted", "seq": 1})
	plant("puck_blocks", map[string]any{"block_id": "blk-planted", "puck_id": "puck-planted", "type": "todos", "created_write": write})
	plant("block_versions", map[string]any{"version_id": "bv-planted", "block_id": "blk-planted", "position": "i", "removed": 0, "seq": 1, "write_id": write})
	setManifest(t, f, m)
	path, _, err := importInto(t, rewrite(t, f, names(f), nil))
	if err != nil {
		t.Fatalf("a schema 12 archive with a planted todos block: %v", err)
	}
	if search := todoRows(t, path); search != 0 {
		t.Errorf("%d to-do search rows", search)
	}
	att, entries := converted(t, path)
	if len(att) != 1 || !strings.Contains(att[0], "Planted list.md") || !strings.Contains(att[0], "To-do list block blk-planted") || len(entries) != 1 {
		t.Fatalf("the planted puck converted to %q and %q", att, entries)
	}
	db := ro(t, path)
	var tables int
	if err := db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name IN ('pucks', 'puck_blocks', 'block_versions')").Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("%d canvas tables remain (%v)", tables, err)
	}
	if check, err := memory.CheckDB(path); err != nil || !check.OK() {
		t.Fatalf("check: %+v %v", check, err)
	}
}
