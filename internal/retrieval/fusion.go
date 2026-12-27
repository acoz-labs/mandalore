// Package retrieval ranks search results by fusing keyword and meaning
// search (docs/design/3.0/02-retrieval.md, fusion and ranking). It works on
// IDs only; callers supply each ranked list and decide what may be ranked.
package retrieval

import "sort"

// Reciprocal rank fusion: score = Σ weight / (k + rank), rank from 1. The
// constants are named and tunable, fitted on the public tuning split only
// (#296 PR 4a). Meaning search's list uses the usual k of 60. The keyword
// list uses 15, which keeps more distance between its ranks: with 60, a
// record second by keyword and first by meaning overtook a clear keyword
// winner meaning search didn't rank (a short question hinging on one
// word), losing a set to v2.5.1; every k from 10 to 15 lost none.
const (
	RRFK          = 60
	KeywordK      = 15
	KeywordWeight = 1.0
	VectorWeight  = 1.0
	// ListLimit is how many items each list contributes.
	ListLimit = 50
)

// Fuse orders the union of keyword and vector (each best first, at most
// ListLimit used) by their fused score. Ties keep keyword's order, then
// vector's, then ID order. With an empty vector list the result is keyword's
// order exactly, so a server without an embedder ranks as keyword search
// alone does.
func Fuse(keyword, vector []string) []string {
	score := map[string]float64{}
	kRank, vRank := map[string]int{}, map[string]int{}
	var ids []string
	add := func(list []string, weight float64, k int, ranks map[string]int) {
		for i, id := range list {
			if i >= ListLimit {
				break
			}
			if _, seen := ranks[id]; seen {
				continue
			}
			ranks[id] = i + 1
			if _, known := score[id]; !known {
				ids = append(ids, id)
			}
			score[id] += weight / float64(k+i+1)
		}
	}
	add(keyword, KeywordWeight, KeywordK, kRank)
	add(vector, VectorWeight, RRFK, vRank)
	rank := func(m map[string]int, id string) int {
		if r, ok := m[id]; ok {
			return r
		}
		return int(^uint(0) >> 1)
	}
	sort.SliceStable(ids, func(i, j int) bool {
		a, b := ids[i], ids[j]
		if score[a] != score[b] {
			return score[a] > score[b]
		}
		if rank(kRank, a) != rank(kRank, b) {
			return rank(kRank, a) < rank(kRank, b)
		}
		if rank(vRank, a) != rank(vRank, b) {
			return rank(vRank, a) < rank(vRank, b)
		}
		return a < b
	})
	return ids
}

// NewerFirst moves the newer of two records on one subject just ahead of
// the older wherever the older ranks above it, as 2.5 does: an old decision
// never comes without the new one or above it. newer maps a record to the
// newer record on its subject, when that newer record is in the list.
func NewerFirst(order []string, newer map[string]string) []string {
	out := append([]string{}, order...)
	for i := 0; i < len(out); i++ {
		n, ok := newer[out[i]]
		if !ok {
			continue
		}
		at := -1
		for j, id := range out {
			if id == n {
				at = j
				break
			}
		}
		if at < 0 || at < i {
			continue
		}
		out = append(out[:at], out[at+1:]...)
		out = append(out[:i], append([]string{n}, out[i:]...)...)
		i++
	}
	return out
}

// JoinAfter joins two rankings of one query (#473): typed up to and
// including last, then main, then what is left of typed, each ID once. With
// last empty, or not in typed, main comes first. Everything up to last
// keeps the place typed gives it.
func JoinAfter(typed, main []string, last string) []string {
	out := make([]string, 0, len(typed)+len(main))
	seen := map[string]bool{}
	add := func(ids []string) {
		for _, id := range ids {
			if !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	if last != "" {
		for i, id := range typed {
			if id == last {
				add(typed[:i+1])
				break
			}
		}
	}
	add(main)
	add(typed)
	return out
}
