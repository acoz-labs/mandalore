// Package portable exports a SQLite signet to a versioned archive and
// imports one into a new, empty signet (docs/design/3.0/03-history-and-
// portability.md, Export and import; docs/signet-export-format.md).
//
// An archive is a zstd-compressed tar: manifest.json first, then one JSON
// Lines file per exported table under tables/, then each blob's bytes under
// blobs/<sha256>. The manifest declares every later entry's name, size and
// SHA-256, so an import refuses anything else before writing it. An export
// leaves out derived tables, which import rebuilds, the signet's
// operational tables, and all server state.
package portable

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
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
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
	"github.com/klauspost/compress/zstd"
)

// Format names the archive format; FormatVersion is its version, which
// changes apart from the database schema.
const (
	Format        = "mandalore-signet-export"
	FormatVersion = 1
)

// LeftOut are the signet's tables an export never carries, and why. Every
// other table in the schema is exported; a test keeps the two lists whole.
var LeftOut = map[string]string{
	"record_state":      "derived: rebuilt from history on import",
	"item_ids":          "derived: rebuilt from history on import",
	"search_items":      "derived: the search index, rebuilt",
	"search_fts":        "derived: the search index, rebuilt",
	"embeddings":        "derived: recomputed",
	"embed_queue":       "derived: requeued",
	"blob_unreferenced": "derived: the blob sweep marks again",
	"requests":          "operational: request keys answer one server's retries for 30 days",
	"adoption_runs":     "operational: one server's sync log, whose errors can name local paths",
}

// oldestImported is the oldest schema an archive may come from: 8, the
// schema of every released 3.x. An earlier archive came from a pre-release
// build.
const oldestImported = 8

// stateDirPrefix marks import_files rows that hold server state (the 2.0
// cutover receipt), which an export leaves out.
const stateDirPrefix = "state_dir/"

// receiptFields are the parts of a migration's receipt an export keeps: the
// signet's own. The slug, the operator's remote-check reason and what
// server.db received are server state, and an error can name local paths.
var receiptFields = []string{"signet_id", "migration_id", "source_commit", "files_archived", "verification", "result"}

// Manifest is manifest.json.
type Manifest struct {
	Format        string           `json:"format"`
	FormatVersion int              `json:"format_version"`
	SignetID      string           `json:"signet_id"`
	Name          string           `json:"name"`
	SchemaVersion int              `json:"schema_version"`
	ExportedAt    string           `json:"exported_at"`
	Tables        map[string]Table `json:"tables"`
	// Files are every entry after manifest.json, in archive order.
	Files   []File   `json:"files"`
	Blobs   int      `json:"blobs"`
	LeftOut []string `json:"left_out"`
	// Warnings say why the export may not be what the signet's owner
	// expects; import ignores them.
	Warnings []string `json:"warnings,omitempty"`
}

// Table is one exported table: its file, row count and columns.
type Table struct {
	File    string   `json:"file"`
	Rows    int      `json:"rows"`
	Columns []Column `json:"columns"`
}

// Column is a column's name and SQLite type (INTEGER, TEXT or BLOB). BLOB
// values are base64 in the JSON Lines.
type Column struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// File is one archive entry: its name, size in bytes and SHA-256.
type File struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// ErrInvalid is any archive that fails a check; import writes nothing.
var ErrInvalid = errors.New("invalid signet archive")

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

// Limits keep a hostile archive from exhausting memory or disk.
const (
	maxEntryBytes   = int64(4) << 30  // one entry, uncompressed
	maxArchiveBytes = int64(64) << 30 // every entry
	maxManifest     = 16 << 20
	maxLine         = 256 << 20 // one row; above base64 of the largest archived 2.x file
	maxWindow       = 64 << 20  // the zstd window; the encoder uses 8 MiB
)

var (
	tableName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)
	tableFile = regexp.MustCompile(`^tables/([a-z][a-z0-9_]{0,62})\.jsonl$`)
	blobName  = regexp.MustCompile(`^blobs/([0-9a-f]{64})$`)
	blobHash  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// exported lists the schema's tables an export carries, in name order.
