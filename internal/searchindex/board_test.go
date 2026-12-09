package searchindex

import (
	"encoding/json"
	"reflect"
	"testing"
)

// Board text groups by frame (#419): a text by its frameId, a bound label
// by its container's, whatever its own says; a frameId naming no frame is outside; text in index
// order; frames in index order, then the outside text; an unnamed frame
// with text is "Frame", an unnamed one without is no piece.
func TestBoardPieces(t *testing.T) {
	raw := []string{
		`{"id":"f2","type":"frame","index":"a2","name":"Shed"}`,
		`{"id":"f1","type":"frame","index":"a1","name":" Beds "}`,
		`{"id":"f3","type":"frame","index":"a3"}`,
		`{"id":"f4","type":"frame","index":"a4"}`,
		`{"id":"box","type":"rectangle","index":"b0","frameId":"f1"}`,
		`{"id":"label","type":"text","index":"b1","containerId":"box","text":"wrapped","originalText":"Cedar planks"}`,
		`{"id":"t2","type":"text","index":"b0","frameId":"f1","text":"North side first"}`,
		`{"id":"t3","type":"text","index":"c0","frameId":"f4","text":"Unnamed frame text"}`,
		`{"id":"t4","type":"text","index":"c1","text":"Loose note"}`,
		`{"id":"t5","type":"text","index":"c0","frameId":"gone","text":"Orphaned frame text"}`,
		`{"id":"t6","type":"text","index":"c2","text":"   "}`,
		`{"id":"shed-box","type":"rectangle","index":"d0","frameId":"f2"}`,
		`{"id":"t7","type":"text","index":"d1","containerId":"shed-box","frameId":"f1","text":"Mower"}`,
	}
	var els []boardText
	for _, r := range raw {
		var e boardText
		if err := json.Unmarshal([]byte(r), &e); err != nil {
			t.Fatal(err)
		}
		els = append(els, e)
	}
	want := []boardPiece{
		{frame: "f1", name: "Beds", text: "North side first\nCedar planks"},
		{frame: "f2", name: "Shed", text: "Mower"},
		{frame: "f4", name: "Frame", text: "Unnamed frame text"},
		{text: "Orphaned frame text\nLoose note"},
	}
	if got := boardPieces(els); !reflect.DeepEqual(got, want) {
		t.Errorf("pieces:\n%+v\nwant\n%+v", got, want)
	}
	if got := BoardPieceKey("blk-a", "T", "x"); got == BoardPieceKey("blk-a", "T", "y") || got == BoardPieceKey("blk-b", "T", "x") || got == BoardPieceKey("blk-a", "U", "x") {
		t.Error("a piece key ignores its block, title or text")
	}
}
