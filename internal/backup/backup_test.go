package backup

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/searchindex"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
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
	// destDir is where the destination's objects sit as files: the
	// directory itself, or a fake remote's backing folder.
	destDir string
	// guard gives the shipper the signet's file check (#451).
	guard bool
}

// rigKind selects the rig's destination: directory, or a local fake of
// s3 or sftp.
var rigKind = "directory"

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
	if err := os.MkdirAll(filepath.Join(dir, "dest"), 0700); err != nil {
		t.Fatal(err)
	}
	r.destDir = filepath.Join(dir, "dest")
	dest := Destination{Name: "local", Kind: "directory", Path: r.destDir}
	switch rigKind {
	case "s3":
		dest, r.destDir = fakeS3Destination(t)
	case "sftp":
		dest = fakeSFTPDestination(t, r.destDir)
	}
	r.cfg = Config{SpoolDir: filepath.Join(dir, "spool"), Recipients: recipients, VerificationKeys: []string{base64.StdEncoding.EncodeToString(pub)},
		IdentityEnv: "TEST_BACKUP_IDENTITY", SigningKeyEnv: "TEST_BACKUP_SIGNING", SpoolCapBytes: 64 << 20,
		Destinations: []Destination{dest}}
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
	src := Source{Stream: "primary", Path: r.path, Writer: r.signet.Writer(), Newest: newest}
	if r.guard {
		src.Files = r.signet.Files()
	}
	return src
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
	r.t.Cleanup(func() { s.Close() })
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
	res := Drill(ctx, r.cfg, r.keys, r.state, r.cfg.Destinations[0], "primary", r.path, true, 0)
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
	if res := Drill(ctx, r.cfg, r.keys, r.state, r.cfg.Destinations[0], "server", src.Path, false, 0); res.Error != "" {
		t.Fatalf("server drill: %+v", res)
	}
}

// ---- the checkpoint rule -------------------------------------------------------

