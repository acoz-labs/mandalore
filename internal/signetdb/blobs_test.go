package signetdb

import (
	"bytes"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
)

// clock lets a test mark blobs in the past. The delete trigger always uses
// SQLite's real clock, so only marking can be moved.
type clock struct{ offset time.Duration }

func (c *clock) now() time.Time { return time.Now().Add(c.offset) }

const day = 24 * time.Hour

func put(t *testing.T, s *Store, data string) string {
	t.Helper()
	var hash string
	if _, err := s.Write(ctx, system(), func(w *Tx) (err error) {
		hash, err = w.PutBlob([]byte(data))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return hash
}

func sweep(t *testing.T, s *Store) SweepResult {
	t.Helper()
	r, err := s.SweepBlobs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func present(t *testing.T, s *Store, hash string) bool {
	t.Helper()
	_, err := s.Blob(ctx, hash)
	if err != nil && !errors.Is(err, ErrContentRemoved) {
		t.Fatal(err)
	}
	return err == nil
}

// referencing rows for each kind of liveness
const (
	scopeRow = "INSERT INTO attachments (attachment_id, scope, created_write) SELECT 'att-one', scope, '$W' FROM scopes"
	puckRows = "INSERT INTO pucks (puck_id, scope, created_write) SELECT 'puck-one', scope, '$W' FROM scopes; " +
		"INSERT INTO puck_blocks (block_id, puck_id, type, created_write) VALUES ('blk-one', 'puck-one', 'board', '$W')"
)

func TestBlobReadAndDeduplicate(t *testing.T) {
	s := newStore(t, Options{})
	a, b := put(t, s, "same"), put(t, s, "same")
	if a != b || count(t, s, "SELECT count(*) FROM blobs") != 1 {
		t.Fatal("blobs not deduplicated by hash")
	}
	got, err := s.Blob(ctx, a)
	if err != nil || !bytes.Equal(got, []byte("same")) {
		t.Fatalf("read %q, %v", got, err)
	}
	if _, err := s.Blob(ctx, strings.Repeat("0", 64)); !errors.Is(err, ErrContentRemoved) {
		t.Fatalf("missing blob reads %v", err)
	}
}

func TestBlobSizeLimit(t *testing.T) {
	s := newStore(t, Options{MaxBlobBytes: 8})
	if _, err := s.Write(ctx, system(), func(w *Tx) error { _, err := w.PutBlob(make([]byte, 9)); return err }); !errors.Is(err, ErrBlobTooLarge) {
		t.Fatalf("oversized blob: %v", err)
	}
	if _, err := (Options{MaxBlobBytes: MaxBlobBytesCeiling + 1}).store(nil); err == nil {
		t.Fatal("limit above the ceiling accepted")
	}
}

func TestSweepKeepsLiveAndRecentAndDeletesOld(t *testing.T) {
	c := &clock{offset: -31 * day}
	s := newStore(t, Options{Now: c.now})
	attached, coded, removed, drawn, erased, recent, old :=
		put(t, s, "attached"), put(t, s, "coded"), put(t, s, "removed"), put(t, s, "drawn"), put(t, s, "erased"), put(t, s, "recent"), put(t, s, "old")
	exec(t, s, scopeRow,
		"INSERT INTO attachment_versions (version_id, attachment_id, name, media_type, blob_sha256, write_id) VALUES ('atv-one', 'att-one', 'a.txt', 'text/plain', '"+attached+"', '$W')",
		"INSERT INTO chaincodes (chaincode_id, kind, title, origin, blob_sha256, created_write) VALUES ('chc-live', 'file', 't', 'supplied', '"+coded+"', '$W')",
		"INSERT INTO chaincodes (chaincode_id, kind, title, origin, blob_sha256, created_write) VALUES ('chc-gone', 'file', 't', 'supplied', '"+removed+"', '$W')",
		"INSERT INTO chaincode_removals (chaincode_id, reason, write_id) VALUES ('chc-gone', 'requested', '$W')")
	for _, q := range strings.Split(puckRows, "; ") {
		exec(t, s, q)
	}
	exec(t, s,
		"INSERT INTO board_files (block_id, file_id, blob_sha256) VALUES ('blk-one', 'file-a', '"+drawn+"')",
		"INSERT INTO board_files (block_id, file_id, blob_sha256) VALUES ('blk-one', 'file-b', '"+erased+"')",
		`INSERT INTO board_elements (block_id, element_id, version, version_nonce, is_deleted, element, seq) VALUES ('blk-one', 'el-a', 1, 1, 0, '{"fileId":"file-a"}', 1)`,
		`INSERT INTO board_elements (block_id, element_id, version, version_nonce, is_deleted, element, seq) VALUES ('blk-one', 'el-b', 2, 1, 1, '{"fileId":"file-b"}', 2)`)

	// First sweep, 31 days ago: marks the four dead blobs, deletes nothing.
	if r := sweep(t, s); r.Marked != 4 || r.Deleted != 0 {
		t.Fatalf("first sweep %+v", r)
	}
	// "recent" is re-marked as if it died yesterday.
	exec(t, s, "DELETE FROM blob_unreferenced WHERE sha256 = '"+recent+"'",
		"INSERT INTO blob_unreferenced (sha256, since) VALUES ('"+recent+"', "+itoa(time.Now().Add(-day).UnixNano())+")")
	c.offset = 0
	writes := count(t, s, "SELECT count(*) FROM writes")
	if r := sweep(t, s); r.Deleted != 3 {
		t.Fatalf("second sweep %+v", r)
	}
	for name, want := range map[string]bool{"attached": true, "coded": true, "drawn": true, "recent": true, "removed": false, "erased": false, "old": false} {
		hash := map[string]string{"attached": attached, "coded": coded, "removed": removed, "drawn": drawn, "erased": erased, "recent": recent, "old": old}[name]
		if present(t, s, hash) != want {
			t.Errorf("%s present = %v, want %v", name, !want, want)
		}
	}
	if count(t, s, "SELECT count(*) FROM writes WHERE via = 'system'") == 0 || count(t, s, "SELECT count(*) FROM writes") != writes+1 {
		t.Fatal("a deleting sweep must record one system write")
	}
	if r := sweep(t, s); r.Deleted != 0 {
		t.Fatalf("a repeated sweep deleted again: %+v", r)
	}
}

func TestReReferencedBlobSurvivesTheSweep(t *testing.T) {
	c := &clock{offset: -31 * day}
	s := newStore(t, Options{Now: c.now})
	hash := put(t, s, "comes back")
	sweep(t, s) // marked dead 31 days ago
	c.offset = 0
	if again := put(t, s, "comes back"); again != hash {
		t.Fatal("hash changed")
	}
	if r := sweep(t, s); r.Deleted != 0 || !present(t, s, hash) {
		t.Fatalf("re-referenced blob swept: %+v", r)
	}
}

func TestDatabaseRefusesBlobChangesOutsideTheSweepRule(t *testing.T) {
	c := &clock{offset: -31 * day}
	s := newStore(t, Options{Now: c.now})
	live, dying := put(t, s, "live"), put(t, s, "dying")
	exec(t, s, scopeRow, "INSERT INTO attachment_versions (version_id, attachment_id, name, media_type, blob_sha256, write_id) VALUES ('atv-one', 'att-one', 'a', 'text/plain', '"+live+"', '$W')")
	refused(t, s, "UPDATE blobs SET data = x'00'", "append-only")
	refused(t, s, "DELETE FROM blobs WHERE sha256 = '"+live+"'", "only a blob unreferenced for 30 days")
	refused(t, s, "DELETE FROM blobs WHERE sha256 = '"+dying+"'", "only a blob unreferenced for 30 days")
	// Marked 31 days ago, the dead blob may go; a forged mark on the live one doesn't help.
	sweep(t, s)
	exec(t, s, "INSERT INTO blob_unreferenced (sha256, since) VALUES ('"+live+"', 0)")
	refused(t, s, "DELETE FROM blobs WHERE sha256 = '"+live+"'", "only a blob unreferenced for 30 days")
	// A clock moved forward can't make a fresh mark old: the trigger uses SQLite's clock.
	fresh := put(t, s, "fresh")
	c.offset = 0
	sweep(t, s)
	c.offset = 31 * day
	if _, err := s.SweepBlobs(ctx); err == nil || !strings.Contains(err.Error(), "only a blob unreferenced for 30 days") {
		t.Fatalf("sweep with a forward clock: %v", err)
	}
	if !present(t, s, fresh) {
		t.Fatal("fresh blob deleted")
	}
}

func TestChainCodeTextGoesOnlyWithARemoval(t *testing.T) {
	s := newStore(t, Options{})
	exec(t, s,
		"INSERT INTO chaincodes (chaincode_id, kind, title, origin, created_write) VALUES ('chc-one', 'bookmark', 't', 'imported', '$W')",
		"INSERT INTO chaincode_text (chaincode_id, text) VALUES ('chc-one', 'text')")
	refused(t, s, "UPDATE chaincode_text SET text = 'other'", "append-only")
	refused(t, s, "DELETE FROM chaincode_text", "only a removed chain code")
	exec(t, s,
		"INSERT INTO chaincode_removals (chaincode_id, reason, write_id) VALUES ('chc-one', 'requested', '$W')",
		"DELETE FROM chaincode_text WHERE chaincode_id = 'chc-one'")
	if count(t, s, "SELECT count(*) FROM chaincodes") != 1 || count(t, s, "SELECT count(*) FROM chaincode_text") != 0 {
		t.Fatal("removal must keep the chain code and drop only its text")
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestReplaceCantRewriteABlob(t *testing.T) {
	s := newStore(t, Options{})
	hash := put(t, s, "content")
	refused(t, s, "INSERT OR REPLACE INTO blobs (sha256, size, data, created_at) VALUES ('"+hash+"', 1, x'00', 0)", "never replaced")
	if got, err := s.Blob(ctx, hash); err != nil || string(got) != "content" {
		t.Fatalf("blob rewritten: %q, %v", got, err)
	}
}

// An element restored and deleted again between two sweeps was live in
// between, so its blob's old mark must not survive.
func TestBoardImageUsedBetweenSweepsIsKept(t *testing.T) {
	c := &clock{offset: -31 * day}
	s := newStore(t, Options{Now: c.now})
	hash := put(t, s, "image")
	for _, q := range strings.Split(puckRows, "; ") {
		exec(t, s, q)
	}
	exec(t, s,
		"INSERT INTO board_files (block_id, file_id, blob_sha256) VALUES ('blk-one', 'file-a', '"+hash+"')",
		`INSERT INTO board_elements (block_id, element_id, version, version_nonce, is_deleted, element, seq) VALUES ('blk-one', 'el-a', 1, 1, 1, '{"fileId":"file-a"}', 1)`)
	sweep(t, s) // marked dead 31 days ago
	c.offset = 0
	exec(t, s, "UPDATE board_elements SET is_deleted = 0, version = 2 WHERE element_id = 'el-a'",
		"UPDATE board_elements SET is_deleted = 1, version = 3 WHERE element_id = 'el-a'")
	if r := sweep(t, s); r.Deleted != 0 || !present(t, s, hash) {
		t.Fatalf("image swept on a stale mark: %+v", r)
	}
}

func TestBlobStoredDirectlyAfterASweepLosesItsOldMark(t *testing.T) {
	c := &clock{offset: -31 * day}
	s := newStore(t, Options{Now: c.now})
	hash := put(t, s, "returns")
	sweep(t, s)
	c.offset = 0
	sweep(t, s) // deleted; its mark stays
	if present(t, s, hash) {
		t.Fatal("setup: blob not swept")
	}
	// A later import or migration may insert without PutBlob.
	exec(t, s, "INSERT INTO blobs (sha256, size, data, created_at) VALUES ('"+hash+"', 7, CAST('returns' AS BLOB), 0)")
	if r := sweep(t, s); r.Deleted != 0 || !present(t, s, hash) {
		t.Fatalf("re-stored blob swept on its old mark: %+v", r)
	}
}

func TestMalformedBoardElementDoesntBlockTheSweep(t *testing.T) {
	c := &clock{offset: -31 * day}
	s := newStore(t, Options{Now: c.now})
	hash := put(t, s, "old")
	for _, q := range strings.Split(puckRows, "; ") {
		exec(t, s, q)
	}
	exec(t, s, `INSERT INTO board_elements (block_id, element_id, version, version_nonce, is_deleted, element, seq) VALUES ('blk-one', 'el-bad', 1, 1, 0, 'not json', 1)`)
	sweep(t, s)
	c.offset = 0
	if r := sweep(t, s); r.Deleted != 1 || present(t, s, hash) {
		t.Fatalf("sweep with a malformed element: %+v", r)
	}
}

func TestUnreferencedMarksCantBeMovedOrFutureDated(t *testing.T) {
	s := newStore(t, Options{})
	hash := put(t, s, "dead")
	sweep(t, s)
	refused(t, s, "UPDATE blob_unreferenced SET since = 0", "never moved")
	refused(t, s, "INSERT INTO blob_unreferenced (sha256, since) VALUES ('x', "+itoa(time.Now().Add(day).UnixNano())+")", "future")
	if !present(t, s, hash) {
		t.Fatal("blob gone")
	}
}

// A hidden chain code's snapshot (#415) is live: the sweep never marks
// it, even 31 days on, and an old mark planted on it is cleared, not acted
// on. It isn't served while hidden, unless something else live names the
// same bytes, and is served again once unhidden.
func TestHiddenChaincodeKeepsItsSnapshot(t *testing.T) {
	c := &clock{offset: -31 * day}
	s := newStore(t, Options{Now: c.now})
	hidden, shared := put(t, s, "hidden"), put(t, s, "shared")
	exec(t, s,
		"INSERT INTO chaincodes (chaincode_id, kind, title, origin, blob_sha256, created_write) VALUES ('chc-hidden', 'file', 't', 'supplied', '"+hidden+"', '$W')",
		"INSERT INTO chaincodes (chaincode_id, kind, title, origin, blob_sha256, created_write) VALUES ('chc-shared-a', 'file', 't', 'supplied', '"+shared+"', '$W')",
		"INSERT INTO chaincodes (chaincode_id, kind, title, origin, blob_sha256, created_write) VALUES ('chc-shared-b', 'file', 't', 'supplied', '"+shared+"', '$W')",
		"INSERT INTO chaincode_hides (event_id, chaincode_id, action, reason, write_id) VALUES ('hide-one', 'chc-hidden', 'hide', 'r', '$W')",
		"INSERT INTO chaincode_hides (event_id, chaincode_id, action, reason, write_id) VALUES ('hide-shared', 'chc-shared-a', 'hide', 'r', '$W')")
	if r := sweep(t, s); r.Marked != 0 {
		t.Fatalf("a hidden chain code's blob was marked: %+v", r)
	}
	c.offset = 0
	exec(t, s, "INSERT INTO blob_unreferenced (sha256, since) VALUES ('"+hidden+"', "+itoa(time.Now().Add(-31*day).UnixNano())+")")
	if r := sweep(t, s); r.Deleted != 0 || r.Cleared != 1 || !present(t, s, hidden) {
		t.Fatalf("the sweep acted on a hidden chain code's blob: %+v", r)
	}
	if _, err := s.ServedBlob(ctx, hidden); !errors.Is(err, ErrSnapshotRemoved) {
		t.Fatalf("a hidden snapshot was served: %v", err)
	}
	if data, err := s.ServedBlob(ctx, shared); err != nil || string(data) != "shared" {
		t.Fatalf("bytes another live chain code names: %q %v", data, err)
	}
	exec(t, s, "INSERT INTO chaincode_hides (event_id, chaincode_id, parent_id, action, reason, write_id) VALUES ('hide-two', 'chc-hidden', 'hide-one', 'unhide', 'r', '$W')")
	if data, err := s.ServedBlob(ctx, hidden); err != nil || string(data) != "hidden" {
		t.Fatalf("an unhidden snapshot: %q %v", data, err)
	}
}
