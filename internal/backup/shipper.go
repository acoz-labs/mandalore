package backup

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/acoz-labs/mandalore/internal/serverdb"
)

// Source is one database the shipper backs up: a stream.
type Source struct {
	Stream string // "server" or a signet slug
	Path   string // the database file
	// Writer is the database's single-writer pool. A transaction on it
	// holds SQLite's write lock (BEGIN IMMEDIATE), so no process commits
	// while the shipper seals or checkpoints.
	Writer *sql.DB
	// Newest reads the newest write inside the shipper's lock: a signet's
	// newest writes row. Nil for server.db, which has none.
	Newest func(ctx context.Context, tx *sql.Tx) (id string, at int64, err error)
	// Files guards the database's files (#451). Verify reports when the WAL
	// or shared-memory file at its path is no longer the one the server
	// holds open, given the -wal the shipper opened or nil. The shipper asks
	// under the write lock before it reads the WAL by path, and again for
	// each WAL file it opens, so it never seals another process's WAL into
	// the server's generation. DatabaseStamp is the size and time of the
	// database file the server holds, read without its path, so a database
	// file deleted under the server doesn't stop the backup, which then
	// holds the only other copy of the saves made since. Nil checks nothing
	// and reads the path. Guarded opens the shipper's own connections, which
	// refuse a database whose files changed since the server opened it (#506).
	Files interface {
		Verify(wal *os.File) error
		Guarded(dsn string) *sql.DB
		DatabaseStamp() (size, modTime int64, err error)
	}
}

// Shipper backs up one stream. Its rules (docs/changes/283-sqlite-storage
// /plan.md, PR 4):
//   - Every segment seal and every checkpoint runs under the database's
//     write lock, so the WAL it reads is stable and the newest write it
//     records is exactly what the sealed frames hold. A snapshot records
//     its point and pins it under the lock, then reads its pages through
//     the pin and seals them outside it (#312 PR 1, #450; see Start).
//   - Checkpoints are PASSIVE, on a dedicated connection with no
//     transaction, while the writer connection holds BEGIN IMMEDIATE. One
//     counts as complete only with busy 0 and every WAL frame
//     checkpointed. RESTART and TRUNCATE are never used.
//   - Each poll checks continuity: the same salts with frames continuing
//     the recorded checksum, or a WAL restart after a complete checkpoint.
//     Anything else starts a new generation; nothing ships across a gap.
//   - Sealed objects wait in a spool; each destination uploads in order
//     and has a backlog cap. A save never waits on any of this.
type Shipper struct {
	cfg   Config
	keys  Keys
	state *serverdb.Store
	src   Source
	now   func() time.Time
	cap   int64

	ckpt *sql.DB // dedicated checkpoint connection

	// pin holds a read transaction on the WAL at the last sealed frame, as
	// Litestream does. While it holds, no other process's checkpoint can
	// copy past it or restart or truncate the WAL, so unsealed frames stay
	// in the WAL. It is renewed after every seal, after our own complete
	// checkpoint (when it no longer holds the WAL, so a restart can go on),
	// and by Start at its snapshot's point, where the snapshot reads its
	// pages through it, so no checkpoint writes into what is being read.
	pinDB *sql.DB
	pin   *sql.Tx

	uploadMu     sync.Mutex  // one upload at a time
	prunePending atomic.Bool // a new generation started; prune after upload

	storesMu sync.Mutex
	stores   map[string]Store // each destination's, kept open between uploads

	failMu  sync.Mutex
	failing map[string]*Failing // by destination, in memory only (#391)

	mu         sync.Mutex
	generation string
	nextSeq    uint64
	prev       string
	pos        walPosition
	marked     bool // pos's WAL was fully sealed and checkpointed
	// markedFile is the database file's size and modification time when
	// the mark was set. A WAL restart after our own complete checkpoint
	// leaves the file untouched; a foreign checkpoint, which may have
	// copied frames we never sealed, writes it. So a restart counts as
	// continuous only while the file is as marked.
	markedFile fileStamp
}

type fileStamp struct {
	size    int64
	modTime int64
}

// stamp reads the database file's stamp: the file the server holds, when
// Files can say, or the one at the path.
func (s *Shipper) stamp() (fileStamp, error) {
	if s.src.Files != nil {
		size, mod, err := s.src.Files.DatabaseStamp()
		return fileStamp{size, mod}, err
	}
	info, err := os.Stat(s.src.Path)
	if err != nil {
		return fileStamp{}, err
	}
	return fileStamp{info.Size(), info.ModTime().UnixNano()}, nil
}

