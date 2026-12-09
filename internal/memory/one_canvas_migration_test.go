package memory_test

import (
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/portable"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// The one-canvas migration (#419, schema step 11) on pucks v3.4.0's own
// writes made (bin/puck-migration-fixture), by upgrade and by import of
// v3.4.0's export.

const pucksFixture = "testdata/v3.4.0-pucks"

func pucksFixtureIDs(t *testing.T) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(pucksFixture, "ids.json"))
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	if err := json.Unmarshal(raw, &ids); err != nil {
		t.Fatal(err)
	}
	return ids
}

// oldPucksSignet is the fixture's schema 10 signet.db, copied out.
func oldPucksSignet(t *testing.T) string {
	t.Helper()
	gz, err := os.Open(filepath.Join(pucksFixture, "signet.db.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	zr, err := gzip.NewReader(gz)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "signet.db")
	out, err := os.Create(path)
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

type puckState struct {
	archived bool
	seq      int64
	live     []string // live blocks, type:id, by position
}

func pucksIn(t *testing.T, db *sql.DB) map[string]puckState {
	t.Helper()
	out := map[string]puckState{}
	rows, err := db.Query(`SELECT p.puck_id, v.archived, s.seq FROM pucks p
		JOIN puck_versions v ON v.puck_id = p.puck_id AND NOT EXISTS (SELECT 1 FROM puck_versions c WHERE c.parent_id = v.version_id)
		JOIN puck_sequences s ON s.puck_id = p.puck_id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		var st puckState
		if err := rows.Scan(&id, &st.archived, &st.seq); err != nil {
			t.Fatal(err)
		}
		out[id] = st
	}
	rows.Close()
	rows, err = db.Query(`SELECT b.puck_id, b.type, b.block_id FROM puck_blocks b
		JOIN block_versions v ON v.block_id = b.block_id AND NOT EXISTS (SELECT 1 FROM block_versions c WHERE c.parent_id = v.version_id)
		WHERE v.removed = 0 ORDER BY b.puck_id, v.position, b.block_id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var puck, typ, block string
		if err := rows.Scan(&puck, &typ, &block); err != nil {
			t.Fatal(err)
		}
		st := out[puck]
		st.live = append(st.live, typ+":"+block)
		out[puck] = st
	}
	rows.Close()
	return out
}

func count(t *testing.T, db *sql.DB, q string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

// checkOneCanvas checks a migrated signet against the fixture: before is
// the pucks as 3.4.0 left them.
func checkOneCanvas(t *testing.T, path string, before map[string]puckState) {
	t.Helper()
	ids := pucksFixtureIDs(t)
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	after := pucksIn(t, db)
	board := func(name string, n int) string { return "board:" + ids["block:"+name+":"+string(rune('0'+n))] }
	type want struct {
		archived bool
		live     []string
		touched  bool
	}
	wants := map[string]want{
		// The first board by position stays; HTML, record and the second
		// board go.
		"multi": {false, []string{board("multi", 1)}, true},
		// The newer board puck is the canvas; the older is archived and
		// keeps its board.
		"two-new": {false, []string{board("two-new", 0)}, false},
		"two-old": {true, []string{board("two-old", 0)}, true},
		// The newest puck has no board: the older one with a board is the
		// canvas.
		"noboard-old": {false, []string{board("noboard-old", 0)}, false},
		"noboard-new": {true, nil, true},
		// HTML only: a new empty board (checked below); the archived
		// HTML-only puck keeps no live block.
		"htmlonly-archived": {true, nil, true},
		// All archived: they stay archived, with no live block.
		"shelved-a": {true, nil, true},
		"shelved-b": {true, nil, true},
	}
	for name, w := range wants {
		id := ids["puck:"+name]
		got := after[id]
		if got.archived != w.archived || !slices.Equal(got.live, w.live) {
			t.Errorf("%s: archived %v, live %v; want %v, %v", name, got.archived, got.live, w.archived, w.live)
		}
		if step := got.seq - before[id].seq; step != map[bool]int64{true: 1, false: 0}[w.touched] {
			t.Errorf("%s: sequence moved by %d", name, step)
		}
	}
	html := after[ids["puck:htmlonly"]]
	if html.archived || len(html.live) != 1 || html.live[0] == "html:"+ids["block:htmlonly:0"] || html.live[0][:6] != "board:" {
		t.Errorf("htmlonly: %+v", html)
	}
	if n := count(t, db, "SELECT count(*) FROM board_elements WHERE block_id = ?", html.live[0][6:]); n != 0 {
		t.Errorf("the new board holds %d elements", n)
	}
	// Retired blocks keep their history: a removal version on top.
	for _, b := range []string{"multi:0", "multi:2", "multi:3", "noboard-new:0", "htmlonly:0", "htmlonly-archived:0", "shelved-a:0", "shelved-b:0"} {
		if n := count(t, db, `SELECT count(*) FROM block_versions v WHERE v.block_id = ? AND v.removed = 1 AND v.parent_id IS NOT NULL
			AND NOT EXISTS (SELECT 1 FROM block_versions c WHERE c.parent_id = v.version_id)`, ids["block:"+b]); n != 1 {
			t.Errorf("block %s isn't retired by a removal version", b)
		}
	}
	// One system write made every change.
	if n := count(t, db, `SELECT count(*) FROM writes WHERE via = 'system'
		AND write_id IN (SELECT write_id FROM block_versions UNION SELECT write_id FROM puck_versions)`); n != 1 {
		t.Errorf("%d system writes made the migration", n)
	}
	// The HTML pieces went; the record's stay.
	if n := count(t, db, "SELECT count(*) FROM search_items WHERE class = 'puck'"); n != 0 {
		t.Errorf("%d puck pieces remain", n)
	}
	if n := count(t, db, "SELECT count(*) FROM search_fts WHERE search_fts MATCH 'quince'"); n != 1 {
		t.Errorf("'quince' matches %d pieces, want the record's 1", n)
	}
	var raw string
	if err := db.QueryRow("SELECT value FROM signet_meta WHERE key = ?", signetdb.OneCanvasMeta).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var counts signetdb.OneCanvasCounts
	_ = json.Unmarshal([]byte(raw), &counts)
	if (counts != signetdb.OneCanvasCounts{PucksArchived: 2, HTMLRetired: 6, RecordRetired: 1, BoardsRetired: 1, BoardsAdded: 1, CitationsCarried: 2, CitationsArchived: 1}) {
		t.Errorf("counts %+v", counts)
	}
	check, err := memory.CheckDB(path)
	if err != nil || !check.OK() {
		t.Fatalf("the migrated signet fails its check: %+v %v", check, err)
	}
}

func pucksBefore(t *testing.T) map[string]puckState {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+oldPucksSignet(t)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	return pucksIn(t, db)
}

// indexRows is the signet's search index rows other than puck pieces, by
// row ID, and how many boards are still marked for their text.
func indexRows(t *testing.T, path string) (map[int64]string, int) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query("SELECT rowid, item_id FROM search_items WHERE class <> 'puck'")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[int64]string{}
	for rows.Next() {
		var id int64
		var item string
		if err := rows.Scan(&id, &item); err != nil {
			t.Fatal(err)
		}
		out[id] = item
	}
	marked := 0
	_ = db.QueryRow("SELECT count(*) FROM board_text_dirty").Scan(&marked)
	return out, marked
}

func openRO(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// reopen opens the signet as a service does, which checks its index.
func reopen(t *testing.T, path string) {
	t.Helper()
	s, err := memory.OpenServiceDB(path, memory.Authorship{DeviceID: "device-laptop", Actor: "Owner", Harness: "test"}, memory.DBOptions{Via: signetdb.ViaCLI})
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
}

// checkCitationsCarried is the requester's acceptance for PR 2 review L1
// (#419): a chain code cited only by a block the step retires in a
// surviving canvas stays cited, and isn't a removal candidate 8 days on;
// one cited only by a puck the step archives stops counting. The counts
// say how many citations each.
func checkCitationsCarried(t *testing.T, path string) {
	t.Helper()
	ids := pucksFixtureIDs(t)
	s, err := memory.OpenServiceDB(path, memory.Authorship{DeviceID: "device-laptop", Actor: "Owner", Harness: "test"}, memory.DBOptions{Via: signetdb.ViaCLI})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	candidates, err := s.RemovalCandidates(time.Now().Add(8*24*time.Hour), 50, nil)
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, c := range candidates {
		listed[c.ChaincodeID] = true
	}
	for name, cited := range map[string]bool{"shared": true, "canvas": true, "added": true, "archived": false} {
		id := ids["chaincode:"+name]
		st, err := s.RemovalState(id)
		if err != nil || !st.Exists || st.Cited != cited || listed[id] == cited {
			t.Errorf("%s: cited %v, a candidate %v, want cited %v (%v)", name, st.Cited, listed[id], cited, err)
		}
	}
	var raw string
	if err := openRO(t, path).QueryRow("SELECT value FROM signet_meta WHERE key = ?", signetdb.OneCanvasMeta).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var counts signetdb.OneCanvasCounts
	if err := json.Unmarshal([]byte(raw), &counts); err != nil || counts.CitationsCarried != 2 || counts.CitationsArchived != 1 {
		t.Errorf("counts: %s %v", raw, err)
	}
	// The kept board's new version carries its own citation and the
	// retired block's, the shared chain code once.
	if n := count(t, openRO(t, path), `SELECT count(*) FROM citations c JOIN block_versions v ON v.version_id = c.block_version_id
		WHERE v.block_id = ? AND NOT EXISTS (SELECT 1 FROM block_versions n WHERE n.parent_id = v.version_id)`, ids["block:multi:1"]); n != 2 {
		t.Errorf("the multi canvas's board cites %d chain codes, want 2", n)
	}
}

// The first open after the one-canvas step rebuilds the boards' text, not
// the whole search index (#419 PR 3 self-review M1): every board starts
// marked, so the index check doesn't see them as missing, and the other
// rows keep their row IDs.
func TestOneCanvasMigrationByUpgrade(t *testing.T) {
	before := pucksBefore(t)
	path := oldPucksSignet(t)
	rows, _ := indexRows(t, path)
	if len(rows) == 0 {
		t.Fatal("the fixture has no index rows to compare")
	}
	st, err := memory.OpenDB(path, memory.DBOptions{})
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	checkOneCanvas(t, path, before)
	if _, marked := indexRows(t, path); marked != count(t, openRO(t, path), "SELECT count(*) FROM puck_blocks WHERE type = 'board'") || marked == 0 {
		t.Fatalf("the upgrade marked %d boards, not every one", marked)
	}
	reopen(t, path)
	after, marked := indexRows(t, path)
	if !maps.Equal(rows, after) || marked != 0 {
		t.Fatalf("the upgrade's open rebuilt the index or left %d boards marked: %d rows before, %d after", marked, len(rows), len(after))
	}
	checkCitationsCarried(t, path)
}

func TestOneCanvasMigrationByImport(t *testing.T) {
	before := pucksBefore(t)
	archive, err := os.Open(filepath.Join(pucksFixture, "signet.tar.zst"))
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	path := filepath.Join(t.TempDir(), "imported", "signet.db")
	m, err := portable.Import(context.Background(), archive, path)
	if err != nil {
		t.Fatal(err)
	}
	if m.SchemaVersion != 10 {
		t.Fatalf("the fixture's archive is schema %d, not 3.4.0's 10", m.SchemaVersion)
	}
	checkOneCanvas(t, path, before)
	rows, marked := indexRows(t, path)
	if marked == 0 {
		t.Fatal("the import left the merged boards unmarked")
	}
	reopen(t, path)
	if after, marked := indexRows(t, path); !maps.Equal(rows, after) || marked != 0 {
		t.Fatalf("the first open rebuilt the index or left %d boards marked", marked)
	}
	checkCitationsCarried(t, path)
}

// The step records counts only when it changed something: a new signet
// has none, and a second run over a migrated signet changes nothing and
// leaves the first run's counts.
func TestOneCanvasRecordsCountsOnlyForChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "signet.db")
	st, err := memory.CreateDB(path, memory.CreateDBInput{Name: "Example", DeviceID: "device-laptop", DeviceLabel: "Laptop"})
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	meta := func(path string) []string {
		t.Helper()
		db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var values []string
		rows, err := db.Query("SELECT value FROM signet_meta WHERE key = ?", signetdb.OneCanvasMeta)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				t.Fatal(err)
			}
			values = append(values, v)
		}
		return values
	}
	if got := meta(path); len(got) != 0 {
		t.Errorf("a new signet recorded one-canvas counts: %v", got)
	}

	migrated := oldPucksSignet(t)
	st, err = memory.OpenDB(migrated, memory.DBOptions{})
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	first := meta(migrated)
	db, err := sql.Open("sqlite", "file:"+migrated)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	counts, err := signetdb.OneCanvas(context.Background(), tx)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if (counts != signetdb.OneCanvasCounts{}) {
		t.Errorf("a second run changed %+v", counts)
	}
	if got := meta(migrated); len(first) != 1 || !slices.Equal(got, first) {
		t.Errorf("counts after a second run: %v, first %v", got, first)
	}
}

