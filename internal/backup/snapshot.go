package backup

import (
	"context"
	"database/sql"
	"fmt"
	"runtime"
)

// snapshotPages reads a database's pages through SQLite, in tx: the pin's
// read transaction at the snapshot's point (#450). After Start's complete
// checkpoint they are the file's bytes, page for page. The server never
// opens the database file itself: closing any descriptor on it would drop
// every POSIX lock the process holds there, though its SQLite connections
// stay open, and an SQLite before 3.51.0 in another process could then
// delete the live WAL when it closed. walPageSize, when not zero, is the
// WAL's page size, which the database's must match.
// collectEvery bounds the garbage a snapshot leaves while it reads: the
// driver returns each page in a slice of its own, so without a collection
// the read peaks near twice the database's size (#450 review M1). With
// one every 64 MiB it peaks near the database's size plus 64 MiB; a
// collection with the snapshot's buffer as nearly all the live heap is
// cheap, as that buffer holds no pointers.
const collectEvery = 64 << 20

func snapshotPages(ctx context.Context, tx *sql.Tx, walPageSize uint32) ([]byte, error) {
	var count, size int64
	if err := tx.QueryRowContext(ctx, "PRAGMA page_count").Scan(&count); err != nil {
		return nil, err
	}
	if err := tx.QueryRowContext(ctx, "PRAGMA page_size").Scan(&size); err != nil {
		return nil, err
	}
	if size < 512 || size > 65536 || size&(size-1) != 0 || count < 1 {
		return nil, fmt.Errorf("snapshot: %d pages of %d bytes", count, size)
	}
	if walPageSize != 0 && int64(walPageSize) != size {
		return nil, fmt.Errorf("snapshot: page size %d, the WAL's %d", size, walPageSize)
	}
	rows, err := tx.QueryContext(ctx, "SELECT pgno, data FROM sqlite_dbpage('main') ORDER BY pgno")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return readPages(rows, count, size)
}

// pageRows is what readPages needs of the page table's rows; a test fakes
// it to check every refusal.
type pageRows interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
}

// readPages joins pages 1 to count, each size bytes, and refuses anything
// else rather than return a short snapshot.
func readPages(rows pageRows, count, size int64) ([]byte, error) {
	data := make([]byte, 0, count*size)
	var n int64
	for rows.Next() {
		var pgno int64
		var page sql.RawBytes
		if err := rows.Scan(&pgno, &page); err != nil {
			return nil, err
		}
		n++
		if pgno != n || int64(len(page)) != size {
			return nil, fmt.Errorf("snapshot: page %d of %d bytes where page %d of %d was due", pgno, len(page), n, size)
		}
		data = append(data, page...)
		if len(data)%collectEvery == 0 {
			runtime.GC()
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if n != count {
		return nil, fmt.Errorf("snapshot: %d pages read of %d", n, count)
	}
	return data, nil
}
