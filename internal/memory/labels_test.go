package memory

import (
	"errors"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/searchindex"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// A puck piece's context label is in its search row and full-text index,
// survives a rebuild of the index from history, counts only while its
// block is unchanged, and is refused when it isn't one line.
func TestPuckPieceLabels(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	html := "<p>Netting over the brassicas keeps the pigeons off.</p>"
	r := savePuck(t, s, "labels-puck-00000001", PuckWrite{Scope: &orchard, Title: str("Pests"), Blocks: []BlockWrite{{Type: "html", HTML: &html}}})
	block := r.Blocks[0].BlockID
	pieces, err := s.UnlabelledPuckPieces(10, 1<<20, nil)
	if err != nil || len(pieces) != 1 || pieces[0].ItemID != block+"#0" || pieces[0].Title != "Pests" || !strings.Contains(pieces[0].Text, "pigeons") {
		t.Fatalf("unlabelled: %+v %v", pieces, err)
	}
	for _, bad := range []string{"", " ", "two\nlines", "tab\tin", strings.Repeat("é", 129), "\xff"} {
		if err := s.Batch(func(b *Batch) error { return b.LabelPuckPiece(block, 0, pieces[0].VersionID, bad) }); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("label %q: %v", bad, err)
		}
	}
	if err := s.Batch(func(b *Batch) error { return b.LabelPuckPiece(block, 1, pieces[0].VersionID, "Bird damage") }); !errors.Is(err, ErrStaleHeads) {
		t.Errorf("a piece that doesn't exist: %v", err)
	}
	if err := s.Batch(func(b *Batch) error { return b.LabelPuckPiece(block, 0, "bv-unknown", "Bird damage") }); !errors.Is(err, ErrStaleHeads) {
		t.Errorf("a version that isn't current: %v", err)
	}
	if err := s.Batch(func(b *Batch) error {
		return b.LabelPuckPiece(block, 0, pieces[0].VersionID, "Bird damage to cabbages")
	}); err != nil {
		t.Fatal(err)
	}
	indexExact(t, s)
	if hits, err := s.SearchPucks("cabbages", nil, 5); err != nil || len(hits) != 1 {
		t.Fatalf("by label: %+v %v", hits, err)
	}
	// A rebuild from history derives the same labels.
	if err := s.store.db.db.Transact(bg, func(tx *signetdb.Tx) error { return searchindex.Rebuild(bg, tx) }); err != nil {
		t.Fatal(err)
	}
	indexExact(t, s)
	if hits, _ := s.SearchPucks("cabbages", nil, 5); len(hits) != 1 {
		t.Fatal("the label was lost in a rebuild")
	}
	if n, _ := s.UnlabelledPuckPieceCount(); n != 0 {
		t.Errorf("unlabelled after labelling: %d", n)
	}
	// A new version of the block: the label no longer counts.
	changed := "<p>Netting and a scarecrow.</p>"
	savePuck(t, s, "labels-puck-00000002", PuckWrite{PuckID: r.PuckID, Blocks: []BlockWrite{{BlockID: block, BaseVersion: r.Blocks[0].VersionID, HTML: &changed}}})
	indexExact(t, s)
	if hits, _ := s.SearchPucks("cabbages", nil, 5); len(hits) != 0 {
		t.Errorf("an old label still finds the changed block: %+v", hits)
	}
	if n, _ := s.UnlabelledPuckPieceCount(); n != 1 {
		t.Errorf("unlabelled after the change: %d", n)
	}
}
