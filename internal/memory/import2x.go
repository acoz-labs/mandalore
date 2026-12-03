package memory

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// ImportFrom2x maps every object of a validated 2.x file signet (format 2)
// into a SQLite signet, in one transaction, under one migration
// (docs/design/3.0/09-migration.md, step 5). Writes rows come one per
// distinct 2.x authorship and time; record_state and item_ids are derived
// in the same transaction. Nothing is written in src.
func ImportFrom2x(src, dst *Store, migrationID string) error {
	if src.db != nil || dst.db == nil {
		return errors.New("import maps a 2.x file signet into signet.db")
	}
	if src.Signet.Version != 2 {
		return errors.New("only a format 2 signet migrates; upgrade format 1 with 2.x first")
	}
	if src.Signet.ID != dst.Signet.ID {
		return errors.New("the target signet must keep the 2.x signet ID")
	}
	if err := src.Validate(); err != nil {
		return fmt.Errorf("the 2.x reader refuses the signet: %w", err)
	}
	b := dst.db
	b.migration, b.migrationWrites = migrationID, map[string]string{}
	defer func() { b.migration, b.migrationWrites = "", nil }()
	return dst.withLock(func() error {
		tx, err := b.writing()
		if err != nil {
			return err
		}
		// Clones may have made objects whose references don't follow
		// clock order; the whole graph is checked at commit.
		if _, err := tx.ExecContext(bg, "PRAGMA defer_foreign_keys = ON"); err != nil {
			return err
		}
		ids, err := src.DeviceIDs()
		if err != nil {
			return err
		}
		for _, id := range ids {
			var d Device
			if err := readJSON(filepath.Join(src.Root, "provenance/devices", id+".json"), &d); err != nil {
				return err
			}
			if err := b.putDevice(d); err != nil {
				return err
			}
		}
		regs, err := src.FoundlingRegistrations()
		if err != nil {
			return err
		}
		sort.SliceStable(regs, func(i, j int) bool { return earlier(regs[i].RecordedAt, regs[i].ID, regs[j].RecordedAt, regs[j].ID) })
		prior := []FoundlingRegistration{}
		for _, r := range regs {
			if err := b.putRegistration(r, prior); err != nil {
				return fmt.Errorf("registration %s: %w", r.ID, err)
			}
			prior = append(prior, r)
		}
		items, err := src.objects2x()
		if err != nil {
			return err
		}
		for _, it := range items {
			if err := it.put(b); err != nil {
				return fmt.Errorf("%s: %w", it.id, err)
			}
		}
		// An empty 2.x signet maps no object; the migration still records
		// one write, so its derived tables are built in the same way.
		if tx.WriteID == "" {
			device, err := dst.db.db.Meta(bg, "server_device_id")
			if err != nil {
				return err
			}
			actor := signetdb.SystemActor
			return b.migrationRecord(tx, signetdb.Provenance{DeviceID: device, Actor: &actor}, time.Now().UnixNano())
		}
		return nil
	})
}

type object2x struct {
	at, id string
	put    func(*sqliteStore) error
}

func earlier(atA, idA, atB, idB string) bool {
	a, errA := time.Parse(time.RFC3339Nano, atA)
	b, errB := time.Parse(time.RFC3339Nano, atB)
	if errA == nil && errB == nil && !a.Equal(b) {
		return a.Before(b)
	}
	return idA < idB
}

