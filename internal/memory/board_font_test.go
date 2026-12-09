package memory

import (
	"encoding/json"
	"testing"
)

// plant writes a stored element as an earlier release left it, outside
// the merge (as 3.5 stored an agent's text without a font).
func plant(t *testing.T, s *Service, block string, seq int64, e BoardElement) {
	t.Helper()
	err := s.store.withLock(func() error {
		tx, err := s.store.db.writing()
		if err != nil {
			return err
		}
		if err := s.store.db.record(tx, s.author, s.writeTime()); err != nil {
			return err
		}
		return putElement(tx, block, seq, e.ID, e.Version, e.Nonce, e.IsDeleted, e.JSON)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// sentAs is an element as the checker passes an agent's copy of a stored
// one to the merge: with the default font filled in when it had none
// (filled), or with an explicit font.
func sentAs(t *testing.T, stored BoardElement, font int, filled bool) BoardElement {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(stored.JSON), &m); err != nil {
		t.Fatal(err)
	}
	delete(m, "version")
	delete(m, "versionNonce")
	delete(m, "updated")
	m["fontFamily"] = font
	raw, _ := json.Marshal(m)
	return BoardElement{ID: stored.ID, JSON: string(raw), FontFilled: filled}
}

func fontOf(t *testing.T, e BoardElement) any {
	t.Helper()
	var m map[string]any
	_ = json.Unmarshal([]byte(e.JSON), &m)
	return m["fontFamily"]
}

// A text 3.5 stored without a font (#425 plan review M2, M6): sent back
// without a font it's no change and no conflict, so it keeps its version
// until it really changes; sent with an explicit fontFamily 5 it is a
// change, applied and stored.
func TestOldTextWithoutAFont(t *testing.T) {
	s := sqliteService(t)
	nameBounty(t, s, orchard)
	puck, block := newPairBoard(t, s, "font-create-01", el("r", "rectangle", 0, 0, false, map[string]any{"index": "a0"}))
	plant(t, s, block, 1, el("old", "text", 1, 7, false, map[string]any{"text": "serif", "index": "a1"}))
	stored := boardState(t, s, block)["old"]
	if fontOf(t, stored) != nil {
		t.Fatalf("the planted text has a font: %s", stored.JSON)
	}

	// Unchanged, without a font: nothing applied, the version kept.
	r := agentPartial(t, s, "font-resend-01", puck, block, sentAs(t, stored, BoardDefaultFont, true))
	if *r.Blocks[0].ElementsApplied != 0 || len(r.Blocks[0].Conflicts) != 0 {
		t.Fatalf("an unchanged re-send: applied %d, conflicts %v", *r.Blocks[0].ElementsApplied, r.Blocks[0].Conflicts)
	}
	if got := boardState(t, s, block)["old"]; got.Version != stored.Version {
		t.Fatalf("an unchanged re-send wrote version %d", got.Version)
	}

	// Read at base, changed by the page since, sent back as read: no
	// conflict the agent didn't cause.
	base := boardSeq(t, s, puck)
	var m map[string]any
	_ = json.Unmarshal([]byte(stored.JSON), &m)
	m["x"] = 40
	moved, _ := json.Marshal(m)
	if _, err := s.ApplyBoardEdits(puck, block, []BoardElement{{ID: "old", Version: stored.Version + 1, Nonce: 3, JSON: string(moved)}}, nil); err != nil {
		t.Fatal(err)
	}
	raws, checked := agentScene(sentAs(t, stored, BoardDefaultFont, true))
	rc, err := s.Typed().SavePuckIdempotent("font-asread-01", PuckWrite{PuckID: puck, Blocks: []BlockWrite{{BlockID: block, BaseSeq: &base, Partial: true, Elements: raws, Board: checked}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rc.Blocks[0].Conflicts) != 0 {
		t.Fatalf("sent back as read: conflicts %v", rc.Blocks[0].Conflicts)
	}

	// An explicit 5 fixes the font.
	now := boardState(t, s, block)["old"]
	r = agentPartial(t, s, "font-explicit-01", puck, block, sentAs(t, now, BoardDefaultFont, false))
	got := boardState(t, s, block)["old"]
	if *r.Blocks[0].ElementsApplied != 1 || got.Version != now.Version+1 || fontOf(t, got) != float64(BoardDefaultFont) {
		t.Fatalf("an explicit font: applied %d, version %d -> %d, font %v", *r.Blocks[0].ElementsApplied, now.Version, got.Version, fontOf(t, got))
	}
}
