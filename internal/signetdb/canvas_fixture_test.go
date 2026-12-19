package signetdb

import (
	"compress/gzip"
	"database/sql"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// canvasFixture is the schema 12 signet v3.8.0's own code made for the
// 4.0 canvas removal (bin/canvas-removal-fixture, #441).
const canvasFixture = "testdata/v3.8.0-pucks"

// canvasFixtureIDs are the IDs the generator recorded.
func canvasFixtureIDs(t *testing.T) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(canvasFixture, "ids.json"))
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	if err := json.Unmarshal(raw, &ids); err != nil {
		t.Fatal(err)
	}
	return ids
}

// canvasFixtureCopy writes the fixture's signet.db to a new temporary
// directory and returns its path.
func canvasFixtureCopy(t *testing.T) string {
	t.Helper()
	gz, err := os.Open(filepath.Join(canvasFixture, "signet.db.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	zr, err := gzip.NewReader(gz)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "signet.db")
	out, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, zr); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// The fixture holds what the canvas removal's tests need: every block kind
// a released signet can hold, live and retired, archived pucks, a board
// with images, a frame, a tombstone and a label, record references to a
// puck and to a frame, block citations, and findability jobs naming board
// pieces, one finished and one leased.
func TestCanvasFixtureShape(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+canvasFixtureCopy(t)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ids := canvasFixtureIDs(t)
	count := func(query string, args ...any) int {
		t.Helper()
		var n int
		if err := db.QueryRow(query, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		return n
	}
	const current = "NOT EXISTS (SELECT 1 FROM block_versions c WHERE c.parent_id = v.version_id)"
	for name, c := range map[string]struct {
		query string
		args  []any
	}{
		"schema 12":            {"SELECT user_version = 12 FROM pragma_user_version", nil},
		"live boards":          {"SELECT count(*) FROM puck_blocks b JOIN block_versions v USING (block_id) WHERE b.type = 'board' AND v.removed = 0 AND " + current, nil},
		"retired boards":       {"SELECT count(*) FROM puck_blocks b JOIN block_versions v USING (block_id) WHERE b.type = 'board' AND v.removed = 1 AND " + current, nil},
		"retired html blocks":  {"SELECT count(*) FROM puck_blocks b JOIN block_versions v USING (block_id) WHERE b.type = 'html' AND v.removed = 1 AND " + current, nil},
		"retired record block": {"SELECT count(*) FROM puck_blocks b JOIN block_versions v USING (block_id) WHERE b.type = 'record' AND v.removed = 1 AND " + current, nil},
		"archived pucks":       {"SELECT count(*) FROM puck_versions v WHERE v.archived = 1 AND NOT EXISTS (SELECT 1 FROM puck_versions c WHERE c.parent_id = v.version_id)", nil},
		"board images":         {"SELECT count(*) FROM board_files WHERE block_id = ?", []any{ids["block:garden:0"]}},
		"frame":                {"SELECT count(*) FROM board_elements WHERE element_id = ? AND json_extract(element, '$.type') = 'frame'", []any{ids["element:frame"]}},
		"tombstone":            {"SELECT count(*) FROM board_elements WHERE element_id = ? AND is_deleted = 1", []any{ids["element:deleted"]}},
		"puck reference":       {"SELECT count(*) FROM puck_refs r JOIN revisions v USING (revision_id) WHERE v.record_id = ?", []any{ids["record:ref-puck"]}},
		"frame reference":      {"SELECT count(*) FROM puck_ref_elements e JOIN revisions v USING (revision_id) WHERE v.record_id = ? AND e.element_id = ?", []any{ids["record:ref-frame"], ids["element:frame"]}},
		"board citation":       {"SELECT count(*) FROM citations WHERE chaincode_id = ? AND block_version_id IS NOT NULL", []any{ids["chaincode:board"]}},
		"board label":          {"SELECT count(*) FROM context_labels WHERE owner_id LIKE ? || '@%'", []any{strings.TrimSuffix(ids["piece:labelled"], "#0")}},
		"finished job":         {"SELECT count(*) FROM droid_jobs WHERE job_id = ? AND state = 'done' AND inputs LIKE '%\"class\":\"puck\"%'", []any{ids["job:done"]}},
		"leased job":           {"SELECT count(*) FROM droid_jobs WHERE job_id = ? AND state = 'leased' AND inputs LIKE '%\"class\":\"puck\"%'", []any{ids["job:leased"]}},
	} {
		if count(c.query, c.args...) == 0 {
			t.Errorf("%s: none", name)
		}
	}
	// Only the board chain code is cited by a block alone.
	if n := count("SELECT count(*) FROM citations WHERE chaincode_id = ? AND revision_id IS NOT NULL", ids["chaincode:board"]); n != 0 {
		t.Errorf("the board's chain code is cited by %d revisions", n)
	}
}