// objects2x lists every object after devices and registrations, oldest
// first, so each scope is created by the earliest object that names it.
func (s *Store) objects2x() ([]object2x, error) {
	var items []object2x
	entries, err := os.ReadDir(filepath.Join(s.Root, "memory/sources"))
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok {
			continue
		}
		var src Source
		if err := s.readSource(id, &src); err != nil {
			return nil, err
		}
		items = append(items, object2x{src.RecordedAt, src.ID, func(b *sqliteStore) error { return b.putSource(src) }})
	}
	records, err := s.revisions()
	if err != nil {
		return nil, err
	}
	for _, r := range records {
		items = append(items, object2x{r.RecordedAt, r.ID, func(b *sqliteStore) error { return b.putRevision(r) }})
	}
	events, err := s.visibilityEvents()
	if err != nil {
		return nil, err
	}
	for _, e := range events {
		items = append(items, object2x{e.RecordedAt, e.ID, func(b *sqliteStore) error { return b.putVisibility(e) }})
	}
	moves, err := s.moves()
	if err != nil {
		return nil, err
	}
	for _, m := range moves {
		items = append(items, object2x{m.RecordedAt, m.ID, func(b *sqliteStore) error { return b.putMove(m) }})
	}
	labels, err := s.ScopeLabels()
	if err != nil {
		return nil, err
	}
	for _, l := range labels {
		items = append(items, object2x{l.RecordedAt, l.ID, func(b *sqliteStore) error { return b.putLabel(l) }})
	}
	journal, err := s.journalEntries("", nil)
	if err != nil {
		return nil, err
	}
	for _, e := range journal {
		items = append(items, object2x{e.RecordedAt, e.ID, func(b *sqliteStore) error { return b.putJournal(e) }})
	}
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		ta, ea := time.Parse(time.RFC3339Nano, a.at)
		tb, eb := time.Parse(time.RFC3339Nano, b.at)
		if ea == nil && eb == nil && !ta.Equal(tb) {
			return ta.Before(tb)
		}
		// Time, then ID (the note's order for a scope's creating object).
		// Foreign keys are checked at commit, so evidence needn't come first.
		return a.id < b.id
	})
	return items, nil
}

// ---- verification -------------------------------------------------------------

// MigrationReceipt is what a migration's verification found
// (docs/design/3.0/09-migration.md, "Verification").
type MigrationReceipt struct {
	Counts           map[string][2]int `json:"counts"` // object type → [2.x reader, signet.db]
	RecordsChecked   int               `json:"records_checked"`
	StateMismatches  []string          `json:"record_state_mismatches"`
	ScopesChecked    int               `json:"bounty_names_checked"`
	NameMismatches   []string          `json:"bounty_name_mismatches"`
	SampleRevisions  []string          `json:"sample_revisions"`
	SampleJournal    []string          `json:"sample_journal_entries"`
	SampleMismatches []string          `json:"sample_mismatches"`
	// Compared counts the objects of the smaller types compared field by
	// field: every source, device, label, visibility event, move,
	// registration revision and adoption source.
	Compared          map[string]int `json:"compared"`
	ContentMismatches []string       `json:"content_mismatches"`
	SearchChecked     int            `json:"search_parity_checked"`
	SearchMismatches  []string       `json:"search_parity_mismatches"`
	// GraphValid says the migrated signet's whole graph passes 2.x
	// validation, which saves no longer check beyond their own record (#301).
	GraphValid bool `json:"graph_valid"`
	OK         bool `json:"ok"`
}

// SampleSize is how many revisions, and how many journal entries, the
// content check rebuilds and compares (all of them when there are fewer).
const SampleSize = 200

