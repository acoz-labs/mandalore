package droid

import (
	"database/sql"
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"github.com/acoz-labs/mandalore/internal/memory"
)

// recordState is everything about a record a revert must put back, with
// no IDs a new write changes: its head's content and evidence, its
// citations (chain code, locator, quote), its puck reference, its source's
// external origin, its visibility and where it is (#415 code review prep).
type recordState struct {
	Kind, Summary, Body, Basis, Confidence, Volatility, Sensitivity string
	Extensions                                                      string
	Citations                                                       []string
	Puck                                                            string
	Origin                                                          string
	Visibility                                                      string
	Placement                                                       memory.Scope
}

func readRecordState(t *testing.T, m *memory.Service, record string) recordState {
	t.Helper()
	v, err := m.VisibilityHistory(record, 0, 1)
	if err != nil || len(v.State.ContentHeads) != 1 {
		t.Fatalf("visibility of %s: %+v %v", record, v.State, err)
	}
	head := v.State.ContentHeads[0]
	store, _ := m.Store()
	db := store.DB().Reader()
	var s recordState
	var ext, origin, puck sql.NullString
	if err := db.QueryRow(`SELECT r.kind, v.summary, v.body, v.basis, v.confidence, v.volatility, v.sensitivity, v.extensions,
		(SELECT p.puck_id || '#' || COALESCE(p.block_id, '') || '#' || COALESCE(e.element_id, '') FROM puck_refs p LEFT JOIN puck_ref_elements e ON e.revision_id = p.revision_id AND e.puck_id = p.puck_id WHERE p.revision_id = v.revision_id),
		(SELECT s.external_origin FROM revision_sources rs JOIN evidence_sources s ON s.source_ref = rs.source_ref WHERE rs.revision_id = v.revision_id AND s.external_origin IS NOT NULL)
		FROM revisions v JOIN records r ON r.record_id = v.record_id WHERE v.revision_id = ?`, head).
		Scan(&s.Kind, &s.Summary, &s.Body, &s.Basis, &s.Confidence, &s.Volatility, &s.Sensitivity, &ext, &puck, &origin); err != nil {
		t.Fatal(err)
	}
	s.Extensions, s.Puck, s.Origin = ext.String, puck.String, origin.String
	cs, err := m.RevisionCitations([]string{head})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cs[head] {
		raw, _ := json.Marshal(struct {
			C string
			L memory.Locator
			Q *string
		}{c.ChaincodeID, c.Locator, c.Quote})
		s.Citations = append(s.Citations, string(raw))
	}
	slices.Sort(s.Citations)
	s.Visibility = v.State.State
	all, err := m.RecallableRecordsAll()
	if err != nil {
		t.Fatal(err)
	}
	if r, ok := all[record]; ok {
		s.Placement = r.Scope
	} else {
		page, err := m.HistoryPage(record, 0, 1)
		if err != nil {
			t.Fatal(err)
		}
		if page.Scope != nil {
			s.Placement = *page.Scope
		}
	}
	return s
}

func sameState(t *testing.T, what string, before, after recordState) {
	t.Helper()
	if !reflect.DeepEqual(before, after) {
		t.Errorf("%s: not put back exactly:\nbefore %+v\nafter  %+v", what, before, after)
	}
}
