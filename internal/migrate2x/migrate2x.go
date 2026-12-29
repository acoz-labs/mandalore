// Package migrate2x converts a 2.x Git signet, and the 2.x server's state,
// into a 3.0 signet.db and server.db (docs/design/3.0/09-migration.md). It
// reads a pinned commit and writes nothing in 2.x: no lock file, no
// .mandalore folder, no Git index refresh.
package migrate2x

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	mrand "math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/server"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
	signetsync "github.com/acoz-labs/mandalore/internal/sync"
)

// Options name one signet of a 2.x server and where its 3.0 files go.
type Options struct {
	Config string // the 2.x server configuration
	Slug   string
	To     string // receives server.db and signets/<slug>/signet.db
	// NoRemoteCheck skips comparing the remote's main with HEAD, for a
	// remote that is gone; the reason is recorded in the receipt.
	NoRemoteCheck string
}

// Receipt is what a migration did and found; it is stored in the
// migrations row and printed.
type Receipt struct {
	Slug         string                  `json:"slug"`
	SignetID     string                  `json:"signet_id"`
	MigrationID  string                  `json:"migration_id,omitempty"`
	SourceCommit string                  `json:"source_commit"`
	RemoteCheck  string                  `json:"remote_check"` // "matched" or "skipped: <reason>"
	Files        int                     `json:"files_archived"`
	Verification memory.MigrationReceipt `json:"verification"`
	ServerState  *ServerStateReceipt     `json:"server_state,omitempty"`
	// PausedSources are adoption sources the 2.x server didn't serve (a
	// canon foundling not in its canon list, a legacy one not in its legacy
	// map), paused so 3.0 fetches nothing 2.x didn't; adopt repin --resume
	// resumes one.
	PausedSources []string `json:"paused_sources,omitempty"`
	Result        string   `json:"result"` // verified or failed
	Error         string   `json:"error,omitempty"`
}

// ServerStateReceipt says what server.db received.
type ServerStateReceipt struct {
	OAuthSHA256   string `json:"oauth_sha256"`
	OAuthImported bool   `json:"oauth_imported"` // false: an earlier signet's migration imported it
	ClientDevices int    `json:"client_devices"`
}

// Test hooks: a late failure after mapping, and after the server.db step.
var (
	afterMap         func() error
	afterServerState func() error
)

// Paths of the 3.0 files under a target directory.
func SignetPath(to, slug string) string { return filepath.Join(to, "signets", slug, "signet.db") }
func ServerPath(to string) string       { return filepath.Join(to, "server.db") }

// stateFilePrefix names 2.x server-state files kept in import_files.
const stateFilePrefix = "state_dir/"