// Verify2x checks a migrated signet against the 2.x reader over the same
// files: counts per object type, every record's state, every bounty's
// current names, a random content sample field by field, and 2.x keyword
// search parity for the sampled records. It changes nothing.
func Verify2x(src, dst *Store, rng *rand.Rand) (MigrationReceipt, error) {
	r := MigrationReceipt{Counts: map[string][2]int{}, StateMismatches: []string{}, NameMismatches: []string{},
		SampleRevisions: []string{}, SampleJournal: []string{}, SampleMismatches: []string{}, SearchMismatches: []string{},
		Compared: map[string]int{}, ContentMismatches: []string{}}
	if src.db != nil || dst.db == nil {
		return r, errors.New("verification compares a 2.x file signet with signet.db")
	}
	// The migrated graph, whole: the receipt says so even when a later
	// comparison stops on the same fault.
	r.GraphValid = dst.Validate() == nil
	// The signet's identity, as the archived signet.json records it.
	r.Compared["signet"] = 1
	if src.Signet.ID != dst.Signet.ID || src.Signet.Name != dst.Signet.Name {
		r.ContentMismatches = append(r.ContentMismatches, "signet "+src.Signet.ID)
	}
	srcRecords, err := src.revisions()
	if err != nil {
		return r, err
	}
	srcStates, err := src.validateGraphState(srcRecords, nil)
	if err != nil {
		return r, fmt.Errorf("the 2.x reader refuses the signet: %w", err)
	}
	dstRecords, err := dst.revisions()
	if err != nil {
		return r, err
	}
	if err := r.count(src, dst, srcRecords, dstRecords); err != nil {
		return r, err
	}

	// Every record's state, not a sample.
	stored, err := storedStates(dst.db.db.Reader())
	if err != nil {
		return r, err
	}
	for id, st := range srcStates {
		r.RecordsChecked++
		if stored[id] != stateRowFor(st) {
			r.StateMismatches = append(r.StateMismatches, id)
		}
	}
	for id := range stored {
		if _, ok := srcStates[id]; !ok {
			r.StateMismatches = append(r.StateMismatches, id)
		}
	}

	// Every bounty's current names.
	srcLabels, err := src.ScopeLabels()
	if err != nil {
		return r, err
	}
	dstLabels, err := dst.ScopeLabels()
	if err != nil {
		return r, err
	}
	srcNames, dstNames := labelHeadsByScope(srcLabels), labelHeadsByScope(dstLabels)
	for scope, heads := range srcNames {
		r.ScopesChecked++
		if !reflect.DeepEqual(heads, dstNames[scope]) {
			r.NameMismatches = append(r.NameMismatches, scope)
		}
	}
	for scope := range dstNames {
		if _, ok := srcNames[scope]; !ok {
			r.NameMismatches = append(r.NameMismatches, scope)
		}
	}

	// A content sample, rebuilt from rows and compared field by field.
	dstByID := map[string]Revision{}
	for _, rev := range dstRecords {
		dstByID[rev.ID] = rev
	}
	for _, i := range sample(rng, len(srcRecords)) {
		want := srcRecords[i]
		r.SampleRevisions = append(r.SampleRevisions, want.ID)
		got, ok := dstByID[want.ID]
		if !ok || !reflect.DeepEqual(comparable2x(got), comparable2x(want)) {
			r.SampleMismatches = append(r.SampleMismatches, want.ID)
		}
	}
	srcJournal, err := src.journalEntries("", nil)
	if err != nil {
		return r, err
	}
	dstJournal, err := dst.journalEntries("", nil)
	if err != nil {
		return r, err
	}
	dstEntries := map[string]JournalEntry{}
	for _, e := range dstJournal {
		dstEntries[e.ID] = e
	}
	for _, i := range sample(rng, len(srcJournal)) {
		want := srcJournal[i]
		r.SampleJournal = append(r.SampleJournal, want.ID)
		got, ok := dstEntries[want.ID]
		if !ok || !reflect.DeepEqual(comparable2x(got), comparable2x(want)) {
			r.SampleMismatches = append(r.SampleMismatches, want.ID)
		}
	}

	// Every object of the smaller types, field by field.
	if err := r.compareAll(src, dst); err != nil {
		return r, err
	}

	// Search parity: each sampled record's summary, recalled with 2.x
	// keyword ranking in its current scope, is found on both or neither.
	srcSvc, dstSvc := &Service{store: src}, &Service{store: dst}
	seen := map[string]bool{}
	for _, id := range r.SampleRevisions {
		rev := dstByID[id]
		st := srcStates[rev.RecordID]
		if seen[rev.RecordID] || st.Placement.Conflicted() {
			continue
		}
		seen[rev.RecordID] = true
		scope := st.Placement.Scope
		found := func(s *Service) (bool, error) {
			p, err := s.Recall(rev.Summary, &scope, 50, 32768)
			if err != nil {
				return false, err
			}
			for _, h := range p.Current {
				if h.RecordID == rev.RecordID {
					return true, nil
				}
			}
			for _, c := range p.Conflicts {
				if c.RecordID == rev.RecordID {
					return true, nil
				}
			}
			return false, nil
		}
		a, err := found(srcSvc)
		if err != nil {
			return r, err
		}
		b, err := found(dstSvc)
		if err != nil {
			return r, err
		}
		r.SearchChecked++
		if a != b {
			r.SearchMismatches = append(r.SearchMismatches, rev.RecordID)
		}
	}
	sort.Strings(r.StateMismatches)
	sort.Strings(r.NameMismatches)
	r.OK = r.GraphValid && len(r.StateMismatches) == 0 && len(r.NameMismatches) == 0 && len(r.SampleMismatches) == 0 && len(r.SearchMismatches) == 0 && len(r.ContentMismatches) == 0
	for _, c := range r.Counts {
		if c[0] != c[1] {
			r.OK = false
		}
	}
	return r, nil
}

