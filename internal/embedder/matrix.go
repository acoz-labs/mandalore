package embedder

import (
	"sort"
	"sync"
)

// Matrix holds one model version's current vectors in one float32 slice
// and searches them exactly, by a dot product with every row
// (docs/design/3.0/02-retrieval.md: no vector index up to about 100,000
// items). Each row remembers the hash of the text it embedded, so a caller
// can drop a hit whose item has changed since.
type Matrix struct {
	mu    sync.RWMutex
	ids   []string
	shas  []string
	data  []float32
	index map[string]int
}

// NewMatrix is an empty matrix.
func NewMatrix() *Matrix { return &Matrix{index: map[string]int{}} }

// Reset empties the matrix.
func (m *Matrix) Reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ids, m.shas, m.data, m.index = nil, nil, nil, map[string]int{}
}

// Len is the number of vectors.
func (m *Matrix) Len() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.ids)
}

// Set adds or replaces an item's vector, which must have Dimensions values.
func (m *Matrix) Set(id, sha string, v []float32) {
	if len(v) != Dimensions {
		panic("embedder: vector of the wrong length")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if i, ok := m.index[id]; ok {
		copy(m.data[i*Dimensions:], v)
		m.shas[i] = sha
		return
	}
	m.index[id] = len(m.ids)
	m.ids = append(m.ids, id)
	m.shas = append(m.shas, sha)
	m.data = append(m.data, v...)
}

// Remove drops an item's vector.
func (m *Matrix) Remove(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	i, ok := m.index[id]
	if !ok {
		return
	}
	last := len(m.ids) - 1
	if i != last {
		m.ids[i], m.shas[i] = m.ids[last], m.shas[last]
		copy(m.data[i*Dimensions:(i+1)*Dimensions], m.data[last*Dimensions:])
		m.index[m.ids[i]] = i
	}
	delete(m.index, id)
	m.ids, m.shas, m.data = m.ids[:last], m.shas[:last], m.data[:last*Dimensions]
}

// Hit is one item a vector search found.
type Hit struct {
	ItemID, ContentSHA256 string
	Score                 float32
}

// Search returns the k rows with the highest dot product with q, best
// first; ties break by item ID.
func (m *Matrix) Search(q []float32, k int) []Hit {
	m.mu.RLock()
	defer m.mu.RUnlock()
	hits := make([]Hit, len(m.ids))
	for i, id := range m.ids {
		row := m.data[i*Dimensions : (i+1)*Dimensions]
		var dot float32
		for j, x := range row {
			dot += x * q[j]
		}
		hits[i] = Hit{ItemID: id, ContentSHA256: m.shas[i], Score: dot}
	}
	sort.Slice(hits, func(a, b int) bool {
		if hits[a].Score != hits[b].Score {
			return hits[a].Score > hits[b].Score
		}
		return hits[a].ItemID < hits[b].ItemID
	})
	if len(hits) > k {
		hits = hits[:k]
	}
	return hits
}