func exported(ctx context.Context, q *sql.Tx) ([]string, error) {
	rows, err := q.QueryContext(ctx, "SELECT name FROM sqlite_schema WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		if _, skip := LeftOut[name]; skip || strings.HasPrefix(name, "search_fts_") || slices.Contains(signetdb.DerivedBefore13, name) {
			continue // search_fts_* are the full-text index's own tables
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// columns are a table's columns as an archive carries them: blobs' bytes
// are files of their own, so its data column is left out.
func columns(ctx context.Context, q *sql.Tx, table string) ([]Column, error) {
	rows, err := q.QueryContext(ctx, "SELECT name, type FROM pragma_table_info(?) ORDER BY cid", table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Column
	for rows.Next() {
		var c Column
		if err := rows.Scan(&c.Name, &c.Type); err != nil {
			return nil, err
		}
		if table == "blobs" && c.Name == "data" {
			continue
		}
		if c.Type != "INTEGER" && c.Type != "TEXT" && c.Type != "BLOB" {
			return nil, fmt.Errorf("column %s.%s has type %s, which the format doesn't carry", table, c.Name, c.Type)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Export writes the signet at path to out as an archive, from one read
// transaction, so a running server's writes meanwhile are wholly in or out.
// It stages the entries in a private folder it creates in stageDir, which
// should be beside the archive, and removes it.
func Export(ctx context.Context, path string, out io.Writer, stageDir string) (Manifest, error) {
	db, err := signetdb.OpenReadOnly(ctx, path, signetdb.Options{})
	if err != nil {
		return Manifest{}, err
	}
	defer db.Close()
	return ExportStore(ctx, db, out, stageDir, nil)
}

// ExportStore is Export for an open signet, with warnings for the manifest.
func ExportStore(ctx context.Context, db *signetdb.Store, out io.Writer, stageDir string, warnings []string) (Manifest, error) {
	var m Manifest
	tx, err := db.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return m, err
	}
	defer tx.Rollback()
	m = Manifest{Format: Format, FormatVersion: FormatVersion, Tables: map[string]Table{}, ExportedAt: time.Now().UTC().Format(time.RFC3339), Warnings: warnings}
	for k := range LeftOut {
		m.LeftOut = append(m.LeftOut, k)
	}
	sort.Strings(m.LeftOut)
	for key, dst := range map[string]*string{"signet_id": &m.SignetID, "name": &m.Name} {
		if err := tx.QueryRowContext(ctx, "SELECT value FROM signet_meta WHERE key = ?", key).Scan(dst); err != nil {
			return m, fmt.Errorf("signet_meta %s: %w", key, err)
		}
	}
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&m.SchemaVersion); err != nil {
		return m, err
	}
	stage, err := os.MkdirTemp(stageDir, ".mandalore-export-") // 0700
	if err != nil {
		return m, err
	}
	defer os.RemoveAll(stage)
	tables, err := exported(ctx, tx)
	if err != nil {
		return m, err
	}
	for _, t := range tables {
		cols, err := columns(ctx, tx, t)
		if err != nil {
			return m, err
		}
		entry := "tables/" + t + ".jsonl"
		f, n, err := writeTable(ctx, tx, t, cols, entry, stage)
		if err != nil {
			return m, fmt.Errorf("table %s: %w", t, err)
		}
		m.Tables[t] = Table{File: entry, Rows: n, Columns: cols}
		m.Files = append(m.Files, f)
	}
	blobs, err := writeBlobs(ctx, tx, stage)
	if err != nil {
		return m, err
	}
	m.Blobs = len(blobs)
	m.Files = append(m.Files, blobs...)

	zw, err := zstd.NewWriter(out)
	if err != nil {
		return m, err
	}
	tw := tar.NewWriter(zw)
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return m, err
	}
	if err := addEntry(tw, "manifest.json", int64(len(raw)), bytes.NewReader(raw)); err != nil {
		return m, err
	}
	for _, f := range m.Files {
		file, err := os.Open(filepath.Join(stage, filepath.FromSlash(f.Name)))
		if err != nil {
			return m, err
		}
		err = addEntry(tw, f.Name, f.Size, file)
		file.Close()
		if err != nil {
			return m, err
		}
	}
	return m, errors.Join(tw.Close(), zw.Close())
}

// writeTable writes a table's rows, by rowid, as JSON Lines.
func writeTable(ctx context.Context, tx *sql.Tx, table string, cols []Column, entry, stage string) (File, int, error) {
	f := File{Name: entry}
	path := filepath.Join(stage, filepath.FromSlash(entry))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return f, 0, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return f, 0, err
	}
	defer file.Close()
	h := sha256.New()
	w := bufio.NewWriter(io.MultiWriter(file, h))
	names := make([]string, len(cols))
	for i, c := range cols {
		names[i] = fmt.Sprintf("%q", c.Name)
	}
	rows, err := tx.QueryContext(ctx, fmt.Sprintf("SELECT %s FROM %q ORDER BY rowid", strings.Join(names, ", "), table))
	if err != nil {
		return f, 0, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return f, 0, err
		}
		obj, keep, err := encodeRow(table, cols, vals)
		if err != nil {
			return f, 0, err
		}
		if !keep {
			continue
		}
		if len(obj) >= maxLine {
			return f, 0, fmt.Errorf("row %d is larger than an archive row may be", n+1)
		}
		if _, err := w.Write(append(obj, '\n')); err != nil {
			return f, 0, err
		}
		f.Size += int64(len(obj)) + 1
		n++
	}
	if err := rows.Err(); err != nil {
		return f, 0, err
	}
	if err := errors.Join(w.Flush(), file.Sync()); err != nil {
		return f, 0, err
	}
	f.SHA256 = hex.EncodeToString(h.Sum(nil))
	return f, n, nil
}

// encodeRow renders one row as a JSON object in column order, applying the
// export's filters: no state_dir import file, and a migration receipt
// reduced to the signet's own fields. Text that isn't UTF-8 is refused:
// JSON would silently replace its bytes.
func encodeRow(table string, cols []Column, vals []any) ([]byte, bool, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, c := range cols {
		v := vals[i]
		if v != nil && c.Type == "TEXT" {
			s := asString(v)
			if !utf8.ValidString(s) {
				return nil, false, fmt.Errorf("column %s.%s holds text that isn't UTF-8, which the format can't carry exactly", table, c.Name)
			}
			v = s
		}
		if table == "import_files" && c.Name == "path" {
			if p, _ := v.(string); strings.HasPrefix(p, stateDirPrefix) {
				return nil, false, nil
			}
		}
		if table == "migrations" && c.Name == "receipt" && v != nil {
			var err error
			if v, err = signetReceipt(v.(string)); err != nil {
				return nil, false, err
			}
		}
		if c.Type == "BLOB" && v != nil {
			v = base64.StdEncoding.EncodeToString(asBytes(v))
		}
		key, _ := json.Marshal(c.Name)
		val, err := json.Marshal(v)
		if err != nil {
			return nil, false, err
		}
		if i > 0 {
			b.WriteByte(',')
		}
		b.Write(key)
		b.WriteByte(':')
		b.Write(val)
	}
	b.WriteByte('}')
	return b.Bytes(), true, nil
}

func asString(v any) string {
	if b, ok := v.([]byte); ok {
		return string(b)
	}
	s, _ := v.(string)
	return s
}

func asBytes(v any) []byte {
	if s, ok := v.(string); ok {
		return []byte(s)
	}
	b, _ := v.([]byte)
	return b
}

// signetReceipt keeps only the signet's own fields of a migration receipt.
func signetReceipt(raw string) (string, error) {
	var all map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &all); err != nil {
		return "", errors.New("a migration receipt is unreadable")
	}
	kept := map[string]json.RawMessage{}
	for _, k := range receiptFields {
		if v, ok := all[k]; ok {
			kept[k] = v
		}
	}
	out, err := json.Marshal(kept)
	return string(out), err
}

