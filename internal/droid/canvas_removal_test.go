package droid

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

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
	// The outcome as 3.8 left it after labelling the board piece.
	store, _ := f.m.Store()
	if _, err := store.DB().Writer().Exec("UPDATE droid_jobs SET outcome = json_set(COALESCE(outcome, '{}'), '$.labels', json_array(?)) WHERE job_id = ?", board.ItemID, job.ID); err != nil {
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
	want := Reverted{Kind: "context-label", Item: board.ItemID, Note: signetdb.RemovedIn4Reason + ": its label is left as it is"}
	_, outcome := f.outcome(job.ID)
	if r, err := revertPieceLabels(f.m, job.ID, outcome); err != nil || len(r) != 1 || r[0] != want {
		t.Fatalf("revert the labels: %+v %v", r, err)
	}
	if r, err := Revert(f.owner(), job.ID); err != nil || len(r) != 1 || r[0] != want {
		t.Fatalf("revert the job: %+v %v", r, err)
	}
	if l, w := counts(); l != labels || w != writes {
		t.Errorf("the revert wrote: %d labels and %d writes, from %d and %d", l, w, labels, writes)
	}
}
