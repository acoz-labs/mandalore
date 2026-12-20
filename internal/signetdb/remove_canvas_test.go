package signetdb

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/acoz-labs/mandalore/internal/sqlstore"
)

// The canvas removal (#441, step 13) as the step itself, on the 3.8.0
// fixture: rows some tests plant in their copy are labelled "planted".

// rawFixture opens a copy of the fixture for planting rows, and returns
// its path.
func rawFixture(t *testing.T) (string, *sql.DB) {
	t.Helper()
	path := canvasFixtureCopy(t)
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return path, db
}

func plant(t *testing.T, db *sql.DB, stmts ...string) {
	t.Helper()
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("planting %s: %v", q, err)
		}
	}
}

// removeCanvas opens the signet at path (schema 12), which upgrades it,
// running step 13, and returns the store and the counts the step
// recorded. A refused upgrade returns its error and no store: the signet
// stays at schema 12, which rawCount reads.
func removeCanvas(t *testing.T, path string) (*Store, RemoveCanvasCounts, error) {
	t.Helper()
	var counts RemoveCanvasCounts
	s, err := Open(ctx, path, Options{})
	if err != nil {
		return nil, counts, err
	}
	t.Cleanup(func() { s.Close() })
	var raw string
	switch err := s.Reader().QueryRow("SELECT value FROM signet_meta WHERE key = ?", RemoveCanvasMeta).Scan(&raw); {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		t.Fatal(err)
	default:
		if err := json.Unmarshal([]byte(raw), &counts); err != nil {
			t.Fatal(err)
		}
	}
	return s, counts, nil
}

