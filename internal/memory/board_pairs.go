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

// Two pair rules keep a board's structure in its data, judged on the
// board as a write leaves it, before anything is stored, so one write
// that deletes half a pair and adds another, in either order, keeps the
// new one.
//
// Labels (#419). A label is a text element inside a shape or on an arrow:
// its containerId names the container, and the container lists it in its
// boundElements. Excalidraw draws a label only while both agree, so a
// board write keeps every pair it touches consistent: a live label whose
// container is deleted or missing is freed (containerId null); one whose
// live container lists another live label naming it is deleted; one whose
// container lists none is added to the container's list (or, if that list
// is full, deleted). The page applies the same rule to a connect's scene
// (web/holotable/board.jsx, pairs).
//
// Arrows (#425; docs/changes/425-structured-boards/plan.md, "The arrow
// pair rule"). An arrow names what it joins in startBinding and
// endBinding, and each element it binds lists it in boundElements ({id,
// type: "arrow"}); Excalidraw moves an arrow with a dragged shape only
// while both agree. A write keeps the pairs it touches consistent: a
// binding to a bindable element that doesn't list the arrow is listed
// (or, if the list is full, dropped); one to a label moves to the label's
// container; one to a deleted, unbindable or (in an agent's write)
// missing element is dropped, as is any binding on a line; a list entry
// naming an arrow that doesn't bind the element, or anything but a live
// arrow, is removed; duplicate entries go. A page write keeps a binding,
// or a list entry, naming an element the block has never stored: the page
// holds aside elements the server refused or that are over its bounds, so
// the other half may not have arrived. The page doesn't apply the arrow
// rule on connect: stored pairs are repaired by the next write that
// touches them, never on open.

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
	StartBinding *pairBinding `json:"startBinding"`
	EndBinding   *pairBinding `json:"endBinding"`
}

type pairBinding struct {
	ElementID string `json:"elementId"`
}

// binds reports whether a live arrow's binding names id at either end.
func (v pairView) binds(id string) bool {
	return v.StartBinding != nil && v.StartBinding.ElementID == id || v.EndBinding != nil && v.EndBinding.ElementID == id
}

// bindable is what an arrow may bind, as Excalidraw 0.18.1's
// isBindableElement, within the types a board keeps.
func (v pairView) bindable() bool {
	switch v.Type {
	case "rectangle", "diamond", "ellipse", "image", "frame":
		return true
	case "text":
		return v.ContainerID == ""
	}
	return false
}