// writeBlobs writes each blob's bytes as blobs/<sha256>, checking the hash.
func writeBlobs(ctx context.Context, tx *sql.Tx, stage string) ([]File, error) {
	rows, err := tx.QueryContext(ctx, "SELECT sha256, data FROM blobs ORDER BY sha256")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if err := os.MkdirAll(filepath.Join(stage, "blobs"), 0700); err != nil {
		return nil, err
	}
	var out []File
	for rows.Next() {
		var hash string
		var data []byte
		if err := rows.Scan(&hash, &data); err != nil {
			return nil, err
		}
		if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != hash {
			return nil, fmt.Errorf("blob %s doesn't match its hash", hash)
		}
		if err := os.WriteFile(filepath.Join(stage, "blobs", hash), data, 0600); err != nil {
			return nil, err
		}
		out = append(out, File{Name: "blobs/" + hash, Size: int64(len(data)), SHA256: hash})
	}
	return out, rows.Err()
}

func addEntry(tw *tar.Writer, name string, size int64, r io.Reader) error {
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: size, Typeflag: tar.TypeReg, ModTime: time.Unix(0, 0)}); err != nil {
		return err
	}
	_, err := io.Copy(tw, r)
	return err
}

// Import loads an archive into a new signet.db at path, which must not
// exist: it never merges into an existing signet. It reads the manifest
// first and refuses any entry it doesn't declare, or of another size or
// hash, before writing it; checks free space for the declared total; then
// builds the new signet in one transaction (schema, rows with foreign keys
// checked at commit, rebuilt derived tables, each table's count against
// the manifest) before linking the file into place. A failure leaves
// nothing behind. An archive from an earlier schema is loaded into a
// signet created at that schema, then the later steps run over its rows,
// as an upgrade would take them, before the derived tables are rebuilt.
func Import(ctx context.Context, archive io.Reader, path string) (Manifest, error) {
	var m Manifest
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return m, errors.New("the target exists; import only creates a new signet")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return m, err
	}
	stage, err := os.MkdirTemp(filepath.Dir(path), ".mandalore-import-")
	if err != nil {
		return m, err
	}
	defer os.RemoveAll(stage)
	if m, err = unpack(archive, stage); err != nil {
		return m, err
	}
	if m.SchemaVersion < oldestImported || m.SchemaVersion > len(signetdb.Kind.Steps) {
		return m, invalid("schema %d isn't one this build imports (%d to %d)", m.SchemaVersion, oldestImported, len(signetdb.Kind.Steps))
	}
	db, err := sqlstore.CreateAt(ctx, path, signetdb.Kind, m.SchemaVersion,
		func(ctx context.Context, tx *sql.Tx) error { return load(ctx, tx, m, stage) },
		func(ctx context.Context, tx *sql.Tx) error { return finish(ctx, tx, m.SignetID) })
	// A later step that refuses the archive's rows refuses the archive; a
	// failure of the environment inside a step is reported as it is.
	if step := (sqlstore.StepError{}); errors.As(err, &step) && !signetdb.IsEnvironment(err) {
		return m, invalid("%v", err)
	}
	if err != nil {
		return m, err
	}
	return m, db.Close()
}

