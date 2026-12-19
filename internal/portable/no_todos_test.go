package portable

import (
	"testing"
)

// todoRows counts what no 3.0 write path may produce (#366): a to-do
// search row. Since 4.0 no todos block can stand: the tables that held
// one are gone (canvas_import_test.go plants one in a 3.x archive).
func todoRows(t *testing.T, path string) (search int) {
	t.Helper()
	if err := ro(t, path).QueryRow("SELECT count(*) FROM search_items WHERE class = 'todo'").Scan(&search); err != nil {
		t.Fatal(err)
	}
	return search
}

// Neither a 2.x migration nor an import makes a to-do (#366, the
// requester's item): migrate from-2x, an export of what it made and the
// import's search rebuild produce no to-do search row.
func TestNoMigrationOrImportMakesATodo(t *testing.T) {
	src := migrated(t)
	if s := todoRows(t, src); s != 0 {
		t.Fatalf("migrate from-2x made %d to-do search rows", s)
	}
	archive, _ := export(t, src)
	dst, _, err := importInto(t, archive)
	if err != nil {
		t.Fatal(err)
	}
	if s := todoRows(t, dst); s != 0 {
		t.Fatalf("the import made %d to-do search rows", s)
	}
}