// After the migration, unarchiving a puck whose blocks it retired gives it
// an empty board, and a second unarchive in that bounty is refused
// (#419, acceptance 5 and the plan's PR 2 test list).
func TestUnarchiveAfterTheMigration(t *testing.T) {
	ids := pucksFixtureIDs(t)
	path := oldPucksSignet(t)
	m, err := memory.OpenServiceDB(path, memory.Authorship{DeviceID: "device-laptop", Actor: "Owner", Harness: "test"}, memory.DBOptions{Via: signetdb.ViaCLI})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	no := false
	r, err := m.SavePuckIdempotent("unarchive-shelved-a", memory.PuckWrite{PuckID: ids["puck:shelved-a"], Archived: &no})
	if err != nil {
		t.Fatal(err)
	}
	p, err := m.Puck(r.PuckID)
	if err != nil {
		t.Fatal(err)
	}
	var live []memory.Block
	for _, b := range p.Blocks {
		if !b.Removed {
			live = append(live, b)
		}
	}
	if p.Archived || len(live) != 1 || live[0].Type != "board" || live[0].BlockID == ids["block:shelved-a:0"] {
		t.Fatalf("the unarchived puck: %+v", p)
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if n := count(t, db, "SELECT count(*) FROM board_elements WHERE block_id = ?", live[0].BlockID); n != 0 {
		t.Errorf("the new board holds %d elements", n)
	}
	_, err = m.SavePuckIdempotent("unarchive-shelved-b", memory.PuckWrite{PuckID: ids["puck:shelved-b"], Archived: &no})
	var exists *memory.PuckExistsError
	if !errors.As(err, &exists) || exists.Canvas != r.PuckID {
		t.Fatalf("a second unarchive: %v", err)
	}
	if check, err := memory.CheckDB(path); err != nil || !check.OK() {
		t.Fatalf("check: %+v %v", check, err)
	}
}

// After the migration, a new takeaway's element must be on the puck's
// live board: naming a board step 11 retired is refused, even with an
// element it holds (PR 3 review L1); the live board's element, and a
// reference to the retired block without an element, are accepted.
func TestElementRefsAfterTheMigration(t *testing.T) {
	path := oldPucksSignet(t)
	ids := pucksFixtureIDs(t)
	s, err := memory.OpenServiceDB(path, memory.Authorship{DeviceID: "device-laptop", Actor: "Owner", Harness: "test"}, memory.DBOptions{Via: signetdb.ViaCLI})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	puck, live, retired := ids["puck:multi"], ids["block:multi:1"], ids["block:multi:3"]
	save := func(key string, link memory.PuckLink) error {
		_, err := s.Typed().RememberIdempotent(key, memory.Write{Kind: "fact", Scope: &memory.Scope{Kind: "project", ID: "multi"},
			Summary: "Quince spacing " + key, Body: "Synthetic.", Basis: "observation", Reason: "Synthetic", Puck: &link})
		return err
	}
	if err := save("ref-retired-element", memory.PuckLink{PuckID: puck, BlockID: retired, Element: "m2"}); !errors.Is(err, memory.ErrInvalidInput) {
		t.Errorf("an element on a retired board: %v", err)
	}
	if err := save("ref-live-element", memory.PuckLink{PuckID: puck, BlockID: live, Element: "m1"}); err != nil {
		t.Errorf("an element on the live board: %v", err)
	}
	if err := save("ref-live-default", memory.PuckLink{PuckID: puck, Element: "m1"}); err != nil {
		t.Errorf("an element with no block named: %v", err)
	}
	if err := save("ref-retired-block", memory.PuckLink{PuckID: puck, BlockID: retired}); err != nil {
		t.Errorf("a retired block without an element: %v", err)
	}
	got, err := s.Puck(puck)
	if err != nil {
		t.Fatal(err)
	}
	elements := map[string]string{}
	for _, tk := range got.Takeaways {
		elements[tk.BlockID] += tk.Element + ","
	}
	if elements[live] != "m1,m1," || elements[retired] != "," {
		t.Errorf("takeaways by block: %v", elements)
	}
}
