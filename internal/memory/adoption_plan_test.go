package memory

import (
	"database/sql"
	"testing"
)

// Every query a sync runs reads one source's rows by an index, so a
// slice's cost doesn't grow with other sources or the run log; the run-log
// queries are shown to scan without schema step 6's index.
func TestAdoptionQueriesUseTheirIndexes(t *testing.T) {
	s := sqliteService(t)
	db := s.store.db.db.Reader()
	unique := "sqlite_autoindex_adopted_items_2" // UNIQUE (source_id, external_id); _1 is the primary key
	cases := []struct {
		name, query, index string
	}{
		{"an item's hash", sqlAdoptedHash, unique},
		{"an item's ID", sqlAdoptedID, unique},
		{"a source's hashes", sqlAdoptedHashes, unique},
		{"a source's item count", sqlAdoptedCount, unique},
		{"a source's items", sqlAdoptedOfSource, unique},
		{"a source's last generation", sqlLastGeneration, "adoption_runs_by_source"},
		{"a source's last done generation", sqlDoneGeneration, "adoption_runs_by_source"},
		{"a source's last run", sqlLastRun, "adoption_runs_by_source"},
		{"a source's last full replace", sqlLastFullStart, "adoption_runs_by_source"},
		{"a source's last done full replace", sqlLastFullDone, "adoption_runs_by_source"},
		{"a source's last counted runs", sqlCountedRuns, "adoption_runs_by_source"},
	}
	args := map[string][]any{}
	for _, c := range cases {
		args[c.name] = []any{"docs", "a.md"}[:min(2, countArgs(c.query))]
		if c.query == sqlCountedRuns {
			args[c.name] = []any{"docs", adoptionInterrupted, adoptionAborted, 3}
		}
		if problem := indexed(queryPlan(t, db, c.query, args[c.name]...), []string{c.index}); problem != "" {
			t.Errorf("%s %s:\n%s", c.name, problem, queryPlan(t, db, c.query, args[c.name]...))
		}
	}
	w, err := sql.Open("sqlite", "file:"+s.Root())
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if _, err := w.Exec("DROP INDEX adoption_runs_by_source"); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		if c.index == "adoption_runs_by_source" && indexed(queryPlan(t, w, c.query, args[c.name]...), []string{c.index}) == "" {
			t.Errorf("%s passes without its index", c.name)
		}
	}
}

func countArgs(q string) int {
	n := 0
	for _, r := range q {
		if r == '?' {
			n++
		}
	}
	return n
}
