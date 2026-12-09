package memory

import (
	"bytes"
	"encoding/json"
	"strings"
)

// An agent's element keeps a fractional index (#419). Excalidraw orders a
// board by each element's index and gives an element without a valid one
// a new index at a new version, which every open page then sends: two
// pages chose different indexes for one agent's shape and sent it back and
// forth, and a page holding such a copy above an agent's later delete
// brought the shape back. So the server keeps the stored index when an
// agent leaves it out, and gives a new element one above the board's
// highest, in the order the agent sent them. A valid index the agent
// sends stands; one that isn't a fractional-indexing key is replaced as
// if left out, and never counts as the board's highest, or one bad key
// would stop every later assignment.

// indexDigits are the fractional-indexing digits Excalidraw uses.
const indexDigits = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

// validIndex reports whether key is a fractional-indexing key: a head
// announcing its integer part's length, that many digits, and a fraction
// that doesn't end in 0.
func validIndex(key string) bool {
	if key == "" {
		return false
	}
	n := integerLength(key[0])
	if n == 0 || len(key) < n || strings.HasSuffix(key[n:], "0") {
		return false
	}
	for i := 1; i < len(key); i++ {
		if strings.IndexByte(indexDigits, key[i]) < 0 {
			return false
		}
	}
	return true
}

// indexOf is an element's index, read from its compact JSON without
// decoding it: the checker writes compact JSON with keys in order, a
// string's quotes inside a value are escaped, and the only other "index"
// key (a fixed segment's) holds a number.
func indexOf(raw string) string {
	const key = `"index":"`
	i := strings.Index(raw, key)
	if i < 0 {
		return ""
	}
	rest := raw[i+len(key):]
	j := strings.IndexByte(rest, '"')
	if j < 0 {
		return ""
	}
	return rest[:j]
}

func withIndex(raw, index string) (string, error) {
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return "", err
	}
	m["index"] = index
	out, err := json.Marshal(m)
	return string(out), err
}

func withoutIndex(raw string) (string, error) {
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return "", err
	}
	delete(m, "index")
	out, err := json.Marshal(m)
	return string(out), err
}

// integerLength is the length of the integer part a key's head announces,
// or 0 for a head that isn't one.
func integerLength(head byte) int {
	switch {
	case head >= 'a' && head <= 'z':
		return int(head-'a') + 2
	case head >= 'A' && head <= 'Z':
		return int('Z'-head) + 2
	}
	return 0
}

// indexAfter is a key above key, as fractional-indexing's
// generateKeyBetween(key, null) makes it: the key's integer part plus
// one. It returns "" for a key it can't read or can't go above.
func indexAfter(key string) string {
	if key == "" {
		return "a0"
	}
	n := integerLength(key[0])
	if n == 0 || len(key) < n {
		return ""
	}
	head, digits := key[0], []byte(key[1:n])
	for i := len(digits) - 1; i >= 0; i-- {
		d := strings.IndexByte(indexDigits, digits[i])
		if d < 0 {
			return ""
		}
		if d+1 < len(indexDigits) {
			digits[i] = indexDigits[d+1]
			return string(head) + string(digits)
		}
		digits[i] = '0'
	}
	// Every digit carried: the next head up.
	switch {
	case head == 'Z':
		return "a0"
	case head == 'z':
		return ""
	case head >= 'a':
		return string(head+1) + string(digits) + "0"
	default:
		return string(head+1) + string(digits[1:])
	}
}

// agentIndexes gives each element an agent sent without a usable index
// the stored one, or, for a new element, an index above the board's
// highest. An index is usable when it is a valid key no other element
// holds: a duplicate, stored or sent in the same write, made every open
// page re-index one of the pair, the owner's own element included (#419
// code review L1). It returns the IDs whose index it set.
func agentIndexes(stored map[string]storedElement, want []BoardElement) (map[string]bool, error) {
	sent := map[string]bool{}
	for _, e := range want {
		sent[e.ID] = true
	}
	top := ""
	used := map[string]bool{} // indexes held by elements the agent didn't send
	for id, st := range stored {
		i := indexOf(st.json)
		if !validIndex(i) {
			continue
		}
		if i > top {
			top = i
		}
		if !sent[id] {
			used[i] = true
		}
	}
	for _, e := range want {
		if i := indexOf(e.JSON); validIndex(i) && i > top {
			top = i
		}
	}
	usable := func(i string) bool { return validIndex(i) && !used[i] }
	set := map[string]bool{}
	for k := range want {
		e := &want[k]
		if i := indexOf(e.JSON); usable(i) {
			used[i] = true
			continue
		}
		index := ""
		if st, ok := stored[e.ID]; ok && usable(indexOf(st.json)) {
			index = indexOf(st.json)
		}
		if index == "" && !e.IsDeleted {
			if index = indexAfter(top); index == "" {
				continue // past the last key: the page gives it one
			}
			top = index
		}
		if index == "" {
			continue
		}
		used[index] = true
		raw, err := withIndex(e.JSON, index)
		if err != nil {
			return nil, err
		}
		e.JSON = raw
		set[e.ID] = true
	}
	return set, nil
}