// The checkpoint runs while the write lock is held (no other connection can
// commit), on its own connection, and an incomplete PASSIVE result never
// counts as complete.
func TestCheckpointPlacement(t *testing.T) {
	// A checkpoint that waited on a lock it should hold would hang; fail
	// within seconds instead of at the package timeout.
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	r := newRig(t, true)
	write(t, r.signet, "before")
	other, err := sql.Open("sqlite", "file:"+r.path+"?_pragma=busy_timeout(0)")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	var lockErr error
	beforeCheckpoint = func(ctx context.Context) {
		_, lockErr = other.ExecContext(ctx, "INSERT INTO devices (device_id, label) VALUES ('device-intruder', 'x')")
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
	for step := range 160 {
		switch k := rng.IntN(24); {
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
		case k == 19:
			// A server restart: everything closes, the last close
			// checkpoints the WAL into the file, and a new shipper starts.
			r.ship.Close()
			second.Close()
			r.signet.Close()
			var err error
			if r.signet, err = signetdb.Open(ctx, r.path, signetdb.Options{}); err != nil {
				t.Fatal(err)
			}
			if second, err = signetdb.Open(ctx, r.path, signetdb.Options{}); err != nil {
				t.Fatal(err)
			}
			r.ship = nil
			r.startShipper()
		case k == 20:
			// Another process's checkpoint, which the pin keeps from
			// copying or restarting past anything unsealed.
			raw, err := sql.Open("sqlite", "file:"+r.path)
			if err != nil {
				t.Fatal(err)
			}
			raw.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
			raw.Close()
		case k == 21:
			// A crash just after the spool holds a new object.
			write(t, r.signet, fmt.Sprintf("write before the late crash %d", step))
			record()
			afterSpool = func() error { return errors.New("killed after the spool") }
			_, err := r.ship.Poll(ctx)
			afterSpool = nil
			if err == nil {
				t.Fatal("the killed seal reported success")
			}
			r.startShipper()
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
			spoolWrite = writeSynced
			r.startShipper()
		}
	}
	r.poll()
	r.upload()
	names, err := r.store().List(ctx, "primary/")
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
	// The point recorded as shipped restores, and to the live signet.
	var gen string
	var seq int64
	if err := r.state.DB.Reader.QueryRow("SELECT generation, last_seq FROM backup_progress WHERE stream = 'primary'").Scan(&gen, &seq); err != nil || seq < 0 {
		t.Fatalf("shipped point: %s %d %v", gen, seq, err)
	}
	last := uint64(seq)
	out := filepath.Join(t.TempDir(), "shipped.db")
	p, err := Restore(ctx, r.store(), "primary", r.keys, Target{Generation: gen, Seq: &last}, out)
	if err != nil || dump(t, out) != oracle[p.WriteID] || dump(t, out) != dump(t, r.path) {
		t.Fatalf("the shipped point doesn't restore to the live signet: %v", err)
	}
}

// ---- continuity ------------------------------------------------------------------

func TestContinuityBreaksStartANewGeneration(t *testing.T) {
	unpin := false
	foreign := func(t *testing.T, r *rig, mode string) {
		t.Helper()
		if unpin {
			r.ship.releasePin() // the pin lost just before another process acts
		}
		raw, err := sql.Open("sqlite", "file:"+r.path)
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		if _, err := raw.Exec("PRAGMA wal_checkpoint(" + mode + ")"); err != nil {
			t.Fatal(err)
		}
	}
	cases := map[string]func(t *testing.T, r *rig){
		"another connection truncates the WAL": func(t *testing.T, r *rig) {
			write(t, r.signet, "unsealed")
			foreign(t, r, "TRUNCATE")
			write(t, r.signet, "after the foreign checkpoint")
		},
		"another connection restarts the WAL": func(t *testing.T, r *rig) {
			write(t, r.signet, "sealed")
			r.poll()
			write(t, r.signet, "unsealed")
			foreign(t, r, "RESTART")
			write(t, r.signet, "into the restarted log")
		},
		"the WAL is emptied after our checkpoint": func(t *testing.T, r *rig) {
			write(t, r.signet, "sealed")
			if ok, err := r.ship.Checkpoint(ctx); err != nil || !ok {
				t.Fatalf("checkpoint: %v %v", ok, err)
			}
			write(t, r.signet, "unsealed")
			foreign(t, r, "TRUNCATE")
		},
	}
	for name, breakIt := range cases {
		// With the pin held, no foreign checkpoint can drop an unsealed
		// frame, so nothing breaks and nothing is lost.
		t.Run(name+", pinned", func(t *testing.T) {
			unpin = false
			r := newRig(t, true)
			breakIt(t, r)
			r.poll()
			r.upload()
			out, _, err := restoreLatest(t, r)
			if err != nil || dump(t, out) != dump(t, r.path) {
				t.Fatalf("latest restore: %v", err)
			}
		})
		// With the pin lost, the break is found and a new generation starts.
		t.Run(name+", pin lost", func(t *testing.T) {
			unpin = true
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
	t.Run("a shorter WAL under the same salts", func(t *testing.T) {
		r := newRig(t, true)
		write(t, r.signet, "sealed")
		r.poll()
		before := r.ship.Generation()
		r.ship.mu.Lock()
		r.ship.pos.Frame += 50 // as if frames we sealed were gone
		r.ship.mu.Unlock()
		write(t, r.signet, "next")
		r.poll()
		if r.ship.Generation() == before {
			t.Fatal("a shorter WAL didn't start a new generation")
		}
	})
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
		names, err := r.store().List(ctx, "primary/")
		if err != nil || len(names) != 4 {
			t.Fatalf("objects: %v %v", names, err)
		}
		return r, names
	}
	dest := func(r *rig) string { return r.destDir }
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
			all, _ := r.store().List(ctx, "primary/")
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
		res := Drill(ctx, r.cfg, r.keys, r.state, r.cfg.Destinations[0], "primary", r.path, true, 0)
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

// switchStore is a destination that fails while *down: the shipper keeps
// one store open, so the switch is checked on every call.
type switchStore struct {
	Store
	down *bool
}

var errDown = errors.New("destination unreachable")

func (s switchStore) Put(ctx context.Context, name string, data []byte) error {
	if *s.down {
		return errDown
	}
	return s.Store.Put(ctx, name, data)
}

func (s switchStore) List(ctx context.Context, prefix string) ([]string, error) {
	if *s.down {
		return nil, errDown
	}
	return s.Store.List(ctx, prefix)
}

func (s switchStore) Get(ctx context.Context, name string, limit int64) ([]byte, error) {
	if *s.down {
		return nil, errDown
	}
	return s.Store.Get(ctx, name, limit)
}

// A destination that always fails can't fill the disk or stop a save:
// past its cap its backlog is dropped, and once it answers again it starts
// on a new generation that restores.
func TestSpoolCapWithAFailingDestination(t *testing.T) {
	r := newRig(t, true)
	r.cfg.SpoolCapBytes = 1 << 20
	down := true
	saved := openStore
	openStore = func(d Destination, k Keys) (Store, error) {
		s, err := saved(d, k)
		return switchStore{s, &down}, err
	}
	defer func() { openStore = saved }()
	r.startShipper()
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
	currentSnapshot := func() int64 {
		info, err := os.Stat(filepath.Join(r.cfg.SpoolDir, filepath.FromSlash(ObjectName("primary", r.ship.Generation(), 0))))
		if err != nil {
			return 0
		}
		return info.Size()
	}
	for i := range 60 {
		write(t, r.signet, strings.Repeat(fmt.Sprintf("bulky entry %d ", i), 400)) // saves keep succeeding
		r.poll()
		if err := r.ship.Upload(ctx); err == nil {
			t.Fatal("upload to a dead destination succeeded")
		}
		// The cap bounds the backlog; the current generation's snapshot
		// is outside it, so a database larger than the cap still ships.
		if size := spoolSize() - currentSnapshot(); size > r.cfg.SpoolCapBytes {
			t.Fatalf("spool backlog %d bytes, over its cap", size)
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
	names, _ := r.store().List(ctx, "primary/")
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
	res := Drill(ctx, r.cfg, r.keys, r.state, r.cfg.Destinations[0], "primary", r.path, true, 0)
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
	if res := Drill(ctx, r.cfg, r.keys, r.state, r.cfg.Destinations[0], "primary", r.path, true, 0); !res.OK {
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
	res := Drill(ctx, r.cfg, r.keys, r.state, r.cfg.Destinations[0], "primary", r.path, true, 0)
	if res.OK || len(res.Mismatches) == 0 || !strings.Contains(strings.Join(res.Mismatches, " "), "journal_entries") {
		t.Fatalf("the drill missed changed content: %+v", res)
	}
}

// ---- the review's proofs -----------------------------------------------------------

// A database larger than the cap still ships to a destination that
// answers, and uploads don't churn new generations.
func TestDatabaseLargerThanTheCapStillShips(t *testing.T) {
	r := newRig(t, true)
	r.cfg.SpoolCapBytes = 64 << 10 // the snapshot alone is about 580 KB
	r.startShipper()
	gen := r.ship.Generation()
	for i := range 5 {
		write(t, r.signet, fmt.Sprintf("entry %d", i))
		r.poll()
		r.upload()
	}
	if r.ship.Generation() != gen {
		t.Fatal("uploads started new generations")
	}
	out, _, err := restoreLatest(t, r)
	if err != nil || dump(t, out) != dump(t, r.path) {
		t.Fatalf("restore: %v", err)
	}
}

// An unreadable newest snapshot is reported and passed over; the newest
// generation that verifies restores, by default and with --at.
func TestCorruptNewestSnapshotFallsBackToTheOlderGeneration(t *testing.T) {
	r := newRig(t, true)
	write(t, r.signet, "in the first generation")
	r.poll()
	r.upload()
	older := r.ship.Generation()
	r.startShipper()
	r.upload()
	newer := ObjectName("primary", r.ship.Generation(), 0)
	if err := os.WriteFile(filepath.Join(r.cfg.Destinations[0].Path, newer), []byte("junk"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, target := range []Target{{}, {At: time.Now()}} {
		p, err := Restore(ctx, r.store(), "primary", r.keys, target, filepath.Join(t.TempDir(), "x.db"))
		if err != nil || p.Generation != older || len(p.Skipped) != 1 {
			t.Fatalf("restore %+v: %+v %v", target, p, err)
		}
	}
}

// After a gap, rerunning with --at at the reported last verified point works.
func TestRerunAtTheLastVerifiedPoint(t *testing.T) {
	r := newRig(t, true)
	for i := range 3 {
		write(t, r.signet, fmt.Sprintf("entry %d", i))
		r.poll()
	}
	r.upload()
	names, _ := r.store().List(ctx, "primary/")
	os.Remove(filepath.Join(r.cfg.Destinations[0].Path, names[2]))
	p, err := Restore(ctx, r.store(), "primary", r.keys, Target{}, filepath.Join(t.TempDir(), "a.db"))
	if !errors.Is(err, ErrGap) || p.Seq != 1 {
		t.Fatalf("gap: %+v %v", p, err)
	}
	// The message prints the sealed time to the nanosecond.
	at := time.Unix(0, p.SealedAt).UTC()
	if !strings.Contains(err.Error(), at.Format(time.RFC3339Nano)) {
		t.Fatalf("message lacks the exact time: %v", err)
	}
	q, err := Restore(ctx, r.store(), "primary", r.keys, Target{At: at}, filepath.Join(t.TempDir(), "b.db"))
	if err != nil || q.Seq != 1 {
		t.Fatalf("rerun at the last verified point: %+v %v", q, err)
	}
}

// Point-in-time restore stops at the last object sealed at or before At.
func TestPointInTimeRestore(t *testing.T) {
	r := newRig(t, true)
	write(t, r.signet, "early")
	r.poll()
	mid := time.Now()
	want := dump(t, r.path)
	time.Sleep(2 * time.Millisecond)
	write(t, r.signet, "late")
	r.poll()
	r.upload()
	out := filepath.Join(t.TempDir(), "t.db")
	if _, err := Restore(ctx, r.store(), "primary", r.keys, Target{At: mid}, out); err != nil {
		t.Fatal(err)
	}
	if dump(t, out) != want {
		t.Fatal("point-in-time restore went past the requested time")
	}
}

// A write after the shipped point doesn't fail the drill, even in a table
// it compares whole.
func TestDrillToleratesWritesAfterTheShippedPoint(t *testing.T) {
	r := newRig(t, true)
	write(t, r.signet, "shipped")
	r.poll()
	r.upload()
	actor := "Owner"
	if _, err := r.signet.Write(ctx, signetdb.Provenance{DeviceID: "device-server", Actor: &actor, Harness: "test", Via: signetdb.ViaCLI}, func(w *signetdb.Tx) error {
		_, err := w.PutBlob([]byte("a later blob"))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	write(t, r.signet, "unshipped")
	if res := Drill(ctx, r.cfg, r.keys, r.state, r.cfg.Destinations[0], "primary", r.path, true, 0); !res.OK || res.StateTables == "compared" {
		t.Fatalf("drill with later writes: %+v", res)
	}
}

// Text a chain-code removal deleted after the shipped point is explained,
// not a mismatch.
func TestDrillExplainsARemovalSince(t *testing.T) {
	r := newRig(t, true)
	actor := "Owner"
	p := signetdb.Provenance{DeviceID: "device-server", Actor: &actor, Harness: "test", Via: signetdb.ViaCLI}
	if _, err := r.signet.Write(ctx, p, func(w *signetdb.Tx) error {
		if _, err := w.ExecContext(ctx, "INSERT INTO chaincodes (chaincode_id, kind, title, origin, created_write) VALUES ('chc-one', 'bookmark', 't', 'imported', ?)", w.WriteID); err != nil {
			return err
		}
		// Every chain code has a capture row (#330 PR 5's CheckDB rule).
		if _, err := w.ExecContext(ctx, "INSERT INTO chaincode_captures (capture_id, chaincode_id, url, write_id) VALUES ('cap-one', 'chc-one', 'https://example.com/', ?)", w.WriteID); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, "INSERT INTO chaincode_text (chaincode_id, text) VALUES ('chc-one', 'text')"); err != nil {
			return err
		}
		// The derived tables a capture keeps (#330 PR 5), so the drill's
		// rebuild matches what was stored.
		if _, err := w.ExecContext(ctx, "INSERT INTO item_ids (id, type) VALUES ('chc-one', 'chaincode')"); err != nil {
			return err
		}
		return searchindex.IndexChaincode(ctx, w, "chc-one")
	}); err != nil {
		t.Fatal(err)
	}
	r.poll()
	r.upload()
	if _, err := r.signet.Write(ctx, p, func(w *signetdb.Tx) error {
		if _, err := w.ExecContext(ctx, "INSERT INTO chaincode_removals (chaincode_id, reason, write_id) VALUES ('chc-one', 'requested', ?)", w.WriteID); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, "DELETE FROM chaincode_text WHERE chaincode_id = 'chc-one'"); err != nil {
			return err
		}
		return searchindex.IndexChaincode(ctx, w, "chc-one")
	}); err != nil {
		t.Fatal(err)
	}
	if res := Drill(ctx, r.cfg, r.keys, r.state, r.cfg.Destinations[0], "primary", r.path, true, 0); !res.OK {
		t.Fatalf("a removal since was reported: %+v", res)
	}
}

// Derived tables that don't rebuild from the restored history fail the drill.
func TestDrillChecksDerivedTables(t *testing.T) {
	r := newRig(t, true)
	write(t, r.signet, "x")
	raw, err := sql.Open("sqlite", "file:"+r.path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec("DELETE FROM item_ids"); err != nil {
		t.Fatal(err)
	}
	r.poll()
	r.upload()
	res := Drill(ctx, r.cfg, r.keys, r.state, r.cfg.Destinations[0], "primary", r.path, true, 0)
	if res.OK || !strings.Contains(strings.Join(res.Mismatches, " "), "derived") {
		t.Fatalf("derived tables not checked: %+v", res)
	}
}

// A snapshot that verifies but isn't a sound database fails the restore's
// integrity check.
func TestRestoreChecksIntegrity(t *testing.T) {
	r := newRig(t, true)
	gen := newGeneration(time.Now().Add(time.Hour))
	junk := bytes.Repeat([]byte{0x41}, 8192)
	copy(junk, "SQLite format 3\x00")
	data, _, err := seal(Header{Stream: "primary", Generation: gen, Seq: 0, Kind: KindSnapshot, Prev: zeroHash, PageSize: 4096}, junk, r.keys.Signing, r.keys.Recipients)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.store().Put(ctx, ObjectName("primary", gen, 0), data); err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(ctx, r.store(), "primary", r.keys, Target{Generation: gen}, filepath.Join(t.TempDir(), "x.db")); err == nil {
		t.Fatal("a corrupt snapshot restored")
	}
}

// A database that shrinks restores at its new size.
func TestRestoreTruncatesToTheCommittedSize(t *testing.T) {
	r := newRig(t, true)
	for i := range 40 {
		write(t, r.signet, strings.Repeat(fmt.Sprintf("bulk %d ", i), 500))
	}
	r.poll()
	raw, err := sql.Open("sqlite", "file:"+r.path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec("DROP TABLE search_fts; DROP TABLE embeddings; VACUUM"); err != nil {
		t.Fatal(err)
	}
	r.poll()
	r.upload()
	out, _, err := restoreLatest(t, r)
	if err != nil {
		t.Fatal(err)
	}
	pages := func(path string) int {
		db, _ := readOnly(path)
		defer db.Close()
		var n int
		db.QueryRow("PRAGMA page_count").Scan(&n)
		return n
	}
	info, _ := os.Stat(out)
	if pages(out) != pages(r.path) || info.Size() != int64(pages(r.path))*4096 {
		t.Fatalf("restored %d pages (%d bytes), live %d", pages(out), info.Size(), pages(r.path))
	}
}

// Start refuses a snapshot while a reader keeps the checkpoint incomplete.
func TestStartRefusesAnIncompleteCheckpoint(t *testing.T) {
	r := newRig(t, true)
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
	before := r.ship.Generation()
	if err := r.ship.Start(ctx); err == nil || r.ship.Generation() != before {
		t.Fatalf("a snapshot was taken past an incomplete checkpoint: %v", err)
	}
	tx.Rollback()
	if err := r.ship.Start(ctx); err != nil {
		t.Fatal(err)
	}
}

// An object signed, named and placed correctly, but chained to the wrong
// predecessor, is refused by the chain alone.
func TestRestoreRefusesAWrongPredecessor(t *testing.T) {
	r := newRig(t, true)
	write(t, r.signet, "a")
	r.poll()
	write(t, r.signet, "b")
	r.poll()
	r.upload()
	gen := r.ship.Generation()
	data, _, err := seal(Header{Stream: "primary", Generation: gen, Seq: 2, Kind: KindSegment, Prev: strings.Repeat("ab", 32), PageSize: 4096}, nil, r.keys.Signing, r.keys.Recipients)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(r.cfg.Destinations[0].Path, ObjectName("primary", gen, 2)), data, 0600)
	if _, _, err := restoreLatest(t, r); !errors.Is(err, ErrGap) || !strings.Contains(err.Error(), "doesn't follow") {
		t.Fatalf("wrong predecessor: %v", err)
	}
}

// readCommitted, unit by unit, on WAL bytes built here.
func TestReadCommittedStopsAtTheLastCommitAndAtBadFrames(t *testing.T) {
	const ps = 512
	header := make([]byte, walHeaderSize)
	binary.BigEndian.PutUint32(header[0:], walMagicLE)
	binary.BigEndian.PutUint32(header[4:], 3007000)
	binary.BigEndian.PutUint32(header[8:], ps)
	binary.BigEndian.PutUint32(header[16:], 11)
	binary.BigEndian.PutUint32(header[20:], 22)
	ck := walChecksum(false, header[:24], [2]uint32{})
	binary.BigEndian.PutUint32(header[24:], ck[0])
	binary.BigEndian.PutUint32(header[28:], ck[1])
	frame := func(page, commit uint32, salt1 uint32, prev [2]uint32) ([]byte, [2]uint32) {
		f := make([]byte, walFrameHeaderSize+ps)
		binary.BigEndian.PutUint32(f[0:], page)
		binary.BigEndian.PutUint32(f[4:], commit)
		binary.BigEndian.PutUint32(f[8:], salt1)
		binary.BigEndian.PutUint32(f[12:], 22)
		for i := walFrameHeaderSize; i < len(f); i++ {
			f[i] = byte(page)
		}
		c := walChecksum(false, f[:8], prev)
		c = walChecksum(false, f[walFrameHeaderSize:], c)
		binary.BigEndian.PutUint32(f[16:], c[0])
		binary.BigEndian.PutUint32(f[20:], c[1])
		return f, c
	}
	write := func(frames ...[]byte) io.ReaderAt {
		return bytes.NewReader(append(append([]byte{}, header...), bytes.Join(frames, nil)...))
	}
	h := walHeader{Magic: walMagicLE, PageSize: ps, Salt1: 11, Salt2: 22, Checksum: ck}
	f1, c1 := frame(1, 0, 11, ck)
	f2, c2 := frame(2, 2, 11, c1) // commit
	f3, c3 := frame(3, 0, 11, c2) // an unfinished transaction
	frames, end, _ := readCommitted(write(f1, f2, f3), h, 0, ck)
	if len(frames) != 2 || end != c2 {
		t.Fatalf("commit boundary: %d frames", len(frames))
	}
	stale, _ := frame(3, 3, 99, c2) // another WAL's salt
	if frames, _, _ := readCommitted(write(f1, f2, stale), h, 0, ck); len(frames) != 2 {
		t.Fatalf("salt check: %d frames", len(frames))
	}
	bad, _ := frame(3, 3, 11, c2)
	bad[walFrameHeaderSize] ^= 1 // the page changed after its checksum
	if frames, _, _ := readCommitted(write(f1, f2, bad), h, 0, ck); len(frames) != 2 {
		t.Fatalf("checksum check: %d frames", len(frames))
	}
	_ = c3
}

// On a filesystem whose modification times are coarse, a foreign
// checkpoint can leave the file's stamp unchanged. The pin is what keeps
// that from losing a commit: the checkpoint can't copy or truncate past it.
func TestThePinHoldsWhereTheStampCantSee(t *testing.T) {
	r := newRig(t, true)
	write(t, r.signet, "sealed")
	// Right after our complete checkpoint the WAL may restart, so only the
	// stamp, or the pin, can tell a foreign checkpoint from ours.
	if ok, err := r.ship.Checkpoint(ctx); err != nil || !ok {
		t.Fatalf("checkpoint: %v %v", ok, err)
	}
	info, err := os.Stat(r.path)
	if err != nil {
		t.Fatal(err)
	}
	// Large enough for overflow pages of its own, which no later write's
	// frames carry: if this commit is lost, the restore shows it.
	write(t, r.signet, strings.Repeat("unsealed ", 2000))
	raw, err := sql.Open("sqlite", "file:"+r.path)
	if err != nil {
		t.Fatal(err)
	}
	raw.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	raw.Close()
	if now, _ := os.Stat(r.path); now.Size() != info.Size() {
		// Keep the size too, as if the file had room: only the pin can tell.
		os.Truncate(r.path, info.Size())
	}
	os.Chtimes(r.path, info.ModTime(), info.ModTime()) // as a coarse clock would
	write(t, r.signet, "after")
	r.poll()
	r.upload()
	out, _, err := restoreLatest(t, r)
	if err != nil || dump(t, out) != dump(t, r.path) {
		t.Fatalf("a commit was lost: %v", err)
	}
}

// The other direction: a row the backup holds that the live signet lost
// fails the drill.
func TestDrillFindsARestoredRowMissingLive(t *testing.T) {
	r := newRig(t, true)
	write(t, r.signet, "backed up, then lost live")
	r.poll()
	r.upload()
	raw, err := sql.Open("sqlite", "file:"+r.path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec("DROP TRIGGER journal_entries_no_delete; DELETE FROM journal_entries WHERE summary = 'backed up, then lost live'"); err != nil {
		t.Fatal(err)
	}
	res := Drill(ctx, r.cfg, r.keys, r.state, r.cfg.Destinations[0], "primary", r.path, true, 0)
	if res.OK || !strings.Contains(strings.Join(res.Mismatches, " "), "journal_entries: a restored row isn't in the live signet") {
		t.Fatalf("a row lost live wasn't found: %+v", res)
	}
}

// A generation's first object makes its folder, and on a new stream the
// stream's folder too, so their entries are synced in their parents; a
// later segment syncs only its generation's folder (PR 4 review low).
func TestNewGenerationFoldersAreSynced(t *testing.T) {
	var synced []string
	saved := syncDir
	syncDir = func(dir string) error {
		synced = append(synced, dir)
		return saved(dir)
	}
	t.Cleanup(func() { syncDir = saved })
	r := newRig(t, true)
	gen := filepath.Join(r.cfg.SpoolDir, "primary", r.ship.Generation())
	for _, want := range []string{gen, filepath.Dir(gen), r.cfg.SpoolDir} {
		if !slices.Contains(synced, want) {
			t.Fatalf("%s not synced after the snapshot: %v", want, synced)
		}
	}
	synced = nil
	write(t, r.signet, "a segment after the snapshot")
	r.poll()
	if len(synced) != 1 || synced[0] != gen {
		t.Fatalf("a segment synced %v, want only %s", synced, gen)
	}
}

// A drill sweeps only a leftover older than a day: another drill (the
// server's, or an operator's) may be running beside it.
func TestDrillSweepsOnlyStaleLeftovers(t *testing.T) {
	r := newRig(t, true)
	write(t, r.signet, "a write to drill")
	r.poll()
	r.upload()
	parent := filepath.Dir(r.cfg.SpoolDir)
	fresh, stale := filepath.Join(parent, drillPrefix+"running"), filepath.Join(parent, drillPrefix+"crashed")
	for _, d := range []string{fresh, stale} {
		if err := os.Mkdir(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-2 * staleDrill)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	if res := Drill(ctx, r.cfg, r.keys, r.state, r.cfg.Destinations[0], "primary", r.path, true, 0); !res.OK {
		t.Fatalf("drill: %+v", res)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatal("a running drill's directory was swept")
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatal("a crashed drill's leftover stayed")
	}
}

// #392: link rows and their events back up, restore identically, and the
// drill passes with them present; a link changed since the shipped point
// is a mismatch.
func TestDrillCarriesLinks(t *testing.T) {
	r := newRig(t, true)
	m, err := memory.OpenServiceDB(r.path, memory.Authorship{DeviceID: "device-server", Actor: "Owner", Harness: "test"}, memory.DBOptions{Via: signetdb.ViaCLI})
	if err != nil {
		t.Fatal(err)
	}
	var recs []memory.Revision
	for _, s := range []string{"Cedar lasts ten years", "Keep the cedar beds"} {
		rev, err := m.Remember(memory.Write{Kind: "fact", Summary: s, Body: s + ".", Basis: "observation", Reason: "Seen"})
		if err != nil {
			t.Fatal(err)
		}
		recs = append(recs, rev)
	}
	l, err := m.Link(memory.LinkAdd{From: recs[1].RecordID, To: recs[0].RecordID, Type: "because", Note: "It lasts"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.WithdrawLink(l.LinkID, "Wrong"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Link(memory.LinkAdd{From: recs[1].RecordID, To: recs[0].RecordID, Type: "depends-on"}); err != nil {
		t.Fatal(err)
	}
	m.Close()
	r.poll()
	r.upload()
	res := Drill(ctx, r.cfg, r.keys, r.state, r.cfg.Destinations[0], "primary", r.path, true, 0)
	if !res.OK {
		t.Fatalf("drill with links: %+v", res)
	}
	restored := filepath.Join(t.TempDir(), "restored.db")
	if _, err := Restore(ctx, r.store(), "primary", r.keys, Target{}, restored); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"record_links", "link_events"} {
		a, b := rowsOf(t, r.path, table), rowsOf(t, restored, table)
		if len(a) == 0 || strings.Join(a, "\n") != strings.Join(b, "\n") {
			t.Fatalf("%s: restored %d rows, stored %d, or they differ", table, len(b), len(a))
		}
	}
	raw, err := sql.Open("sqlite", "file:"+r.path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec("DROP TRIGGER record_links_no_update; UPDATE record_links SET note = 'changed since' WHERE link_id = ?", l.LinkID); err != nil {
		t.Fatal(err)
	}
	if res := Drill(ctx, r.cfg, r.keys, r.state, r.cfg.Destinations[0], "primary", r.path, true, 0); res.OK || !strings.Contains(strings.Join(res.Mismatches, " "), "record_links") {
		t.Fatalf("the drill missed a changed link: %+v", res)
	}
}

// rowsOf is a table's rows, in rowid order, as text.
func rowsOf(t *testing.T, path, table string) []string {
	t.Helper()
	db, err := readOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(fmt.Sprintf("SELECT * FROM %q ORDER BY rowid", table))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	var out []string
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprint(vals...))
	}
	return out
}

func TestShipperRefusesASelfCheckpointingWriter(t *testing.T) {
	r := newRig(t, false)
	// SQLite's default: a checkpoint after any commit past 1,000 frames.
	raw, err := sql.Open("sqlite", "file:"+r.path+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if err := r.state.DB.SelfCheckpoint(); err != nil {
		t.Fatal(err)
	}
	for name, src := range map[string]Source{
		"a raw writer with SQLite's default": {Stream: "primary", Path: r.path, Writer: raw, Newest: newest},
		"a store opened with SelfCheckpoint": {Stream: "server", Path: r.state.DB.Path, Writer: r.state.DB.Writer},
	} {
		s, err := NewShipper(r.cfg, r.keys, r.state, src, nil)
		if !errors.Is(err, ErrSelfCheckpointing) {
			if s != nil {
				s.Close()
			}
			t.Fatalf("%s: NewShipper = %v, want ErrSelfCheckpointing", name, err)
		}
	}
}

// countingFiles counts the connections the shipper opens through the guard.
type countingFiles struct {
	*sqlstore.DB
	opened int
}

func (c *countingFiles) Guarded(dsn string) *sql.DB { c.opened++; return c.DB.Guarded(dsn) }

// Both of the shipper's connections, the checkpointer and the pin, open
// through the server's guard: by path, either could write the server's WAL
// into a file put there (#506).
func TestShipperOpensThroughTheGuard(t *testing.T) {
	r := newRig(t, true)
	src := r.source()
	files := &countingFiles{DB: r.signet.Files()}
	src.Files = files
	s, err := NewShipper(r.cfg, r.keys, r.state, src, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if files.opened != 2 {
		t.Errorf("%d connections passed the guard, want 2", files.opened)
	}
}
