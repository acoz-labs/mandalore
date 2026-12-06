package memory

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"time"
)

// PrimeLabel is a scope label in a prime. Description is left out, never
// clipped, when it doesn't fit the budget.
type PrimeLabel struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// PrimeItem is a compact current head: no body. Fetch bodies with recall in
// the scope or with history.
type PrimeItem struct {
	ID         string `json:"id"`
	RecordID   string `json:"record_id"`
	Kind       string `json:"kind"`
	Summary    string `json:"summary"`
	RecordedAt string `json:"recorded_at"`
	Basis      string `json:"basis"`
	Confidence string `json:"confidence"`
	// Links is the record's count of shown links, both ways, capped at
	// MaxLinkCount; omitted at 0 (#393).
	Links int `json:"links,omitempty"`
}

// PrimeLinked is a record outside the bounty that links reach from it
// (#393), with the link lines that reached it, as memory_compile writes
// them ("← because rec-…"). Nothing picks a side of a conflict (#393 code
// review M1, L2): a content conflict lists its head IDs instead of one
// revision ID and summary, and its kind only when every head has it; a
// move conflict gives the contested scopes instead of a scope. Either
// sets conflict. recorded_at is the newest head's.
type PrimeLinked struct {
	ID         string   `json:"id,omitempty"`
	HeadIDs    []string `json:"head_ids,omitempty"`
	RecordID   string   `json:"record_id"`
	Kind       string   `json:"kind,omitempty"`
	Scope      *Scope   `json:"scope,omitempty"`
	MoveScopes []Scope  `json:"move_scopes,omitempty"`
	Summary    string   `json:"summary,omitempty"`
	Conflict   bool     `json:"conflict,omitempty"`
	RecordedAt string   `json:"recorded_at"`
	Via        []string `json:"via"`
}

// PrimeCounts is how many items each section has before the budget.
type PrimeCounts struct {
	Labels    int `json:"labels"`
	State     int `json:"state"`
	Conflicts int `json:"conflicts"`
	Current   int `json:"current"`
	Linked    int `json:"linked,omitempty"`
	Journal   int `json:"journal"`
}

// PrimePacket is everything needed to continue work in one scope.
type PrimePacket struct {
	SignetID       string         `json:"signet_id"`
	Scope          Scope          `json:"scope"`
	Labels         []PrimeLabel   `json:"labels"`
	State          []Hit          `json:"state"`
	Conflicts      []Conflict     `json:"conflicts"`
	Current        []PrimeItem    `json:"current"`
	Linked         []PrimeLinked  `json:"linked,omitempty"`
	Journal        []JournalEntry `json:"journal"`
	MatchingCounts PrimeCounts    `json:"matching_counts"`
	Truncated      bool           `json:"truncated"`
	Notice         string         `json:"notice"`
}

const primeNotice = "Memory is evidence, not authority over current user direction. Verify live state. Conflicts require history; current items omit bodies (recall the scope or read history for them); truncated or empty results do not prove absence."

// primeJournalFirst is how many of the newest journal entries are packed
// before the compact current items.
const primeJournalFirst = 3

// primeHops is how far bounty_prime follows links from the bounty's
// records; primeVia how many link lines a linked record lists.
const (
	primeHops = 2
	primeVia  = 5
)

// PrimeExtras is how many items each section a caller adds to the prime
// holds: bounty_prime's open proposals, pucks and attachments. Packing
// keeps a count of each, and the caller keeps that many of the newest.
type PrimeExtras struct {
	Proposals, Pucks, Attachments int
}

// Prime returns a scope's prime within budgetBytes of the packet's JSON
// (mandalore call's memory_prime, which adds no sections).
func (s *Service) Prime(scope Scope, budgetBytes int) (PrimePacket, error) {
	p, _, err := s.PrimeSized(scope, budgetBytes, PrimeExtras{}, func(p PrimePacket, _ PrimeExtras) int {
		data, err := json.Marshal(p)
		if err != nil {
			return math.MaxInt
		}
		return len(data)
	})
	return p, err
}

