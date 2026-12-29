package signetdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/acoz-labs/mandalore/internal/sqlstore"
)

// OpenReport opens a signet.db to report from it, changing neither the file
// nor a leftover -wal (sqlstore.OpenReport). name is the file in messages;
// record is the server's record of its files, or "".
func OpenReport(ctx context.Context, path, name, record string, o Options) (*Store, sqlstore.Log, error) {
	db, log, err := sqlstore.OpenReport(ctx, path, Kind, sqlstore.Report{Name: name, Record: record, Kept: keepsWrites})
	if err != nil {
		return nil, log, err
	}
	s, err := o.store(db)
	if err != nil {
		db.Close()
	}
	return s, log, err
}

// keepsWrites reports whether a signet read with its -wal is the signet the
// file alone shows, with every write that has and what each write made. An
// older copy beside a later log can pass SQLite's own checks with rows
// missing (#514).
func keepsWrites(ctx context.Context, alone, pair *sql.Conn) (bool, error) {
	var ids [2]string
	var schema [2]int
	for i, c := range []*sql.Conn{alone, pair} {
		if err := errors.Join(c.QueryRowContext(ctx, "SELECT value FROM signet_meta WHERE key = 'signet_id'").Scan(&ids[i]),
			c.QueryRowContext(ctx, "PRAGMA user_version").Scan(&schema[i])); err != nil {
			return false, err
		}
	}
	if ids[0] != ids[1] {
		return false, nil
	}
	if ok, err := samePrefix(ctx, alone, pair); !ok || err != nil {
		return false, err
	}
	if schema[0] != schema[1] {
		return true, nil // the log holds an upgrade, whose steps drop tables
	}
	for _, query := range []func(context.Context, *sql.Conn) (string, error){rowlessWrites, unrooted} {
		q, err := query(ctx, pair)
		if err != nil {
			return false, err
		}
		lost, err := idSet(ctx, pair, q)
		if err != nil {
			return false, err
		}
		if len(lost) == 0 {
			continue
		}
		// What the file alone lacks too isn't the log's doing: an upgrade
		// dropped the rows, or the signet was damaged before.
		before, err := idSet(ctx, alone, q)
		if err != nil {
			return false, err
		}
		for id := range lost {
			if !before[id] {
				return false, nil
			}
		}
	}
	return true, nil
}

// samePrefix reports whether pair holds every write alone has, in the same
// place.
func samePrefix(ctx context.Context, alone, pair *sql.Conn) (bool, error) {
	const query = "SELECT rowid, write_id FROM writes ORDER BY rowid"
	a, err := alone.QueryContext(ctx, query)
	if err != nil {
		return false, err
	}
	defer a.Close()
	b, err := pair.QueryContext(ctx, query)
	if err != nil {
		return false, err
	}
	defer b.Close()
	for a.Next() {
		var i, j int64
		var x, y string
		if err := a.Scan(&i, &x); err != nil {
			return false, err
		}
		if !b.Next() {
			return false, b.Err()
		}
		if err := b.Scan(&j, &y); err != nil {
			return false, err
		}
		if i != j || x != y {
			return false, nil
		}
	}
	return true, a.Err()
}

// RowlessWrites lists the writes keepsWrites would miss a row of. A write a
// server or command makes must never be among them, or a report refuses a
// healthy -wal: signettest.EveryWriteHasRows holds the test suites to it.
func RowlessWrites(ctx context.Context, c *sql.Conn) ([]string, error) {
	q, err := rowlessWrites(ctx, c)
	if err != nil {
		return nil, err
	}
	ids, err := idSet(ctx, c, q)
	return slices.Sorted(maps.Keys(ids)), err
}

// rowlessWrites selects the writes no row names. Adoption's rows are
// replaced and deleted by later syncs, and the system's own work (a blob
// sweep, a device, a schema step) makes none.
func rowlessWrites(ctx context.Context, c *sql.Conn) (string, error) {
	rows, err := c.QueryContext(ctx, `SELECT DISTINCT m.name, f."from" FROM sqlite_master m, pragma_foreign_key_list(m.name) f
		WHERE m.type = 'table' AND f."table" = 'writes'`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var named []string
	for rows.Next() {
		var table, column string
		if err := rows.Scan(&table, &column); err != nil {
			return "", err
		}
		named = append(named, fmt.Sprintf("SELECT %[2]q AS id FROM %[1]q WHERE %[2]q IS NOT NULL", table, column))
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(named) == 0 {
		return "", errors.New("no table names its write")
	}
	return "SELECT write_id FROM writes WHERE via NOT IN ('system', 'adoption') AND write_id NOT IN (" + strings.Join(named, " UNION ALL ") + ")", nil
}

// unrooted selects the records without exactly one first version, which the
// signet's own validation refuses. A correction that lost its link to the
// version it corrects looks like a second first one.
func unrooted(context.Context, *sql.Conn) (string, error) {
	return `SELECT record_id FROM records c WHERE (SELECT count(*) FROM revisions r WHERE r.record_id = c.record_id
		AND NOT EXISTS (SELECT 1 FROM revision_parents p WHERE p.revision_id = r.revision_id)) <> 1`, nil
}

func idSet(ctx context.Context, c *sql.Conn, query string) (map[string]bool, error) {
	rows, err := c.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}