// load fills the new signet, created at the archive's schema, inside its
// creating transaction, before the later schema steps run.
func load(ctx context.Context, tx *sql.Tx, m Manifest, stage string) error {
	if _, err := tx.ExecContext(ctx, "PRAGMA defer_foreign_keys = ON"); err != nil {
		return err
	}
	// The archive carries exactly its schema's exported tables, each with
	// exactly its columns: the signet is at that schema now (8 on, every
	// 3.x release).
	want, err := exported(ctx, tx)
	if err != nil {
		return err
	}
	names := make([]string, 0, len(m.Tables))
	for name := range m.Tables {
		names = append(names, name)
	}
	sort.Strings(names)
	if !slices.Equal(names, want) {
		return invalid("the archive's tables aren't schema %d's exported tables", m.SchemaVersion)
	}
	for _, name := range names {
		cols, err := columns(ctx, tx, name)
		if err != nil {
			return err
		}
		if !slices.Equal(cols, m.Tables[name].Columns) {
			return invalid("table %s's columns aren't schema %d's", name, m.SchemaVersion)
		}
		if err := loadTable(ctx, tx, name, m.Tables[name], stage); err != nil {
			return err
		}
	}
	var blobs int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM blobs").Scan(&blobs); err != nil {
		return err
	}
	if blobs != m.Blobs {
		return invalid("%d blob rows, %d blob files", blobs, m.Blobs)
	}
	var id string
	if err := tx.QueryRowContext(ctx, "SELECT value FROM signet_meta WHERE key = 'signet_id'").Scan(&id); err != nil || id != m.SignetID {
		return invalid("signet_meta doesn't name the manifest's signet")
	}
	// The counts check covers every exported table, writes included.
	for _, name := range names {
		var n int
		if err := tx.QueryRowContext(ctx, fmt.Sprintf("SELECT count(*) FROM %q", name)).Scan(&n); err != nil {
			return err
		}
		if n != m.Tables[name].Rows {
			return invalid("table %s has %d rows after import, manifest says %d", name, n, m.Tables[name].Rows)
		}
	}
	// The later steps read record states, as they do on an upgrade, where
	// the table is already filled.
	if err := memory.RebuildRecordState(ctx, tx, id); err != nil {
		return invalid("the history doesn't rebuild: %v", err)
	}
	return nil
}