// Test hooks.
var (
	// beforeCheckpoint runs inside the write lock, just before the
	// checkpoint; a test proves no write can commit then.
	beforeCheckpoint func(ctx context.Context)
	// afterCheckpoint runs just after the checkpoint, still inside the
	// write lock; the snapshot measurement times the checkpoint's share.
	afterCheckpoint func()
	// afterSnapshotLock runs when Start has released the write lock and
	// before it reads the pages; a test writes and checkpoints there.
	afterSnapshotLock func()
	// lockHeld sees how long each hold of the write lock lasted, from
	// BEGIN IMMEDIATE to its rollback (the snapshot measurement).
	lockHeld func(time.Duration)
	// spoolWrite writes a spool object durably; a test fails it midway.
	spoolWrite = writeSynced
	// openStore opens a destination; a test swaps in one that fails.
	openStore = func(d Destination, k Keys) (Store, error) { return d.OpenWith(k.Lookup) }
	// afterDrillDir sees the drill's temporary directory.
	afterDrillDir func(dir string)
	// afterSpool fails just after the spool holds a new object, as a crash
	// there would.
	afterSpool func() error
)

// ErrSelfCheckpointing refuses a shipper for a writer whose connection
// checkpoints the database itself.
var ErrSelfCheckpointing = errors.New("the database checkpoints itself; a shipper must be its only checkpointer")

// NewShipper opens a stream's shipper. Call Start before anything else.
func NewShipper(cfg Config, keys Keys, state *serverdb.Store, src Source, now func() time.Time) (*Shipper, error) {
	if keys.Signing == nil {
		return nil, errors.New("a shipper needs the signing key")
	}
	// The shipper must be the database's only checkpointer: it seals every
	// committed frame before a checkpoint may pass it. Refuse a writer that
	// would checkpoint on its own (#446).
	var pages int
	if err := src.Writer.QueryRow("PRAGMA wal_autocheckpoint").Scan(&pages); err != nil {
		return nil, err
	}
	if pages != 0 {
		return nil, ErrSelfCheckpointing
	}
	if now == nil {
		now = time.Now
	}
	if err := os.MkdirAll(filepath.Join(cfg.SpoolDir, src.Stream), 0700); err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("mode", "rw") // never create a database at a vacated path (#451)
	q.Add("_pragma", "busy_timeout(0)")
	q.Add("_pragma", "wal_autocheckpoint(0)")
	file := "file:" + (&url.URL{Path: src.Path}).EscapedPath() + "?"
	open := func(dsn string) (*sql.DB, error) { return sql.Open("sqlite", dsn) }
	if src.Files != nil {
		open = func(dsn string) (*sql.DB, error) { return src.Files.Guarded(dsn), nil }
	}
	ckpt, err := open(file + q.Encode())
	if err != nil {
		return nil, err
	}
	ckpt.SetMaxOpenConns(1)
	pinDB, err := open(file + readOnlyQuery)
	if err != nil {
		ckpt.Close()
		return nil, err
	}
	pinDB.SetMaxOpenConns(1)
	// Both connections open now, while the files at the path are the
	// server's, and their pools keep them: opened later, after a database
	// file was replaced, either would pair the new file with the server's
	// WAL (#451). Defence in depth: every use already follows a passing
	// verify under the write lock, which refuses another file at the path.
	for _, db := range []*sql.DB{ckpt, pinDB} {
		var n int
		if err := db.QueryRow("SELECT count(*) FROM sqlite_schema").Scan(&n); err != nil {
			ckpt.Close()
			pinDB.Close()
			return nil, err
		}
	}
	return &Shipper{cfg: cfg, keys: keys, state: state, src: src, now: now, cap: cfg.spoolCap(), ckpt: ckpt, pinDB: pinDB}, nil
}

// Close releases the pin and the shipper's connections.
func (s *Shipper) Close() error {
	s.releasePin()
	errs := []error{s.pinDB.Close(), s.ckpt.Close()}
	s.storesMu.Lock()
	for _, st := range s.stores {
		errs = append(errs, st.Close())
	}
	s.stores = nil
	s.storesMu.Unlock()
	return errors.Join(errs...)
}

// store returns a destination's store, opened once and kept: a remote
// store holds its connection between uploads and reconnects on its own.
func (s *Shipper) store(d Destination) (Store, error) {
	s.storesMu.Lock()
	defer s.storesMu.Unlock()
	if st, ok := s.stores[d.Name]; ok {
		return st, nil
	}
	st, err := openStore(d, s.keys)
	if err != nil {
		return nil, err
	}
	if s.stores == nil {
		s.stores = map[string]Store{}
	}
	s.stores[d.Name] = st
	return st, nil
}