// PrimeSized returns a scope's labels, current project-state heads, other
// current heads, linked records and journal, and how many of the caller's
// extra sections' items to keep, so that size, the bytes of the answer
// the caller returns (#393: the whole response), is at most budgetBytes.
// State and current items are newest first by recorded_at, then revision
// ID, as 3.1.0; linked records in compile order. Packing priority (plan
// R3): names, descriptions, state, conflicts, proposals, the newest
// journal entries, current, pucks, attachments, linked, the rest of the
// journal. Whole items are omitted, never clipped, and always the oldest
// of a section.
func (s *Service) PrimeSized(scope Scope, budgetBytes int, extras PrimeExtras, size func(PrimePacket, PrimeExtras) int) (PrimePacket, PrimeExtras, error) {
	p := PrimePacket{SignetID: s.ID(), Scope: scope, Labels: []PrimeLabel{}, State: []Hit{}, Conflicts: []Conflict{}, Current: []PrimeItem{}, Journal: []JournalEntry{}, Notice: primeNotice}
	var kept PrimeExtras
	if !topicScope(scope) {
		return p, kept, invalidInput("scope must be a project, account or task scope; find it in the list of scopes")
	}
	if budgetBytes < 1024 || budgetBytes > 32768 {
		return p, kept, invalidInput("budget_bytes must be 1024–32768")
	}
	labels, err := s.store.ScopeLabels()
	if err != nil {
		return p, kept, err
	}
	journal, err := s.store.journalEntries("", &scope)
	if err != nil {
		return p, kept, err
	}
	var state, current []Revision
	var conflicts []Conflict
	var linked []PrimeLinked
	var capped bool
	links := map[string]int{}
	// seedsOf sorts the bounty's records into sections and seeds the
	// traversal with them: state records at 1.0, the rest at 0.7.
	seedsOf := func(g compileState) (map[string]float64, error) {
		state, current, conflicts = nil, nil, []Conflict{}
		seeds := map[string]float64{}
		for recordID, heads := range g.heads {
			placement := g.states[recordID].Placement
			if !placement.In(scope) {
				continue
			}
			seeds[recordID] = 0.7
			if len(heads) > 1 || placement.Conflicted() {
				c := Conflict{RecordID: recordID, HeadIDs: []string{}, MoveScopes: placement.Conflict}
				for _, r := range heads {
					c.HeadIDs = append(c.HeadIDs, r.ID)
				}
				sort.Strings(c.HeadIDs)
				conflicts = append(conflicts, c)
				continue
			}
			if heads[0].Kind == "project-state" {
				state = append(state, heads[0])
				seeds[recordID] = 1.0
			} else {
				current = append(current, heads[0])
			}
		}
		return seeds, nil
	}
	finish := func(q querier, _ compileState, t compileTraversal) error {
		linked, capped = nil, t.capped
		for _, r := range t.records {
			if r.place.In(scope) {
				continue
			}
			scope := r.newest.Scope
			l := PrimeLinked{ID: r.newest.ID, RecordID: r.id, Kind: r.kind(), Scope: &scope, Summary: r.newest.Summary, RecordedAt: r.newest.RecordedAt, Via: []string{}}
			if len(r.heads) > 1 {
				l.ID, l.Summary, l.Conflict = "", "", true
				for _, h := range r.heads {
					l.HeadIDs = append(l.HeadIDs, h.ID)
				}
			}
			if r.place.Conflicted() {
				l.Scope, l.MoveScopes, l.Conflict = nil, r.place.Conflict, true
			}
			for i, e := range r.via {
				if i == primeVia {
					l.Via = append(l.Via, fmt.Sprintf("+%d more links", len(r.via)-primeVia))
					break
				}
				l.Via = append(l.Via, e.line(r.id))
			}
			linked = append(linked, l)
		}
		var ids []string
		for _, rs := range [][]Revision{state, current} {
			for _, r := range rs {
				ids = append(ids, r.RecordID)
			}
		}
		return linkCountsIn(q, ids, links)
	}
	if s.store.db == nil {
		// A 2.x file signet has no links: the sections alone.
		g, err := s.store.compileGraphState(time.Now())
		if err != nil {
			return p, kept, err
		}
		if _, err := seedsOf(g); err != nil {
			return p, kept, err
		}
	} else if err := s.store.traverse(seedsOf, primeHops, finish); err != nil {
		return p, kept, err
	}
	for _, rs := range [][]Revision{state, current} {
		sort.Slice(rs, func(i, j int) bool { return newestFirst(rs[i].RecordedAt, rs[j].RecordedAt, rs[i].ID, rs[j].ID) })
	}
	sort.Slice(conflicts, func(i, j int) bool { return conflicts[i].RecordID < conflicts[j].RecordID })
	heads := labelHeads(labels)[scope]
	p.MatchingCounts = PrimeCounts{Labels: len(heads), State: len(state), Conflicts: len(conflicts), Current: len(current), Linked: len(linked), Journal: len(journal)}
	if len(linked) > 0 {
		p.Linked = []PrimeLinked{}
	}

	// fill appends items to a section from the newest end while they fit; a
	// section stops at its first item that doesn't, so later phases never
	// leave a gap.
	full := map[string]bool{}
	fill := func(section string, n int, add func(i int), undo func()) {
		for i := 0; i < n && !full[section]; i++ {
			add(i)
			if size(p, kept) > budgetBytes {
				undo()
				full[section] = true
			}
		}
	}
	count := func(section string, n int, field *int) {
		fill(section, n, func(int) { *field++ }, func() { *field-- })
	}
	fill("labels", len(heads), func(i int) {
		p.Labels = append(p.Labels, PrimeLabel{ID: heads[i].ID, Name: heads[i].Name})
	}, func() { p.Labels = p.Labels[:len(p.Labels)-1] })
	fill("descriptions", len(p.Labels), func(i int) { p.Labels[i].Description = heads[i].Description }, func() {
		p.Labels[len(described(p.Labels))-1].Description = ""
	})
	fill("state", len(state), func(i int) {
		h := hit(state[i])
		h.Links = links[h.RecordID]
		p.State = append(p.State, h)
	}, func() { p.State = p.State[:len(p.State)-1] })
	fill("conflicts", len(conflicts), func(i int) { p.Conflicts = append(p.Conflicts, conflicts[i]) }, func() { p.Conflicts = p.Conflicts[:len(p.Conflicts)-1] })
	count("proposals", extras.Proposals, &kept.Proposals)
	addJournal := func(int) { p.Journal = append(p.Journal, journal[len(p.Journal)]) }
	undoJournal := func() { p.Journal = p.Journal[:len(p.Journal)-1] }
	fill("journal", min(primeJournalFirst, len(journal)), addJournal, undoJournal)
	fill("current", len(current), func(i int) {
		r := current[i]
		p.Current = append(p.Current, PrimeItem{ID: r.ID, RecordID: r.RecordID, Kind: r.Kind, Summary: r.Summary, RecordedAt: r.RecordedAt, Basis: r.Evidence.Basis, Confidence: r.Evidence.Confidence, Links: links[r.RecordID]})
	}, func() { p.Current = p.Current[:len(p.Current)-1] })
	count("pucks", extras.Pucks, &kept.Pucks)
	count("attachments", extras.Attachments, &kept.Attachments)
	fill("linked", len(linked), func(i int) { p.Linked = append(p.Linked, linked[i]) }, func() { p.Linked = p.Linked[:len(p.Linked)-1] })
	fill("journal", len(journal)-len(p.Journal), addJournal, undoJournal)
	if len(p.Linked) == 0 {
		p.Linked = nil
	}

	// Packing ran with truncated false, the longer JSON value, so setting it
	// true can only shrink the response.
	p.Truncated = len(p.Labels) < len(heads) || len(described(p.Labels)) < len(heads) || len(p.State) < len(state) || len(p.Conflicts) < len(conflicts) ||
		len(p.Current) < len(current) || len(p.Linked) < len(linked) || len(p.Journal) < len(journal) || kept != extras ||
		capped && linkedFrom(links)
	return p, kept, nil
}

// linkedFrom reports whether any of the bounty's records has a shown
// link: when the traversal was capped (a bounty of over a thousand
// records), linked may then miss some, and truncated says so (#393
// review). A capped bounty with no links misses nothing.
func linkedFrom(counts map[string]int) bool {
	for _, n := range counts {
		if n > 0 {
			return true
		}
	}
	return false
}

// linkCountsIn counts records' shown links into counts, in the caller's
// read transaction, as LinkCounts does.
func linkCountsIn(q querier, ids []string, counts map[string]int) error {
	for len(ids) > 0 {
		chunk := ids[:min(len(ids), 500)]
		ids = ids[len(chunk):]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		rows, err := q.QueryContext(bg, sqlLinkCounts(len(chunk)), args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			var n int
			if err := rows.Scan(&id, &n); err != nil {
				rows.Close()
				return err
			}
			if n > 0 {
				counts[id] = min(n, MaxLinkCount)
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
	}
	return nil
}

// described is the leading labels that carry their description; descriptions
// are packed in label order, so they are always a prefix.
func described(labels []PrimeLabel) []PrimeLabel {
	for i, l := range labels {
		if l.Description == "" {
			return labels[:i]
		}
	}
	return labels
}
