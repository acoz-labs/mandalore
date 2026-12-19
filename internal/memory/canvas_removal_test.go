package memory

import (
	"compress/gzip"
	"database/sql"
	"encoding/json"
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

// openCanvasFixture copies the 3.8.0 fixture and opens it as a server
// would, which upgrades it through step 13, and returns the service and
// the fixture's IDs.
func openCanvasFixture(t *testing.T) (*Service, string, map[string]string) {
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
	ids := map[string]string{}
	rawIDs, err := os.ReadFile(filepath.Join(canvasFixture38, "ids.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(rawIDs, &ids); err != nil {
		t.Fatal(err)
	}
	s, err := OpenServiceDB(path, Authorship{DeviceID: device, Actor: "Example", Harness: "test"}, DBOptions{Via: signetdb.ViaCLI})
	if err != nil {
		t.Fatalf("opening the 3.8.0 fixture: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s, path, ids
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
	for _, key := range []string{"record:ref-frame", "record:ref-puck"} {
		r, ok := records[ids[key]]
		if !ok || !strings.Contains(r.Summary, "ear") {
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