func (s *Shipper) releasePin() {
	if s.pin != nil {
		s.pin.Rollback()
		s.pin = nil
	}
}

// renewPin moves the pin to the database's current end. The caller holds
// the write lock, so that end is exactly what was just sealed or
// checkpointed.
func (s *Shipper) renewPin(ctx context.Context) error {
	s.releasePin()
	tx, err := s.pinDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	var n int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema").Scan(&n); err != nil {
		tx.Rollback()
		return err
	}
	s.pin = tx
	return nil
}

// Generation is the stream's current generation.
func (s *Shipper) Generation() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.generation
}

func newGeneration(now time.Time) string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return fmt.Sprintf("g%020d-%s", now.UnixNano(), hex.EncodeToString(b[:]))
}

// locked runs fn under the database's write lock and releases it without
// committing anything.
func (s *Shipper) locked(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.src.Writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if lockHeld != nil {
		start := time.Now()
		defer func() { lockHeld(time.Since(start)) }()
	}
	defer tx.Rollback()
	if err := s.verify(nil); err != nil {
		return err
	}
	return fn(tx)
}

// verify refuses work on a database whose files changed under the server.
func (s *Shipper) verify(wal *os.File) error {
	if s.src.Files == nil {
		return nil
	}
	if err := s.src.Files.Verify(wal); err != nil {
		return fmt.Errorf("%w: %w", errFilesChanged, err)
	}
	return nil
}

// checkpoint runs a PASSIVE checkpoint on the dedicated connection. The
// caller holds the write lock. It reports whether every frame was copied.
func (s *Shipper) checkpoint(ctx context.Context) (bool, error) {
	if beforeCheckpoint != nil {
		beforeCheckpoint(ctx)
	}
	var busy, log, done int
	if err := s.ckpt.QueryRowContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)").Scan(&busy, &log, &done); err != nil {
		return false, err
	}
	if afterCheckpoint != nil {
		afterCheckpoint()
	}
	return busy == 0 && log == done, nil
}