// rawCount runs a count query on the signet at path, at whatever schema.
func rawCount(t *testing.T, path, q string) int {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(q).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

// canvasAttachment is an attachment the step made, as stored.
type canvasAttachment struct {
	id, scope, name, media string
	data                   []byte
	text                   sql.NullString
}

func canvasAttachments(t *testing.T, s *Store) map[string]canvasAttachment {
	t.Helper()
	rows, err := s.Reader().Query(`SELECT a.attachment_id, a.scope, v.name, v.media_type, b.data, x.text FROM attachments a
		JOIN attachment_versions v ON v.attachment_id = a.attachment_id
		JOIN blobs b ON b.sha256 = v.blob_sha256
		LEFT JOIN attachment_text x ON x.attachment_id = a.attachment_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]canvasAttachment{}
	for rows.Next() {
		var a canvasAttachment
		if err := rows.Scan(&a.id, &a.scope, &a.name, &a.media, &a.data, &a.text); err != nil {
			t.Fatal(err)
		}
		out[a.name] = a
	}
	return out
}

func journalOf(t *testing.T, s *Store) map[string]string {
	t.Helper()
	rows, err := s.Reader().Query("SELECT entry_id, scope, summary FROM journal_entries WHERE kind = 'canvas_removed'")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, scope, summary string
		if err := rows.Scan(&id, &scope, &summary); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(id, "event-") {
			t.Errorf("journal entry ID %s isn't memory's form", id)
		}
		out[summary] = scope
	}
	return out
}

type excalidrawFile struct {
	Type     string                       `json:"type"`
	Version  int                          `json:"version"`
	Elements []map[string]json.RawMessage `json:"elements"`
	Files    map[string]struct {
		ID       string `json:"id"`
		MimeType string `json:"mimeType"`
		DataURL  string `json:"dataURL"`
	} `json:"files"`
}

func readExcalidraw(t *testing.T, a canvasAttachment) excalidrawFile {
	t.Helper()
	var f excalidrawFile
	if err := json.Unmarshal(a.data, &f); err != nil {
		t.Fatalf("%s: %v", a.name, err)
	}
	if f.Type != "excalidraw" || f.Version != 2 || a.media != "application/vnd.excalidraw+json" {
		t.Fatalf("%s: type %q version %d media %q", a.name, f.Type, f.Version, a.media)
	}
	return f
}

func elementIDs(f excalidrawFile) []string {
	var out []string
	for _, e := range f.Elements {
		var id string
		_ = json.Unmarshal(e["id"], &id)
		out = append(out, id)
	}
	return out
}

func TestRemoveCanvasConvertsTheFixture(t *testing.T) {
	path, raw := rawFixture(t)
	ids := canvasFixtureIDs(t)
	// What the step must keep, read before it runs.
	liveGarden := func() []string {
		rows, err := raw.Query(`SELECT element_id FROM board_elements WHERE block_id = ? AND is_deleted = 0
			ORDER BY json_extract(element, '$.index'), element_id`, ids["block:garden:0"])
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var id string
			_ = rows.Scan(&id)
			out = append(out, id)
		}
		return out
	}()
	images := map[string][]byte{}
	rows, err := raw.Query("SELECT f.file_id, b.data FROM board_files f JOIN blobs b ON b.sha256 = f.blob_sha256 WHERE f.block_id = ?", ids["block:garden:0"])
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		var data []byte
		_ = rows.Scan(&id, &data)
		images[id] = data
	}
	rows.Close()
	var pucks, revisionCites int
	_ = raw.QueryRow("SELECT count(*) FROM pucks").Scan(&pucks)
	_ = raw.QueryRow("SELECT count(*) FROM citations WHERE revision_id IS NOT NULL").Scan(&revisionCites)
	var revisions int
	_ = raw.QueryRow("SELECT count(*) FROM revisions").Scan(&revisions)
	// Planted: the leased job set back to queued exactly as v3.8.0 queues
	// one, so the queued case is covered beside the fixture's leased one.
	plant(t, raw, "INSERT INTO droid_jobs (job_id, type, scope, inputs, state, leased_by, lease_count, lease_until, created_at, finished_at, outcome) "+
		"SELECT 'job-planted-queued', type, scope, inputs, 'queued', NULL, 0, NULL, created_at, NULL, NULL FROM droid_jobs WHERE job_id = '"+ids["job:leased"]+"'")
	raw.Close()

	s, counts, err := removeCanvas(t, path)
	if err != nil {
		t.Fatal(err)
	}
	if counts.Pucks != pucks || counts.Sources == 0 || counts.JobsEnded != 2 {
		t.Errorf("counts: %+v, %d pucks", counts, pucks)
	}
	atts := canvasAttachments(t, s)

	// The garden board: its live elements in index order, its tombstone
	// left out, its images embedded byte for byte with their sniffed type.
	// For the one-off Excalidraw check of an embedded file, as for the
	// split one below.
	if out := os.Getenv("MANDALORE_CANVAS_EMBEDDED_OUT"); out != "" {
		if err := os.WriteFile(out, atts["Garden map.excalidraw"].data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	garden := readExcalidraw(t, atts["Garden map.excalidraw"])
	if got := elementIDs(garden); !slices.Equal(got, liveGarden) || slices.Contains(got, ids["element:deleted"]) {
		t.Errorf("garden elements %v, want %v", got, liveGarden)
	}
	if len(garden.Files) != len(images) || len(images) != 2 {
		t.Fatalf("garden files %d, images %d", len(garden.Files), len(images))
	}
	for id, data := range images {
		f := garden.Files[id]
		if f.MimeType != "image/png" || f.DataURL != "data:image/png;base64,"+base64.StdEncoding.EncodeToString(data) {
			t.Errorf("image %s: %s %.40s", id, f.MimeType, f.DataURL)
		}
	}
	md := atts["Garden map.md"]
	for _, want := range []string{"# Garden map", ids["puck:garden"], "Saved as Garden map.excalidraw.",
		"on the arrow", "Beds", ids["chaincode:board"], "espaliered pears", "## Attachments", atts["Garden map.excalidraw"].id} {
		if !bytes.Contains(md.data, []byte(want)) {
			t.Errorf("Garden map.md lacks %q:\n%s", want, md.data)
		}
	}
	if !md.text.Valid || md.text.String != string(md.data) || !strings.HasPrefix(md.media, "text/markdown") {
		t.Errorf("Garden map.md text or media: %v %q", md.text.Valid, md.media)
	}
	// Its source copy: the chain code only the board cited.
	src, ok := atts["Garden map source "+ids["chaincode:board"]+".txt"]
	if !ok || !strings.Contains(src.text.String, "espaliered pears") {
		t.Errorf("no source copy: %v", sortedKeys(atts))
	}

	// A 3.4-era puck: retired html, record and board blocks, each marked,
	// with the carried citations.
	orchard := string(atts["Orchard plan.md"].data)
	for _, want := range []string{"## HTML block " + ids["block:multi:0"] + " (retired in an earlier version)", "<p>quince multi notes</p>",
		"## Record block " + ids["block:multi:2"] + " (retired in an earlier version)", ids["record"], "Quince trees fruit in their third year",
		"## Board " + ids["block:multi:3"] + " (retired in an earlier version)", "Orchard plan (board " + ids["block:multi:3"] + ", retired).excalidraw"} {
		if !strings.Contains(orchard, want) {
			t.Errorf("Orchard plan.md lacks %q:\n%s", want, orchard)
		}
	}
	if _, ok := atts["Orchard plan (board "+ids["block:multi:3"]+", retired).excalidraw"]; !ok {
		t.Error("no retired board file")
	}
	// Names: a title that empties falls back to the puck ID; a shared title
	// gets each puck's ID.
	for _, name := range []string{ids["puck:odd"] + ".md", "Seed list (" + ids["puck:dup-a"] + ").md", "Seed list (" + ids["puck:dup-b"] + ").md"} {
		if _, ok := atts[name]; !ok {
			t.Errorf("no %s in %v", name, sortedKeys(atts))
		}
	}

	// One journal entry per puck, in its scope, reaching every attachment.
	journal := journalOf(t, s)
	if len(journal) != pucks {
		t.Errorf("%d journal entries for %d pucks", len(journal), pucks)
	}
	for summary, scope := range journal {
		if len(summary) > canvasSummaryBytes || scope == "" {
			t.Errorf("entry in %q is %d bytes: %s", scope, len(summary), summary)
		}
	}
	for _, a := range atts {
		found := false
		for summary, scope := range journal {
			if scope == a.scope && strings.Contains(summary, a.id) {
				found = true
			}
		}
		if !found {
			t.Errorf("no journal entry names %s (%s)", a.id, a.name)
		}
	}
	for summary := range journal {
		if strings.Contains(summary, ids["puck:dup-a"]) && !strings.Contains(summary, "(archived)") {
			t.Errorf("an archived puck's entry doesn't say so: %s", summary)
		}
	}

	// Every attachment and journal entry the step made has its item ID, as
	// memory's own writes give one, or the database check reports drift.
	for q, want := range map[string]int{
		"SELECT count(*) FROM attachments a WHERE NOT EXISTS (SELECT 1 FROM item_ids i WHERE i.id = a.attachment_id AND i.type = 'attachment')": 0,
		"SELECT count(*) FROM journal_entries j WHERE NOT EXISTS (SELECT 1 FROM item_ids i WHERE i.id = j.entry_id AND i.type = 'journal')":     0,
	} {
		if got := count(t, s, q); got != want {
			t.Errorf("%s: %d, want %d", q, got, want)
		}
	}

	// What goes: the tables, the derived rows, the jobs, the labels.
	for _, table := range canvasTables {
		if count(t, s, "SELECT count(*) FROM sqlite_master WHERE name = ?", table) != 0 {
			t.Errorf("%s remains", table)
		}
	}
	for q, want := range map[string]int{
		"SELECT count(*) FROM search_items WHERE class = 'puck'":                                                                 0,
		"SELECT count(*) FROM item_ids WHERE type IN ('puck', 'block')":                                                          0,
		"SELECT count(*) FROM requests WHERE tool = 'puck'":                                                                      0,
		"SELECT count(*) FROM context_labels":                                                                                    0,
		"SELECT count(*) FROM droid_jobs WHERE type = 'findability' AND state IN ('queued', 'leased')":                           0,
		"SELECT count(*) FROM droid_jobs WHERE state = 'failed' AND outcome = json_object('failed', '" + RemovedIn4Reason + "')": 2,
		"SELECT count(*) FROM citations":                                                                                         revisionCites,
		"SELECT count(*) FROM revisions":                                                                                         revisions,
		// The garden's images: embedded in its file, named by nothing.
		"SELECT count(*) FROM blob_unreferenced": len(images),
	} {
		if got := count(t, s, q); got != want {
			t.Errorf("%s: %d, want %d", q, got, want)
		}
	}
	// Only the search_items CHECK may still name a canvas word.
	rows, err = s.Reader().Query("SELECT name FROM sqlite_master WHERE sql LIKE '%puck%' OR sql LIKE '%board%' OR sql LIKE '%block_version%'")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name string
		_ = rows.Scan(&name)
		if name != "search_items" {
			t.Errorf("%s still names the canvas", name)
		}
	}
	rows.Close()
	integrity(t, s)
	historyHolds(t, s)
	// The sweep's trigger stands without the board tables: deleting a
	// blob nothing names is refused only for its age.
	if _, err := s.db.Writer.Exec("DELETE FROM blobs WHERE sha256 = (SELECT sha256 FROM blob_unreferenced LIMIT 1)"); err == nil || !strings.Contains(err.Error(), "30 days") {
		t.Errorf("deleting a fresh unreferenced blob: %v", err)
	}
}

// integrity checks foreign keys and the file.
func integrity(t *testing.T, s *Store) {
	t.Helper()
	rows, err := s.Reader().Query("PRAGMA foreign_key_check")
	if err != nil {
		t.Fatal(err)
	}
	if rows.Next() {
		t.Error("foreign key check found rows")
	}
	rows.Close()
	var ok string
	if err := s.Reader().QueryRow("PRAGMA integrity_check").Scan(&ok); err != nil || ok != "ok" {
		t.Errorf("integrity: %s %v", ok, err)
	}
}

// historyHolds checks every history table still refuses UPDATE and
// DELETE, and every guarded table a replacing INSERT (M5).
func historyHolds(t *testing.T, s *Store) {
	t.Helper()
	for _, table := range HistoryTables() {
		if slices.Contains(canvasTables, table) {
			continue
		}
		for _, q := range []string{"UPDATE " + table + " SET rowid = rowid", "DELETE FROM " + table} {
			// An empty table refuses nothing: give it no rows to act on
			// only when it has none, by checking the trigger exists.
			if count(t, s, "SELECT count(*) FROM "+table) == 0 {
				event := strings.Fields(q)[0]
				if count(t, s, "SELECT count(*) FROM sqlite_master WHERE type = 'trigger' AND tbl_name = ? AND sql LIKE ?", table, "%BEFORE "+event+"%") == 0 {
					t.Errorf("%s has no %s trigger", table, event)
				}
				continue
			}
			if _, err := s.db.Writer.Exec(q); err == nil {
				t.Errorf("%s: allowed", q)
			}
		}
	}
	for _, table := range []string{"citations", "context_labels", "attachments", "journal_entries"} {
		if count(t, s, "SELECT count(*) FROM sqlite_master WHERE type = 'trigger' AND name = ?", table+"_no_replace") != 1 {
			t.Errorf("%s has no key guard", table)
		}
	}
	if count(t, s, "SELECT count(*) FROM citations") > 0 {
		if _, err := s.db.Writer.Exec("INSERT INTO citations SELECT * FROM citations LIMIT 1"); err == nil || !strings.Contains(err.Error(), "never replaced") {
			t.Errorf("a replacing citation: %v", err)
		}
	}
}

// A run that fails partway, after the drops begin, leaves schema 12 with
// every row as it was, and the next run converts once.
func TestRemoveCanvasFailureLeavesEverything(t *testing.T) {
	path, raw := rawFixture(t)
	var before [4]int
	for i, q := range []string{"SELECT count(*) FROM pucks", "SELECT count(*) FROM board_elements", "SELECT count(*) FROM citations", "SELECT count(*) FROM attachments"} {
		_ = raw.QueryRow(q).Scan(&before[i])
	}
	raw.Close()
	failed := errors.New("planted failure")
	canvasDropHook = func(table string) error {
		if table == "board_elements" {
			return failed
		}
		return nil
	}
	t.Cleanup(func() { canvasDropHook = nil })
	if _, _, err := removeCanvas(t, path); !errors.Is(err, failed) {
		t.Fatalf("run: %v", err)
	}
	if v := rawCount(t, path, "SELECT user_version FROM pragma_user_version"); v != 12 {
		t.Errorf("schema %d after a failed run, want 12", v)
	}
	for i, q := range []string{"SELECT count(*) FROM pucks", "SELECT count(*) FROM board_elements", "SELECT count(*) FROM citations", "SELECT count(*) FROM attachments"} {
		if got := rawCount(t, path, q); got != before[i] {
			t.Errorf("%s: %d after a failed run, %d before", q, got, before[i])
		}
	}
	if n := rawCount(t, path, "SELECT count(*) FROM journal_entries WHERE kind = 'canvas_removed'"); n != 0 {
		t.Errorf("%d journal entries after a failed run", n)
	}
	canvasDropHook = nil
	s, _, err := removeCanvas(t, path)
	if err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, "SELECT count(*) FROM journal_entries WHERE kind = 'canvas_removed'"); n != before[0] {
		t.Errorf("%d journal entries, want %d", n, before[0])
	}
	// Run again on the converted signet: nothing to convert, nothing to
	// drop, and the step refuses rather than half-running.
	if err := s.Transact(ctx, func(w *Tx) error { _, err := RemoveCanvas(ctx, w.Tx); return err }); err == nil {
		t.Error("a second run on a converted signet succeeded")
	}
	if n := count(t, s, "SELECT count(*) FROM journal_entries WHERE kind = 'canvas_removed'"); n != before[0] {
		t.Errorf("%d journal entries after a second run", n)
	}
}

// A new signet runs the step with no pucks and no server device.
func TestRemoveCanvasOnANewSignet(t *testing.T) {
	path := filepath.Join(t.TempDir(), "signet.db")
	if len(Kind.Steps) != RemoveCanvasStep {
		t.Fatalf("step 13 isn't the latest step (%d steps)", len(Kind.Steps))
	}
	db, err := sqlstore.Create(ctx, path, Kind, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Reader.Query("SELECT name, tbl_name FROM sqlite_master WHERE type IN ('trigger', 'index', 'view', 'table')")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var name, table string
		_ = rows.Scan(&name, &table)
		if slices.Contains(canvasTables, table) || slices.Contains(canvasTables, name) {
			t.Errorf("%s on %s survives", name, table)
		}
	}
}

// fixtureBlock is a block's current version in a raw fixture copy.
func currentVersion(t *testing.T, db *sql.DB, block string) (version string, seq int64) {
	t.Helper()
	if err := db.QueryRow(`SELECT v.version_id, v.seq FROM block_versions v WHERE v.block_id = ?
		AND NOT EXISTS (SELECT 1 FROM block_versions c WHERE c.parent_id = v.version_id)`, block).Scan(&version, &seq); err != nil {
		t.Fatal(err)
	}
	return version, seq
}

func anyWrite(t *testing.T, db *sql.DB) string {
	t.Helper()
	var w string
	if err := db.QueryRow("SELECT write_id FROM writes ORDER BY at DESC LIMIT 1").Scan(&w); err != nil {
		t.Fatal(err)
	}
	return w
}

// Planted rows the fixture can't hold: a todos block, an html block with a
// run of backticks, a hidden chain code (named, not copied: ruling 5)
// and a bookmark with no content,
// each cited only by the garden board.
func TestRemoveCanvasPlantedBlocksAndSources(t *testing.T) {
	path, raw := rawFixture(t)
	ids := canvasFixtureIDs(t)
	w := anyWrite(t, raw)
	garden := ids["puck:garden"]
	gv, _ := currentVersion(t, raw, ids["block:garden:0"])
	plant(t, raw,
		// planted: a todos block, live, which no release could make.
		fmt.Sprintf("INSERT INTO puck_blocks (block_id, puck_id, type, created_write) VALUES ('blk-plantedtodos0000000000000', '%s', 'todos', '%s')", garden, w),
		fmt.Sprintf("INSERT INTO block_versions (version_id, block_id, parent_id, position, html, record_id, removed, seq, write_id) VALUES ('bv-plantedtodos00000000000000', 'blk-plantedtodos0000000000000', NULL, 'z', NULL, NULL, 0, 1, '%s')", w),
		// planted: an html block holding four backticks.
		fmt.Sprintf("INSERT INTO puck_blocks (block_id, puck_id, type, created_write) VALUES ('blk-plantedhtml00000000000000', '%s', 'html', '%s')", garden, w),
		fmt.Sprintf("INSERT INTO block_versions (version_id, block_id, parent_id, position, html, record_id, removed, seq, write_id) VALUES ('bv-plantedhtml000000000000000', 'blk-plantedhtml00000000000000', NULL, 'y', '<pre>````go</pre>', NULL, 0, 1, '%s')", w),
		// planted: the board's chain code hidden; a bookmark with nothing captured.
		fmt.Sprintf("INSERT INTO chaincode_hides (event_id, chaincode_id, parent_id, action, reason, write_id) VALUES ('chh-planted000000000000000000', '%s', NULL, 'hide', 'planted', '%s')", ids["chaincode:board"], w),
		fmt.Sprintf("INSERT INTO chaincodes (chaincode_id, kind, title, origin_url, origin, media_type, blob_sha256, created_write) VALUES ('chc-plantedbookmark000000000', 'bookmark', 'Pear nursery', 'https://example.com/nursery', 'supplied', NULL, NULL, '%s')", w),
		fmt.Sprintf("INSERT INTO citations (citation_id, chaincode_id, revision_id, block_version_id, locator, quote, write_id) VALUES ('cit-plantedbookmark000000000', 'chc-plantedbookmark000000000', NULL, '%s', '{}', NULL, '%s')", gv, w),
	)
	raw.Close()
	s, _, err := removeCanvas(t, path)
	if err != nil {
		t.Fatal(err)
	}
	atts := canvasAttachments(t, s)
	md := string(atts["Garden map.md"].data)
	for _, want := range []string{"## To-do list block blk-plantedtodos0000000000000", "removed in 3.0",
		"`````html\n<pre>````go</pre>\n`````", "Pear nursery", "https://example.com/nursery"} {
		if !strings.Contains(md, want) {
			t.Errorf("Garden map.md lacks %q:\n%s", want, md)
		}
	}
	// Ruling 5: the hidden chain code is named, not copied, and stays as
	// it was: hidden, its text kept.
	hidden := ids["chaincode:board"]
	if !strings.Contains(md, "- "+hidden+", hidden in 3.x: not copied") {
		t.Errorf("Garden map.md doesn't name the hidden chain code:\n%s", md)
	}
	var hiddenText string
	if err := s.Reader().QueryRow("SELECT text FROM chaincode_text WHERE chaincode_id = ?", hidden).Scan(&hiddenText); err != nil || hiddenText == "" {
		t.Fatalf("the hidden chain code's text: %q %v", hiddenText, err)
	}
	for name, a := range atts {
		if strings.Contains(name, hidden) {
			t.Errorf("the hidden chain code was copied as %s", name)
		}
		if a.text.Valid && strings.Contains(a.text.String, hiddenText) {
			t.Errorf("%s holds the hidden chain code's text", name)
		}
	}
	var summary string
	if err := s.Reader().QueryRow("SELECT summary FROM journal_entries WHERE kind = 'canvas_removed' AND summary LIKE ?", "%"+garden+"%").Scan(&summary); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(summary, "Hidden in 3.x, not copied: "+hidden+".") {
		t.Errorf("the garden entry doesn't name the hidden chain code: %s", summary)
	}
	if n := count(t, s, "SELECT count(*) FROM chaincode_hides WHERE chaincode_id = ? AND action = 'hide' AND NOT EXISTS (SELECT 1 FROM chaincode_hides c WHERE c.parent_id = chaincode_hides.event_id)", hidden); n != 1 {
		t.Error("the chain code is no longer hidden")
	}
	for name := range atts {
		if strings.Contains(name, "chc-plantedbookmark") {
			t.Errorf("a bookmark with nothing captured got %s", name)
		}
	}
}

// pngOf is n bytes that sniff as PNG, distinct for each seed.
func pngOf(seed byte, n int) []byte {
	b := bytes.Repeat([]byte{seed}, n)
	copy(b, "\x89PNG\r\n\x1a\n")
	return b
}

// plantImages puts images on a board: blobs, board files and image
// elements naming them (planted).
func plantImages(t *testing.T, db *sql.DB, block string, files map[string][]byte) {
	t.Helper()
	n := 0
	for _, id := range sortedKeys(files) {
		data := files[id]
		n++
		hash := fmt.Sprintf("%x", sha256Sum(data))
		if _, err := db.Exec("INSERT INTO blobs (sha256, size, data, created_at) SELECT ?, ?, ?, 0 WHERE NOT EXISTS (SELECT 1 FROM blobs WHERE sha256 = ?1)", hash, len(data), data); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("INSERT INTO board_files (block_id, file_id, blob_sha256) VALUES (?, ?, ?)", block, id, hash); err != nil {
			t.Fatal(err)
		}
		el := fmt.Sprintf(`{"id":"img-%s","type":"image","x":0,"y":0,"width":10,"height":10,"fileId":"%s","index":"aY%d","customData":{"kept":true},"version":1,"versionNonce":1,"isDeleted":false}`, id, id, n)
		if _, err := db.Exec("INSERT INTO board_elements (block_id, element_id, version, version_nonce, is_deleted, element, seq) VALUES (?, ?, 1, 1, 0, ?, 1)", block, "img-"+id, el); err != nil {
			t.Fatal(err)
		}
	}
}

// A board whose images make its file pass the bound gets each image as an
// attachment of the puck, shared with its retired board; a board just
// under the bound keeps its images inside.
func TestRemoveCanvasSplitsAnOversizedBoard(t *testing.T) {
	path, raw := rawFixture(t)
	ids := canvasFixtureIDs(t)
	big := map[string][]byte{}
	for i := range 4 { // planted: four 5 MiB images, about 27 MiB as base64
		big[fmt.Sprintf("%040d", i)] = pngOf(byte('a'+i), 5<<20)
	}
	plantImages(t, raw, ids["block:multi:1"], big) // the live board
	plantImages(t, raw, ids["block:multi:3"], big) // the retired board: the same images
	under := map[string][]byte{"underfile": pngOf('u', 15<<20)}
	plantImages(t, raw, ids["block:two-new:0"], under) // planted: one 15 MiB image, 20 MiB as base64
	raw.Close()
	s, counts, err := removeCanvas(t, path)
	if err != nil {
		t.Fatal(err)
	}
	if counts.Images != len(big) {
		t.Errorf("%d images split, want %d", counts.Images, len(big))
	}
	atts := canvasAttachments(t, s)
	for id, data := range big {
		a, ok := atts["Orchard plan image "+id+".png"]
		if !ok || a.media != "image/png" || !bytes.Equal(a.data, data) {
			t.Fatalf("image %s: %v %q", id, ok, a.media)
		}
		for _, name := range []string{"Orchard plan.excalidraw", "Orchard plan (board " + ids["block:multi:3"] + ", retired).excalidraw"} {
			f := readExcalidraw(t, atts[name])
			if len(f.Files) != 0 {
				t.Errorf("%s keeps %d files", name, len(f.Files))
			}
			var custom map[string]json.RawMessage
			for _, e := range f.Elements {
				var fileID string
				_ = json.Unmarshal(e["fileId"], &fileID)
				if fileID == id {
					_ = json.Unmarshal(e["customData"], &custom)
				}
			}
			var ref map[string]string
			_ = json.Unmarshal(custom["mandalore_attachment"], &ref)
			if ref["id"] != a.id || ref["name"] != a.name || string(custom["kept"]) != "true" {
				t.Errorf("%s: image %s's customData %s", name, id, custom)
			}
		}
		if md := string(atts["Orchard plan.md"].data); !strings.Contains(md, "| "+id+" | "+a.id) || !strings.Contains(md, "drop each image onto its placeholder") {
			t.Errorf("the Markdown file doesn't map %s", id)
		}
	}
	// For the one-off Excalidraw check of a split file (#441 plan, Size
	// cap), which can't stay in bin/ci once Excalidraw is gone.
	if out := os.Getenv("MANDALORE_CANVAS_SPLIT_OUT"); out != "" {
		if err := os.WriteFile(out, atts["Orchard plan.excalidraw"].data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f := readExcalidraw(t, atts["New beds.excalidraw"])
	if len(f.Files) != 1 || len(atts["New beds.excalidraw"].data) > canvasFileBytes {
		t.Errorf("a board under the bound: %d files, %d bytes", len(f.Files), len(atts["New beds.excalidraw"].data))
	}
	integrity(t, s)
}

// Elements alone past the bound fail the step, naming the puck, and leave
// everything as it was.
func TestRemoveCanvasRefusesElementsPastTheBound(t *testing.T) {
	path, raw := rawFixture(t)
	ids := canvasFixtureIDs(t)
	text := strings.Repeat("x", 47<<10)
	tx, err := raw.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := range 560 { // planted: 560 elements of 47 KiB, about 26 MiB
		el := fmt.Sprintf(`{"id":"big%d","type":"text","text":"%s","index":"c%05d","version":1,"versionNonce":1,"isDeleted":false}`, i, text, i)
		if _, err := tx.Exec("INSERT INTO board_elements (block_id, element_id, version, version_nonce, is_deleted, element, seq) VALUES (?, ?, 1, 1, 0, ?, 1)", ids["block:two-old:0"], fmt.Sprintf("big%d", i), el); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	_, _, err = removeCanvas(t, path)
	if err == nil || !strings.Contains(err.Error(), ids["puck:two-old"]) {
		t.Fatalf("run: %v", err)
	}
	if rawCount(t, path, "SELECT count(*) FROM pucks") == 0 || rawCount(t, path, "SELECT count(*) FROM attachments") != 0 {
		t.Error("a refused run changed the signet")
	}
}

func TestCanvasStems(t *testing.T) {
	long := strings.Repeat("é", 128) // 256 bytes
	pucks := []*canvasPuck{
		{id: "puck-01aaaaaaaaaaaaaaaaaaaaaaaa", scope: "project:a", title: "/:*?<>|"},
		{id: "puck-01bbbbbbbbbbbbbbbbbbbbbbbb", scope: "project:a", title: "Seed list"},
		{id: "puck-01cccccccccccccccccccccccc", scope: "project:a", title: "seed LIST"},
		{id: "puck-01dddddddddddddddddddddddd", scope: "project:b", title: "Seed list"},
		{id: "puck-01eeeeeeeeeeeeeeeeeeeeeeee", scope: "project:c", title: strings.Repeat("a", 250) + "one"},
		{id: "puck-01ffffffffffffffffffffffff", scope: "project:c", title: strings.Repeat("a", 250) + "two"},
		{id: "puck-01gggggggggggggggggggggggg", scope: "project:d", title: long,
			blocks: []canvasBlock{{id: "blk-01hhhhhhhhhhhhhhhhhhhhhhhh", typ: "board", retired: true}}},
		{id: "puck-01iiiiiiiiiiiiiiiiiiiiiiii", scope: "project:d", title: long},
		{id: "puck-01jjjjjjjjjjjjjjjjjjjjjjjj", scope: "project:e", title: "../\u202eevil\x00"},
	}
	canvasStems(pucks)
	stem := map[string]string{}
	for _, p := range pucks {
		stem[p.id] = p.stem
	}
	if stem[pucks[0].id] != pucks[0].id {
		t.Errorf("an emptied title: %q", stem[pucks[0].id])
	}
	if stem[pucks[1].id] != "Seed list ("+pucks[1].id+")" || stem[pucks[2].id] != "seed LIST ("+pucks[2].id+")" || stem[pucks[3].id] != "Seed list" {
		t.Errorf("shared titles: %q %q %q", stem[pucks[1].id], stem[pucks[2].id], stem[pucks[3].id])
	}
	if stem[pucks[4].id] == stem[pucks[5].id] || !strings.HasSuffix(stem[pucks[4].id], "("+pucks[4].id+")") {
		t.Errorf("titles alike in the part kept: %q %q", stem[pucks[4].id], stem[pucks[5].id])
	}
	if strings.Contains(stem[pucks[8].id], "/") || strings.ContainsRune(stem[pucks[8].id], '\u202e') {
		t.Errorf("a hostile title: %q", stem[pucks[8].id])
	}
	// The worst case: every suffix on the longest stem.
	worst := stem[pucks[6].id]
	if !strings.HasSuffix(worst, "("+pucks[6].id+")") {
		t.Errorf("the long titles weren't told apart: %q", worst)
	}
	names := []string{worst + ".md", worst + ".excalidraw", worst + " (board blk-01hhhhhhhhhhhhhhhhhhhhhhhh, retired).excalidraw",
		worst + " image " + strings.Repeat("f", canvasMaxFileID) + ".webp", worst + " source chc-01kkkkkkkkkkkkkkkkkkkkkkkk.html"}
	for _, p := range pucks {
		if p != pucks[6] {
			names = append(names, p.stem+" image "+strings.Repeat("f", canvasMaxFileID)+".webp")
		}
	}
	seen := map[string]bool{}
	for _, n := range names {
		if err := checkCanvasName(n); err != nil || !utf8.ValidString(n) {
			t.Errorf("%q (%d bytes): %v", n, len(n), err)
		}
		if seen[n] {
			t.Errorf("%q twice", n)
		}
		seen[n] = true
	}
}

func TestCanvasSummaryForms(t *testing.T) {
	p := &canvasPuck{id: "puck-01aaaaaaaaaaaaaaaaaaaaaaaa", title: strings.Repeat("Long title ", 40), stem: "Long", archived: true}
	file := func(name string, hash string) canvasFile {
		return canvasFile{id: NewID("att"), name: name, hash: hash}
	}
	build := func(boards, images, sources int) []canvasFile {
		files := []canvasFile{file("Long.md", "")}
		for i := range boards {
			files = append(files, file(fmt.Sprintf("Long (board %d, retired).excalidraw", i), ""))
		}
		for i := range images {
			files = append(files, file(fmt.Sprintf("Long image %040d.png", i), "h"))
		}
		for i := range sources {
			files = append(files, file(fmt.Sprintf("Long source chc-%d.txt", i), ""))
		}
		return files
	}
	hiddenIDs := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = NewID("chc")
		}
		return out
	}
	for name, c := range map[string]struct {
		files  []canvasFile
		hidden []string
		every  bool
		want   string
	}{
		"40 images":                  {build(1, 40, 0), nil, true, "became 42 attachments: "},
		"200 images":                 {build(1, 200, 0), nil, false, "and 200 images, each listed by ID and name in"},
		"200 boards and 110 sources": {build(200, 5, 110), nil, false, "200 boards, 5 images and 110 source copies"},
		// Ruling 5: hidden chain codes are named by ID while the entry has
		// room, and by count in the count form.
		"40 images and 2 hidden":                 {build(1, 40, 0), hiddenIDs(2), true, "Hidden in 3.x, not copied: "},
		"200 boards, 110 sources and 150 hidden": {build(200, 5, 110), hiddenIDs(150), false, "150 chain codes hidden in 3.x weren't copied"},
	} {
		p := *p
		p.hidden = c.hidden
		got := canvasSummary(&p, c.files)
		if len(got) > canvasSummaryBytes || !strings.Contains(got, c.want) || !strings.Contains(got, "(archived)") || !strings.Contains(got, c.files[0].id) {
			t.Errorf("%s: %d bytes: %.300s", name, len(got), got)
		}
		for _, f := range c.files {
			if c.every && !strings.Contains(got, f.id) {
				t.Errorf("%s: %s missing", name, f.id)
			}
		}
		for _, id := range c.hidden {
			if c.every && !strings.Contains(got, id) {
				t.Errorf("%s: hidden %s missing", name, id)
			}
		}
	}
}

func sha256Sum(b []byte) [32]byte { return sha256.Sum256(b) }

// A record behind a record block is quoted only while it is visible: the
// Markdown file is searchable attachment text, and search withholds a
// withdrawn record and one in a visibility conflict (self-review M1).
func TestRemoveCanvasKeepsAHiddenRecordOut(t *testing.T) {
	for visibility, named := range map[string]string{"withdrawn": "(withdrawn)", "conflict": "(in a visibility conflict)"} {
		t.Run(visibility, func(t *testing.T) {
			path, raw := rawFixture(t)
			ids := canvasFixtureIDs(t)
			// planted: the record the retired record block shows, hidden.
			plant(t, raw, "UPDATE record_state SET visibility = '"+visibility+"' WHERE record_id = '"+ids["record"]+"'")
			raw.Close()
			s, _, err := removeCanvas(t, path)
			if err != nil {
				t.Fatal(err)
			}
			md := string(canvasAttachments(t, s)["Orchard plan.md"].data)
			if !strings.Contains(md, "Record "+ids["record"]+" "+named) || strings.Contains(md, "Quince trees fruit in their third year") {
				t.Errorf("Orchard plan.md:\n%s", md)
			}
		})
	}
}

// 3.3 and 3.4 keyed an html piece's label by its bare block ID
// (writeLabel); step 13 drops those with the 3.5 board labels (self-review
// M2).
func TestRemoveCanvasDropsA34PieceLabel(t *testing.T) {
	path, raw := rawFixture(t)
	ids := canvasFixtureIDs(t)
	w := anyWrite(t, raw)
	// planted: a label as v3.4.0's writeLabel wrote it, on a fixture block.
	plant(t, raw, "INSERT INTO context_labels (owner_id, chunk, label, write_id) VALUES ('"+ids["block:htmlonly:0"]+"', 0, 'Planted 3.4 label', '"+w+"')")
	raw.Close()
	s, _, err := removeCanvas(t, path)
	if err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, "SELECT count(*) FROM context_labels"); n != 0 {
		t.Errorf("%d piece labels remain", n)
	}
}

// A Markdown file past the bound fails the step, naming the puck, rather
// than being cut.
func TestRemoveCanvasRefusesAMarkdownFilePastTheBound(t *testing.T) {
	path, raw := rawFixture(t)
	ids := canvasFixtureIDs(t)
	w := anyWrite(t, raw)
	html := "<p>" + strings.Repeat("x", 13<<20) + "</p>"
	for i := range 2 { // planted: two live html blocks of 13 MiB
		block := fmt.Sprintf("blk-plantedbig%015d", i)
		plant(t, raw,
			fmt.Sprintf("INSERT INTO puck_blocks (block_id, puck_id, type, created_write) VALUES ('%s', '%s', 'html', '%s')", block, ids["puck:odd"], w),
			fmt.Sprintf("INSERT INTO block_versions (version_id, block_id, parent_id, position, html, record_id, removed, seq, write_id) VALUES ('bv-plantedbig%016d', '%s', NULL, 'y%d', '%s', NULL, 0, 1, '%s')", i, block, i, html, w))
	}
	raw.Close()
	_, _, err := removeCanvas(t, path)
	if err == nil || !strings.Contains(err.Error(), ids["puck:odd"]) || !strings.Contains(err.Error(), "Markdown") {
		t.Fatalf("run: %v", err)
	}
	if rawCount(t, path, "SELECT count(*) FROM attachments") != 0 {
		t.Error("a refused run changed the signet")
	}
}

// A step's error reaches the server's output, which hides every other open
// error in case it names a path (#441's acceptance), so it never quotes
// stored text that could be one: a planted element ID that is a path stays
// out, and so does a refused attachment name built from a stored ID, while
// the puck, what the file holds and the reason stay in.
func TestRemoveCanvasErrorsQuoteNoStoredPath(t *testing.T) {
	ids := canvasFixtureIDs(t)
	for _, test := range []struct {
		name, puck, reason string
		plant              func(*sql.DB)
	}{
		{"an element ID", "puck:two-old", "element (an ID of an unexpected shape): invalid character", func(db *sql.DB) {
			if _, err := db.Exec("INSERT INTO board_elements (block_id, element_id, version, version_nonce, is_deleted, element, seq) VALUES (?, ?, 1, 1, 0, ?, 1)",
				ids["block:two-old:0"], "/srv/example/private signet", "{not json"); err != nil {
				t.Fatal(err)
			}
		}},
		{"a chain code ID in a copy's name", "puck:garden", "the name for its copy of chain code (an ID of an unexpected shape): has an empty, '.' or '..' part", func(db *sql.DB) {
			// planted: a chain code only the garden puck cites, whose ID puts
			// a '..' part in its copy's name.
			id := "chc-x/../../srv/example/private"
			w := anyWrite(t, db)
			gv, _ := currentVersion(t, db, ids["block:garden:0"])
			plant(t, db,
				fmt.Sprintf("INSERT INTO chaincodes (chaincode_id, kind, title, origin_url, origin, media_type, blob_sha256, created_write) VALUES ('%s', 'bookmark', 'Planted', 'https://example.com/planted', 'supplied', NULL, NULL, '%s')", id, w),
				fmt.Sprintf("INSERT INTO chaincode_text (chaincode_id, text) VALUES ('%s', 'planted text')", id),
				fmt.Sprintf("INSERT INTO citations (citation_id, chaincode_id, revision_id, block_version_id, locator, quote, write_id) VALUES ('cit-plantedpath0000000000000', '%s', NULL, '%s', '{}', NULL, '%s')", id, gv, w))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			path, raw := rawFixture(t)
			test.plant(raw)
			raw.Close()
			_, _, err := removeCanvas(t, path)
			if err == nil || !strings.Contains(err.Error(), "schema step 13: puck "+ids[test.puck]+": ") || !strings.Contains(err.Error(), test.reason) {
				t.Fatalf("run: %v", err)
			}
			if strings.Contains(err.Error(), "example") {
				t.Fatalf("the error quotes the planted path: %v", err)
			}
			if rawCount(t, path, "SELECT count(*) FROM pucks") == 0 || rawCount(t, path, "SELECT count(*) FROM attachments") != 0 {
				t.Error("a refused run changed the signet")
			}
		})
	}
}

func TestStepID(t *testing.T) {
	for id, want := range map[string]string{
		"puck-01JZ8Q0000000000000000000": "puck-01JZ8Q0000000000000000000",
		"img_a-1":                        "img_a-1",
		"/srv/example/x":                 "(an ID of an unexpected shape)",
		"":                               "(an ID of an unexpected shape)",
		strings.Repeat("a", 129):         "(an ID of an unexpected shape)",
	} {
		if got := stepID(id); got != want {
			t.Errorf("stepID(%q) = %q, want %q", id, got, want)
		}
	}
}
