package droid

import (
	"strings"
	"testing"
)

// Revert's reads of a job's writes, the report's reads of a record's
// reverts, and the changes listing's reads use indexes: a job's writes by writes_by_job, then each table's
// write index; a record's writes by its record index (#415 plan review M5).
// A lost index shows as a SCAN of the table.
func TestDroidQueriesUseTheirIndexes(t *testing.T) {
	f := newFixture(t)
	store, _ := f.m.Store()
	// The writer's connection: a reader may hold an older schema.
	db := store.DB().Writer()
	queries := append(append(JobQueries(), sqlRecordRevisions, sqlRecordVisibility, sqlRecordMoves), ChangesQueries()...)
	for _, q := range queries {
		args := make([]any, strings.Count(q, "?"))
		for i := range args {
			args[i] = "x"
		}
		rows, err := db.Query("EXPLAIN QUERY PLAN "+q, args...)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		rows.Close()
		text := strings.Join(plan, "\n")
		for _, line := range plan {
			// json_each over one row's JSON (a record's heads) isn't a table.
			if strings.HasPrefix(line, "SCAN ") && !strings.Contains(line, "USING") && !strings.Contains(line, "VIRTUAL TABLE") {
				t.Errorf("%s\nscans:\n%s", q, text)
			}
		}
		if strings.Contains(q, "w.at >= ?") && !strings.Contains(text, "writes_by_droid_time") {
			t.Errorf("%s\ndoesn't use writes_by_droid_time:\n%s", q, text)
		}
		if strings.Contains(q, "w.job_id = ?") && !strings.Contains(text, "writes_by_job") {
			t.Errorf("%s\ndoesn't use writes_by_job:\n%s", q, text)
		}
	}
}