// finish rebuilds and checks the derived tables once the later schema
// steps have run over the loaded rows, inside the same transaction.
func finish(ctx context.Context, tx *sql.Tx, id string) error {
	if err := memory.RebuildDerived(ctx, tx, id); err != nil {
		return invalid("the history doesn't rebuild: %v", err)
	}
	// A save checks only its own record (#301), so an archive of a signet
	// with a graph fault is refused here, before it becomes a live signet.
	if err := memory.ValidateGraph(ctx, tx, id); err != nil {
		return invalid("the history fails graph validation; check the source signet with mandalore signet check")
	}
	rows, err := tx.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return err
	}
	bad := rows.Next()
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if bad {
		return invalid("rows refer to rows the archive doesn't hold")
	}
	return nil
}

// checkManifest checks the manifest's own structure: every file declared
// once, by a known name and a bounded size, one per table, and the blob
// files it counts.
func checkManifest(m Manifest) (int64, error) {
	if m.Format != Format || m.FormatVersion != FormatVersion {
		return 0, invalid("format %q version %d isn't %q version %d", m.Format, m.FormatVersion, Format, FormatVersion)
	}
	if m.SignetID == "" || len(m.Tables) == 0 {
		return 0, invalid("manifest names no signet")
	}
	seen := map[string]bool{}
	var total int64
	blobs := 0
	for _, f := range m.Files {
		if seen[f.Name] || f.Size < 0 || f.Size > maxEntryBytes || len(f.SHA256) != 64 {
			return 0, invalid("file %q declared twice or with a bad size or hash", f.Name)
		}
		seen[f.Name] = true
		if total += f.Size; total > maxArchiveBytes {
			return 0, invalid("archive too large")
		}
		switch t, b := tableFile.FindStringSubmatch(f.Name), blobName.FindStringSubmatch(f.Name); {
		case t != nil:
			if m.Tables[t[1]].File != f.Name {
				return 0, invalid("file %s belongs to no table", f.Name)
			}
		case b != nil:
			if b[1] != f.SHA256 {
				return 0, invalid("blob %s is declared with another hash", f.Name)
			}
			if f.Size > signetdb.MaxBlobBytesCeiling {
				return 0, invalid("blob %s is above the %d-byte blob ceiling", f.Name, signetdb.MaxBlobBytesCeiling)
			}
			blobs++
		default:
			return 0, invalid("unexpected file %q", f.Name)
		}
	}
	for name, t := range m.Tables {
		if !tableName.MatchString(name) || t.File != "tables/"+name+".jsonl" || !seen[t.File] {
			return 0, invalid("table %q has no file", name)
		}
	}
	if blobs != m.Blobs {
		return 0, invalid("%d blob files declared, manifest counts %d", blobs, m.Blobs)
	}
	return total, nil
}

// unpack reads the manifest, which must come first, then extracts exactly
// the files it declares, in its order, each checked for size and hash as
// it streams. Nothing undeclared is written.
func unpack(archive io.Reader, stage string) (Manifest, error) {
	var m Manifest
	zr, err := zstd.NewReader(archive, zstd.WithDecoderMaxWindow(maxWindow), zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(maxWindow))
	if err != nil {
		return m, invalid("not zstd")
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	h, err := tr.Next()
	if err != nil || h.Typeflag != tar.TypeReg || h.Name != "manifest.json" || h.Size > maxManifest {
		return m, invalid("the archive doesn't start with manifest.json")
	}
	raw, err := io.ReadAll(io.LimitReader(tr, h.Size))
	if err != nil || json.Unmarshal(raw, &m) != nil {
		return m, invalid("manifest unreadable")
	}
	total, err := checkManifest(m)
	if err != nil {
		return m, err
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(stage, &st); err == nil && uint64(total)*2 > uint64(st.Bavail)*uint64(st.Bsize) {
		// The staged files and the new signet each take about the total.
		return m, errors.New("not enough free space beside the target for this archive")
	}
	for _, f := range m.Files {
		h, err := tr.Next()
		if err != nil {
			return m, invalid("missing file %s", f.Name)
		}
		if h.Typeflag != tar.TypeReg || h.Name != f.Name || h.Size != f.Size {
			return m, invalid("entry %q isn't the declared regular file %s of %d bytes", h.Name, f.Name, f.Size)
		}
		dst := filepath.Join(stage, filepath.FromSlash(f.Name))
		if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
			return m, err
		}
		file, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return m, err
		}
		sum := sha256.New()
		n, err := io.Copy(io.MultiWriter(file, sum), io.LimitReader(tr, f.Size))
		if err = errors.Join(err, file.Close()); err != nil || n != f.Size {
			return m, invalid("file %s truncated", f.Name)
		}
		if hex.EncodeToString(sum.Sum(nil)) != f.SHA256 {
			return m, invalid("file %s doesn't match its hash", f.Name)
		}
	}
	if _, err := tr.Next(); !errors.Is(err, io.EOF) {
		return m, invalid("the archive holds entries the manifest doesn't declare")
	}
	return m, nil
}

