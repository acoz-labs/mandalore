package backup

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"filippo.io/age"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

var ctx = context.Background()

type rig struct {
	t        *testing.T
	cfg      Config
	keys     Keys
	state    *serverdb.Store
	signet   *signetdb.Store
	path     string
	identity *age.X25519Identity
	offline  *age.X25519Identity
	seed     string
	ship     *Shipper
}

// newRig makes a signet, a server.db for backup state, keys in the
// environment, and a directory destination.
func newRig(t *testing.T, offline bool) *rig {
	t.Helper()
	dir := t.TempDir()
	r := &rig{t: t, path: filepath.Join(dir, "signet.db")}
	var err error
	if r.identity, err = age.GenerateX25519Identity(); err != nil {
		t.Fatal(err)
	}
	if r.offline, err = age.GenerateX25519Identity(); err != nil {
		t.Fatal(err)
	}
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	r.seed = base64.StdEncoding.EncodeToString(priv.Seed())
	t.Setenv("TEST_BACKUP_IDENTITY", r.identity.String())
	t.Setenv("TEST_BACKUP_SIGNING", r.seed)
	recipients := []string{r.identity.Recipient().String()}
	if offline {
		recipients = append(recipients, r.offline.Recipient().String())
	}
	r.cfg = Config{SpoolDir: filepath.Join(dir, "spool"), Recipients: recipients, VerificationKeys: []string{base64.StdEncoding.EncodeToString(pub)},
		IdentityEnv: "TEST_BACKUP_IDENTITY", SigningKeyEnv: "TEST_BACKUP_SIGNING", SpoolCapBytes: 64 << 20,
		Destinations: []Destination{{Name: "local", Kind: "directory", Path: filepath.Join(dir, "dest")}}}
	if err := r.cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if r.keys, err = r.cfg.LoadKeys(true); err != nil {
		t.Fatal(err)
	}
	if r.state, err = serverdb.Create(ctx, filepath.Join(dir, "server.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.state.Close() })
	if r.signet, err = signetdb.Create(ctx, r.path, signetdb.CreateInput{Name: "Synthetic", DeviceID: "device-server", DeviceLabel: "Server"}, signetdb.Options{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.signet.Close() })
	r.startShipper()
	return r
}

func newest(ctx context.Context, tx *sql.Tx) (string, int64, error) {
	var id string
	var at int64
	err := tx.QueryRowContext(ctx, "SELECT write_id, at FROM writes ORDER BY rowid DESC LIMIT 1").Scan(&id, &at)
	return id, at, err
}

func (r *rig) source() Source {
	return Source{Stream: "primary", Path: r.path, Writer: r.signet.Writer(), Newest: newest}
}

func (r *rig) startShipper() {
	r.t.Helper()
	if r.ship != nil {
		r.ship.Close()
	}
	var err error
	if r.ship, err = NewShipper(r.cfg, r.keys, r.state, r.source(), nil); err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { r.ship.Close() })
	if err := r.ship.Start(ctx); err != nil {
		r.t.Fatal(err)
	}
}

var entry int

// write saves one journal entry through s, as a client's write would.
func write(t *testing.T, s *signetdb.Store, summary string) {
	t.Helper()
	actor := "Owner"
	entry++
	id := fmt.Sprintf("entry-%06d", entry)
	if _, err := s.Write(ctx, signetdb.Provenance{DeviceID: "device-server", Actor: &actor, Harness: "test", Via: signetdb.ViaCLI}, func(w *signetdb.Tx) error {
		if _, err := w.ExecContext(ctx, "INSERT INTO journal_entries (entry_id, kind, summary, write_id) VALUES (?, 'note', ?, ?)", id, summary, w.WriteID); err != nil {
			return err
		}
		// As the engine does: item_ids is derived, and the drill checks it.
		_, err := w.ExecContext(ctx, "INSERT INTO item_ids (id, type) VALUES (?, 'journal')", id)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func (r *rig) poll() {
	r.t.Helper()
	if _, err := r.ship.Poll(ctx); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) upload() {
	r.t.Helper()
	if err := r.ship.Upload(ctx); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) store() Store {
	s, err := r.cfg.Destinations[0].Open()
	if err != nil {
		r.t.Fatal(err)
	}
	return s
}

// dump is a database's logical content: every table's rows, canonically
// encoded and sorted, hashed. It is the oracle a restore must match.
func dump(t *testing.T, path string) string {
	t.Helper()
	db, err := readOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, "SELECT name FROM sqlite_schema WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var n string
		rows.Scan(&n)
		tables = append(tables, n)
	}
	rows.Close()
	h := sha256.New()
	for _, table := range tables {
		set, err := tableRows(ctx, tx, table, "", 0)
		if err != nil {
			t.Fatal(err)
		}
		var list []string
		for row := range set {
			list = append(list, row)
		}
		sort.Strings(list)
		fmt.Fprintf(h, "%s\x1e%s\x1d", table, strings.Join(list, "\x1e"))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func newestWrite(t *testing.T, path string) string {
	t.Helper()
	db, err := readOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var id string
	if err := db.QueryRow("SELECT write_id FROM writes ORDER BY rowid DESC LIMIT 1").Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func restoreLatest(t *testing.T, r *rig) (string, Point, error) {
	t.Helper()
	out := filepath.Join(t.TempDir(), "restored.db")
	p, err := Restore(ctx, r.store(), "primary", r.keys, Target{}, out)
	return out, p, err
}

// ---- acceptance 3 -----------------------------------------------------------

// An encrypted backup restores in the drill: snapshot, segments across a
// checkpoint and a WAL restart, uploaded to a directory, restored and
// compared with the live signet.
func TestEncryptedBackupRestoresInTheDrill(t *testing.T) {
	r := newRig(t, true)
	for i := range 5 {
		write(t, r.signet, fmt.Sprintf("first batch %d", i))
	}
	r.poll()
	if ok, err := r.ship.Checkpoint(ctx); err != nil || !ok {
		t.Fatalf("checkpoint: %v %v", ok, err)
	}
	for i := range 5 {
		write(t, r.signet, fmt.Sprintf("after the restart %d", i))
	}
	r.poll()
	r.upload()
	res := Drill(ctx, r.cfg, r.keys, r.state, r.cfg.Destinations[0], "primary", r.path, true)
	if !res.OK || res.TablesHashed != len(governingWrite) || res.StateTables != "compared" || res.Point.Seq < 2 {
		t.Fatalf("drill: %+v", res)
	}
	out, p, err := restoreLatest(t, r)
	if err != nil {
		t.Fatal(err)
	}
	if dump(t, out) != dump(t, r.path) || p.WriteID != newestWrite(t, r.path) {
		t.Fatal("restore doesn't equal the live signet")
	}
	var health, msg string
	if err := r.state.DB.Reader.QueryRow("SELECT state, message FROM health WHERE check_name = 'backup drill local'").Scan(&health, &msg); err != nil || health != "ok" {
		t.Fatalf("health: %s %s %v", health, msg, err)
	}
	if strings.Contains(msg, "batch") {
		t.Fatal("a health message carries signet content")
	}
}

func TestServerDatabaseIsItsOwnStream(t *testing.T) {
	r := newRig(t, true)
	src := Source{Stream: "server", Path: filepath.Join(filepath.Dir(r.path), "server.db"), Writer: r.state.DB.Writer}
	s, err := NewShipper(r.cfg, r.keys, r.state, src, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := r.state.DB.Writer.Exec("INSERT INTO jobs_schedule (task, signet_slug, next_run_at) VALUES ('drill', '', 1)"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Upload(ctx); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "server.db")
	if _, err := Restore(ctx, r.store(), "server", r.keys, Target{}, out); err != nil {
		t.Fatal(err)
	}
	db, _ := readOnly(out)
	defer db.Close()
	var n int
	if err := db.QueryRow("SELECT count(*) FROM jobs_schedule").Scan(&n); err != nil || n != 1 {
		t.Fatalf("restored server.db: %d %v", n, err)
	}
	if res := Drill(ctx, r.cfg, r.keys, r.state, r.cfg.Destinations[0], "server", src.Path, false); res.Error != "" {
		t.Fatalf("server drill: %+v", res)
	}
}

// ---- the checkpoint rule -------------------------------------------------------

// The checkpoint runs while the write lock is held (no other connection can
// commit), on its own connection, and an incomplete PASSIVE result never
// counts as complete.
func TestCheckpointPlacement(t *testing.T) {
	r := newRig(t, true)
	write(t, r.signet, "before")
	other, err := sql.Open("sqlite", "file:"+r.path+"?_pragma=busy_timeout(0)")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	var lockErr error
	beforeCheckpoint = func(ctx context.Context) {
		_, lockErr = other.Exec("INSERT INTO devices (device_id, label) VALUES ('device-intruder', 'x')")
	}
	ok, err := r.ship.Checkpoint(ctx)
	beforeCheckpoint = nil
	if err != nil || !ok {
		t.Fatalf("checkpoint: %v %v", ok, err)
	}
	if lockErr == nil {
		t.Fatal("another connection committed during the checkpoint: it ran outside the write lock")
	}
	// A reader pinned at an old snapshot keeps PASSIVE from copying every
	// frame; that checkpoint isn't complete and records nothing.
	reader, err := readOnly(r.path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	tx, err := reader.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var n int
	tx.QueryRow("SELECT count(*) FROM writes").Scan(&n)
	write(t, r.signet, "after the reader")
	ok, err = r.ship.Checkpoint(ctx)
	if err != nil || ok || r.ship.marked {
		t.Fatalf("an incomplete checkpoint counted as complete: %v %v %v", ok, r.ship.marked, err)
	}
	tx.Rollback()
	if ok, err := r.ship.Checkpoint(ctx); err != nil || !ok || !r.ship.marked {
		t.Fatalf("checkpoint after the reader left: %v %v", ok, err)
	}
}

// ---- the oracle ------------------------------------------------------------------

// Random writes from two connections, with checkpoints, shipper and server
// restarts and a shipper killed mid-segment along the way. Every shipped
// point restores to exactly the database as it was at that point's write.
func TestRestoreToEveryShippedPoint(t *testing.T) {
	r := newRig(t, true)
	second, err := signetdb.Open(ctx, r.path, signetdb.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { second.Close() }()
	oracle := map[string]string{} // newest write ID → dump
	record := func() { oracle[newestWrite(t, r.path)] = dump(t, r.path) }
	record()
	rng := rand.New(rand.NewPCG(283, 4))
	for step := range 120 {
		switch k := rng.IntN(20); {
		case k < 8:
			write(t, r.signet, fmt.Sprintf("server write %d", step))
			record()
		case k < 13:
			write(t, second, fmt.Sprintf("second connection write %d", step))
			record()
		case k < 15:
			r.poll()
		case k < 17:
			if _, err := r.ship.Checkpoint(ctx); err != nil {
				t.Fatal(err)
			}
		case k == 17:
			r.upload()
		case k == 18:
			r.startShipper() // a shipper restart: a new generation
		default:
			// A shipper killed mid-segment: the spool write fails halfway.
			write(t, r.signet, fmt.Sprintf("write before the crash %d", step))
			record()
			spoolWrite = func(name string, data []byte, perm os.FileMode) error {
				os.WriteFile(name, data[:len(data)/2], perm)
				return errors.New("killed")
			}
			if _, err := r.ship.Poll(ctx); err == nil {
				t.Fatal("the killed seal reported success")
			}
			spoolWrite = os.WriteFile
			r.startShipper()
		}
	}
	r.poll()
	r.upload()
	names, err := r.store().List("primary/")
	if err != nil {
		t.Fatal(err)
	}
	restored := 0
	for _, n := range names {
		_, gen, seq, ok := parseName(n)
		if !ok {
			continue
		}
		out := filepath.Join(t.TempDir(), "p.db")
		p, err := Restore(ctx, r.store(), "primary", r.keys, Target{Generation: gen, Seq: &seq}, out)
		if err != nil {
			t.Fatalf("restore %s: %v", n, err)
		}
		want, ok := oracle[p.WriteID]
		if !ok {
			t.Fatalf("%s ends at write %s, which no commit recorded", n, p.WriteID)
		}
		if got := dump(t, out); got != want {
			t.Fatalf("%s doesn't restore to the database at write %s", n, p.WriteID)
		}
		restored++
	}
	if restored < 20 {
		t.Fatalf("only %d points restored", restored)
	}
}

// ---- continuity ------------------------------------------------------------------

func TestContinuityBreaksStartANewGeneration(t *testing.T) {
	cases := map[string]func(t *testing.T, r *rig){
		"another connection checkpoints with automatic checkpoints on": func(t *testing.T, r *rig) {
			write(t, r.signet, "unsealed")
			raw, err := sql.Open("sqlite", "file:"+r.path)
			if err != nil {
				t.Fatal(err)
			}
			defer raw.Close()
			if _, err := raw.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
				t.Fatal(err)
			}
			write(t, r.signet, "after the foreign checkpoint")
		},
		"the WAL is replaced": func(t *testing.T, r *rig) {
			write(t, r.signet, "sealed")
			r.poll()
			write(t, r.signet, "unsealed")
			raw, err := sql.Open("sqlite", "file:"+r.path)
			if err != nil {
				t.Fatal(err)
			}
			defer raw.Close()
			if _, err := raw.Exec("PRAGMA wal_checkpoint(RESTART)"); err != nil {
				t.Fatal(err)
			}
			write(t, r.signet, "into the replaced log")
		},
	}
	for name, breakIt := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, true)
			before := r.ship.Generation()
			breakIt(t, r)
			r.poll()
			if r.ship.Generation() == before {
				t.Fatal("no new generation after a break")
			}
			r.upload()
			out, _, err := restoreLatest(t, r)
			if err != nil || dump(t, out) != dump(t, r.path) {
				t.Fatalf("latest restore after a break: %v", err)
			}
		})
	}
	t.Run("a write while the server is down", func(t *testing.T) {
		r := newRig(t, true)
		write(t, r.signet, "before stopping")
		r.poll()
		r.upload()
		before := r.ship.Generation()
		r.ship.Close()
		r.signet.Close()
		other, err := signetdb.Open(ctx, r.path, signetdb.Options{})
		if err != nil {
			t.Fatal(err)
		}
		write(t, other, "while down")
		other.Close() // the last close checkpoints and deletes the WAL
		if r.signet, err = signetdb.Open(ctx, r.path, signetdb.Options{}); err != nil {
			t.Fatal(err)
		}
		r.ship = nil
		r.startShipper()
		if r.ship.Generation() == before {
			t.Fatal("a start must begin a new generation")
		}
		r.upload()
		out, _, err := restoreLatest(t, r)
		if err != nil || dump(t, out) != dump(t, r.path) {
			t.Fatalf("restore after downtime: %v", err)
		}
	})
}

// ---- tampering ---------------------------------------------------------------------

func TestRestoreRefusesTamperedObjects(t *testing.T) {
	setup := func(t *testing.T) (*rig, []string) {
		r := newRig(t, true)
		for i := range 3 {
			write(t, r.signet, fmt.Sprintf("entry %d", i))
			r.poll()
		}
		r.upload()
		names, err := r.store().List("primary/")
		if err != nil || len(names) != 4 {
			t.Fatalf("objects: %v %v", names, err)
		}
		return r, names
	}
	dest := func(r *rig) string { return r.cfg.Destinations[0].Path }
	for name, tamper := range map[string]func(t *testing.T, r *rig, names []string){
		"forged with another key": func(t *testing.T, r *rig, names []string) {
			_, other, _ := ed25519.GenerateKey(nil)
			_, gen, _, _ := parseName(names[2])
			data, _, err := seal(Header{Stream: "primary", Generation: gen, Seq: 2, Kind: KindSegment, Prev: zeroHash}, []byte("x"), other, r.keys.Recipients)
			if err != nil {
				t.Fatal(err)
			}
			os.WriteFile(filepath.Join(dest(r), names[2]), data, 0600)
		},
		"encrypted to the recipient but unsigned": func(t *testing.T, r *rig, names []string) {
			var out bytes.Buffer
			w, _ := age.Encrypt(&out, r.keys.Recipients...)
			w.Write([]byte(`{"format":1}`))
			w.Close()
			os.WriteFile(filepath.Join(dest(r), names[2]), out.Bytes(), 0600)
		},
		"content altered and re-encrypted": func(t *testing.T, r *rig, names []string) {
			// The recipients are public, so anyone can re-encrypt. The last
			// object has no successor whose chain link would notice, so only
			// the signature can tell.
			data, _ := os.ReadFile(filepath.Join(dest(r), names[3]))
			pr, err := age.Decrypt(bytes.NewReader(data), r.keys.Identities...)
			if err != nil {
				t.Fatal(err)
			}
			var plain bytes.Buffer
			plain.ReadFrom(pr)
			raw := plain.Bytes()
			raw[len(raw)-ed25519.SignatureSize-1] ^= 0xff
			var out bytes.Buffer
			w, _ := age.Encrypt(&out, r.keys.Recipients...)
			w.Write(raw)
			w.Close()
			os.WriteFile(filepath.Join(dest(r), names[3]), out.Bytes(), 0600)
		},
		"a dropped segment": func(t *testing.T, r *rig, names []string) {
			os.Remove(filepath.Join(dest(r), names[2]))
		},
		"two segments swapped": func(t *testing.T, r *rig, names []string) {
			a, _ := os.ReadFile(filepath.Join(dest(r), names[1]))
			b, _ := os.ReadFile(filepath.Join(dest(r), names[2]))
			os.WriteFile(filepath.Join(dest(r), names[1]), b, 0600)
			os.WriteFile(filepath.Join(dest(r), names[2]), a, 0600)
		},
		"a truncated object": func(t *testing.T, r *rig, names []string) {
			data, _ := os.ReadFile(filepath.Join(dest(r), names[2]))
			os.WriteFile(filepath.Join(dest(r), names[2]), data[:len(data)-40], 0600)
		},
		"an object from another stream": func(t *testing.T, r *rig, names []string) {
			_, gen, _, _ := parseName(names[2])
			data, _, err := seal(Header{Stream: "other", Generation: gen, Seq: 2, Kind: KindSegment, Prev: zeroHash}, []byte("x"), r.keys.Signing, r.keys.Recipients)
			if err != nil {
				t.Fatal(err)
			}
			os.WriteFile(filepath.Join(dest(r), names[2]), data, 0600)
		},
		"an object from another generation": func(t *testing.T, r *rig, names []string) {
			r.startShipper()
			write(t, r.signet, "next generation")
			r.poll()
			r.upload()
			all, _ := r.store().List("primary/")
			newest := all[len(all)-1]
			data, _ := os.ReadFile(filepath.Join(dest(r), newest))
			// The newer generation's segment, put in place of the older one's.
			os.WriteFile(filepath.Join(dest(r), names[2]), data, 0600)
			// Hide the newer generation so the older one is restored.
			_, gen, _, _ := parseName(newest)
			os.RemoveAll(filepath.Join(dest(r), "primary", gen))
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, names := setup(t)
			tamper(t, r, names)
			_, _, err := restoreLatest(t, r)
			if err == nil || !(errors.Is(err, ErrTampered) || errors.Is(err, ErrGap)) || !strings.Contains(err.Error(), "last verified point") {
				t.Fatalf("not refused with the last verified point: %v", err)
			}
		})
	}
	t.Run("the newest objects hidden", func(t *testing.T) {
		r, names := setup(t)
		os.Remove(filepath.Join(dest(r), names[3]))
		if _, _, err := restoreLatest(t, r); err != nil {
			t.Fatalf("a hidden tail restores (only the drill can tell): %v", err)
		}
		res := Drill(ctx, r.cfg, r.keys, r.state, r.cfg.Destinations[0], "primary", r.path, true)
		if res.OK || len(res.Mismatches) == 0 {
			t.Fatalf("the drill missed a hidden tail: %+v", res)
		}
	})
	t.Run("a wrong identity", func(t *testing.T) {
		r, _ := setup(t)
		wrong, _ := age.GenerateX25519Identity()
		keys := r.keys
		keys.Identities = []age.Identity{wrong}
		if _, err := Restore(ctx, r.store(), "primary", keys, Target{}, filepath.Join(t.TempDir(), "x.db")); !errors.Is(err, ErrTampered) {
			t.Fatalf("wrong identity: %v", err)
		}
	})
	t.Run("the offline identity alone restores", func(t *testing.T) {
		r, _ := setup(t)
		keys := r.keys
		keys.Identities = []age.Identity{r.offline}
		if _, err := Restore(ctx, r.store(), "primary", keys, Target{}, filepath.Join(t.TempDir(), "x.db")); err != nil {
			t.Fatalf("offline identity: %v", err)
		}
	})
}

// ---- the spool cap -------------------------------------------------------------------

type failingStore struct{ Store }

var errDown = errors.New("destination unreachable")

func (failingStore) Put(string, []byte) error          { return errDown }
func (failingStore) List(string) ([]string, error)     { return nil, errDown }
func (f failingStore) Get(name string) ([]byte, error) { return nil, errDown }

// A destination that always fails can't fill the disk or stop a save:
// past its cap its backlog is dropped, and once it answers again it starts
// on a new generation that restores.
func TestSpoolCapWithAFailingDestination(t *testing.T) {
	r := newRig(t, true)
	r.cfg.SpoolCapBytes = 1 << 20
	r.startShipper()
	down := true
	openStore = func(d Destination) (Store, error) {
		s, err := d.Open()
		if down {
			return failingStore{s}, err
		}
		return s, err
	}
	defer func() { openStore = func(d Destination) (Store, error) { return d.Open() } }()
	spoolSize := func() int64 {
		var n int64
		filepath.WalkDir(r.cfg.SpoolDir, func(p string, e os.DirEntry, err error) error {
			if err == nil && !e.IsDir() {
				if info, err := e.Info(); err == nil {
					n += info.Size()
				}
			}
			return nil
		})
		return n
	}
	for i := range 60 {
		write(t, r.signet, strings.Repeat(fmt.Sprintf("bulky entry %d ", i), 400)) // saves keep succeeding
		r.poll()
		if err := r.ship.Upload(ctx); err == nil {
			t.Fatal("upload to a dead destination succeeded")
		}
		if size := spoolSize(); size > r.cfg.SpoolCapBytes {
			t.Fatalf("spool %d bytes, over its cap", size)
		}
	}
	var state string
	r.state.DB.Reader.QueryRow("SELECT state FROM backup_state WHERE stream = 'primary' AND destination = 'local'").Scan(&state)
	if state != "failing" {
		t.Fatalf("destination state %q", state)
	}
	before := r.ship.Generation()
	down = false
	r.upload()
	if r.ship.Generation() == before {
		t.Fatal("a recovered destination didn't start a new generation")
	}
	out, _, err := restoreLatest(t, r)
	if err != nil || dump(t, out) != dump(t, r.path) {
		t.Fatalf("restore after recovery: %v", err)
	}
}

// ---- keys, retention, secrets ---------------------------------------------------------

func TestKeyRotationKeepsOlderGenerationsRestorable(t *testing.T) {
	r := newRig(t, true)
	write(t, r.signet, "under the first key")
	r.poll()
	r.upload()
	first := r.ship.Generation()
	oldKey := r.cfg.VerificationKeys[0]
	pub, priv, _ := ed25519.GenerateKey(nil)
	t.Setenv("TEST_BACKUP_SIGNING", base64.StdEncoding.EncodeToString(priv.Seed()))
	r.cfg.VerificationKeys = append(r.cfg.VerificationKeys, base64.StdEncoding.EncodeToString(pub))
	var err error
	if r.keys, err = r.cfg.LoadKeys(true); err != nil {
		t.Fatal(err)
	}
	r.startShipper() // a rotation starts a new generation
	write(t, r.signet, "under the second key")
	r.poll()
	r.upload()
	if r.ship.Generation() == first {
		t.Fatal("rotation didn't start a new generation")
	}
	if _, err := Restore(ctx, r.store(), "primary", r.keys, Target{Generation: first}, filepath.Join(t.TempDir(), "a.db")); err != nil {
		t.Fatalf("older generation with both keys: %v", err)
	}
	r.cfg.VerificationKeys = r.cfg.VerificationKeys[1:]
	keys, _ := r.cfg.LoadKeys(false)
	if _, err := Restore(ctx, r.store(), "primary", keys, Target{Generation: first}, filepath.Join(t.TempDir(), "b.db")); !errors.Is(err, ErrTampered) {
		t.Fatalf("older generation without its key: %v", err)
	}
	_ = oldKey
}

func TestRetentionKeepsWholeGenerations(t *testing.T) {
	r := newRig(t, true)
	r.cfg.RetainGenerations = 2
	for i := range 4 {
		r.startShipper()
		write(t, r.signet, fmt.Sprintf("generation %d", i))
		r.poll()
		r.upload()
	}
	r.startShipper() // the prune runs at a generation's start
	names, _ := r.store().List("primary/")
	gens := map[string]bool{}
	for _, n := range names {
		_, g, _, _ := parseName(n)
		gens[g] = true
	}
	if len(gens) > 2 {
		t.Fatalf("%d generations kept", len(gens))
	}
	if _, _, err := restoreLatest(t, r); err != nil {
		t.Fatal(err)
	}
}

// Destinations and the spool hold ciphertext only; no secret or content
// shows in them, in a drill result or in health.
func TestNoSecretOrContentLeaves(t *testing.T) {
	r := newRig(t, true)
	canary := "PLANTED-CANARY-283"
	write(t, r.signet, canary)
	r.poll()
	r.upload()
	write(t, r.signet, canary+" spooled")
	r.poll()
	res := Drill(ctx, r.cfg, r.keys, r.state, r.cfg.Destinations[0], "primary", r.path, true)
	raw, _ := json.Marshal(res)
	secrets := []string{canary, r.identity.String(), r.seed}
	for _, root := range []string{r.cfg.Destinations[0].Path, r.cfg.SpoolDir} {
		filepath.WalkDir(root, func(p string, e os.DirEntry, err error) error {
			if err != nil || e.IsDir() {
				return err
			}
			data, _ := os.ReadFile(p)
			for _, s := range secrets {
				if bytes.Contains(data, []byte(s)) || strings.Contains(p, s) {
					t.Errorf("%s holds a secret or content", p)
				}
			}
			return nil
		})
	}
	var health bytes.Buffer
	rows, _ := r.state.DB.Reader.Query("SELECT message FROM health")
	for rows.Next() {
		var m string
		rows.Scan(&m)
		health.WriteString(m)
	}
	rows.Close()
	for _, s := range secrets {
		if bytes.Contains(raw, []byte(s)) || strings.Contains(health.String(), s) {
			t.Errorf("a drill result or health message holds %q", s[:8])
		}
	}
}

func TestOfflineKeyWarning(t *testing.T) {
	for _, offline := range []bool{false, true} {
		r := newRig(t, offline)
		if err := CheckOfflineKey(ctx, r.state, r.keys); err != nil {
			t.Fatal(err)
		}
		var state string
		r.state.DB.Reader.QueryRow("SELECT state FROM health WHERE check_name = 'backup offline key'").Scan(&state)
		if want := map[bool]string{false: "warn", true: "ok"}[offline]; state != want {
			t.Fatalf("offline %v: %s", offline, state)
		}
	}
}

func TestDrillDirectoryIsPrivateAndRemoved(t *testing.T) {
	r := newRig(t, true)
	write(t, r.signet, "x")
	r.poll()
	r.upload()
	var seen string
	afterDrillDir = func(dir string) {
		if info, err := os.Stat(dir); err == nil && info.Mode().Perm() == 0700 {
			seen = dir
		}
	}
	defer func() { afterDrillDir = nil }()
	if res := Drill(ctx, r.cfg, r.keys, r.state, r.cfg.Destinations[0], "primary", r.path, true); !res.OK {
		t.Fatalf("%+v", res)
	}
	if seen == "" {
		t.Fatal("the drill directory isn't 0700")
	}
	if _, err := os.Stat(seen); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the drill directory was left")
	}
}

// The drill hashes every history table signetdb declares.
func TestDrillCoversEveryHistoryTable(t *testing.T) {
	for _, table := range signetdb.HistoryTables() {
		if _, ok := governingWrite[table]; !ok {
			t.Errorf("the drill doesn't hash %s", table)
		}
	}
	if len(governingWrite) != len(signetdb.HistoryTables()) {
		t.Errorf("the drill hashes %d tables, signetdb declares %d", len(governingWrite), len(signetdb.HistoryTables()))
	}
}

// The drill compares content, not counts: a history row that differs from
// what was backed up fails it, though every count matches.
func TestDrillFindsChangedContent(t *testing.T) {
	r := newRig(t, true)
	write(t, r.signet, "as backed up")
	r.poll()
	r.upload()
	raw, err := sql.Open("sqlite", "file:"+r.path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec("DROP TRIGGER journal_entries_no_update; UPDATE journal_entries SET summary = 'changed since'"); err != nil {
		t.Fatal(err)
	}
	res := Drill(ctx, r.cfg, r.keys, r.state, r.cfg.Destinations[0], "primary", r.path, true)
	if res.OK || len(res.Mismatches) == 0 || !strings.Contains(strings.Join(res.Mismatches, " "), "journal_entries") {
		t.Fatalf("the drill missed changed content: %+v", res)
	}
}
