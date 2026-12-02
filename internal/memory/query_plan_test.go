package memory

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/searchindex"
)

// queryPlan is SQLite's plan for a query, one line per step.
func queryPlan(t *testing.T, db *sql.DB, query string, args ...any) string {
	t.Helper()
	rows, err := db.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("%v\n%s", err, query)
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, detail)
	}
	return strings.Join(lines, "\n")
}

// indexed reports what's wrong with a plan: an index it doesn't use, or a
// scan of a to-do or attachment table.
func indexed(plan string, indexes []string) string {
	for _, ix := range indexes {
		if !strings.Contains(plan, "INDEX "+ix+" ") {
			return "doesn't use " + ix
		}
	}
	for _, line := range strings.Split(plan, "\n") {
		// SQLite's one constant row, and json_each over one row's JSON (a
		// record's heads), aren't tables.
		if strings.HasPrefix(line, "SCAN ") && !strings.Contains(line, "USING") && line != "SCAN CONSTANT ROW" && !strings.Contains(line, "VIRTUAL TABLE") {
			return "scans: " + line
		}
	}
	return ""
}

// Every to-do and attachment query a save or read runs uses its index, so
// its cost doesn't grow with the signet (#335 review M1; docs/repository.md:
// a ratio guard misses a scan small beside the write). Each check is shown
// to fail without its index, so a lost index is noticed.
func TestItemQueriesUseTheirIndexes(t *testing.T) {
	s := sqliteService(t).Typed()
	seedItems(t, s, 20)
	db := s.store.db.db.Reader()
	cases := []struct {
		name    string
		query   string
		args    []any
		indexes []string
	}{
		{"currentTodo", sqlCurrentTodo, []any{"todo-x"}, []string{"todo_versions_by_todo"}},
		{"IndexTodo", searchindex.SQLTodoItem, []any{"todo-x"}, []string{"todo_versions_by_todo"}},
		{"a to-do's last position", fmt.Sprintf(sqlTodoNeighbour, "max(v.position)", ""), []any{"project:orchard", "todo-x"}, []string{"todos_by_scope", "todo_versions_by_todo"}},
		{"a to-do's next position", fmt.Sprintf(sqlTodoNeighbour, "min(v.position)", " AND v.position > ?"), []any{"project:orchard", "todo-x", "i"}, []string{"todos_by_scope", "todo_versions_by_todo"}},
		{"a to-do's versions", sqlTodoVersionCount, []any{"todo-x"}, []string{"todo_versions_by_todo"}},
		{"currentAttachment", sqlCurrentAttachment, []any{"att-x"}, []string{"attachment_versions_by_attachment"}},
		{"IndexAttachment", searchindex.SQLAttachmentItem, []any{"att-x"}, []string{"attachment_versions_by_attachment"}},
		{"an attachment's versions", sqlAttachmentVersionCount, []any{"att-x"}, []string{"attachment_versions_by_attachment"}},
		{"BountyAttachments", sqlBountyAttachments, []any{"project:orchard", 20}, []string{"attachments_by_scope", "attachment_versions_by_attachment"}},
		{"a chain code by content", sqlLiveChaincodeByContent, []any{"ff"}, []string{"chaincodes_by_content"}},
		{"a chain code's captures", sqlChaincodeCaptures, []any{"chc-x", 20}, []string{"chaincode_captures_by_chaincode"}},
		{"a chain code's capture count", sqlChaincodeCaptureCount, []any{"chc-x"}, []string{"chaincode_captures_by_chaincode"}},
		{"chain codes by URL", sqlChaincodesByURL, []any{"https://example.com/", "chc-x"}, []string{"chaincode_captures_by_url"}},
		{"a revision's citations", sqlCitationsOfRevision, []any{"rev-x"}, []string{"citations_by_revision"}},
		{"a block version's citations", sqlCitationsOfBlockVersion, []any{"bv-x"}, []string{"citations_by_block_version"}},
		{"a revision's carried citations", sqlCarriedOfRevision, []any{"rev-x"}, []string{"citations_by_revision"}},
		{"a block version's carried citations", sqlCarriedOfBlockVersion, []any{"bv-x"}, []string{"citations_by_block_version"}},
		{"citations dropped since a parent", sqlDroppedSince, []any{"rev-p", "rev-x"}, []string{"citations_by_revision"}},
		{"whether a current version cites a chain code", sqlCurrentlyCited, []any{"chc-x"}, []string{"citations_by_chaincode", "puck_versions_by_puck"}},
		{"a chain code's newest citation", sqlNewestCitation, []any{"chc-x"}, []string{"citations_by_chaincode"}},
		{"a live bookmark by URL", sqlLiveBookmarkByURL, []any{"https://example.com/"}, []string{"chaincode_captures_by_url"}},
		{"a revision's citation count", sqlCitationCountOfRevision, []any{"rev-x"}, []string{"citations_by_revision"}},
		{"a block version's citation count", sqlCitationCountOfBlockVersion, []any{"bv-x"}, []string{"citations_by_block_version"}},
		{"a page of a revision's citations", sqlCitationsOfRevision + " LIMIT ? OFFSET ?", []any{"rev-x", 20, 40}, []string{"citations_by_revision"}},
	}
	for _, c := range cases {
		if problem := indexed(queryPlan(t, db, c.query, c.args...), c.indexes); problem != "" {
			t.Errorf("%s %s:\n%s", c.name, problem, queryPlan(t, db, c.query, c.args...))
		}
	}
	// Without each index, the check fails.
	w, err := sql.Open("sqlite", "file:"+s.Root())
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	for _, ix := range []string{"todo_versions_by_todo", "todos_by_scope", "attachment_versions_by_attachment", "attachments_by_scope",
		"chaincodes_by_content", "chaincode_captures_by_chaincode", "chaincode_captures_by_url", "citations_by_revision", "citations_by_block_version", "citations_by_chaincode", "puck_versions_by_puck"} {
		def := ""
		if err := w.QueryRow("SELECT sql FROM sqlite_schema WHERE type = 'index' AND name = ?", ix).Scan(&def); err != nil {
			t.Fatalf("%s: %v", ix, err)
		}
		if _, err := w.Exec("DROP INDEX " + ix); err != nil {
			t.Fatal(err)
		}
		for _, c := range cases {
			needs := false
			for _, want := range c.indexes {
				needs = needs || want == ix
			}
			if needs && indexed(queryPlan(t, w, c.query, c.args...), c.indexes) == "" {
				t.Errorf("%s passes without %s", c.name, ix)
			}
		}
		if _, err := w.Exec(def); err != nil {
			t.Fatal(err)
		}
	}
}
