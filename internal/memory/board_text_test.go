package memory

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/searchindex"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// tel is a text element.
func tel(id, text string, frame any) BoardElement {
	raw, _ := json.Marshal(map[string]any{"id": id, "type": "text", "x": 0, "y": 0, "text": text, "originalText": text, "frameId": frame, "version": 1, "versionNonce": 1, "isDeleted": false})
	return BoardElement{ID: id, Version: 1, Nonce: 1, JSON: string(raw)}
}

// frel is a frame.
func frel(id, name string) BoardElement {
	raw, _ := json.Marshal(map[string]any{"id": id, "type": "frame", "x": 0, "y": 0, "width": 100, "height": 100, "name": name, "version": 1, "versionNonce": 1, "isDeleted": false})
	return BoardElement{ID: id, Version: 1, Nonce: 1, JSON: string(raw)}
}

func puckHits(t *testing.T, s *Service, query string) []PuckHit {
	t.Helper()
	hits, err := s.SearchPucks(query, nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	return hits
}

// A board's text is searchable once its edits settle (#419): a change
// marks the board and upkeep rebuilds its pieces BoardTextSettle later;
// meanwhile the index check leaves the board out. A retitle or an archive
// change rebuilds at once. A label follows the text it was written for.
func TestBoardTextSettlesIntoSearch(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	raws, checked := agentScene(frel("beds", "Raised beds"), tel("t1", "Cedar planks along the north side", "beds"), tel("t2", "Quince by the gate", nil))
	p := savePuck(t, s, "text-puck-0001", PuckWrite{Scope: &orchard, Title: str("Garden plan"), Blocks: []BlockWrite{{Type: "board", Elements: raws, Board: checked}}})
	block := p.Blocks[0].BlockID
	if len(puckHits(t, s, "cedar")) != 0 {
		t.Fatal("a board's text was searchable before its edits settled")
	}
	indexExact(t, s)
	if err := s.FlushBoardText(time.Now()); err != nil || len(puckHits(t, s, "cedar")) != 0 {
		t.Fatalf("rebuilt before it settled: %v", err)
	}
	if err := s.FlushBoardText(time.Now().Add(searchindex.BoardTextSettle + time.Second)); err != nil {
		t.Fatal(err)
	}
	hits := puckHits(t, s, "cedar")
	if len(hits) != 1 || hits[0].BlockID != block || hits[0].Title != "Garden plan › Raised beds" {
		t.Fatalf("the frame's piece: %+v", hits)
	}
	if hits := puckHits(t, s, "quince"); len(hits) != 1 || hits[0].Title != "Garden plan" {
		t.Fatalf("the outside piece: %+v", hits)
	}
	indexExact(t, s)

	// A label for the frame's piece; then the text changes and the label
	// stops counting, and a label for the old text is stale.
	pieces, err := s.UnlabelledPieces(10, 1<<20, nil)
	if err != nil || len(pieces) != 2 || pieces[0].Class != "puck" || pieces[0].OwnerID != block {
		t.Fatalf("pieces: %+v %v", pieces, err)
	}
	frame := pieces[0]
	if err := s.Batch(func(b *Batch) error { return b.LabelPiece(frame, "Timber for the beds") }); err != nil {
		t.Fatal(err)
	}
	if hits := puckHits(t, s, "timber"); len(hits) != 1 {
		t.Fatalf("search by label: %+v", hits)
	}
	seq := p.Seq
	raws, checked = agentScene(tel("t1", "Larch planks along the north side", "beds"))
	savePuck(t, s, "text-puck-0002", PuckWrite{PuckID: p.PuckID, Blocks: []BlockWrite{{BlockID: block, BaseSeq: &seq, Elements: raws, Board: checked, Partial: true}}})
	indexExact(t, s)
	if err := s.Batch(func(b *Batch) error { return b.LabelPiece(frame, "Again") }); !errors.Is(err, ErrStaleHeads) {
		t.Fatalf("a label for changed text: %v", err)
	}
	if err := s.FlushAllBoardText(); err != nil {
		t.Fatal(err)
	}
	if len(puckHits(t, s, "cedar")) != 0 || len(puckHits(t, s, "timber")) != 0 || len(puckHits(t, s, "larch")) != 1 {
		t.Fatal("the rebuilt piece kept the old text or its label")
	}
	// Retitled: rebuilt at once, with no flush.
	savePuck(t, s, "text-puck-0003", PuckWrite{PuckID: p.PuckID, Title: str("Allotment plan")})
	if hits := puckHits(t, s, "quince"); len(hits) != 1 || hits[0].Title != "Allotment plan" {
		t.Fatalf("after a retitle: %+v", hits)
	}
	// Archived: gone at once; unarchived: back.
	yes, no := true, false
	savePuck(t, s, "text-puck-0004", PuckWrite{PuckID: p.PuckID, Archived: &yes})
	if len(puckHits(t, s, "quince")) != 0 {
		t.Fatal("an archived puck's text is searchable")
	}
	savePuck(t, s, "text-puck-0005", PuckWrite{PuckID: p.PuckID, Archived: &no})
	if len(puckHits(t, s, "quince")) != 1 {
		t.Fatal("an unarchived puck's text isn't searchable")
	}
	indexExact(t, s)
}

// A board marked when its server stopped is rebuilt when the signet is
// next opened, so its text doesn't wait for upkeep and the open's index
// check doesn't rebuild the whole index.
func TestOpenRebuildsMarkedBoards(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	raws, checked := agentScene(tel("t1", "Medlar in the corner", nil))
	savePuck(t, s, "text-open-0001", PuckWrite{Scope: &orchard, Title: str("Corner"), Blocks: []BlockWrite{{Type: "board", Elements: raws, Board: checked}}})
	path := s.Root()
	s.Close()
	again, err := OpenServiceDB(path, s.author, DBOptions{Via: signetdb.ViaCLI})
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	var marked int
	if err := again.store.db.db.Reader().QueryRow("SELECT count(*) FROM board_text_dirty").Scan(&marked); err != nil || marked != 0 {
		t.Fatalf("%d boards still marked: %v", marked, err)
	}
	if len(puckHits(t, again, "medlar")) != 1 {
		t.Fatal("the marked board's text isn't searchable after the open")
	}
}

// The record preview's states (#419): a record saved signet-wide is
// shown with the unplaced note; a content conflict with every head and
// the conflict note; a move conflict with its note.
func TestRecordViewNotes(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	loose := remember(t, s, Write{Kind: "fact", Summary: "Loose", Body: "Signet-wide.", Basis: "observation", Reason: "r"})
	placed := remember(t, s, Write{Kind: "fact", Summary: "Placed", Body: "In the orchard.", Basis: "observation", Reason: "r", Scope: &orchard})
	view := func(id string) RecordView {
		t.Helper()
		v, err := s.RecordView(id)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	if v := view(loose.RecordID); v.State != "visible" || len(v.Notes) != 1 || v.Notes[0] != NoteUnplaced {
		t.Fatalf("signet-wide: %+v", v)
	}
	if v := view(placed.RecordID); v.State != "visible" || len(v.Notes) != 0 || v.Scope == nil || *v.Scope != orchard || len(v.Heads) != 1 || v.Heads[0].Citations.Citations == nil {
		t.Fatalf("placed: %+v", v)
	}
	// Planted flags, as the link tests plant them.
	if _, err := s.store.db.db.Writer().Exec("UPDATE record_state SET content_conflict = 1, move_conflict = 1 WHERE record_id = ?", placed.RecordID); err != nil {
		t.Fatal(err)
	}
	if v := view(placed.RecordID); v.State != "conflict" || len(v.Notes) != 2 || v.Notes[0] != NoteConflict || v.Notes[1] != NoteMove {
		t.Fatalf("conflicted: %+v", v)
	}
	if v := view("rec-01jdq5x8k2m4n6p8r0s2t4v6w8"); v.State != "missing" || len(v.Heads) != 0 {
		t.Fatalf("missing: %+v", v)
	}
}