// FromTwoX migrates one signet. A preflight failure writes nothing. After
// signet.db exists, a failure marks its migration failed and leaves it for
// inspection; server.db is written only after signet.db verifies, and the
// migration is verified only after that.
func FromTwoX(ctx context.Context, o Options) (Receipt, error) {
	r := Receipt{Slug: o.Slug, Result: signetdb.MigrationFailed}
	cfg, err := loadTwoXConfig(o.Config)
	if err != nil {
		return r, err
	}
	var sc *twoXSignet
	for i := range cfg.Signets {
		if cfg.Signets[i].Slug == o.Slug {
			sc = &cfg.Signets[i]
		}
	}
	if sc == nil {
		return r, fmt.Errorf("no signet %q in the configuration", o.Slug)
	}
	r.SignetID = sc.SignetID
	if o.To == "" {
		return r, errors.New("a target directory is required")
	}
	target := SignetPath(o.To, o.Slug)
	if err := refuseRerun(ctx, target); err != nil {
		return r, err
	}

	// 1. Preflight, read-only.
	head, err := preflight(ctx, cfg, *sc, o.NoRemoteCheck)
	if err != nil {
		return r, fmt.Errorf("preflight: %w", err)
	}
	r.SourceCommit = head
	r.RemoteCheck = "matched"
	if o.NoRemoteCheck != "" {
		r.RemoteCheck = "skipped: " + o.NoRemoteCheck
	}

	// 2. Pin: every file from the commit's tree, never the worktree.
	files, err := readTree(ctx, sc.Root, head)
	if err != nil {
		return r, fmt.Errorf("pin: %w", err)
	}
	stateFile := filepath.Join(cfg.StateDir, "signets", sc.Slug, "migration.json")
	if raw, err := os.ReadFile(stateFile); err == nil {
		files = append(files, signetdb.NewImportFile(stateFilePrefix+"signets/"+sc.Slug+"/migration.json", raw))
	} else if !errors.Is(err, os.ErrNotExist) {
		return r, err
	}
	// The working copy lives beside signet.db, not in a shared temporary
	// directory; a crash's leftover is swept here on the next run.
	if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
		return r, err
	}
	if err := sweepExtracts(filepath.Dir(target)); err != nil {
		return r, err
	}
	src, cleanup, err := extract(filepath.Dir(target), files)
	if err != nil {
		return r, err
	}
	defer cleanup()
	if src.Signet.ID != sc.SignetID {
		return r, errors.New("preflight: the checkout's signet ID doesn't match the configuration")
	}
	if err := src.Validate(); err != nil {
		return r, fmt.Errorf("preflight: the 2.x reader refuses the signet: %w", err)
	}
	label, err := deviceLabel(src.Root, sc.DeviceID)
	if err != nil {
		return r, fmt.Errorf("preflight: server device: %w", err)
	}

	// 3–4. Create signet.db, start the receipt, archive every file.
	created, err := signetdb.Create(ctx, target, signetdb.CreateInput{SignetID: sc.SignetID, Migrated: true, Name: src.Signet.Name, DeviceID: sc.DeviceID, DeviceLabel: label}, signetdb.Options{})
	if err != nil {
		return r, err
	}
	created.Close()
	dst, err := memory.OpenDB(target, memory.DBOptions{Via: signetdb.ViaMigration})
	if err != nil {
		return r, err
	}
	defer dst.Close()
	db := dst.DB()
	if r.MigrationID, err = db.StartMigration(ctx, src.Signet.Version, head, files); err != nil {
		return r, err
	}
	r.Files = len(files)
	fail := func(err error) (Receipt, error) {
		r.Result, r.Error = signetdb.MigrationFailed, err.Error()
		if ferr := db.FinishMigration(ctx, r.MigrationID, signetdb.MigrationFailed, r); ferr != nil {
			return r, errors.Join(err, ferr)
		}
		return r, err
	}
	archived, err := db.ImportFiles(ctx, r.MigrationID)
	if err != nil {
		return fail(err)
	}
	if !sameFiles(archived, files) {
		return fail(errors.New("the archive doesn't hold exactly the pinned tree's files"))
	}

	// 5–6. Map, and derive record_state and item_ids, in one transaction.
	if err := memory.ImportFrom2x(src, dst, r.MigrationID); err != nil {
		return fail(fmt.Errorf("map: %w", err))
	}
	if afterMap != nil {
		if err := afterMap(); err != nil {
			return fail(err)
		}
	}

	// 8. Verify against the 2.x reader over the archived files.
	if r.Verification, err = verifyArchive(ctx, dst, r.MigrationID); err != nil {
		return fail(fmt.Errorf("verify: %w", err))
	}
	if !r.Verification.OK {
		return fail(errors.New("verification found differences; see the receipt"))
	}

	// After verification: keep the 2.x server's choice of what it served.
	if r.PausedSources, err = pauseUnserved(dst, *sc, ownerName(cfg)); err != nil {
		return fail(fmt.Errorf("adoption sources: %w", err))
	}

	// 7. Server state, once signet.db verifies.
	if r.ServerState, err = importServerState(ctx, o.To, cfg.StateDir, sc.Slug); err != nil {
		return fail(fmt.Errorf("server state: %w", err))
	}
	if afterServerState != nil {
		if err := afterServerState(); err != nil {
			return fail(err)
		}
	}
	r.Result = signetdb.MigrationVerified
	if err := db.FinishMigration(ctx, r.MigrationID, signetdb.MigrationVerified, r); err != nil {
		r.Result = signetdb.MigrationFailed
		return r, err
	}
	return r, nil
}