// Start begins a new generation. Under the write lock it runs a complete
// checkpoint, records the WAL point and the newest write, and pins a read
// transaction there; after a complete checkpoint with no writer able to
// commit, the file is exactly the database at that point, page for page,
// so segments replay onto it. Its pages are then read through the pin
// (snapshotPages: never by opening the file, #450), sealed and spooled
// after the lock is released, so saves go on meanwhile: the pin's read
// transaction keeps every checkpoint, ours or another process's, from
// copying a later frame into the file until the pin moves (a checkpoint
// can't write past an open reader's point), so the file stays as it was
// at the recorded point. Segment sealing waits on s.mu as before. The
// generation and position change only once the spool holds the snapshot.
// A server always starts a new generation, which covers whatever
// happened while it was down.
func (s *Shipper) Start(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for attempt := 0; ; attempt++ {
		var h Header
		var pos walPosition
		var mark fileStamp
		started := false
		err := s.locked(ctx, func(tx *sql.Tx) error {
			// The pin would hold back the checkpoint a snapshot needs; the
			// write lock covers the WAL meanwhile.
			s.releasePin()
			complete, err := s.checkpoint(ctx)
			if err != nil || !complete {
				return err
			}
			if pos, err = s.walEnd(s.src.Path + "-wal"); err != nil {
				return err
			}
			h = Header{Stream: s.src.Stream, Generation: newGeneration(s.now()), Seq: 0, Kind: KindSnapshot, Prev: zeroHash,
				PageSize: pos.PageSize, Salt1: pos.Salt1, Salt2: pos.Salt2, Frame: pos.Frame}
			if err := s.newest(ctx, tx, &h); err != nil {
				return err
			}
			if mark, err = s.stamp(); err != nil {
				return err
			}
			if err := s.renewPin(ctx); err != nil {
				return err
			}
			started = true
			return nil
		})
		if err != nil {
			return err
		}
		if started {
			if afterSnapshotLock != nil {
				afterSnapshotLock()
			}
			data, err := snapshotPages(ctx, s.pin, h.PageSize)
			if err != nil {
				return err
			}
			if err := s.sealAndSpool(h, data); err != nil {
				return err
			}
			s.generation, s.pos, s.marked, s.markedFile = h.Generation, pos, true, mark
			if err := s.saveState(ctx); err != nil {
				return err
			}
			// Old generations are pruned by the next upload, outside the
			// lock and off the start: a slow destination never holds up
			// sealing, a snapshot or the server's start.
			s.prunePending.Store(true)
			return nil
		}
		if attempt == 50 {
			return errors.New("a reader kept the checkpoint from completing; no snapshot taken")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// walEnd is the position at the end of a WAL that has just been fully
// checkpointed: its salts and committed frame count.
func (s *Shipper) walEnd(path string) (walPosition, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return walPosition{}, nil
	}
	if err != nil {
		return walPosition{}, err
	}
	defer f.Close()
	if err := s.verify(f); err != nil {
		return walPosition{}, err
	}
	h, err := readWALHeader(f)
	if errors.Is(err, errNoWAL) {
		return walPosition{}, nil
	}
	if err != nil {
		return walPosition{}, err
	}
	frames, ck, err := readCommitted(f, h, 0, h.Checksum)
	if err != nil {
		return walPosition{}, err
	}
	return walPosition{Salt1: h.Salt1, Salt2: h.Salt2, Frame: uint32(len(frames)), Checksum: ck, PageSize: h.PageSize}, nil
}

func (s *Shipper) newest(ctx context.Context, tx *sql.Tx, h *Header) error {
	h.SealedAt = s.now().UnixNano()
	if s.src.Newest == nil {
		return nil
	}
	id, at, err := s.src.Newest(ctx, tx)
	if err != nil {
		return err
	}
	h.WriteID, h.WriteAt = id, at
	return nil
}

// Poll seals every committed frame not yet sealed, under the write lock,
// and reports how many it sealed. A break in continuity starts a new
// generation instead.
func (s *Shipper) Poll(ctx context.Context) (int, error) {
	s.mu.Lock()
	n, broke, err := 0, false, error(nil)
	err = s.locked(ctx, func(tx *sql.Tx) error {
		var e error
		n, broke, e = s.sealNew(ctx, tx)
		return e
	})
	if err == nil && n > 0 {
		err = s.saveState(ctx)
	}
	s.mu.Unlock()
	if err == nil && broke {
		return 0, s.Start(ctx)
	}
	return n, err
}

// Checkpoint seals every committed frame and checkpoints, all under one
// write lock. Only a complete checkpoint records the WAL as fully sealed
// and checkpointed, the mark that lets the next WAL restart continue the
// generation.
func (s *Shipper) Checkpoint(ctx context.Context) (bool, error) {
	s.mu.Lock()
	var complete, broke bool
	err := s.locked(ctx, func(tx *sql.Tx) error {
		var err error
		if _, broke, err = s.sealNew(ctx, tx); err != nil || broke {
			return err
		}
		if complete, err = s.checkpoint(ctx); err != nil || !complete {
			return err
		}
		s.marked = true
		if s.markedFile, err = s.stamp(); err != nil {
			return err
		}
		return s.renewPin(ctx)
	})
	if err == nil && !broke {
		err = s.saveState(ctx)
	}
	s.mu.Unlock()
	if err == nil && broke {
		return false, s.Start(ctx)
	}
	return complete, err
}

// sealNew reads the WAL under the lock and seals its new committed frames.
// It reports a break in continuity rather than sealing across one.
func (s *Shipper) sealNew(ctx context.Context, tx *sql.Tx) (int, bool, error) {
	if s.generation == "" {
		return 0, true, nil
	}
	path := s.src.Path + "-wal"
	// An emptied or deleted WAL lost nothing only after our own complete
	// checkpoint, and only if nothing else has written the file since.
	gone := func() (int, bool, error) {
		if !s.marked {
			return 0, s.pos.Frame > 0, nil
		}
		now, err := s.stamp()
		if err != nil {
			return 0, false, err
		}
		return 0, now != s.markedFile, nil
	}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return gone()
	}
	if err != nil {
		return 0, false, err
	}
	defer f.Close()
	if err := s.verify(f); err != nil {
		return 0, false, err
	}
	h, err := readWALHeader(f)
	info, statErr := f.Stat()
	if errors.Is(err, errNoWAL) {
		return gone()
	}
	if err != nil {
		return 0, true, nil
	}
	if statErr != nil {
		return 0, false, statErr
	}
	frameSize := int64(walFrameHeaderSize) + int64(h.PageSize)
	var after uint32
	var from [2]uint32
	switch {
	case s.pos.PageSize != 0 && h.PageSize != s.pos.PageSize:
		return 0, true, nil
	case h.Salt1 == s.pos.Salt1 && h.Salt2 == s.pos.Salt2 && s.pos.Salt1|s.pos.Salt2 != 0:
		if info.Size() < walHeaderSize+int64(s.pos.Frame)*frameSize {
			return 0, true, nil // a shorter WAL under the same salts
		}
		after, from = s.pos.Frame, s.pos.Checksum
	case s.marked:
		// A restart after our complete checkpoint continues the generation,
		// but only if nothing else has checkpointed into the file since.
		now, err := s.stamp()
		if err != nil {
			return 0, false, err
		}
		if now != s.markedFile {
			return 0, true, nil
		}
		after, from = 0, h.Checksum
	default:
		return 0, true, nil
	}
	frames, ck, err := readCommitted(f, h, after, from)
	if err != nil {
		return 0, false, err
	}
	if len(frames) == 0 {
		// Under the write lock no transaction is in progress; frames past
		// the last commit are a rolled-back transaction's, not the log.
		return 0, false, nil
	}
	var payload []byte
	for _, fr := range frames {
		payload = append(payload, fr.Raw...)
	}
	next := walPosition{Salt1: h.Salt1, Salt2: h.Salt2, Frame: after + uint32(len(frames)), Checksum: ck, PageSize: h.PageSize}
	hd := Header{Stream: s.src.Stream, Generation: s.generation, Seq: s.nextSeq, Kind: KindSegment, Prev: s.prev,
		PageSize: h.PageSize, Salt1: next.Salt1, Salt2: next.Salt2, Frame: next.Frame}
	if err := s.newest(ctx, tx, &hd); err != nil {
		return 0, false, err
	}
	if err := s.sealAndSpool(hd, payload); err != nil {
		return 0, false, err
	}
	// The mark clears as soon as a poll sees a frame after the marked one.
	s.pos, s.marked = next, false
	return len(frames), false, s.renewPin(ctx)
}

// writeSynced writes a file and flushes it to disk before closing it.
func writeSynced(name string, data []byte, perm os.FileMode) error {
	f, err := os.OpenFile(name, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

// syncDir makes a directory's entries durable; a test records its calls.
var syncDir = func(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// sealAndSpool seals an object and writes it to the spool. It advances the
// chain only once the spool holds the object.
func (s *Shipper) sealAndSpool(h Header, payload []byte) error {
	data, sum, err := seal(h, payload, s.keys.Signing, s.keys.Recipients)
	if err != nil {
		return err
	}
	p := filepath.Join(s.cfg.SpoolDir, filepath.FromSlash(ObjectName(h.Stream, h.Generation, h.Seq)))
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		return err
	}
	tmp := p + ".partial"
	if err := spoolWrite(tmp, data, 0600); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		return err
	}
	// The object and its name are on disk before anything may checkpoint
	// past the frames it holds: the spool is the only copy until upload.
	// A generation's first object also made its folder, and maybe the
	// stream's, so their entries are synced in their parents too.
	dirs := []string{filepath.Dir(p)}
	if h.Seq == 0 {
		dirs = append(dirs, filepath.Dir(filepath.Dir(p)), s.cfg.SpoolDir)
	}
	for _, dir := range dirs {
		if err := syncDir(dir); err != nil {
			return err
		}
	}
	if afterSpool != nil {
		if err := afterSpool(); err != nil {
			return err // a crash after the spool holds the object
		}
	}
	s.prev, s.nextSeq = sum, h.Seq+1
	return nil
}

func (s *Shipper) saveState(ctx context.Context) error {
	_, err := s.state.DB.Writer.ExecContext(ctx, `INSERT INTO backup_streams (stream, generation, next_seq, prev, salt1, salt2, frame,
		checksum1, checksum2, page_size, marked, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (stream) DO UPDATE SET generation = excluded.generation, next_seq = excluded.next_seq, prev = excluded.prev,
		salt1 = excluded.salt1, salt2 = excluded.salt2, frame = excluded.frame, checksum1 = excluded.checksum1,
		checksum2 = excluded.checksum2, page_size = excluded.page_size, marked = excluded.marked, updated_at = excluded.updated_at`,
		s.src.Stream, s.generation, s.nextSeq, s.prev, s.pos.Salt1, s.pos.Salt2, s.pos.Frame, s.pos.Checksum[0], s.pos.Checksum[1],
		s.pos.PageSize, s.marked, s.now().UnixNano())
	return err
}

// ---- the spool and the destinations ----------------------------------------------

type spooled struct {
	name       string
	generation string
	seq        uint64
	size       int64
}

func (s *Shipper) spool() ([]spooled, error) {
	root := filepath.Join(s.cfg.SpoolDir, s.src.Stream)
	var out []spooled
	err := filepath.WalkDir(root, func(p string, e os.DirEntry, err error) error {
		if err != nil || e.IsDir() || strings.HasSuffix(p, ".partial") {
			return err
		}
		rel, err := filepath.Rel(s.cfg.SpoolDir, p)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(rel)
		_, gen, seq, ok := parseName(name)
		if !ok {
			return nil
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		out = append(out, spooled{name, gen, seq, info.Size()})
		return nil
	})
	sort.Slice(out, func(i, j int) bool {
		if out[i].generation != out[j].generation {
			return out[i].generation < out[j].generation
		}
		return out[i].seq < out[j].seq
	})
	return out, err
}

// progress is where a destination stands: the generation it is in and the
// last sequence number it holds there (-1 none; -2 backlog dropped, so it
// needs a later generation from its snapshot).
type progress struct {
	generation string
	lastSeq    int64
}

const dropped = -2

func (s *Shipper) progressOf(ctx context.Context, dest string) (progress, error) {
	var p progress
	err := s.state.DB.Writer.QueryRowContext(ctx, "SELECT generation, last_seq FROM backup_progress WHERE stream = ? AND destination = ?", s.src.Stream, dest).Scan(&p.generation, &p.lastSeq)
	if errors.Is(err, sql.ErrNoRows) {
		return progress{lastSeq: -1}, nil
	}
	return p, err
}

func (s *Shipper) setProgress(ctx context.Context, dest string, p progress) error {
	_, err := s.state.DB.Writer.ExecContext(ctx, `INSERT INTO backup_progress (stream, destination, generation, last_seq) VALUES (?, ?, ?, ?)
		ON CONFLICT (stream, destination) DO UPDATE SET generation = excluded.generation, last_seq = excluded.last_seq`, s.src.Stream, dest, p.generation, p.lastSeq)
	return err
}

func (s *Shipper) setState(ctx context.Context, dest, state string, seq *uint64, snapshot bool) error {
	var last any
	if seq != nil {
		last = int64(*seq)
	}
	var snap any
	if snapshot {
		snap = s.now().UnixNano()
	}
	_, err := s.state.DB.Writer.ExecContext(ctx, `INSERT INTO backup_state (stream, destination, last_segment, last_snapshot_at, state) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (stream, destination) DO UPDATE SET state = excluded.state,
		last_segment = coalesce(excluded.last_segment, backup_state.last_segment),
		last_snapshot_at = coalesce(excluded.last_snapshot_at, backup_state.last_snapshot_at)`, s.src.Stream, dest, last, snap, state)
	return err
}

// MarkFailing records every destination of the stream as failing, for a
// seal or snapshot that failed with cause: nothing new reaches any destination until
// the stream seals again, and an upload of what is already spooled must
// not report it shipped meanwhile.
func (s *Shipper) MarkFailing(ctx context.Context, cause error) error {
	failure := errSealFailing
	if errors.Is(cause, errFilesChanged) {
		failure = errFilesChanged
	}
	var errs []error
	for _, d := range s.cfg.Destinations {
		s.recordFailure(newFailure(d, failure))
		errs = append(errs, s.setState(ctx, d.Name, "failing", nil, false))
	}
	return errors.Join(errs...)
}

// Failing is a destination's failure since it last shipped: the latest
// failure, or a recent auth one (see recordFailure), when the first
// began, and how many attempts have failed.
type Failing struct {
	Failure  Failure
	Since    time.Time
	Attempts int
	authAt   time.Time // the last attempt that failed for auth
}

// Destinations lists the stream's destinations, in configuration order.
func (s *Shipper) Destinations() []Destination { return s.cfg.Destinations }

// Failing reports a destination's failure since it last shipped; ok is
// false once it ships again. It is kept in memory only.
func (s *Shipper) Failing(dest string) (f Failing, ok bool) {
	s.failMu.Lock()
	defer s.failMu.Unlock()
	if p := s.failing[dest]; p != nil {
		return *p, true
	}
	return Failing{}, false
}

// Retries counts a destination's operations that succeeded on a fresh
// connection after its kept one was found closed (SFTP only).
func (s *Shipper) Retries(dest string) uint64 {
	s.storesMu.Lock()
	st := s.stores[dest]
	s.storesMu.Unlock()
	if r, ok := st.(interface{ Retries() uint64 }); ok {
		return r.Retries()
	}
	return 0
}

func (s *Shipper) recordFailure(f *Failure) {
	s.failMu.Lock()
	defer s.failMu.Unlock()
	if s.failing == nil {
		s.failing = map[string]*Failing{}
	}
	p := s.failing[f.Destination]
	if p == nil {
		p = &Failing{Since: s.now()}
		s.failing[f.Destination] = p
	}
	// An auth failure isn't replaced by a network or timeout one for
	// authSticks after the last attempt that failed for auth: OpenSSH 9.8
	// and later penalise an address after a refused key (up to 10 minutes)
	// and drop its connections meanwhile, so a refused key would otherwise
	// read as network on most attempts (#391 code review). Any other
	// class replaces it, and so does a network failure once the auth one
	// is that old: the key may have been fixed and the host gone down.
	now := s.now()
	if f.Class == ClassAuth {
		p.authAt = now
	}
	held := p.Failure.Class == ClassAuth && (f.Class == ClassNetwork || f.Class == ClassTimeout) && now.Sub(p.authAt) < authSticks
	if !held {
		p.Failure = *f
	}
	p.Attempts++
}

// authSticks is how long an auth failure holds against later network or
// timeout ones: longer than OpenSSH's largest default penalty.
const authSticks = 15 * time.Minute

func (s *Shipper) recordShipped(dest string) {
	s.failMu.Lock()
	defer s.failMu.Unlock()
	delete(s.failing, dest)
}

// needs reports whether a destination still needs a spooled object.
func needs(p progress, o spooled) bool {
	switch {
	case o.generation > p.generation:
		return true
	case o.generation < p.generation || p.lastSeq == dropped:
		return false
	}
	return int64(o.seq) > p.lastSeq
}

// Upload ships the spool to every destination in order. A failing
// destination never blocks the others or a save; past its backlog cap its
// backlog is dropped and it waits for a new generation, which starts as
// soon as it answers again. A destination new to the stream waits for one
// the same way.
func (s *Shipper) Upload(ctx context.Context) error {
	s.uploadMu.Lock()
	defer s.uploadMu.Unlock()
	return s.upload(ctx, true)
}

func (s *Shipper) upload(ctx context.Context, mayStart bool) error {
	objects, err := s.spool()
	if err != nil {
		return err
	}
	// Each destination uploads on its own, so a slow or stalled one never
	// holds back the others.
	type result struct {
		newGeneration bool
		failure, err  error
	}
	results := make([]result, len(s.cfg.Destinations))
	var wg sync.WaitGroup
	for i, d := range s.cfg.Destinations {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var r result
			r.newGeneration, r.failure, r.err = s.uploadTo(ctx, d, objects, mayStart)
			results[i] = r
		}()
	}
	wg.Wait()
	var failures, errs []error
	newGeneration := false
	for _, r := range results {
		newGeneration = newGeneration || r.newGeneration
		failures = append(failures, r.failure)
		errs = append(errs, r.err)
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	if err := s.trimSpool(ctx, objects); err != nil {
		return err
	}
	if s.prunePending.Swap(false) && !s.prune(ctx) {
		s.prunePending.Store(true) // a destination wasn't reached: next time
	}
	if newGeneration {
		if err := s.Start(ctx); err != nil {
			return err
		}
		return s.upload(ctx, false)
	}
	return errors.Join(failures...)
}

// uploadTo ships what one destination still needs. It reports whether the
// destination asks for a new generation, the destination's own failure
// (which makes it failing), and an error of the shipper's own state.
func (s *Shipper) uploadTo(ctx context.Context, d Destination, objects []spooled, mayStart bool) (bool, error, error) {
	newGeneration := false
	var failure error
	store, err := s.store(d)
	if err != nil {
		// A destination that can't open (its credentials missing) is
		// failing; the others still ship.
		if err := s.setState(ctx, d.Name, "failing", nil, false); err != nil {
			return false, nil, err
		}
		return false, s.failed(d, err), nil
	}
	p, err := s.progressOf(ctx, d.Name)
	if err != nil {
		return false, nil, err
	}
	if p.generation == "" {
		// New to the stream: it takes the current generation if the
		// spool still holds its snapshot, else it starts at the next one.
		p = progress{s.Generation(), dropped}
		for _, o := range objects {
			if o.generation == p.generation && o.seq == 0 {
				p.lastSeq = -1
			}
		}
		if err := s.setProgress(ctx, d.Name, p); err != nil {
			return false, nil, err
		}
	}
	if p.lastSeq == dropped && mayStart && p.generation >= s.Generation() {
		// Only a destination that accepts a write again gets a new
		// generation; a listing alone proves nothing.
		probe := s.src.Stream + "/.probe"
		if err := store.Put(ctx, probe, []byte("probe")); err == nil {
			store.Delete(ctx, probe)
			newGeneration = true
		}
	}
	if p.lastSeq == dropped && p.generation >= s.Generation() {
		// It holds nothing of the current generation and waits for the
		// next; until then it is failing, never shipped.
		if err := s.setState(ctx, d.Name, "failing", nil, false); err != nil {
			return false, nil, err
		}
		return newGeneration, s.failed(d, errWaitingNewGen), nil
	}
	// The current generation's snapshot isn't backlog: a destination
	// that answers always gets the chance to upload it, so a database
	// larger than the cap is still backed up.
	var backlog int64
	current := s.Generation()
	for _, o := range objects {
		if needs(p, o) && !(o.seq == 0 && o.generation == current) {
			backlog += o.size
		}
	}
	if backlog > s.cap {
		if err := s.setProgress(ctx, d.Name, progress{s.Generation(), dropped}); err != nil {
			return false, nil, err
		}
		if err := s.setState(ctx, d.Name, "failing", nil, false); err != nil {
			return false, nil, err
		}
		return false, s.failed(d, errBacklogDropped), nil
	}
	state := "shipped"
	for _, o := range objects {
		if !needs(p, o) {
			continue
		}
		if o.seq != 0 && o.generation != p.generation {
			continue // a later generation starts at its snapshot
		}
		data, err := os.ReadFile(filepath.Join(s.cfg.SpoolDir, filepath.FromSlash(o.name)))
		if err != nil {
			return false, nil, err
		}
		if err := store.Put(ctx, o.name, data); err != nil {
			state = "failing"
			failure = s.failed(d, err)
			break
		}
		p = progress{o.generation, int64(o.seq)}
		if err := s.setProgress(ctx, d.Name, p); err != nil {
			return false, nil, err
		}
		seq := o.seq
		if err := s.setState(ctx, d.Name, "pending", &seq, o.seq == 0); err != nil {
			return false, nil, err
		}
	}
	if err := s.setState(ctx, d.Name, state, nil, false); err != nil {
		return false, nil, err
	}
	if failure == nil {
		s.recordShipped(d.Name)
	}
	return newGeneration, failure, nil
}

// failed records a destination's failure and returns it.
func (s *Shipper) failed(d Destination, err error) *Failure {
	f := newFailure(d, err)
	s.recordFailure(f)
	return f
}

// trimSpool removes objects no destination still needs.
func (s *Shipper) trimSpool(ctx context.Context, objects []spooled) error {
	var all []progress
	for _, d := range s.cfg.Destinations {
		p, err := s.progressOf(ctx, d.Name)
		if err != nil {
			return err
		}
		all = append(all, p)
	}
	current := s.Generation()
	for _, o := range objects {
		needed := false
		for _, p := range all {
			if needs(p, o) {
				needed = true
			}
		}
		// The current generation's objects stay until every destination has
		// them; older ones go once nobody needs them.
		_ = current
		if !needed {
			if err := os.Remove(filepath.Join(s.cfg.SpoolDir, filepath.FromSlash(o.name))); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

// prune keeps the newest generations at every destination and deletes
// older ones whole, never the middle of a chain.
func (s *Shipper) prune(ctx context.Context) bool {
	keep := s.cfg.retain()
	reached := true
	for _, d := range s.cfg.Destinations {
		store, err := s.store(d)
		if err != nil {
			reached = false
			continue // pruned once it opens
		}
		names, err := store.List(ctx, s.src.Stream+"/")
		if err != nil {
			reached = false
			continue // an unreachable destination is pruned next time
		}
		gens := map[string][]string{}
		for _, n := range names {
			if _, g, _, ok := parseName(n); ok {
				gens[g] = append(gens[g], n)
			}
		}
		var order []string
		for g := range gens {
			order = append(order, g)
		}
		sort.Strings(order)
	generations:
		for i := 0; i+keep < len(order); i++ {
			for _, n := range gens[order[i]] {
				// A destination that refuses deletes (an append-only bucket
				// policy) keeps its old generations; the others still prune.
				if err := store.Delete(ctx, n); err != nil {
					break generations
				}
			}
		}
	}
	return reached
}
