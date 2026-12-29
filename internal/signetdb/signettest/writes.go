package signettest

import (
	"context"
	"database/sql"
	"os"
	"testing"

	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// EveryWriteHasRows fails t if a write in the signet at path left no row
// that names it. The reporting commands take such a write for one whose rows
// a foreign -wal lost, and refuse (#514): a new kind of write that makes none
// needs an exception there. Fixtures run it on what each test wrote; a
// signet the test removed or damaged is passed over.
func EveryWriteHasRows(t testing.TB, path string) {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		return
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		return
	}
	defer db.Close()
	conn, err := db.Conn(context.Background())
	if err != nil {
		return
	}
	defer conn.Close()
	ids, err := signetdb.RowlessWrites(context.Background(), conn)
	if err == nil && len(ids) > 0 {
		t.Errorf("%d writes left no row, such as %s: a reporting command would refuse this signet's own -wal", len(ids), ids[0])
	}
}
