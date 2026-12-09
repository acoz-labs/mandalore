package memory

import (
	"bytes"
	"encoding/json"
	"sort"
	"strings"
	"sync/atomic"
)

// BoardListItems is the board checker's bound on a container's
// boundElements (holotable/board.MaxListItems). memory doesn't import
// the checker; a test in holotable/board keeps the two equal.
const BoardListItems = 256

// A label is a text element inside a shape or on an arrow: its
// containerId names the container, and the container lists it in its
// boundElements. Excalidraw draws a label only while both agree, so a
// board write keeps every pair it touches consistent (#419): a live label
// whose container is deleted or missing is freed (containerId null); one
// whose live container lists another live label naming it is deleted; one
// whose container lists none is added to the container's list (or, if
// that list is full, deleted). The rule
// is judged on the board as the write leaves it, before anything is
// stored, so one write that deletes a label and adds another, in either
// order, keeps the new one. The page applies the same rule to a connect's
// scene (web/holotable/board.jsx, pairs).

// boardWrite is one element a write stores: its version, nonce and JSON.
type boardWrite struct {
	id             string
	version, nonce int64
	deleted        bool
	raw            string
}

// pairView is what the rule reads of an element.
type pairView struct {
	Type          string `json:"type"`
	IsDeleted     bool   `json:"isDeleted"`
	ContainerID   string `json:"containerId"`
	BoundElements []struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	} `json:"boundElements"`
}

// pairViews counts viewOf's decodes, for the guard that a write's rule
// doesn't decode the whole board (TestBoardPairsDecodeOnlyWhatTheyJudge).
var pairViews atomic.Int64

func viewOf(raw string) pairView {
	pairViews.Add(1)
	var v pairView
	_ = json.Unmarshal([]byte(raw), &v)
	return v
}

// containerIn is the containerId a stored element's compact JSON names,
// read without decoding it.
func containerIn(raw string) (string, bool) {
	const key = `"containerId":"`
	i := strings.Index(raw, key)
	if i < 0 {
		return "", false
	}
	rest := raw[i+len(key):]
	j := strings.IndexByte(rest, '"')
	if j < 0 {
		return "", false
	}
	return rest[:j], true
}

// boardPairs applies the pair rule to a write's elements over the stored
// board. It returns the writes to store, with any repair folded in, and
// the IDs it repaired. A repaired element is stored one version past both
// the stored and the sent copy, with a new nonce, so every page adopts it.
func boardPairs(stored map[string]storedElement, writes []boardWrite) ([]boardWrite, []string, error) {
	index := map[string]int{}
	for i, w := range writes {
		index[w.id] = i
	}
	current := func(id string) (string, bool) {
		if i, ok := index[id]; ok {
			return writes[i].raw, true
		}
		st, ok := stored[id]
		return st.json, ok
	}
	repaired := map[string]bool{}
	// set stores a repaired form of an element, written once per write.
	set := func(id string, change func(map[string]any) map[string]any) error {
		raw, _ := current(id)
		var m map[string]any
		dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
		dec.UseNumber()
		if err := dec.Decode(&m); err != nil {
			return err
		}
		m = change(m)
		version := stored[id].version
		if i, ok := index[id]; ok {
			version = max(version, writes[i].version)
		}
		version++
		if version > maxVersion {
			return limitExceeded("element %s is at its last version", id)
		}
		deleted, _ := m["isDeleted"].(bool)
		body, err := json.Marshal(m)
		if err != nil {
			return err
		}
		n := nonce()
		out, err := withVersion(string(body), version, n, deleted)
		if err != nil {
			return err
		}
		w := boardWrite{id: id, version: version, nonce: n, deleted: deleted, raw: out}
		if i, ok := index[id]; ok {
			writes[i] = w
		} else {
			index[id] = len(writes)
			writes = append(writes, w)
		}
		repaired[id] = true
		return nil
	}
	// The labels to judge: every live label the write stores, and every
	// label a container the write stores lists, before or after it.
	// A write that deletes a container also judges the labels naming it,
	// listed or not (a 3.4 orphan isn't listed).
	labels, gone := map[string]bool{}, map[string]bool{}
	for _, w := range writes {
		v := viewOf(w.raw)
		if v.Type == "text" && !w.deleted && v.ContainerID != "" {
			labels[w.id] = true
		}
		if w.deleted {
			gone[w.id] = true
		}
		for _, raw := range []string{stored[w.id].json, w.raw} {
			for _, b := range viewOf(raw).BoundElements {
				labels[b.ID] = true
			}
		}
	}
	if len(gone) > 0 {
		// Found by the stored JSON's containerId bytes (the checker writes
		// compact JSON, and IDs need no escaping), so a delete decodes only
		// the labels naming what it deletes, not the whole board.
		for id, st := range stored {
			if c, ok := containerIn(st.json); ok && gone[c] {
				labels[id] = true
			}
		}
	}
	ids := make([]string, 0, len(labels))
	for id := range labels {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		raw, ok := current(id)
		if !ok {
			continue
		}
		t := viewOf(raw)
		if t.Type != "text" || t.IsDeleted || t.ContainerID == "" {
			continue
		}
		craw, ok := current(t.ContainerID)
		c := viewOf(craw)
		if !ok || c.IsDeleted {
			if err := set(id, func(m map[string]any) map[string]any { m["containerId"] = nil; return m }); err != nil {
				return nil, nil, err
			}
			continue
		}
		// The container's list without stale text entries (labels deleted,
		// gone, or naming another container): Excalidraw takes the first
		// text entry as the label, so a stale one ahead of a live label
		// hides it.
		var keep []map[string]any
		listed, other, stale := false, false, false
		for _, b := range c.BoundElements {
			if b.Type == "text" {
				oraw, ok := current(b.ID)
				o := viewOf(oraw)
				if !ok || o.Type != "text" || o.IsDeleted || o.ContainerID != t.ContainerID {
					stale = true
					continue
				}
				if b.ID == id {
					listed = true
				} else {
					other = true
				}
			}
			keep = append(keep, map[string]any{"id": b.ID, "type": b.Type})
		}
		relist := func(add bool) error {
			return set(t.ContainerID, func(m map[string]any) map[string]any {
				list := keep
				if add {
					list = append(list, map[string]any{"id": id, "type": "text"})
				}
				if list == nil {
					list = []map[string]any{}
				}
				m["boundElements"] = list
				return m
			})
		}
		var err error
		switch {
		case listed && stale:
			err = relist(false)
		case listed:
		case other || len(keep) >= BoardListItems:
			// Another label stands, or the container's list is full.
			if err = set(id, func(m map[string]any) map[string]any { m["isDeleted"] = true; return m }); err == nil && stale {
				err = relist(false)
			}
		default:
			err = relist(true)
		}
		if err != nil {
			return nil, nil, err
		}
	}
	out := make([]string, 0, len(repaired))
	for id := range repaired {
		out = append(out, id)
	}
	sort.Strings(out)
	return writes, out, nil
}
