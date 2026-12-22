package sqlstore

import (
	"os"
	"testing"
)

func TestFramesInUse(t *testing.T) {
	d, path := create(t, kind(Exec("CREATE TABLE b (x BLOB) STRICT")))
	defer d.Close()
	if n := FramesInUse(path + ".missing"); n != 0 {
		t.Fatalf("a missing WAL counts %d frames", n)
	}
	// SQLite's own count: a checkpoint's log column is the frames in the
	// WAL. Automatic checkpoints are off, so only these run.
	sqliteCount := func() int64 {
		var busy, log, done int64
		if err := d.Writer.QueryRowContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)").Scan(&busy, &log, &done); err != nil {
			t.Fatal(err)
		}
		return log
	}
	write := func(rows int) {
		for range rows {
			if _, err := d.Writer.ExecContext(ctx, "INSERT INTO b VALUES (randomblob(3000))"); err != nil {
				t.Fatal(err)
			}
		}
	}
	size := func() int64 {
		info, err := os.Stat(path + "-wal")
		if err != nil {
			t.Fatal(err)
		}
		return info.Size()
	}
	write(300)
	largest := size()
	// Each round restarts the WAL (the last checkpoint copied every frame
	// and no read is open), then writes fewer frames than the round before,
	// so frames from earlier generations lie past the end.
	for round, rows := range []int{200, 40, 3} {
		before := FramesInUse(path)
		if want := sqliteCount(); before != want || before == 0 {
			t.Fatalf("round %d: FramesInUse = %d, SQLite counts %d", round, before, want)
		}
		write(rows)
		got := FramesInUse(path)
		if got >= before {
			t.Fatalf("round %d: %d frames in use after a restart, %d before", round, got, before)
		}
		if want := sqliteCount(); got != want {
			t.Fatalf("round %d: FramesInUse = %d after a restart, SQLite counts %d", round, got, want)
		}
		if size() != largest {
			t.Fatalf("round %d: the WAL file changed size (%d, was %d); the test needs older frames left past the end", round, size(), largest)
		}
	}
	if err := os.WriteFile(path+"-wal", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if n := FramesInUse(path); n != 0 {
		t.Fatalf("an empty WAL counts %d frames", n)
	}
}
