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

// The merge reads a stored text without a font as the checker's default,
// so the two must agree (#425).
func TestDefaultFontAgrees(t *testing.T) {
	if memory.BoardDefaultFont != board.DefaultFontFamily {
		t.Fatalf("memory.BoardDefaultFont %d, board.DefaultFontFamily %d", memory.BoardDefaultFont, board.DefaultFontFamily)
	}
}
