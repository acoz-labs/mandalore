package memory

import (
	"bytes"
	"encoding/json"
	"sort"

	"github.com/acoz-labs/mandalore/internal/holotable/board"
)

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

func viewOf(raw string) pairView {
	var v pairView
	_ = json.Unmarshal([]byte(raw), &v)
	return v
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
	labels := map[string]bool{}
	for _, w := range writes {
		v := viewOf(w.raw)
		if v.Type == "text" && !w.deleted && v.ContainerID != "" {
			labels[w.id] = true
		}
		for _, raw := range []string{stored[w.id].json, w.raw} {
			for _, b := range viewOf(raw).BoundElements {
				labels[b.ID] = true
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
		listed, other := false, false
		for _, b := range c.BoundElements {
			if b.ID == id {
				listed = true
				continue
			}
			if b.Type != "text" {
				continue
			}
			if oraw, ok := current(b.ID); ok {
				if o := viewOf(oraw); o.Type == "text" && !o.IsDeleted && o.ContainerID == t.ContainerID {
					other = true
				}
			}
		}
		switch {
		case listed:
		case other, len(c.BoundElements) >= board.MaxListItems:
			// Another label stands, or the container's list is full.
			if err := set(id, func(m map[string]any) map[string]any { m["isDeleted"] = true; return m }); err != nil {
				return nil, nil, err
			}
		default:
			if err := set(t.ContainerID, func(m map[string]any) map[string]any {
				list, _ := m["boundElements"].([]any)
				m["boundElements"] = append(list, map[string]any{"id": id, "type": "text"})
				return m
			}); err != nil {
				return nil, nil, err
			}
		}
	}
	out := make([]string, 0, len(repaired))
	for id := range repaired {
		out = append(out, id)
	}
	sort.Strings(out)
	return writes, out, nil
}
