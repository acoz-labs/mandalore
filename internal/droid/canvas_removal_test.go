package droid

import (
	"compress/gzip"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// oldPieces are a findability job's inputs as 3.8 wrote them for a 3.x
// board piece (class "puck", keyed by a hash of its text), beside an html
// piece queued before 3.5 (no class).
const oldPieces = `{"items":[` +
	`{"item_id":"` + oldBlock + `#0","class":"puck","owner_id":"` + oldBlock + `","chunk":0,"version_id":"5f1c0a7e9b3d2c4f6a8e0b1d3c5f7a9e2b4d6f8a0c1e3b5d7f9a2c4e6b8d0f1a","title":"Shed","text":"The shed door sticks in wet weather."},` +
	`{"item_id":"` + oldBlock + `#1","block_id":"` + oldBlock + `","chunk":1,"version_id":"bv-01jdq5x8k2m4n6p8r0s2t4v6w9","title":"Shed","text":"Hinges on the left."}]}`

// A findability job from before 4.0 still decodes; labelling either of
// its old pieces is stale, the 3.x board piece's with the 4.0 reason, so
// the report finishes; reverting a 3.x board piece's label leaves it and
// writes nothing.
func TestPre4FindabilityPieces(t *testing.T) {
	f := newFixture(t)
	job := f.claimType(TypeFindability, "", json.RawMessage(oldPieces))
	in := pieces(job)
	board, html := in[oldBlock+"#0"], in[oldBlock+"#1"]
	if len(in) != 2 || board.Class != memory.RemovedPieceClass || board.OwnerID != oldBlock || board.Text == "" ||
		html.Class != "" || html.BlockID != oldBlock || html.Chunk != 1 || html.Text == "" {
		t.Fatalf("pieces: %+v", in)
	}
	err := f.m.Batch(func(b *memory.Batch) error { return b.LabelPiece(board, "Shed door") })
	if !errors.Is(err, memory.ErrStaleHeads) || !strings.Contains(err.Error(), signetdb.RemovedIn4Reason) {
		t.Errorf("labelling a 3.x board piece: %v", err)
	}
	if err := f.m.Batch(func(b *memory.Batch) error { return b.LabelPiece(html, "Hinges") }); !errors.Is(err, memory.ErrStaleHeads) {
		t.Errorf("labelling an html piece: %v", err)
	}
	out, err := Report(f.as(job.ID), "droid-a", job.ID, []Action{
		{Kind: KindLabel, ItemID: board.ItemID, Label: "Shed door"},
		{Kind: KindLabel, ItemID: html.ItemID, Label: "Hinges"},
	}, DefaultLimits, f.now)
	if err != nil || out.Stale != 2 || len(out.Labels) != 0 {
		t.Fatalf("report: %+v %v", out, err)
	}
	// The outcome as 3.8 left it after labelling the board piece, and as
	// 3.4 left one that labelled an html piece.
	store, _ := f.m.Store()
	if _, err := store.DB().Writer().Exec("UPDATE droid_jobs SET outcome = json_set(COALESCE(outcome, '{}'), '$.labels', json_array(?, ?)) WHERE job_id = ?", board.ItemID, html.ItemID, job.ID); err != nil {
		t.Fatal(err)
	}
	counts := func() (labels, writes int) {
		t.Helper()
		db := store.DB().Reader()
		if err := db.QueryRow("SELECT (SELECT count(*) FROM context_labels), (SELECT count(*) FROM writes)").Scan(&labels, &writes); err != nil {
			t.Fatal(err)
		}
		return
	}
	labels, writes := counts()
	note := signetdb.RemovedIn4Reason + ": its label went with it"
	want := []Reverted{{Kind: "context-label", Item: board.ItemID, Note: note}, {Kind: "context-label", Item: html.ItemID, Note: note}}
	_, outcome := f.outcome(job.ID)
	if r, err := revertPieceLabels(f.m, job.ID, outcome); err != nil || !slices.Equal(r, want) {
		t.Fatalf("revert the labels: %+v %v", r, err)
	}
	if r, err := Revert(f.owner(), job.ID); err != nil || !slices.Equal(r, want) {
		t.Fatalf("revert the job: %+v %v", r, err)
	}
	if l, w := counts(); l != labels || w != writes {
		t.Errorf("the revert wrote: %d labels and %d writes, from %d and %d", l, w, labels, writes)
	}
}

// openCanvasFixture38 copies the 3.8.0 signet (bin/canvas-removal-fixture)
// and opens it as a server would, which upgrades it through step 13.
func openCanvasFixture38(t *testing.T) (*memory.Service, string, map[string]string) {
	t.Helper()
	dir := "../signetdb/testdata/v3.8.0-pucks"
	gz, err := os.Open(filepath.Join(dir, "signet.db.gz"))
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
	rawIDs, err := os.ReadFile(filepath.Join(dir, "ids.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(rawIDs, &ids); err != nil {
		t.Fatal(err)
	}
	m, err := memory.OpenServiceDB(path, memory.Authorship{DeviceID: device, Actor: "Example", Harness: "test"}, memory.DBOptions{Via: signetdb.ViaCLI})
	if err != nil {
		t.Fatalf("opening the 3.8.0 fixture: %v", err)
	}
	t.Cleanup(func() { m.Close() })
	return m, device, ids
}

// Criterion 6 on the 3.8.0 fixture: the board findability job a droid held
// when 3.8 stopped ends failed with the 4.0 reason, the droid's report on
// it is refused as not leased with nothing written, health's failed count
// leaves it out (stage A attack, M3), and reverting the finished job that
// labelled a board piece leaves that label and says why.
func TestCanvasFixtureJobsAfterTheUpgrade(t *testing.T) {
	m, device, ids := openCanvasFixture38(t)
	store, err := m.Store()
	if err != nil {
		t.Fatal(err)
	}
	db := store.DB().Reader()
	var state, outcome string
	if err := db.QueryRow("SELECT state, outcome FROM droid_jobs WHERE job_id = ?", ids["job:leased"]).Scan(&state, &outcome); err != nil {
		t.Fatal(err)
	}
	var failed map[string]string
	if err := json.Unmarshal([]byte(outcome), &failed); err != nil || state != "failed" || failed["failed"] != signetdb.RemovedIn4Reason || len(failed) != 1 {
		t.Fatalf("the held job is %s with %s (%v)", state, outcome, err)
	}
	writes := func() (n int) {
		if err := db.QueryRow("SELECT count(*) FROM writes").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := writes()
	droidM, err := m.As(memory.Authorship{DeviceID: device, Actor: "Synthetic droid", Harness: "droid", JobID: ids["job:leased"]})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Report(droidM, "droid-fixture", ids["job:leased"], []Action{{Kind: KindLabel, ItemID: ids["piece:labelled"], Label: "Garden beds"}}, DefaultLimits, time.Now()); !errors.Is(err, ErrNotLeased) {
		t.Fatalf("a report on the ended job: %v, want ErrNotLeased", err)
	}
	if writes() != before {
		t.Fatal("a refused report wrote")
	}
	b, err := Queue(m, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if b.Failed != 0 {
		t.Errorf("health counts %d failed droid jobs after the upgrade, want 0", b.Failed)
	}
	reverted, err := Revert(m, ids["job:done"])
	if err != nil {
		t.Fatalf("reverting the finished board job: %v", err)
	}
	left := false
	for _, r := range reverted {
		if r.Item == ids["piece:labelled"] && strings.HasPrefix(r.Note, signetdb.RemovedIn4Reason) {
			left = true
		}
	}
	if !left {
		t.Errorf("the revert doesn't say the board label is left: %+v", reverted)
	}
	if writes() != before {
		t.Error("reverting the board label wrote")
	}
}
