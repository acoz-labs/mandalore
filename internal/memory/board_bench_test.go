package memory

import (
	"errors"
	"fmt"
	"path/filepath"
	"testing"
)

// errRollBack ends a measuring transaction without writing.
var errRollBack = errors.New("roll back")

// BenchmarkElementsAtAfter100kChanges measures reading elements as they
// stood at an agent's base_seq on a board with 100,000 changes (#357):
// 100 elements changed 1,000 times each (long histories), and 10,000
// changed 10 times. bin/ci doesn't run it; the figures are in
// docs/changes/357-board-merge-follow-ups/plan.md.
//
//	go test -run '^$' -bench ElementsAtAfter100kChanges ./internal/memory
func BenchmarkElementsAtAfter100kChanges(b *testing.B) {
	for _, shape := range []struct {
		elements, changes int
		checks            []int
	}{{100, 1000, []int{1, 100}}, {10000, 10, []int{1, 100, 10000}}} {
		s, block, last, ids := boardWithHistory(b, shape.elements, shape.changes)
		for _, n := range shape.checks {
			want := make([]BoardElement, n)
			for i := range want {
				want[i] = BoardElement{ID: ids[i]}
			}
			for _, base := range []int64{1, last - 1} {
				b.Run(fmt.Sprintf("%dx%d/check-%d/base-%d", shape.elements, shape.changes, n, base), func(b *testing.B) {
					err := s.store.withLock(func() error {
						tx, err := s.store.db.writing()
						if err != nil {
							return err
						}
						for b.Loop() {
							if _, err := elementsAt(tx, block, base, want); err != nil {
								return err
							}
						}
						return errRollBack
					})
					if !errors.Is(err, errRollBack) {
						b.Fatal(err)
					}
				})
			}
		}
	}
}

// boardWithHistory makes a board of elements elements, each changed
// changes times through the real write paths (an agent's save, then the
// page's edits), and returns its block, its last seq and the element IDs.
func boardWithHistory(b *testing.B, elements, changes int) (*Service, string, int64, []string) {
	b.Helper()
	store, err := CreateDB(filepath.Join(b.TempDir(), "signet.db"), CreateDBInput{Name: "Example", DeviceID: "device-laptop", DeviceLabel: "Laptop"})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { store.Close() })
	s := &Service{store: store, author: Authorship{DeviceID: "device-laptop", Actor: "Example", Harness: "test"}}
	ids := make([]string, elements)
	first := make([]BoardElement, elements)
	for i := range ids {
		ids[i] = fmt.Sprintf("e%05d", i)
		first[i] = bel(ids[i], i, 0, 0, false)
	}
	raws, checked := agentScene(first...)
	r, err := s.Typed().SavePuckIdempotent("board-history-0001", PuckWrite{Scope: &orchard, Title: str("Board"), Blocks: []BlockWrite{{Type: "board", Elements: raws, Board: checked}}})
	if err != nil {
		b.Fatal(err)
	}
	puck, block := r.PuckID, r.Blocks[0].BlockID
	for round := 2; round <= changes; round++ {
		batch := make([]BoardElement, elements)
		for i, id := range ids {
			batch[i] = bel(id, i+round, int64(round), 1, false)
		}
		if _, err := s.ApplyBoardEdits(puck, block, batch, nil); err != nil {
			b.Fatal(err)
		}
	}
	p, err := s.Puck(puck)
	if err != nil {
		b.Fatal(err)
	}
	return s, block, p.Seq, ids
}
