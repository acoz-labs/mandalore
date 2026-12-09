package board_test

import (
	"testing"

	"github.com/acoz-labs/mandalore/internal/holotable/board"
	"github.com/acoz-labs/mandalore/internal/memory"
)

// The label rule (memory) deletes a label rather than list it past the
// checker's bound, so the two bounds must agree (#419).
func TestLabelRuleListBound(t *testing.T) {
	if memory.BoardListItems != board.MaxListItems {
		t.Fatalf("memory.BoardListItems %d, board.MaxListItems %d", memory.BoardListItems, board.MaxListItems)
	}
}