// refuseRerun refuses an existing signet.db: verified ones are done;
// failed, running or unreadable ones must be removed before a rerun.
func refuseRerun(ctx context.Context, target string) error {
	if _, err := os.Lstat(target); errors.Is(err, os.ErrNotExist) {
		// SQLite would replay a stale WAL into the new file.
		for _, suffix := range []string{"-wal", "-shm"} {
			if _, err := os.Lstat(target + suffix); !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("%s%s is left from an earlier run; remove %s, %s-wal and %s-shm, then rerun", target, suffix, target, target, target)
			}
		}
		return nil
	}
	s, err := signetdb.OpenReadOnly(ctx, target, signetdb.Options{})
	if err != nil {
		return fmt.Errorf("%s exists and isn't a readable signet; remove it and rerun (with its -wal and -shm files)", target)
	}
	defer s.Close()
	_, state, ok, err := s.LatestMigration(ctx)
	switch {
	case err != nil || !ok:
		return fmt.Errorf("%s exists with no migration; remove it and rerun (with its -wal and -shm files)", target)
	case state == signetdb.MigrationVerified:
		return fmt.Errorf("already migrated: %s", target)
	}
	return fmt.Errorf("%s holds a %s migration; remove it and rerun (with its -wal and -shm files)", target, state)
}

// ---- preflight ------------------------------------------------------------------

func preflight(ctx context.Context, cfg twoXConfig, sc twoXSignet, noRemoteCheck string) (string, error) {
	// The 2.x server holds its locks only while it writes, so a running but
	// idle server is found by its listener: anything answering there refuses.
	if conn, err := net.DialTimeout("tcp", cfg.Listen, 500*time.Millisecond); err == nil {
		conn.Close()
		return "", fmt.Errorf("something answers on %s; stop the 2.x server first", cfg.Listen)
	}
	// The 2.x writer lock and the OAuth state lock are free. Neither file is
	// created: a missing one is free.
	for _, lock := range []string{filepath.Join(sc.Root, ".mandalore", "write.lock"), filepath.Join(cfg.StateDir, "oauth.lock")} {
		if err := lockFree(lock); err != nil {
			return "", err
		}
	}
	top, err := git(ctx, sc.Root, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", errors.New("the signet root isn't a Git checkout, or Git refuses it (check its owner and safe.directory)")
	}
	root, err := filepath.EvalSymlinks(sc.Root)
	if err != nil {
		return "", err
	}
	if top, err = filepath.EvalSymlinks(top); err != nil || top != root {
		return "", errors.New("the signet root must be the checkout's top level")
	}
	if branch, err := git(ctx, sc.Root, "symbolic-ref", "--quiet", "--short", "HEAD"); err != nil || branch != "main" {
		return "", errors.New("the checkout must be on main")
	}
	if status, err := git(ctx, sc.Root, "status", "--porcelain=v1", "--untracked-files=all"); err != nil || status != "" {
		return "", errors.New("the checkout must be clean")
	}
	head, err := git(ctx, sc.Root, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", err
	}
	store, err := memory.Open(sc.Root)
	if err != nil {
		return "", err
	}
	if store.Signet.Version != 2 {
		return "", errors.New("only a format 2 signet migrates; upgrade it with 2.x first")
	}
	if pending, err := store.PendingIntents(); err != nil || len(pending) > 0 {
		return "", fmt.Errorf("pending write intents: %v %v", pending, err)
	}
	var backup struct {
		State   string `json:"state"`
		Pending bool   `json:"pending_push"`
	}
	raw, err := os.ReadFile(filepath.Join(cfg.StateDir, "signets", sc.Slug, "backup.json"))
	if err != nil || json.Unmarshal(raw, &backup) != nil || backup.State != "pushed" || backup.Pending {
		return "", errors.New("the backup state must say pushed")
	}
	if noRemoteCheck == "" {
		out, err := git(ctx, sc.Root, "ls-remote", "--", sc.Remote, "refs/heads/main")
		if err != nil {
			return "", errors.New("cannot read the remote's main")
		}
		remote, _, _ := strings.Cut(out, "\t")
		if remote != head {
			return "", errors.New("the remote's main doesn't equal HEAD; another writer's commits would be left behind")
		}
	}
	return head, nil
}