func (r *MigrationReceipt) count(src, dst *Store, srcRecords, dstRecords []Revision) error {
	q := dst.db.db.Reader()
	rows := func(query string) (int, error) {
		var n int
		err := q.QueryRowContext(bg, query).Scan(&n)
		return n, err
	}
	distinct := func(revs []Revision) int {
		seen := map[string]bool{}
		for _, r := range revs {
			seen[r.RecordID] = true
		}
		return len(seen)
	}
	sources, err := os.ReadDir(filepath.Join(src.Root, "memory/sources"))
	if err != nil {
		return err
	}
	nSources := 0
	for _, e := range sources {
		if strings.HasSuffix(e.Name(), ".json") {
			nSources++
		}
	}
	devices, err := src.DeviceIDs()
	if err != nil {
		return err
	}
	events, err := src.visibilityEvents()
	if err != nil {
		return err
	}
	moves, err := src.moves()
	if err != nil {
		return err
	}
	labels, err := src.ScopeLabels()
	if err != nil {
		return err
	}
	regs, err := src.FoundlingRegistrations()
	if err != nil {
		return err
	}
	journal, err := src.journalEntries("", nil)
	if err != nil {
		return err
	}
	scoped := 0
	for _, e := range journal {
		if e.Scope != nil {
			scoped++
		}
	}
	for _, c := range []struct {
		name  string
		src   int
		query string
	}{
		{"revisions", len(srcRecords), "SELECT count(*) FROM revisions"},
		{"records", distinct(srcRecords), "SELECT count(*) FROM records"},
		{"sources", nSources, "SELECT count(*) FROM evidence_sources"},
		{"devices", len(devices), "SELECT count(*) FROM devices"},
		{"journal entries, unscoped", len(journal) - scoped, "SELECT count(*) FROM journal_entries WHERE scope IS NULL"},
		{"journal entries, scoped", scoped, "SELECT count(*) FROM journal_entries WHERE scope IS NOT NULL"},
		{"visibility events", len(events), "SELECT count(*) FROM visibility_events"},
		{"labels", len(labels), "SELECT count(*) FROM bounty_labels"},
		{"moves", len(moves), "SELECT count(*) FROM record_moves"},
		{"registration revisions", len(regs), "SELECT count(*) FROM adoption_source_revisions WHERE schema_version < 3"},
	} {
		n, err := rows(c.query)
		if err != nil {
			return err
		}
		r.Counts[c.name] = [2]int{c.src, n}
	}
	_ = dstRecords
	return nil
}

func sample(rng *rand.Rand, n int) []int {
	idx := rng.Perm(n)
	if len(idx) > SampleSize {
		idx = idx[:SampleSize]
	}
	sort.Ints(idx)
	return idx
}

func labelHeadsByScope(labels []ScopeLabel) map[string][]string {
	superseded := map[string]bool{}
	for _, l := range labels {
		for _, p := range l.Supersedes {
			superseded[p] = true
		}
	}
	out := map[string][]string{}
	for _, l := range labels {
		if !superseded[l.ID] {
			key := scopeKey(l.Scope)
			out[key] = append(out[key], l.ID+"\x00"+l.Name+"\x00"+l.Description)
		}
	}
	for _, heads := range out {
		sort.Strings(heads)
	}
	return out
}