// bindingsNaming adds to into the IDs of stored elements whose compact
// JSON binds one of gone, read without decoding them.
func bindingsNaming(stored map[string]storedElement, gone map[string]bool, into map[string]bool) {
	const key = `"elementId":"`
	for id, st := range stored {
		rest := st.json
		for {
			i := strings.Index(rest, key)
			if i < 0 {
				break
			}
			rest = rest[i+len(key):]
			j := strings.IndexByte(rest, '"')
			if j < 0 {
				break
			}
			if gone[rest[:j]] {
				into[id] = true
				break
			}
			rest = rest[j:]
		}
	}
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
//
// fromPage is a page's write, which keeps a binding or list entry naming
// an element the block has never stored.
func boardPairs(stored map[string]storedElement, writes []boardWrite, fromPage bool) ([]boardWrite, []string, error) {
	index := map[string]int{}
	for i, w := range writes {
		index[w.id] = i
	}
	// view decodes each distinct JSON once per write, for both rules.
	views := map[string]pairView{}
	view := func(raw string) pairView {
		v, ok := views[raw]
		if !ok {
			v = viewOf(raw)
			views[raw] = v
		}
		return v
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
		if !repaired[id] {
			version++ // once per write, though both rules change it
		}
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
		v := view(w.raw)
		if v.Type == "text" && !w.deleted && v.ContainerID != "" {
			labels[w.id] = true
		}
		if w.deleted {
			gone[w.id] = true
		}
		for _, raw := range []string{stored[w.id].json, w.raw} {
			for _, b := range view(raw).BoundElements {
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
		t := view(raw)
		if t.Type != "text" || t.IsDeleted || t.ContainerID == "" {
			continue
		}
		craw, ok := current(t.ContainerID)
		c := view(craw)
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
				o := view(oraw)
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
	if err := arrowPairs(stored, writes, view, current, set, fromPage); err != nil {
		return nil, nil, err
	}
	out := make([]string, 0, len(repaired))
	for id := range repaired {
		out = append(out, id)
	}
	sort.Strings(out)
	return writes, out, nil
}

// binderReads counts the arrows arrowPairs' list pass reads, for its
// growth guard (TestArrowRuleGrowsLinearly).
var binderReads atomic.Int64

// arrowPairs applies the arrow rule to a write (see the comment above
// boardWrite). written is the write's elements as the label rule left
// them; current and set read and repair elements as boardPairs does.
func arrowPairs(stored map[string]storedElement, written []boardWrite, view func(string) pairView, current func(string) (string, bool),
	set func(string, func(map[string]any) map[string]any) error, fromPage bool) error {
	// The pairs to judge: every arrow or line the write stores; every arrow
	// listed, before or after, by an element it stores; the elements its
	// arrows bound before the write (so an arrow moved off one leaves its
	// list clean) and the elements it stores, whose lists are judged; and
	// the arrows binding anything it deletes, listed or not.
	arrows, targets, gone, sent := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, w := range written {
		sent[w.id] = true
		now, before := view(w.raw), pairView{}
		if st, ok := stored[w.id]; ok {
			before = view(st.json)
		}
		targets[w.id] = true
		if now.Type == "arrow" || now.Type == "line" {
			arrows[w.id] = true
			for _, b := range []*pairBinding{before.StartBinding, before.EndBinding} {
				if b != nil {
					targets[b.ElementID] = true
				}
			}
		}
		for _, v := range []pairView{before, now} {
			for _, b := range v.BoundElements {
				if b.Type == "arrow" {
					arrows[b.ID] = true
				}
			}
		}
		if w.deleted {
			gone[w.id] = true
		}
	}
	if len(gone) > 0 {
		bindingsNaming(stored, gone, arrows)
	}
	// neverStored is an ID the block has no row for, live or deleted, and
	// the write doesn't store.
	neverStored := func(id string) bool {
		_, ok := current(id)
		return !ok
	}
	for _, id := range sortedKeys(arrows) {
		raw, ok := current(id)
		if !ok {
			continue
		}
		a := view(raw)
		if a.IsDeleted || a.Type != "arrow" && a.Type != "line" {
			continue
		}
		for _, end := range []string{"startBinding", "endBinding"} {
			b := a.StartBinding
			if end == "endBinding" {
				b = a.EndBinding
			}
			if b == nil {
				continue
			}
			target, drop := b.ElementID, a.Type == "line"
			var t pairView
			if !drop {
				traw, ok := current(target)
				switch {
				case !ok && (fromPage || !sent[id]):
					// Not arrived yet: kept as the page sent it, and kept on
					// an arrow an agent write only reached through a list.
					continue
				case !ok:
					drop = true
				default:
					t = view(traw)
					if !t.IsDeleted && t.Type == "text" && t.ContainerID != "" {
						// A label: the binding moves to its container.
						target = t.ContainerID
						craw, ok := current(target)
						t = view(craw)
						drop = !ok
					}
					drop = drop || t.IsDeleted || !t.bindable() || target == id
				}
			}
			switch {
			case drop:
				if err := set(id, func(m map[string]any) map[string]any { m[end] = nil; return m }); err != nil {
					return err
				}
			case target != b.ElementID:
				if err := set(id, func(m map[string]any) map[string]any {
					if bm, ok := m[end].(map[string]any); ok {
						bm["elementId"] = target
					}
					return m
				}); err != nil {
					return err
				}
			}
			if !drop {
				targets[target] = true
			}
			if raw, ok = current(id); ok {
				a = view(raw)
			}
		}
	}
	// binders is each element's binding arrows among those judged, built
	// once in ID order, so the list pass reads only its own arrows (#426
	// code review M1: walking every judged arrow for every judged element
	// cost 6.7 s for a write of 4,000 shapes and 4,000 arrows).
	binders := map[string][]string{}
	for _, aid := range sortedKeys(arrows) {
		araw, found := current(aid)
		if !found {
			continue
		}
		av := view(araw)
		if av.Type != "arrow" || av.IsDeleted {
			continue
		}
		for _, b := range []*pairBinding{av.StartBinding, av.EndBinding} {
			if b != nil && (len(binders[b.ElementID]) == 0 || binders[b.ElementID][len(binders[b.ElementID])-1] != aid) {
				binders[b.ElementID] = append(binders[b.ElementID], aid)
			}
		}
	}
	// Each judged element's list, against the arrows as they now stand:
	// arrow entries kept only for a live arrow binding it (or, in a page
	// write, one never stored), text entries left to the label rule, and
	// duplicates of either dropped, keeping the first.
	for _, id := range sortedKeys(targets) {
		raw, ok := current(id)
		if !ok {
			continue
		}
		v := view(raw)
		if v.IsDeleted {
			continue
		}
		var keep []map[string]any
		seen := map[string]bool{}
		changed := false
		for _, e := range v.BoundElements {
			ok := !seen[e.ID]
			if ok && e.Type == "arrow" {
				if araw, found := current(e.ID); found {
					av := view(araw)
					ok = av.Type == "arrow" && !av.IsDeleted && av.binds(id)
				} else {
					ok = fromPage && neverStored(e.ID)
				}
			}
			if !ok {
				changed = true
				continue
			}
			seen[e.ID] = true
			keep = append(keep, map[string]any{"id": e.ID, "type": e.Type})
		}
		listed := map[string]bool{}
		for _, e := range keep {
			listed[e["id"].(string)] = true
		}
		// Arrows binding it that it doesn't list: only those this write's
		// arrow pass judged, read from the arrows it named.
		for _, aid := range binders[id] {
			binderReads.Add(1)
			if listed[aid] {
				continue
			}
			araw, found := current(aid)
			if !found {
				continue
			}
			av := view(araw)
			if av.Type != "arrow" || av.IsDeleted || !av.binds(id) {
				continue
			}
			if len(keep) >= BoardListItems {
				// The list is full: the binding naming it is dropped, so
				// no half-pair is stored.
				if err := set(aid, func(m map[string]any) map[string]any {
					for _, end := range []string{"startBinding", "endBinding"} {
						if bm, ok := m[end].(map[string]any); ok && bm["elementId"] == id {
							m[end] = nil
						}
					}
					return m
				}); err != nil {
					return err
				}
				continue
			}
			keep = append(keep, map[string]any{"id": aid, "type": "arrow"})
			listed[aid] = true
			changed = true
		}
		if changed {
			if keep == nil {
				keep = []map[string]any{}
			}
			if err := set(id, func(m map[string]any) map[string]any { m["boundElements"] = keep; return m }); err != nil {
				return err
			}
		}
	}
	return nil
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
