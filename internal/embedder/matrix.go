package embedder

import (
	"slices"
	"sort"
	"sync"
)

// Matrix holds one model version's current vectors in one float32 slice
// and searches them exactly, by a dot product with every row
// (docs/design/3.0/02-retrieval.md: no vector index up to about 100,000
// items). Each row remembers the hash of the text it embedded, so a caller
// can drop a hit whose item has changed since.
type Matrix struct {
	dims   int
	mu     sync.RWMutex
	ids    []string
	shas   []string
	scopes []string
	data   []float32
	index  map[string]int
	// log, while a reload runs (BeginReload), holds every Set and Remove
	// since, for Replace to apply to the reloaded matrix.
	log []matrixOp
}

// matrixOp is one logged Set (v not nil) or Remove.
type matrixOp struct {
	id, sha, scope string
	v              []float32
}

// NewMatrix is an empty matrix of vectors with dims values each.
func NewMatrix(dims int) *Matrix { return &Matrix{dims: dims, index: map[string]int{}} }

// Dimensions is the length of the matrix's vectors.
func (m *Matrix) Dimensions() int { return m.dims }

// Reset empties the matrix.
func (m *Matrix) Reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ids, m.shas, m.scopes, m.data, m.index = nil, nil, nil, nil, map[string]int{}
}

// Len is the number of vectors.
func (m *Matrix) Len() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.ids)
}

// Set adds or replaces an item's vector, which must have the matrix's dimensions,
// with the scope it sits in ("" for none), so a search can keep to scopes.
func (m *Matrix) Set(id, sha, scope string, v []float32) {
	if len(v) != m.dims {
		panic("embedder: vector of the wrong length")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.log != nil {
		m.log = append(m.log, matrixOp{id, sha, scope, slices.Clone(v)})
	}
	m.set(id, sha, scope, v)
}

func (m *Matrix) set(id, sha, scope string, v []float32) {
	if i, ok := m.index[id]; ok {
		copy(m.data[i*m.dims:], v)
		m.shas[i], m.scopes[i] = sha, scope
		return
	}
	m.index[id] = len(m.ids)
	m.ids = append(m.ids, id)
	m.shas = append(m.shas, sha)
	m.scopes = append(m.scopes, scope)
	m.data = append(m.data, v...)
}

// Remove drops an item's vector.
func (m *Matrix) Remove(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.log != nil {
		m.log = append(m.log, matrixOp{id: id})
	}
	m.remove(id)
}

func (m *Matrix) remove(id string) {
	i, ok := m.index[id]
	if !ok {
		return
	}
	last := len(m.ids) - 1
	if i != last {
		m.ids[i], m.shas[i], m.scopes[i] = m.ids[last], m.shas[last], m.scopes[last]
		copy(m.data[i*m.dims:(i+1)*m.dims], m.data[last*m.dims:])
		m.index[m.ids[i]] = i
	}
	delete(m.index, id)
	m.ids, m.shas, m.scopes, m.data = m.ids[:last], m.shas[:last], m.scopes[:last], m.data[:last*m.dims]
}

// Hit is one item a vector search found.
type Hit struct {
	ItemID, ContentSHA256 string
	Score                 float32
}

// Search returns the k rows with the highest dot product with q among
// those whose scope allow accepts (every row when allow is nil), best
// first; ties break by item ID. Filtering before ranking means a small
// scope in a large signet still gets its own nearest pieces.
func (m *Matrix) Search(q []float32, k int, allow func(scope string) bool) []Hit {
	m.mu.RLock()
	defer m.mu.RUnlock()
	hits := make([]Hit, 0, len(m.ids))
	for i, id := range m.ids {
		if allow != nil && !allow(m.scopes[i]) {
			continue
		}
		row := m.data[i*m.dims : (i+1)*m.dims]
		var dot float32
		for j, x := range row {
			dot += x * q[j]
		}
		hits = append(hits, Hit{ItemID: id, ContentSHA256: m.shas[i], Score: dot})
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

// Score is the dot product of q with item id's vector, and the hash of the
// text that vector was made from; ok is false when the matrix has no
// vector for id.
func (m *Matrix) Score(q []float32, id string) (score float32, sha string, ok bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	i, ok := m.index[id]
	if !ok || len(q) != m.dims {
		return 0, "", false
	}
	for j, x := range m.data[i*m.dims : (i+1)*m.dims] {
		score += x * q[j]
	}
	return score, m.shas[i], true
}

// BeginReload starts logging Sets and Removes, so a matrix loaded afresh
// meanwhile can take this one's place with Replace and lose none of them.
func (m *Matrix) BeginReload() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.log = []matrixOp{}
}

// Replace takes fresh's vectors, then applies every Set and Remove made on
// m since BeginReload, all at once: a search sees the old vectors or the
// new, never a half-loaded matrix. fresh must not be used after.
func (m *Matrix) Replace(fresh *Matrix) {
	fresh.mu.Lock()
	ids, shas, scopes, data, index := fresh.ids, fresh.shas, fresh.scopes, fresh.data, fresh.index
	fresh.mu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ids, m.shas, m.scopes, m.data, m.index = ids, shas, scopes, data, index
	for _, op := range m.log {
		if op.v != nil {
			m.set(op.id, op.sha, op.scope, op.v)
		} else {
			m.remove(op.id)
		}
	}
	m.log = nil
}

// EndReload stops logging without a swap: the reload failed and m stays
// as it is.
func (m *Matrix) EndReload() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.log = nil
}