// loadTable inserts a table's rows; their columns are the manifest's,
// which load checked against the schema.
func loadTable(ctx context.Context, tx *sql.Tx, name string, t Table, stage string) error {
	var names, marks []string
	for _, c := range t.Columns {
		names = append(names, fmt.Sprintf("%q", c.Name))
		marks = append(marks, "?")
	}
	if name == "blobs" {
		names, marks = append(names, `"data"`), append(marks, "?")
	}
	stmt, err := tx.PrepareContext(ctx, fmt.Sprintf("INSERT INTO %q (%s) VALUES (%s)", name, strings.Join(names, ", "), strings.Join(marks, ", ")))
	if err != nil {
		return err
	}
	defer stmt.Close()
	f, err := os.Open(filepath.Join(stage, filepath.FromSlash(t.File)))
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), maxLine)
	n := 0
	for sc.Scan() {
		dec := json.NewDecoder(bytes.NewReader(sc.Bytes()))
		dec.UseNumber()
		var row map[string]any
		if err := dec.Decode(&row); err != nil || len(row) != len(t.Columns) {
			return invalid("table %s row %d unreadable", name, n+1)
		}
		if _, err := dec.Token(); !errors.Is(err, io.EOF) {
			return invalid("table %s row %d has data after its object", name, n+1)
		}
		args := make([]any, 0, len(names))
		for _, c := range t.Columns {
			v, ok := row[c.Name]
			if !ok {
				return invalid("table %s row %d lacks %s", name, n+1, c.Name)
			}
			arg, err := decodeValue(c.Type, v)
			if err != nil {
				return invalid("table %s row %d column %s: %v", name, n+1, c.Name, err)
			}
			args = append(args, arg)
		}
		if name == "blobs" {
			data, err := blobData(row, stage)
			if err != nil {
				return err
			}
			args = append(args, data)
		}
		if _, err := stmt.ExecContext(ctx, args...); err != nil {
			return invalid("table %s row %d: %v", name, n+1, err)
		}
		n++
	}
	if err := sc.Err(); err != nil {
		return invalid("table %s unreadable or a row too large", name)
	}
	if n != t.Rows {
		return invalid("table %s has %d rows, manifest says %d", name, n, t.Rows)
	}
	return nil
}

// blobData reads a blobs row's bytes from blobs/<sha256>, which unpack
// checked against its hash, and checks the row's size.
func blobData(row map[string]any, stage string) ([]byte, error) {
	hash, _ := row["sha256"].(string)
	size, _ := row["size"].(json.Number)
	if !blobHash.MatchString(hash) {
		return nil, invalid("a blob row has no hash")
	}
	want, err := size.Int64()
	if err != nil || want < 0 || want > signetdb.MaxBlobBytesCeiling {
		return nil, invalid("blob %s's recorded size is outside the blob ceiling", hash)
	}
	// The size is checked before the bytes are read.
	file := filepath.Join(stage, "blobs", hash)
	info, err := os.Lstat(file)
	if err != nil || !info.Mode().IsRegular() {
		return nil, invalid("blob %s has no file", hash)
	}
	if info.Size() != want {
		return nil, invalid("blob %s isn't its recorded size", hash)
	}
	data, err := os.ReadFile(file)
	if err != nil || int64(len(data)) != want {
		return nil, invalid("blob %s unreadable", hash)
	}
	return data, nil
}

func decodeValue(typ string, v any) (any, error) {
	if v == nil {
		return nil, nil
	}
	switch typ {
	case "INTEGER":
		n, ok := v.(json.Number)
		if !ok {
			return nil, errors.New("not an integer")
		}
		return n.Int64()
	case "TEXT":
		s, ok := v.(string)
		if !ok {
			return nil, errors.New("not text")
		}
		return s, nil
	case "BLOB":
		s, ok := v.(string)
		if !ok {
			return nil, errors.New("not base64")
		}
		return base64.StdEncoding.DecodeString(s)
	}
	return nil, errors.New("unknown type")
}
