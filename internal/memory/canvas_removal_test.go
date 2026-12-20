package memory

import (
	"compress/gzip"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// canvasFixture38 is the 3.8.0 signet with pucks in every shape 3.8 made
// (internal/signetdb/testdata/v3.8.0-pucks, bin/canvas-removal-fixture).
const canvasFixture38 = "../signetdb/testdata/v3.8.0-pucks"

// canvasFixtureCopy writes a copy of the 3.8.0 fixture's signet to a new
// test directory and returns its path.
func canvasFixtureCopy(t *testing.T) string {
	t.Helper()
	gz, err := os.Open(filepath.Join(canvasFixture38, "signet.db.gz"))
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
	path := filepath.Join(t.TempDir(), "signet.db")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// canvasFixtureIDs38 are the 3.8.0 fixture's named IDs.
func canvasFixtureIDs38(t *testing.T) map[string]string {
	t.Helper()
	ids := map[string]string{}
	raw, err := os.ReadFile(filepath.Join(canvasFixture38, "ids.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &ids); err != nil {
		t.Fatal(err)
	}
	return ids
}

// openFixtureAt opens a fixture copy as a server would, with its own
// server device, which upgrades it through step 13.
func openFixtureAt(t *testing.T, path string) *Service {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	var device string
	err = raw.QueryRow("SELECT value FROM signet_meta WHERE key = 'server_device_id'").Scan(&device)
	raw.Close()
	if err != nil {
		t.Fatal(err)
	}
	s, err := OpenServiceDB(path, Authorship{DeviceID: device, Actor: "Example", Harness: "test"}, DBOptions{Via: signetdb.ViaCLI})
	if err != nil {
		t.Fatalf("opening the 3.8.0 fixture: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// openCanvasFixture opens a fresh copy of the 3.8.0 fixture and returns
// the service, its path and the fixture's IDs.
func openCanvasFixture(t *testing.T) (*Service, string, map[string]string) {
	t.Helper()
	path := canvasFixtureCopy(t)
	return openFixtureAt(t, path), path, canvasFixtureIDs38(t)
}

// Criterion 3 through a real open: a 3.8.0 signet with pucks upgrades at
// its first open, checks clean, and what the pucks held is found and read
// through memory's own reads: a board by its label text and by its frame's
// name, the converted files with get, their journal entries, and the
// bounty's prime; the records that referred to the canvas keep their text.
func TestCanvasFixtureThroughARealOpen(t *testing.T) {
	s, path, ids := openCanvasFixture(t)
	if check, err := CheckDB(path); err != nil || !check.OK() {
		t.Fatalf("the upgraded 3.8.0 signet doesn't check clean: %+v %v", check, err)
	}
	garden := Scope{Kind: "project", ID: "garden"}
	for _, q := range []string{"ellipse", "Beds"} {
		hits, err := s.SearchAttachments(q, &garden, 10)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, h := range hits {
			if strings.HasPrefix(h.Where, "Garden map") {
				found = true
			}
		}
		if !found {
			t.Errorf("search for %q in the garden finds no converted board: %+v", q, hits)
		}
	}
	entries, err := s.Journal("", &garden, 20)
	if err != nil {
		t.Fatal(err)
	}
	var entry *JournalEntry
	for i, e := range entries {
		if e.Kind == "canvas_removed" && strings.Contains(e.Summary, ids["puck:garden"]) {
			entry = &entries[i]
		}
	}
	if entry == nil {
		t.Fatalf("no journal entry names the garden puck: %+v", entries)
	}
	if entry.Authorship.Actor != signetdb.SystemActor || entry.Authorship.Harness == "" {
		t.Errorf("the entry's authorship: %+v", entry.Authorship)
	}
	// Every attachment the entry lists reads through get.
	var listed int
	for _, field := range strings.Fields(entry.Summary) {
		id := strings.TrimRight(field, ".,;:)")
		if !strings.HasPrefix(id, "att-") {
			continue
		}
		listed++
		view, err := s.GetAttachment(id, 0, 10, 0, 1<<20)
		if err != nil {
			t.Errorf("get %s: %v", id, err)
			continue
		}
		if view.Scope != garden {
			t.Errorf("%s is in %v, not the garden", id, view.Scope)
		}
	}
	if listed == 0 {
		t.Fatalf("the garden entry lists no attachment: %q", entry.Summary)
	}
	p, err := s.Prime(garden, 16384)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(p)
	if strings.Contains(string(raw), "puck_id") || strings.Contains(string(raw), `"pucks"`) {
		t.Errorf("the garden prime still carries a puck: %s", raw)
	}
	records, err := s.RecallableRecords(&garden)
	if err != nil {
		t.Fatal(err)
	}
	for key, summary := range map[string]string{"record:ref-frame": "The pear bed sits in the east frame", "record:ref-puck": "Pears were drawn on the garden map"} {
		r, ok := records[ids[key]]
		if !ok || r.Summary != summary {
			t.Errorf("%s lost its text: %q", key, r.Summary)
		}
	}
	// A second open changes nothing.
	before := dumpForCanvas(t, path)
	s.Close()
	again, err := OpenDB(path, DBOptions{})
	if err != nil {
		t.Fatal(err)
	}
	again.Close()
	if after := dumpForCanvas(t, path); after != before {
		t.Error("reopening the converted signet changed it")
	}
}

func dumpForCanvas(t *testing.T, path string) string {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	return dumpTables(t, raw)
}

// Ruling 4's size case end to end: the garden puck planted with 200 boards
// (its live one and 199 retired) and 100 chain codes only its board cites,
// beside the one the fixture's board already cites alone, so neither the full list nor the short form fits. Its one journal entry
// takes the count form, under 4,096 bytes, read through the journal; it
// names the Markdown file, and the Markdown file names every attachment
// made from the puck (self-review M3).
func TestCanvasCountFormThroughARealOpen(t *testing.T) {
	path := canvasFixtureCopy(t)
	ids := canvasFixtureIDs38(t)
	raw, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	var write, live string
	err = errors.Join(
		raw.QueryRow("SELECT write_id FROM writes ORDER BY rowid LIMIT 1").Scan(&write),
		raw.QueryRow(`SELECT v.version_id FROM block_versions v WHERE v.block_id = ?
			AND NOT EXISTS (SELECT 1 FROM block_versions c WHERE c.parent_id = v.version_id)`, ids["block:garden:0"]).Scan(&live))
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := raw.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for i := range 199 { // planted: retired boards, each a live version then its removal
		block, v1, v2 := signetdb.NewID("blk"), signetdb.NewID("bv"), signetdb.NewID("bv")
		exec("INSERT INTO puck_blocks (block_id, puck_id, type, created_write) VALUES (?, ?, 'board', ?)", block, ids["puck:garden"], write)
		exec("INSERT INTO block_versions (version_id, block_id, parent_id, position, html, record_id, removed, seq, write_id) VALUES (?, ?, NULL, ?, NULL, NULL, 0, ?, ?)", v1, block, fmt.Sprintf("r%04d", i), 10000+2*i, write)
		exec("INSERT INTO block_versions (version_id, block_id, parent_id, position, html, record_id, removed, seq, write_id) VALUES (?, ?, ?, ?, NULL, NULL, 1, ?, ?)", v2, block, v1, fmt.Sprintf("r%04d", i), 10001+2*i, write)
	}
	for i := range 100 { // planted: captured pages the live board alone cites
		chc := signetdb.NewID("chc")
		page := []byte(fmt.Sprintf("<p>Planted source text %d</p>", i))
		sum := sha256.Sum256(page)
		hash := hex.EncodeToString(sum[:])
		exec("INSERT INTO blobs (sha256, size, data, created_at) VALUES (?, ?, ?, 0)", hash, len(page), page)
		exec("INSERT INTO chaincodes (chaincode_id, kind, title, origin_url, origin, media_type, blob_sha256, created_write) VALUES (?, 'page', ?, ?, 'fetched', 'text/html', ?, ?)", chc, fmt.Sprintf("Planted source %d", i), fmt.Sprintf("https://example.com/source/%d", i), hash, write)
		exec("INSERT INTO chaincode_text (chaincode_id, text) VALUES (?, ?)", chc, fmt.Sprintf("Planted source text %d", i))
		exec("INSERT INTO item_ids (id, type) VALUES (?, 'chaincode')", chc)
		exec("INSERT INTO chaincode_captures (capture_id, chaincode_id, url, final_url, http_status, write_id) VALUES (?, ?, ?, ?, 200, ?)", signetdb.NewID("cap"), chc, fmt.Sprintf("https://example.com/source/%d", i), fmt.Sprintf("https://example.com/source/%d", i), write)
		exec("INSERT INTO citations (citation_id, chaincode_id, revision_id, block_version_id, locator, quote, write_id) VALUES (?, ?, NULL, ?, '{}', NULL, ?)", signetdb.NewID("cit"), chc, live, write)
	}
	raw.Close()

	s := openFixtureAt(t, path)
	if check, err := CheckDB(path); err != nil || !check.OK() {
		t.Fatalf("the upgraded signet doesn't check clean: %+v %v", check, err)
	}
	garden := Scope{Kind: "project", ID: "garden"}
	entries, err := s.Journal("", &garden, 50)
	if err != nil {
		t.Fatal(err)
	}
	var summary string
	for _, e := range entries {
		if e.Kind == "canvas_removed" && strings.Contains(e.Summary, ids["puck:garden"]) {
			summary = e.Summary
		}
	}
	if summary == "" || len(summary) > 4096 || !strings.Contains(summary, "200 boards") || !strings.Contains(summary, "101 source copies") {
		t.Fatalf("the garden entry (%d bytes): %q", len(summary), summary)
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var mdID, md string
	if err := db.QueryRow(`SELECT a.attachment_id, t.text FROM attachments a JOIN attachment_text t ON t.attachment_id = a.attachment_id
		JOIN attachment_versions v ON v.attachment_id = a.attachment_id WHERE a.scope = 'project:garden' AND v.name = 'Garden map.md'`).Scan(&mdID, &md); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(summary, mdID) {
		t.Errorf("the entry doesn't name the Markdown file %s", mdID)
	}
	rows, err := db.Query("SELECT attachment_id FROM attachments WHERE scope = 'project:garden' AND created_write IN (SELECT write_id FROM writes WHERE actor = ?)", signetdb.SystemActor)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		n++
		if id != mdID && !strings.Contains(md, id) {
			t.Errorf("the Markdown file doesn't name %s", id)
		}
	}
	if n != 302 {
		t.Errorf("%d attachments from the garden puck, want 302 (the Markdown file, 200 boards, 101 sources)", n)
	}
}