var errLocked = errors.New("a 2.x writer holds its lock; stop the 2.x server first")

// lockFree probes a lock without creating it or anything above it.
func lockFree(lock string) error {
	fd, err := syscall.Open(lock, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if errors.Is(err, syscall.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	defer syscall.Close(fd)
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errLocked
	}
	return syscall.Flock(fd, syscall.LOCK_UN)
}

// git runs one read-only Git command with the clean environment
// (GIT_OPTIONAL_LOCKS=0), so it never refreshes the index.
func git(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := gitBytes(ctx, dir, nil, args...)
	return strings.TrimSpace(string(out)), err
}

func gitBytes(ctx context.Context, dir string, stdin io.Reader, args ...string) ([]byte, error) {
	// Config the user or the repository sets can't make a read write or run
	// anything: no filesystem monitor (it starts a daemon and writes under
	// .git), no untracked cache, no hooks, no ext transport.
	overrides := []string{"-C", dir, "-c", "core.fsmonitor=false", "-c", "core.untrackedCache=false", "-c", "core.hooksPath=/dev/null",
		"-c", "protocol.ext.allow=never", "-c", "core.splitIndex=false", "-c", "maintenance.auto=false", "-c", "gc.auto=0"}
	cmd := exec.CommandContext(ctx, "git", append(overrides, args...)...)
	cmd.Env = signetsync.CleanEnvironment()
	cmd.Stdin = stdin
	var out, errout bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errout
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %w", args[0], err)
	}
	return out.Bytes(), nil
}

// ---- the pinned tree ----------------------------------------------------------------

const (
	maxFileBytes = 16 << 20
	maxTreeBytes = 1 << 30
)

// readTree reads every file of a commit's tree from Git's objects.
func readTree(ctx context.Context, root, commit string) ([]signetdb.ImportFile, error) {
	listing, err := gitBytes(ctx, root, nil, "ls-tree", "-r", "-z", "--full-tree", "-l", commit)
	if err != nil {
		return nil, err
	}
	type entry struct{ path, sha string }
	var entries []entry
	var batch bytes.Buffer
	total := int64(0)
	for _, line := range bytes.Split(listing, []byte{0}) {
		if len(line) == 0 {
			continue
		}
		meta, p, ok := bytes.Cut(line, []byte{'\t'})
		fields := strings.Fields(string(meta))
		if !ok || len(fields) != 4 {
			return nil, errors.New("unexpected tree listing")
		}
		if fields[0] != "100644" && fields[0] != "100755" || fields[1] != "blob" {
			return nil, fmt.Errorf("unsupported tree entry %s (%s)", p, fields[0])
		}
		size, err := strconv.ParseInt(fields[3], 10, 64)
		if err != nil || size > maxFileBytes {
			return nil, fmt.Errorf("file %s is too large", p)
		}
		if total += size; total > maxTreeBytes {
			return nil, errors.New("the tree is larger than a signet can be")
		}
		name := string(p)
		if !validPath(name) {
			return nil, fmt.Errorf("unsafe path %q", name)
		}
		entries = append(entries, entry{name, fields[2]})
		batch.WriteString(fields[2] + "\n")
	}
	raw, err := gitBytes(ctx, root, &batch, "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	rd := bufio.NewReader(bytes.NewReader(raw))
	files := make([]signetdb.ImportFile, 0, len(entries))
	for _, e := range entries {
		header, err := rd.ReadString('\n')
		if err != nil {
			return nil, err
		}
		parts := strings.Fields(header)
		if len(parts) != 3 || parts[0] != e.sha || parts[1] != "blob" {
			return nil, fmt.Errorf("unexpected object for %s", e.path)
		}
		size, _ := strconv.Atoi(parts[2])
		data := make([]byte, size)
		if _, err := io.ReadFull(rd, data); err != nil {
			return nil, err
		}
		if b, err := rd.ReadByte(); err != nil || b != '\n' {
			return nil, errors.New("malformed object stream")
		}
		files = append(files, signetdb.NewImportFile(e.path, data))
	}
	return files, nil
}

func validPath(p string) bool {
	return p != "" && !strings.HasPrefix(p, "/") && path.Clean(p) == p && !strings.HasPrefix(p, "../") && p != ".." &&
		!strings.HasPrefix(p, stateFilePrefix) && !strings.Contains(p, "\\")
}

const extractPrefix = ".extract-"

// extract writes the signet's files (not the server-state ones) into a
// fresh private directory beside signet.db and opens them with the 2.x
// reader.
func extract(beside string, files []signetdb.ImportFile) (*memory.Store, func(), error) {
	dir, err := os.MkdirTemp(beside, extractPrefix)
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { os.RemoveAll(dir) }
	root := filepath.Join(dir, "signet")
	for _, f := range files {
		if strings.HasPrefix(f.Path, stateFilePrefix) {
			continue
		}
		p := filepath.Join(root, filepath.FromSlash(f.Path))
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			cleanup()
			return nil, nil, err
		}
		if err := os.WriteFile(p, f.Bytes, 0600); err != nil {
			cleanup()
			return nil, nil, err
		}
	}
	s, err := memory.Open(root)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	return s, cleanup, nil
}

