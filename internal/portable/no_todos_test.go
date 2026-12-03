package portable

import (
	"database/sql"
	"errors"
	"testing"
)

// todoRows counts what no 3.0 write path may produce (#366): a todos puck
// block that isn't removed, and a to-do search row.
func todoRows(t *testing.T, path string) (blocks, search int) {
	t.Helper()
	db := ro(t, path)
	if err := db.QueryRow(`SELECT count(*) FROM puck_blocks b WHERE b.type = 'todos' AND EXISTS (SELECT 1 FROM block_versions v
		WHERE v.block_id = b.block_id AND v.removed = 0 AND NOT EXISTS (SELECT 1 FROM block_versions c WHERE c.parent_id = v.version_id))`).Scan(&blocks); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT count(*) FROM search_items WHERE class = 'todo'").Scan(&search); err != nil {
		t.Fatal(err)
	}
	return blocks, search
}

// Neither a 2.x migration nor an import makes a to-do (#366, the
// requester's item): migrate from-2x, an export of what it made and the
// import's search rebuild produce no todos block and no to-do search row;
// an archive carrying a live todos block is refused rather than imported.
func TestNoMigrationOrImportMakesATodo(t *testing.T) {
	src := migrated(t)
	if b, s := todoRows(t, src); b != 0 || s != 0 {
		t.Fatalf("migrate from-2x made %d todos blocks and %d to-do search rows", b, s)
	}
	archive, _ := export(t, src)
	dst, _, err := importInto(t, archive)
	if err != nil {
		t.Fatal(err)
	}
	if b, s := todoRows(t, dst); b != 0 || s != 0 {
		t.Fatalf("the import made %d todos blocks and %d to-do search rows", b, s)
	}

	// A damaged or forged signet with a live todos block exports (export
	// always writes the archive), and import refuses it.
	raw, err := sql.Open("sqlite", "file:"+src+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var write, scope string
	if err := raw.QueryRow("SELECT write_id FROM writes ORDER BY rowid DESC LIMIT 1").Scan(&write); err != nil {
		t.Fatal(err)
	}
	if err := raw.QueryRow("SELECT scope FROM scopes WHERE kind = 'project' LIMIT 1").Scan(&scope); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"INSERT INTO pucks (puck_id, scope, created_write) VALUES ('puck-forged', ?2, ?1)",
		"INSERT INTO puck_versions (version_id, puck_id, parent_id, title, archived, write_id) VALUES ('pv-forged', 'puck-forged', NULL, 'Forged', 0, ?1)",
		"INSERT INTO puck_sequences (puck_id, seq) VALUES ('puck-forged', 1)",
		"INSERT INTO puck_blocks (block_id, puck_id, type, created_write) VALUES ('blk-forged', 'puck-forged', 'todos', ?1)",
		"INSERT INTO block_versions (version_id, block_id, parent_id, position, removed, seq, write_id) VALUES ('bv-forged', 'blk-forged', NULL, 'i', 0, 1, ?1)",
	} {
		if _, err := raw.Exec(q, write, scope); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	forged, _ := export(t, src)
	if _, _, err := importInto(t, forged); !errors.Is(err, ErrInvalid) {
		t.Fatalf("an archive with a live todos block imported: %v", err)
	}
}