// comparable2x renders a 2.x document for the sample check: timestamps as
// UTC instants (signet.db keeps instants; the original strings are in
// import_files) and ID lists as sets (2.x gives them no order).
func comparable2x(doc any) any {
	raw, _ := json.Marshal(canonicalLists(doc))
	var v any
	_ = json.Unmarshal(raw, &v)
	var walk func(any) any
	walk = func(x any) any {
		switch y := x.(type) {
		case map[string]any:
			for k, val := range y {
				y[k] = walk(val)
			}
		case []any:
			for i, val := range y {
				y[i] = walk(val)
			}
		case string:
			if t, err := time.Parse(time.RFC3339Nano, y); err == nil && strings.Contains(y, "T") {
				return t.UTC().Format(time.RFC3339Nano)
			}
		}
		return x
	}
	return walk(v)
}

// compareAll compares every source, device, label, visibility event, move
// and registration revision field by field (times as instants, ID lists as
// sets), and checks each adoption source against its 2.x heads with a
// mapping written here, apart from the one the import uses.
func (r *MigrationReceipt) compareAll(src, dst *Store) error {
	mismatch := func(kind, id string) { r.ContentMismatches = append(r.ContentMismatches, kind+" "+id) }
	compare := func(kind string, want, got map[string]any) {
		for id, w := range want {
			r.Compared[kind]++
			g, ok := got[id]
			if !ok || !reflect.DeepEqual(comparable2x(g), comparable2x(w)) {
				mismatch(kind, id)
			}
		}
		for id := range got {
			if _, ok := want[id]; !ok {
				mismatch(kind, id)
			}
		}
	}
	byID := func(n int, at func(int) (string, any)) map[string]any {
		out := map[string]any{}
		for i := range n {
			id, v := at(i)
			out[id] = v
		}
		return out
	}

	// Sources.
	entries, err := os.ReadDir(filepath.Join(src.Root, "memory/sources"))
	if err != nil {
		return err
	}
	wantSources := map[string]any{}
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok {
			continue
		}
		var s Source
		if err := src.readSource(id, &s); err != nil {
			return err
		}
		wantSources[id] = s
	}
	gotSources, err := dst.db.sources()
	if err != nil {
		return err
	}
	compare("source", wantSources, byID(len(gotSources), func(i int) (string, any) { return gotSources[i].ID, gotSources[i] }))

	// Devices: labels as 2.x recorded them.
	ids, err := src.DeviceIDs()
	if err != nil {
		return err
	}
	wantDevices := map[string]any{}
	for _, id := range ids {
		var d Device
		if err := readJSON(filepath.Join(src.Root, "provenance/devices", id+".json"), &d); err != nil {
			return err
		}
		wantDevices[id] = d
	}
	gotIDs, err := dst.db.deviceIDs()
	if err != nil {
		return err
	}
	gotDevices := map[string]any{}
	for _, id := range gotIDs {
		d, err := dst.db.device(dst.db.db.Reader(), id)
		if err != nil {
			return err
		}
		gotDevices[id] = d
	}
	compare("device", wantDevices, gotDevices)

	// Labels, visibility events, moves, registration revisions.
	sl, err := src.ScopeLabels()
	if err != nil {
		return err
	}
	dl, err := dst.ScopeLabels()
	if err != nil {
		return err
	}
	compare("label", byID(len(sl), func(i int) (string, any) { return sl[i].ID, sl[i] }), byID(len(dl), func(i int) (string, any) { return dl[i].ID, dl[i] }))
	se, err := src.visibilityEvents()
	if err != nil {
		return err
	}
	de, err := dst.visibilityEvents()
	if err != nil {
		return err
	}
	compare("visibility event", byID(len(se), func(i int) (string, any) { return se[i].ID, se[i] }), byID(len(de), func(i int) (string, any) { return de[i].ID, de[i] }))
	sm, err := src.moves()
	if err != nil {
		return err
	}
	dm, err := dst.moves()
	if err != nil {
		return err
	}
	compare("move", byID(len(sm), func(i int) (string, any) { return sm[i].ID, sm[i] }), byID(len(dm), func(i int) (string, any) { return dm[i].ID, dm[i] }))
	sr, err := src.FoundlingRegistrations()
	if err != nil {
		return err
	}
	dr, err := dst.FoundlingRegistrations()
	if err != nil {
		return err
	}
	compare("registration", byID(len(sr), func(i int) (string, any) { return sr[i].ID, sr[i] }), byID(len(dr), func(i int) (string, any) { return dr[i].ID, dr[i] }))

	// Adoption sources: one per foundling, from its heads
	// (docs/design/3.0/01-data-model.md, the mapping's registration row).
	superseded := map[string]bool{}
	for _, reg := range sr {
		for _, p := range reg.Supersedes {
			superseded[p] = true
		}
	}
	heads := map[string][]FoundlingRegistration{}
	for _, reg := range sr {
		if !superseded[reg.ID] {
			heads[reg.FoundlingID] = append(heads[reg.FoundlingID], reg)
		}
	}
	want := map[string]any{}
	for id, hs := range heads {
		sort.Slice(hs, func(i, j int) bool { return hs[i].ID < hs[j].ID })
		h := hs[0]
		mode := "legacy"
		if h.Mode == "canon" {
			mode = "canon"
		}
		adapter := map[string]string{"git": "git", "local": "folder"}[h.Source.Kind]
		if mode == "canon" {
			adapter = "signet2"
		}
		state := "paused"
		if len(hs) == 1 && h.State == "active" {
			state = "active"
		}
		row := []string{adapter, mode, state}
		if len(hs) == 1 {
			row = append(row, h.Name, h.Description, h.Source.Locator, h.Branch, h.SourceSignetID, h.Pin.Algorithm, h.Pin.Value)
		}
		want[id] = row
	}
	rows, err := dst.db.db.Reader().QueryContext(bg, `SELECT source_id, adapter, mode, state, name, description, coalesce(locator, ''),
		coalesce(branch, ''), coalesce(expected_signet_id, ''), coalesce(pin_algorithm, ''), coalesce(pin, ''), in_context FROM adoption_sources`)
	if err != nil {
		return err
	}
	defer rows.Close()
	got := map[string]any{}
	for rows.Next() {
		var id, name, desc, locator, branch, signet, alg, pin string
		var inContext int
		row := make([]string, 3)
		if err := rows.Scan(&id, &row[0], &row[1], &row[2], &name, &desc, &locator, &branch, &signet, &alg, &pin, &inContext); err != nil {
			return err
		}
		if len(heads[id]) == 1 {
			row = append(row, name, desc, locator, branch, signet, alg, pin)
		}
		if inContext != 1 {
			row = append(row, "in_context off")
		}
		got[id] = row
	}
	if err := rows.Err(); err != nil {
		return err
	}
	// A source with a 3.0 settings revision has 3.0 settings now; its 2.x
	// registrations were compared above, revision by revision. A source
	// whose only 3.0 change is the migration's own pause (one the 2.x server
	// didn't serve) is still compared in every field but its state; one a
	// later mandalore adopt changed isn't compared.
	managed, err := stringColumn(dst.db.db.Reader(), "SELECT DISTINCT source_id FROM adoption_source_revisions WHERE schema_version >= 3")
	if err != nil {
		return err
	}
	pausedOnly, err := stringColumn(dst.db.db.Reader(), `SELECT source_id FROM adoption_source_revisions WHERE schema_version >= 3
		GROUP BY source_id HAVING min(change_reason) = ? AND max(change_reason) = ?`, MigrationPauseReason, MigrationPauseReason)
	if err != nil {
		return err
	}
	for _, id := range managed {
		if slices.Contains(pausedOnly, id) {
			if w, ok := want[id].([]string); ok && len(w) > 2 {
				w[2] = "paused by the migration"
			}
			if g, ok := got[id].([]string); ok && len(g) > 2 && g[2] == "paused" {
				g[2] = "paused by the migration"
			}
			continue
		}
		delete(want, id)
		delete(got, id)
	}
	compare("adoption source", want, got)
	sort.Strings(r.ContentMismatches)
	return nil
}