// sweepExtracts removes working copies an interrupted run left beside
// signet.db. It owns only directories it names with extractPrefix.
func sweepExtracts(dir string) error {
	leftovers, err := filepath.Glob(filepath.Join(dir, extractPrefix+"*"))
	if err != nil {
		return err
	}
	for _, p := range leftovers {
		if info, err := os.Lstat(p); err == nil && info.IsDir() {
			if err := os.RemoveAll(p); err != nil {
				return err
			}
		}
	}
	return nil
}

func sameFiles(a, b []signetdb.ImportFile) bool {
	if len(a) != len(b) {
		return false
	}
	want := map[string]string{}
	for _, f := range b {
		want[f.Path] = f.SHA256
	}
	for _, f := range a {
		if want[f.Path] != f.SHA256 || signetdb.NewImportFile(f.Path, f.Bytes).SHA256 != f.SHA256 {
			return false
		}
	}
	return true
}

func deviceLabel(root, id string) (string, error) {
	var d memory.Device
	raw, err := os.ReadFile(filepath.Join(root, "provenance", "devices", id+".json"))
	if err != nil {
		return "", err
	}
	if err := json.Unmarshal(raw, &d); err != nil || d.ID != id {
		return "", errors.New("unreadable device")
	}
	return d.Label, nil
}

// ---- verification -------------------------------------------------------------------

// verifyArchive rebuilds the 2.x signet from import_files and checks the
// migrated rows against the 2.x reader over it.
func verifyArchive(ctx context.Context, dst *memory.Store, migrationID string) (memory.MigrationReceipt, error) {
	files, err := dst.DB().ImportFiles(ctx, migrationID)
	if err != nil {
		return memory.MigrationReceipt{}, err
	}
	src, cleanup, err := extract(filepath.Dir(dst.Root), files)
	if err != nil {
		return memory.MigrationReceipt{}, err
	}
	defer cleanup()
	var seed [16]byte
	if _, err := rand.Read(seed[:]); err != nil {
		return memory.MigrationReceipt{}, err
	}
	rng := mrand.New(mrand.NewPCG(binary.LittleEndian.Uint64(seed[:8]), binary.LittleEndian.Uint64(seed[8:])))
	return memory.Verify2x(src, dst, rng)
}

// SignetVerification is one signet's result from Verify.
type SignetVerification struct {
	Slug        string                  `json:"slug"`
	Path        string                  `json:"path"`
	MigrationID string                  `json:"migration_id"`
	State       string                  `json:"state"`
	Receipt     memory.MigrationReceipt `json:"verification"`
	Error       string                  `json:"error,omitempty"`
}

