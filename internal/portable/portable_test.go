package portable

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/migrate2x"
	"github.com/acoz-labs/mandalore/internal/searchindex"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
	"github.com/acoz-labs/mandalore/internal/testfixture"
	"github.com/klauspost/compress/zstd"
)

var ctx = context.Background()

// migrated is a synthetic 2.x server's signet migrated with migrate from-2x,
// so it holds every 2.x object, import_files with the 2.0 cutover receipt,
// and a migration receipt with server state; plus a blob and a 3.0 write.
func migrated(t *testing.T) string {
	t.Helper()
	path, _ := migratedWithServer(t)
	return path
}

// migratedWithServer also returns the server.db the migration wrote.
func migratedWithServer(t *testing.T) (string, string) {
	t.Helper()
	srv := testfixture.NewTwoXServer(t, false, "primary")
	to := t.TempDir()
	if r, err := migrate2x.FromTwoX(ctx, migrate2x.Options{Config: srv.Config, Slug: "primary", To: to}); err != nil || r.Result != signetdb.MigrationVerified {
		t.Fatalf("migrate: %+v %v", r, err)
	}
	path := migrate2x.SignetPath(to, "primary")
	db, err := signetdb.Open(ctx, path, signetdb.Options{})
	if err != nil {
		t.Fatal(err)
	}
	device, err := db.Meta(ctx, "server_device_id")
	if err != nil {
		t.Fatal(err)
	}
	actor := signetdb.SystemActor
	if _, err := db.Write(ctx, signetdb.Provenance{DeviceID: device, Actor: &actor, Via: signetdb.ViaSystem}, func(w *signetdb.Tx) error {
		_, err := w.PutBlob([]byte("synthetic attachment bytes"))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	db.Close()
	m, err := memory.OpenServiceDB(path, memory.Authorship{DeviceID: device, Actor: "Synthetic owner", Harness: "test"}, memory.DBOptions{Via: signetdb.ViaCLI, LocalDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Remember(memory.Write{Kind: "fact", Summary: "Written on 3.0", Body: "Synthetic.", Basis: "observation", Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	m.Close()
	return path, migrate2x.ServerPath(to)
}

func export(t *testing.T, path string) ([]byte, Manifest) {
	t.Helper()
	var buf bytes.Buffer
	m, err := Export(ctx, path, &buf, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return buf.Bytes(), m
}

func importInto(t *testing.T, archive []byte) (string, Manifest, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "imported", "signet.db")
	m, err := Import(ctx, bytes.NewReader(archive), path)
	return path, m, err
}

func ro(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func count(t *testing.T, db *sql.DB, table string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(fmt.Sprintf("SELECT count(*) FROM %q", table)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// dump lists a table's rows as text, in rowid order.
func dump(t *testing.T, db *sql.DB, table string) []string {
	t.Helper()
	rows, err := db.Query(fmt.Sprintf("SELECT * FROM %q ORDER BY rowid", table))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	var out []string
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%q", vals))
	}
	return out
}

// Acceptance 4: an export imports into an empty signet with equal counts in
// every table, writes included, and equal content; derived tables are
// rebuilt to the same rows; the result passes signet check. Exporting the
// import gives the same table files, byte for byte.
func TestExportImportsWithEqualCountsAndContent(t *testing.T) {
	src := migrated(t)
	archive, m := export(t, src)
	dst, _, err := importInto(t, archive)
	if err != nil {
		t.Fatal(err)
	}
	a, b := ro(t, src), ro(t, dst)
	if m.Tables["writes"].Rows == 0 || m.Blobs != 1 || m.Tables["import_files"].Rows == 0 || m.Tables["migrations"].Rows != 1 {
		t.Fatalf("the fixture doesn't exercise the export: %+v", m)
	}
	for name, table := range m.Tables {
		want := count(t, a, name)
		if name == "import_files" {
			var stateDir int
			if err := a.QueryRow("SELECT count(*) FROM import_files WHERE path LIKE 'state_dir/%'").Scan(&stateDir); err != nil || stateDir != 1 {
				t.Fatalf("the fixture has %d state_dir files: %v", stateDir, err)
			}
			want -= stateDir
		}
		if got := count(t, b, name); got != want || table.Rows != want {
			t.Errorf("%s: %d rows imported, %d in the manifest, %d in the source", name, got, table.Rows, want)
		}
		x, y := dump(t, a, name), dump(t, b, name)
		switch name {
		case "import_files":
			// The source without its state_dir/ file.
			x = slices.DeleteFunc(x, func(row string) bool { return strings.Contains(row, `"state_dir/`) })
		case "migrations":
			// The receipt keeps only the signet's own fields.
			x = migrationsWithSignetReceipts(t, a)
		}
		if !equal(x, y) {
			t.Errorf("%s: content differs", name)
		}
	}
	// The migrated source was indexed as it was mapped; the import rebuilds
	// the same index.
	for _, derived := range []string{"record_state", "item_ids", "search_items"} {
		x, y := dump(t, a, derived), dump(t, b, derived)
		sort.Strings(x)
		sort.Strings(y)
		if len(x) == 0 || !equal(x, y) {
			t.Errorf("%s: rebuilt rows differ (%d vs %d)", derived, len(x), len(y))
		}
	}
	if c, err := memory.CheckDB(dst); err != nil || !c.OK() {
		t.Fatalf("signet check on the import: %+v %v", c, err)
	}
	for _, db := range []*sql.DB{a, b} {
		if diffs, err := searchindex.Check(context.Background(), db); err != nil || len(diffs) != 0 {
			t.Errorf("search index: %v %v", diffs, err)
		}
	}
	_, again := export(t, dst)
	if !slices.Equal(again.Files, m.Files) {
		t.Error("a re-export of the import differs")
	}
}

// migrationsWithSignetReceipts dumps migrations as an export carries them.
func migrationsWithSignetReceipts(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query("SELECT migration_id, from_format, source_commit, at, state, receipt FROM migrations ORDER BY rowid")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id, commit, state string
		var format, at int64
		var receipt sql.NullString
		if err := rows.Scan(&id, &format, &commit, &at, &state, &receipt); err != nil {
			t.Fatal(err)
		}
		var kept any
		if receipt.Valid {
			r, err := signetReceipt(receipt.String)
			if err != nil {
				t.Fatal(err)
			}
			kept = r
		}
		out = append(out, fmt.Sprintf("%q", []any{id, format, commit, at, state, kept}))
	}
	return out
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// entries reads an archive's files.
func entries(t *testing.T, archive []byte) map[string][]byte {
	t.Helper()
	zr, err := zstd.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	out := map[string][]byte{}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out[h.Name], _ = io.ReadAll(tr)
	}
}

// The plan's proof: the migrated fixture's server state (token hashes,
// passkeys, installations, client device keys, the cutover receipt, what
// the migration put in server.db) is nowhere in the archive.
func TestExportCarriesNoServerState(t *testing.T) {
	src, serverDB := migratedWithServer(t)
	archive, _ := export(t, src)
	all := entries(t, archive)
	var text strings.Builder
	for name, data := range all {
		if strings.Contains(name, "state_dir") || strings.Contains(name, "oauth") || strings.HasSuffix(name, "devices.json") || strings.HasSuffix(name, "backup.json") {
			t.Errorf("archive entry %s", name)
		}
		text.WriteString(name + "\n")
		text.Write(data)
	}
	hash := func(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
	// The positive control: every value is in the migrated source (server.db,
	// or the signet's archived cutover receipt and migration receipt), so
	// its absence from the archive is the export's doing.
	var source strings.Builder
	for _, db := range []struct {
		path   string
		tables []string
	}{{serverDB, []string{"tokens", "passkeys", "installations", "owner_enrollments", "client_devices"}}, {src, []string{"import_files", "migrations"}}} {
		for _, table := range db.tables {
			for _, row := range dump(t, ro(t, db.path), table) {
				source.WriteString(row + "\n")
			}
		}
	}
	for _, secret := range []string{
		hash("synthetic-access"), hash("synthetic-refresh"), hash("synthetic-rotated"), hash("synthetic-enrollment-link"),
		"synthetic-credential", "inst-dcr-synthetic", "inst-synthetic-doc", "inst-synthetic-primary", "client-dcr-synthetic",
		"state_dir/", "migration.json", `\"server_state\"`, `\"oauth_sha256\"`, `\"remote_check\"`, `\"slug\"`,
	} {
		if !strings.Contains(source.String(), secret) {
			t.Errorf("the fixture doesn't hold %q, so its absence proves nothing", secret)
		}
		if strings.Contains(text.String(), strings.ReplaceAll(secret, `\"`, `"`)) {
			t.Errorf("the archive holds %q", secret)
		}
	}
	var receipt string
	for _, line := range strings.Split(string(all["tables/migrations.jsonl"]), "\n") {
		if line != "" {
			var row map[string]any
			if err := json.Unmarshal([]byte(line), &row); err != nil {
				t.Fatal(err)
			}
			receipt, _ = row["receipt"].(string)
		}
	}
	if !strings.Contains(receipt, `"verification"`) || !strings.Contains(receipt, `"result":"verified"`) {
		t.Fatalf("the migration receipt lost the signet's own fields: %s", receipt)
	}
}

// Import never merges: an existing target is refused, untouched.
func TestImportRefusesAnExistingSignet(t *testing.T) {
	src := migrated(t)
	archive, _ := export(t, src)
	before, _ := os.ReadFile(src)
	if _, err := Import(ctx, bytes.NewReader(archive), src); err == nil {
		t.Fatal("import into an existing signet succeeded")
	}
	if after, _ := os.ReadFile(src); !bytes.Equal(before, after) {
		t.Fatal("a refused import changed the existing signet")
	}
}

// rewrite builds an archive from entries, in the given order.
func rewrite(t *testing.T, files map[string][]byte, order []string, mutate func(h *tar.Header)) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw, _ := zstd.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for _, name := range order {
		h := &tar.Header{Name: name, Mode: 0600, Size: int64(len(files[name])), Typeflag: tar.TypeReg}
		if mutate != nil {
			mutate(h)
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		tw.Write(files[name])
	}
	tw.Close()
	zw.Close()
	return buf.Bytes()
}

// names orders an archive's entries as an export does: the manifest, then
// its declared files that are present, then any undeclared extras.
func names(files map[string][]byte) []string {
	var m Manifest
	_ = json.Unmarshal(files["manifest.json"], &m)
	out := []string{"manifest.json"}
	declared := map[string]bool{"manifest.json": true}
	for _, f := range m.Files {
		declared[f.Name] = true
		if _, ok := files[f.Name]; ok {
			out = append(out, f.Name)
		}
	}
	var extra []string
	for n := range files {
		if !declared[n] {
			extra = append(extra, n)
		}
	}
	sort.Strings(extra)
	return append(out, extra...)
}

func manifestOf(t *testing.T, files map[string][]byte) Manifest {
	t.Helper()
	var m Manifest
	if err := json.Unmarshal(files["manifest.json"], &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func setManifest(t *testing.T, files map[string][]byte, m Manifest) {
	t.Helper()
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	files["manifest.json"] = raw
}

func sum(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// Every tampered archive is refused, and nothing is written.
func TestImportRefusesTamperedArchives(t *testing.T) {
	archive, _ := export(t, migrated(t))
	clone := func() map[string][]byte {
		out := map[string][]byte{}
		for k, v := range entries(t, archive) {
			out[k] = bytes.Clone(v)
		}
		return out
	}
	// redeclare puts a changed file's size and hash in the manifest, as a
	// careful forger would.
	redeclare := func(f map[string][]byte, m *Manifest, name string) {
		for i := range m.Files {
			if m.Files[i].Name == name {
				m.Files[i].Size, m.Files[i].SHA256 = int64(len(f[name])), sum(f[name])
			}
		}
	}
	blob := func(f map[string][]byte) string {
		for n := range f {
			if strings.HasPrefix(n, "blobs/") {
				return n
			}
		}
		t.Fatal("no blob")
		return ""
	}
	cases := map[string]func() []byte{
		"a changed row": func() []byte {
			f := clone()
			f["tables/journal_entries.jsonl"] = bytes.Replace(f["tables/journal_entries.jsonl"], []byte(`"summary":"`), []byte(`"summary":"forged `), 1)
			return rewrite(t, f, names(f), nil)
		},
		"a dropped row with the manifest fixed": func() []byte {
			// import_files refers to the migration; the foreign-key check at
			// commit refuses the archive.
			f := clone()
			f["tables/migrations.jsonl"] = nil
			m := manifestOf(t, f)
			d := m.Tables["migrations"]
			d.Rows = 0
			m.Tables["migrations"] = d
			redeclare(f, &m, "tables/migrations.jsonl")
			setManifest(t, f, m)
			return rewrite(t, f, names(f), nil)
		},
		"a wrong row count": func() []byte {
			f := clone()
			m := manifestOf(t, f)
			w := m.Tables["writes"]
			w.Rows++
			m.Tables["writes"] = w
			setManifest(t, f, m)
			return rewrite(t, f, names(f), nil)
		},
		"an altered blob of the same length": func() []byte {
			f := clone()
			n := blob(f)
			f[n] = bytes.Repeat([]byte("x"), len(f[n]))
			return rewrite(t, f, names(f), nil)
		},
		"an altered blob redeclared": func() []byte {
			f := clone()
			n := blob(f)
			f[n] = bytes.Repeat([]byte("x"), len(f[n]))
			m := manifestOf(t, f)
			redeclare(f, &m, n)
			setManifest(t, f, m)
			return rewrite(t, f, names(f), nil)
		},
		"a missing blob": func() []byte {
			f := clone()
			delete(f, blob(f))
			return rewrite(t, f, names(f), nil)
		},
		"an undeclared entry": func() []byte {
			f := clone()
			f["tables/extra.jsonl"] = []byte("{}\n")
			return rewrite(t, f, names(f), nil)
		},
		"a path outside the archive": func() []byte {
			f := clone()
			f["../escape"] = []byte("x")
			return rewrite(t, f, names(f), nil)
		},
		"a symlink entry": func() []byte {
			f := clone()
			return rewrite(t, f, names(f), func(h *tar.Header) {
				if strings.HasPrefix(h.Name, "blobs/") {
					h.Typeflag, h.Linkname, h.Size = tar.TypeSymlink, "/etc/passwd", 0
				}
			})
		},
		"the manifest not first": func() []byte {
			f := clone()
			order := names(f)
			return rewrite(t, f, append(order[1:], order[0]), nil)
		},
		"a derived table": func() []byte {
			f := clone()
			f["tables/record_state.jsonl"] = []byte{}
			m := manifestOf(t, f)
			m.Tables["record_state"] = Table{File: "tables/record_state.jsonl"}
			m.Files = append(m.Files, File{Name: "tables/record_state.jsonl", SHA256: sum(nil)})
			setManifest(t, f, m)
			return rewrite(t, f, names(f), nil)
		},
		"a full-text index table": func() []byte {
			f := clone()
			f["tables/search_fts_docsize.jsonl"] = []byte("{\"id\":1,\"sz\":\"AAAA\"}\n")
			m := manifestOf(t, f)
			m.Tables["search_fts_docsize"] = Table{File: "tables/search_fts_docsize.jsonl", Rows: 1, Columns: []Column{{"id", "INTEGER"}, {"sz", "BLOB"}}}
			m.Files = append(m.Files, File{Name: "tables/search_fts_docsize.jsonl"})
			redeclare(f, &m, "tables/search_fts_docsize.jsonl")
			setManifest(t, f, m)
			return rewrite(t, f, names(f), nil)
		},
		"a table left out": func() []byte {
			f := clone()
			delete(f, "tables/journal_entries.jsonl")
			m := manifestOf(t, f)
			delete(m.Tables, "journal_entries")
			m.Files = slices.DeleteFunc(m.Files, func(x File) bool { return x.Name == "tables/journal_entries.jsonl" })
			setManifest(t, f, m)
			return rewrite(t, f, names(f), nil)
		},
		"a column left out": func() []byte {
			f := clone()
			m := manifestOf(t, f)
			d := m.Tables["devices"]
			d.Columns = d.Columns[:len(d.Columns)-1]
			m.Tables["devices"] = d
			setManifest(t, f, m)
			return rewrite(t, f, names(f), nil)
		},
		"blobs without their size column": func() []byte {
			f := clone()
			m := manifestOf(t, f)
			d := m.Tables["blobs"]
			d.Columns = slices.DeleteFunc(d.Columns, func(c Column) bool { return c.Name == "size" })
			m.Tables["blobs"] = d
			setManifest(t, f, m)
			return rewrite(t, f, names(f), nil)
		},
		"a blob declared over the ceiling": func() []byte {
			f := clone()
			n := blob(f)
			m := manifestOf(t, f)
			for i := range m.Files {
				if m.Files[i].Name == n {
					m.Files[i].Size = signetdb.MaxBlobBytesCeiling + 1
				}
			}
			setManifest(t, f, m)
			return rewrite(t, f, names(f), nil)
		},
		"a blob row over the ceiling": func() []byte {
			f := clone()
			row := regexp.MustCompile(`"size":[0-9]+`)
			f["tables/blobs.jsonl"] = row.ReplaceAll(f["tables/blobs.jsonl"], []byte(fmt.Sprintf(`"size":%d`, signetdb.MaxBlobBytesCeiling+1)))
			m := manifestOf(t, f)
			redeclare(f, &m, "tables/blobs.jsonl")
			setManifest(t, f, m)
			return rewrite(t, f, names(f), nil)
		},
		"data after a row": func() []byte {
			f := clone()
			f["tables/devices.jsonl"] = bytes.Replace(f["tables/devices.jsonl"], []byte("}\n"), []byte("} {}\n"), 1)
			m := manifestOf(t, f)
			redeclare(f, &m, "tables/devices.jsonl")
			setManifest(t, f, m)
			return rewrite(t, f, names(f), nil)
		},
		"another format version": func() []byte {
			f := clone()
			m := manifestOf(t, f)
			m.FormatVersion = FormatVersion + 1
			setManifest(t, f, m)
			return rewrite(t, f, names(f), nil)
		},
		"not an archive": func() []byte { return []byte("not zstd") },
	}
	for name, build := range cases {
		t.Run(name, func(t *testing.T) {
			path, _, err := importInto(t, build())
			if err == nil {
				t.Fatal("imported")
			}
			t.Logf("refused: %v", err)
			if _, statErr := os.Lstat(path); !os.IsNotExist(statErr) {
				t.Fatalf("a refused import left %s: %v", path, err)
			}
			leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(path), "*"))
			hidden, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".*"))
			if len(leftovers)+len(hidden) != 0 {
				t.Fatalf("a refused import left %v %v", leftovers, hidden)
			}
		})
	}
}

// Every table in the schema is either exported or left out on purpose, so
// a new table can't slip out of (or into) exports unnoticed.
func TestEveryTableIsExportedOrLeftOut(t *testing.T) {
	path := filepath.Join(t.TempDir(), "signet.db")
	s, err := signetdb.Create(ctx, path, signetdb.CreateInput{Name: "Synthetic", DeviceID: "device-server", DeviceLabel: "Server"}, signetdb.Options{})
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	_, m := export(t, path)
	rows, err := ro(t, path).Query("SELECT name FROM sqlite_schema WHERE type = 'table' AND name NOT LIKE 'sqlite_%'")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	schema := map[string]bool{}
	for rows.Next() {
		var name string
		rows.Scan(&name)
		schema[name] = true
		_, out := LeftOut[name]
		_, in := m.Tables[name]
		if in == out && !strings.HasPrefix(name, "search_fts_") {
			t.Errorf("table %s: exported %v, left out %v", name, in, out)
		}
	}
	for name := range LeftOut {
		if !schema[name] {
			t.Errorf("left-out table %s isn't in the schema", name)
		}
	}
	// An export of a new signet imports too.
	if _, _, err := importInto(t, func() []byte { a, _ := export(t, path); return a }()); err != nil {
		t.Fatal(err)
	}
}

// A WAL left beside the target by another signet is never replayed into
// the import: the import is refused.
func TestImportRefusesAStaleWAL(t *testing.T) {
	archive, _ := export(t, migrated(t))
	path := filepath.Join(t.TempDir(), "signet.db")
	if err := os.WriteFile(path+"-wal", []byte("stale"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Import(ctx, bytes.NewReader(archive), path); err == nil {
		t.Fatal("imported beside a stale WAL")
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("a refused import left the signet")
	}
}

// Text that isn't UTF-8 would be changed by JSON, so export refuses it,
// naming the column, not the value.
func TestExportRefusesTextThatIsNotUTF8(t *testing.T) {
	path := filepath.Join(t.TempDir(), "signet.db")
	s, err := signetdb.Create(ctx, path, signetdb.CreateInput{Name: "Synthetic", DeviceID: "device-server", DeviceLabel: "Server"}, signetdb.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Writer().Exec("INSERT INTO signet_meta (key, value) VALUES ('synthetic', CAST(X'61ff62' AS TEXT))"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	_, err = Export(ctx, path, io.Discard, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "signet_meta.value") || strings.Contains(err.Error(), "\xff") {
		t.Fatalf("export of non-UTF-8 text: %v", err)
	}
}

// A migration receipt keeps only the signet's own fields: never the slug,
// the remote-check reason, server state or an error that can name paths.
func TestSignetReceiptKeepsOnlySignetFields(t *testing.T) {
	raw := `{"slug":"primary","signet_id":"signet-x","migration_id":"mig-x","source_commit":"abc","remote_check":"skipped: synthetic reason",
		"files_archived":3,"verification":{"ok":false},"server_state":{"oauth_sha256":"00"},"result":"failed","error":"open /synthetic/private/path: denied"}`
	got, err := signetReceipt(raw)
	if err != nil {
		t.Fatal(err)
	}
	var kept map[string]any
	if err := json.Unmarshal([]byte(got), &kept); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"slug", "remote_check", "server_state", "error"} {
		if _, ok := kept[k]; ok {
			t.Errorf("kept %s", k)
		}
	}
	if kept["result"] != "failed" || kept["signet_id"] != "signet-x" || len(kept) != len(receiptFields) {
		t.Fatalf("receipt %s", got)
	}
}

// Values round-trip exactly by type: NULL, int64's extremes, empty and
// binary BLOBs, and text with escapes and non-ASCII.
func TestValuesRoundTrip(t *testing.T) {
	cols := []Column{{"i", "INTEGER"}, {"j", "INTEGER"}, {"k", "INTEGER"}, {"b", "BLOB"}, {"e", "BLOB"}, {"t", "TEXT"}, {"n", "TEXT"}}
	vals := []any{int64(-1 << 63), int64(1<<63 - 1), int64(0), []byte{0, 255, 10}, []byte{}, "line\n\"quote\" é 日本", nil}
	obj, keep, err := encodeRow("synthetic", cols, vals)
	if err != nil || !keep {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(obj))
	dec.UseNumber()
	var row map[string]any
	if err := dec.Decode(&row); err != nil {
		t.Fatal(err)
	}
	for i, c := range cols {
		got, err := decodeValue(c.Type, row[c.Name])
		if err != nil {
			t.Fatal(err)
		}
		if fmt.Sprintf("%#v", got) != fmt.Sprintf("%#v", vals[i]) && !(c.Name == "e" && len(got.([]byte)) == 0) {
			t.Errorf("%s: %#v became %#v", c.Name, vals[i], got)
		}
	}
}

// asSchema returns archive with its manifest naming schema version, and
// drop's tables left out.
func asSchema(t *testing.T, archive []byte, version int, drop ...string) []byte {
	t.Helper()
	f := entries(t, archive)
	m := manifestOf(t, f)
	m.SchemaVersion = version
	for _, table := range drop {
		name := m.Tables[table].File
		delete(m.Tables, table)
		delete(f, name)
		m.Files = slices.DeleteFunc(m.Files, func(e File) bool { return e.Name == name })
	}
	setManifest(t, f, m)
	return rewrite(t, f, names(f), nil)
}

// schemaTables are the tables, with their columns, that an export at
// schema version carries, read from a database created at that step.
func schemaTables(t *testing.T, version int) map[string][]Column {
	t.Helper()
	k := signetdb.Kind
	k.Steps = k.Steps[:version]
	db, err := sqlstore.Create(ctx, filepath.Join(t.TempDir(), "schema.db"), k, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	out := map[string][]Column{}
	err = db.Transact(ctx, func(tx *sql.Tx) error {
		tables, err := exported(ctx, tx)
		for _, name := range tables {
			if err != nil {
				break
			}
			out[name], err = columns(ctx, tx, name)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// atSchema returns archive as an export at schema version would have
// written it, as far as its rows allow: exactly that schema's tables, an
// absent one empty, each with that schema's columns, a column the archive
// lacks NULL in every row, and the manifest's files redeclared.
func atSchema(t *testing.T, archive []byte, version int) []byte {
	t.Helper()
	f := entries(t, archive)
	m := manifestOf(t, f)
	want := schemaTables(t, version)
	for name, table := range m.Tables {
		if _, ok := want[name]; !ok {
			delete(m.Tables, name)
			delete(f, table.File)
			m.Files = slices.DeleteFunc(m.Files, func(e File) bool { return e.Name == table.File })
		}
	}
	for name, cols := range want {
		table, ok := m.Tables[name]
		var out bytes.Buffer
		if ok {
			for _, line := range bytes.Split(bytes.TrimSuffix(f[table.File], []byte("\n")), []byte("\n")) {
				if len(line) == 0 {
					continue
				}
				dec := json.NewDecoder(bytes.NewReader(line))
				dec.UseNumber()
				var row map[string]any
				if err := dec.Decode(&row); err != nil {
					t.Fatal(err)
				}
				reshaped := map[string]any{}
				for _, c := range cols {
					reshaped[c.Name] = row[c.Name]
				}
				raw, err := json.Marshal(reshaped)
				if err != nil {
					t.Fatal(err)
				}
				out.Write(append(raw, '\n'))
			}
		} else {
			table = Table{File: "tables/" + name + ".jsonl"}
			m.Files = append(m.Files, File{Name: table.File})
		}
		table.Columns = cols
		m.Tables[name] = table
		f[table.File] = out.Bytes()
		for i := range m.Files {
			if m.Files[i].Name == table.File {
				m.Files[i].Size, m.Files[i].SHA256 = int64(out.Len()), sum(out.Bytes())
			}
		}
	}
	m.SchemaVersion = version
	setManifest(t, f, m)
	return rewrite(t, f, names(f), nil)
}

// An archive from a released 3.x (schema 8) imports into this build: it
// loads at schema 8 and the later steps run over its rows, so every table
// both schemas export holds what was exported, the tables later steps add
// stay empty, and the database check is clean. Anything else is still
// refused (#392, requester decision B).
func TestImportTakesAnArchiveFromSchemaEight(t *testing.T) {
	archive, exported := export(t, migrated(t))
	old := atSchema(t, archive, 8)
	at8 := schemaTables(t, 8)
	path, m, err := importInto(t, old)
	if err != nil {
		t.Fatalf("a schema 8 archive: %v", err)
	}
	if m.SchemaVersion != 8 {
		t.Fatalf("manifest: %+v", m)
	}
	db := ro(t, path)
	var added []string
	for table, want := range exported.Tables {
		if _, ok := at8[table]; !ok {
			added = append(added, table)
			want.Rows = 0
		}
		if n := count(t, db, table); n != want.Rows {
			t.Errorf("%s: %d rows, want %d", table, n, want.Rows)
		}
	}
	if len(added) == 0 {
		t.Fatal("no table is added after schema 8; the test proves nothing about them")
	}
	if check, err := memory.CheckDB(path); err != nil || len(check.RecordState) > 0 || len(check.ItemIDs) > 0 || check.Validation != "" {
		t.Fatalf("check after a schema 8 import: %+v %v", check, err)
	}
	latest := len(signetdb.Kind.Steps)
	refused := map[string][]byte{
		"schema 8 carrying a later table":   atSchemaPlus(t, old, archive, added[0]),
		"schema 8 missing another table":    asSchema(t, old, 8, "journal_entries"),
		"the latest schema missing a table": asSchema(t, archive, latest, added[0]),
		"the latest schema with schema 8's": asSchema(t, old, latest),
		"schema 7":                          asSchema(t, old, 7),
		"a newer schema":                    asSchema(t, archive, latest+1),
	}
	for name, a := range refused {
		t.Run(name, func(t *testing.T) {
			if _, _, err := importInto(t, a); !errors.Is(err, ErrInvalid) {
				t.Fatalf("imported, or refused other than as invalid: %v", err)
			}
		})
	}
}

// atSchemaPlus returns old with table copied in from archive, declared.
func atSchemaPlus(t *testing.T, old, archive []byte, table string) []byte {
	t.Helper()
	f, from := entries(t, old), entries(t, archive)
	m, src := manifestOf(t, f), manifestOf(t, from)
	entry := src.Tables[table]
	m.Tables[table] = entry
	f[entry.File] = from[entry.File]
	m.Files = append(m.Files, File{Name: entry.File, Size: int64(len(from[entry.File])), SHA256: sum(from[entry.File])})
	setManifest(t, f, m)
	return rewrite(t, f, names(f), nil)
}

// #392: an export carries links and their events, and an import holds
// them exactly, with the database check clean and the links shown.
func TestExportImportCarriesLinks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "signet.db")
	created, err := memory.CreateDB(path, memory.CreateDBInput{Name: "Example", DeviceID: "device-test", DeviceLabel: "Test"})
	if err != nil {
		t.Fatal(err)
	}
	created.Close()
	m, err := memory.OpenServiceDB(path, memory.Authorship{DeviceID: "device-test", Actor: "Example", Harness: "test"}, memory.DBOptions{Via: signetdb.ViaCLI})
	if err != nil {
		t.Fatal(err)
	}
	var recs []memory.Revision
	for _, s := range []string{"Cedar lasts ten years", "Keep the cedar beds"} {
		r, err := m.Remember(memory.Write{Kind: "fact", Summary: s, Body: s + ".", Basis: "observation", Reason: "Seen"})
		if err != nil {
			t.Fatal(err)
		}
		recs = append(recs, r)
	}
	l, err := m.Link(memory.LinkAdd{From: recs[1].RecordID, To: recs[0].RecordID, Type: "because", Note: "It lasts"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.WithdrawLink(l.LinkID, "Wrong"); err != nil {
		t.Fatal(err)
	}
	kept, err := m.Link(memory.LinkAdd{From: recs[1].RecordID, To: recs[0].RecordID, Type: "depends-on"})
	if err != nil {
		t.Fatal(err)
	}
	m.Close()
	archive, manifest := export(t, path)
	if manifest.Tables["record_links"].Rows != 2 || manifest.Tables["link_events"].Rows != 1 {
		t.Fatalf("manifest: %+v %+v", manifest.Tables["record_links"], manifest.Tables["link_events"])
	}
	dst, _, err := importInto(t, archive)
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"record_links", "link_events"} {
		if !equal(dump(t, ro(t, path), table), dump(t, ro(t, dst), table)) {
			t.Errorf("%s differs after the import", table)
		}
	}
	if c, err := memory.CheckDB(dst); err != nil || !c.OK() {
		t.Fatalf("check: %+v %v", c, err)
	}
	imported, err := memory.OpenServiceDB(dst, memory.Authorship{DeviceID: "device-test", Actor: "Example", Harness: "test"}, memory.DBOptions{Via: signetdb.ViaCLI})
	if err != nil {
		t.Fatal(err)
	}
	defer imported.Close()
	p, err := imported.RecordLinks(recs[1].RecordID, "", 10)
	if err != nil || p.OutgoingCount != 1 || p.Outgoing[0].LinkID != kept.LinkID {
		t.Fatalf("links after the import: %+v %v", p, err)
	}
	// An archive carrying a link the write path would refuse is refused.
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`INSERT INTO record_links (link_id, from_record, to_record, type, write_id, created_at)
		SELECT 'lnk-planted', ?, ?, 'supports', write_id, at FROM writes ORDER BY rowid DESC LIMIT 1`, recs[0].RecordID, recs[1].RecordID); err != nil {
		t.Fatal(err)
	}
	bad, _ := export(t, path)
	if _, _, err := importInto(t, bad); err == nil {
		t.Fatal("an archive with an unknown link type imported")
	}
}
