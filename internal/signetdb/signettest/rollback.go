// Package signettest helps tests that need a signet at an earlier schema
// step than the latest, as an older release left it.
package signettest

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/sqlstore"

	_ "modernc.org/sqlite"
)

// object is a schema object as sqlite_schema holds it.
type object struct{ kind, table, sql string }

// schema reads every named schema object of db that has SQL, leaving out
// SQLite's own and the full-text index's shadow tables, which their
// virtual table makes.
func schema(t testing.TB, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}) map[string]object {
	t.Helper()
	rows, err := q.QueryContext(context.Background(), `SELECT type, name, tbl_name, sql FROM sqlite_schema
		WHERE sql IS NOT NULL AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]object{}
	for rows.Next() {
		var name string
		var o object
		if err := rows.Scan(&o.kind, &name, &o.table, &o.sql); err != nil {
			t.Fatal(err)
		}
		out[name] = o
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for name, o := range out {
		if o.kind == "table" && strings.HasPrefix(o.sql, "CREATE TABLE '") && strings.Contains(name, "_") {
			if parent, ok := out[name[:strings.LastIndex(name, "_")]]; ok && strings.HasPrefix(parent.sql, "CREATE VIRTUAL TABLE") {
				delete(out, name)
			}
		}
	}
	return out
}

// RollBack turns the signet at path, at the latest schema, into one at
// step: its schema becomes exactly what the first step steps create,
// object by object, from a database created at that step. A table the
// later steps dropped comes back empty; a table they changed is rebuilt
// with that step's definition, keeping the rows' shared columns; a table,
// index or trigger they added goes, with its rows. Every row a step
// shares with the latest schema stays as it is.
func RollBack(t testing.TB, path string, step int) {
	t.Helper()
	ctx := context.Background()
	k := signetdb.Kind
	if step < 1 || step >= len(k.Steps) {
		t.Fatalf("roll back to step %d of %d", step, len(k.Steps))
	}
	k.Steps = k.Steps[:step]
	scratch, err := sqlstore.Create(ctx, filepath.Join(t.TempDir(), "step.db"), k, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := schema(t, scratch.Reader)
	scratch.Close()

	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// Rebuilding a table others refer to must neither cascade nor rewrite
	// their references to it.
	for _, p := range []string{"PRAGMA foreign_keys = OFF", "PRAGMA legacy_alter_table = ON"} {
		if _, err := conn.ExecContext(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	have := schema(t, conn)
	exec := func(q string) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec("BEGIN IMMEDIATE")
	// Tables to rebuild: in both, defined differently.
	rebuild := map[string]bool{}
	for name, o := range want {
		if h, ok := have[name]; ok && o.kind == "table" && h.sql != o.sql {
			if strings.HasPrefix(o.sql, "CREATE VIRTUAL TABLE") {
				t.Fatalf("virtual table %s changed after step %d; RollBack can't rebuild it", name, step)
			}
			rebuild[name] = true
		}
	}
	// Indexes and triggers go first: those the step lacks or defines
	// differently, and every one on a table to rebuild.
	for _, kind := range []string{"trigger", "index"} {
		for name, h := range sorted(have) {
			if o, ok := want[name]; h.kind == kind && (!ok || o.sql != h.sql || rebuild[h.table]) {
				exec(fmt.Sprintf("DROP %s %q", strings.ToUpper(kind), name))
			}
		}
	}
	for name, h := range sorted(have) {
		if _, ok := want[name]; h.kind == "table" && !ok {
			exec(fmt.Sprintf("DROP TABLE %q", name))
		}
	}
	for name := range sorted(rebuild) {
		old := name + "__rollback"
		cols := columns(t, conn, name)
		exec(fmt.Sprintf("ALTER TABLE %q RENAME TO %q", name, old))
		exec(want[name].sql)
		var shared []string
		for _, c := range columns(t, conn, name) {
			if slices.Contains(cols, c) {
				shared = append(shared, fmt.Sprintf("%q", c))
			}
		}
		list := strings.Join(shared, ", ")
		exec(fmt.Sprintf("INSERT INTO %q (%s) SELECT %s FROM %q", name, list, list, old))
		exec(fmt.Sprintf("DROP TABLE %q", old))
	}
	for _, kind := range []string{"table", "index", "trigger"} {
		for name, o := range sorted(want) {
			if h, ok := have[name]; o.kind == kind && (!ok || h.sql != o.sql || (kind != "table" && rebuild[o.table])) && !(kind == "table" && rebuild[name]) {
				exec(o.sql)
			}
		}
	}
	exec(fmt.Sprintf("PRAGMA user_version = %d", step))
	exec("COMMIT")
	if got := schema(t, conn); !sameSchema(got, want) {
		t.Fatalf("the rolled-back schema isn't step %d's", step)
	}
}

func columns(t testing.TB, conn *sql.Conn, table string) []string {
	t.Helper()
	rows, err := conn.QueryContext(context.Background(), "SELECT name FROM pragma_table_info(?) ORDER BY cid", table)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			t.Fatal(err)
		}
		out = append(out, c)
	}
	return out
}

func sameSchema(a, b map[string]object) bool {
	if len(a) != len(b) {
		return false
	}
	for name, o := range a {
		if b[name].sql != o.sql {
			return false
		}
	}
	return true
}

// sorted iterates a map by key, so drops and creates run in one order.
func sorted[V any](m map[string]V) func(func(string, V) bool) {
	return func(yield func(string, V) bool) {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			if !yield(k, m[k]) {
				return
			}
		}
	}
}