// Verify re-runs the verification of every signet under a target
// directory, from its archived files. It changes nothing and needs no 2.x
// checkout. A signet whose -wal isn't its own fails with that as its error;
// w gets a warning for each it can't be sure of (sqlstore.OpenReport).
func Verify(ctx context.Context, to string, w *sqlstore.Warnings) ([]SignetVerification, bool, error) {
	paths, err := filepath.Glob(filepath.Join(to, "signets", "*", "signet.db"))
	if err != nil {
		return nil, false, err
	}
	if len(paths) == 0 {
		return nil, false, errors.New("no migrated signet under that directory")
	}
	ok := true
	var out []SignetVerification
	for _, p := range paths {
		v := SignetVerification{Slug: filepath.Base(filepath.Dir(p)), Path: p}
		err := func() error {
			dst, log, err := memory.OpenReportDB(p, server.SignetName(v.Slug), "")
			if err != nil {
				return err
			}
			defer dst.Close()
			w.Add(log)
			id, state, migrated, err := dst.DB().LatestMigration(ctx)
			if err != nil || !migrated {
				return errors.Join(errors.New("not a migrated signet"), err)
			}
			v.MigrationID, v.State = id, state
			v.Receipt, err = verifyArchive(ctx, dst, id)
			return err
		}()
		if err != nil {
			v.Error = err.Error()
		}
		if err != nil || !v.Receipt.OK || v.State != signetdb.MigrationVerified {
			ok = false
		}
		out = append(out, v)
	}
	return out, ok, nil
}

// ---- server state ---------------------------------------------------------------------

// importServerState writes the 2.x server state into server.db in one
// transaction: oauth.json once per server, recorded by its SHA-256 so a
// later signet refuses a changed file, and this signet's client devices,
// replaced key for key so a rerun is idempotent.
func importServerState(ctx context.Context, to, stateDir, slug string) (*ServerStateReceipt, error) {
	path := ServerPath(to)
	var sdb *serverdb.Store
	var err error
	if _, err = os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		sdb, err = serverdb.Create(ctx, path)
	} else {
		sdb, err = serverdb.Open(ctx, path)
	}
	if err != nil {
		return nil, err
	}
	defer sdb.Close()
	out := &ServerStateReceipt{}
	err = sdb.DB.Transact(ctx, func(tx *sql.Tx) error {
		var err error
		out.OAuthSHA256, out.OAuthImported, out.ClientDevices, err = server.ImportMigrated2x(ctx, tx, stateDir, slug)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// pauseUnserved pauses every active adoption source the 2.x server didn't
// serve: a signet2 (canon) source not in the signet's canon list, or a git
// or folder (legacy) source not in its legacy map. Each pause is a 3.0
// settings revision, written by the owner through the CLI on the server's
// device, after the migration has verified the 2.x registrations.
func pauseUnserved(dst *memory.Store, sc twoXSignet, owner string) ([]string, error) {
	sources, err := dst.AdoptionSources()
	if err != nil {
		return nil, err
	}
	served := map[string]bool{}
	for _, id := range sc.Canon {
		served["signet2\x00"+id] = true
	}
	for id := range sc.Legacy {
		served["git\x00"+id], served["folder\x00"+id] = true, true
	}
	author := memory.Authorship{DeviceID: sc.DeviceID, Actor: owner, Harness: "mandalore migrate from-2x", Via: signetdb.ViaCLI}
	paused := []string{}
	for _, src := range sources {
		if src.State != "active" || served[src.Adapter+"\x00"+src.ID] {
			continue
		}
		if _, err := dst.ChangeAdoptionSource(src.ID, memory.SourceChange{Pause: true, Reason: memory.MigrationPauseReason}, author); err != nil {
			return nil, err
		}
		paused = append(paused, src.ID)
	}
	return paused, nil
}

// ownerName is the 2.x configuration's owner name, or "Owner".
func ownerName(c twoXConfig) string {
	if name, ok := c.Owner["name"].(string); ok && name != "" {
		return name
	}
	return "Owner"
}
