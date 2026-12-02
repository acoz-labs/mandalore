package retrieval

import (
	"reflect"
	"testing"
)

func TestFuseWithoutVectorsKeepsKeywordOrder(t *testing.T) {
	k := []string{"c", "a", "b"}
	if got := Fuse(k, nil); !reflect.DeepEqual(got, k) {
		t.Errorf("got %v", got)
	}
}

func TestFuseRanksByReciprocalRank(t *testing.T) {
	// "b" is second in both lists: 2/(62) beats "a"'s 1/61 and "c"'s 1/61.
	got := Fuse([]string{"a", "b"}, []string{"c", "b"})
	if !reflect.DeepEqual(got, []string{"b", "a", "c"}) {
		t.Errorf("got %v", got)
	}
	// A vector-only item enters after equal-scored keyword items.
	if got := Fuse([]string{"a"}, []string{"z"}); !reflect.DeepEqual(got, []string{"a", "z"}) {
		t.Errorf("tie: %v", got)
	}
	// Only ListLimit of each list count.
	long := make([]string, ListLimit+5)
	for i := range long {
		long[i] = string(rune('A' + i))
	}
	if got := Fuse(long, nil); len(got) != ListLimit {
		t.Errorf("%d fused from a longer list", len(got))
	}
}

func TestNewerFirst(t *testing.T) {
	got := NewerFirst([]string{"old", "x", "new"}, map[string]string{"old": "new"})
	if !reflect.DeepEqual(got, []string{"new", "old", "x"}) {
		t.Errorf("got %v", got)
	}
	if got := NewerFirst([]string{"new", "old"}, map[string]string{"old": "new"}); !reflect.DeepEqual(got, []string{"new", "old"}) {
		t.Errorf("already first: %v", got)
	}
	if got := NewerFirst([]string{"old", "x"}, map[string]string{"old": "new"}); !reflect.DeepEqual(got, []string{"old", "x"}) {
		t.Errorf("newer absent: %v", got)
	}
}
