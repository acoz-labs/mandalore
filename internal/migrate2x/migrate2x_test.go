package migrate2x

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

var ctx = context.Background()

// tree lists every path under the roots, the .git folder included, with
// its type, mode and content hash, so a new, changed or removed file, a
// mode change or a rewritten index all show.
func tree(t *testing.T, roots ...string) []string {
	t.Helper()
	var out []string
	for _, root := range roots {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			info, err := os.Lstat(p)
			if err != nil {
				return err
			}
			line := fmt.Sprintf("%s %v", p, info.Mode())
			if info.Mode().IsRegular() {
				raw, err := os.ReadFile(p)
				if err != nil {
					return err
				}
				sum := sha256.Sum256(raw)
				line += " " + hex.EncodeToString(sum[:])
			}
			out = append(out, line)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	sort.Strings(out)
	return out
}

func sameTree(t *testing.T, before, after []string) {
	t.Helper()
	if strings.Join(before, "\n") != strings.Join(after, "\n") {
		a, b := map[string]bool{}, map[string]bool{}
		for _, l := range before {
			a[l] = true
		}
		for _, l := range after {
			b[l] = true
		}
		for l := range a {
			if !b[l] {
				t.Errorf("changed or removed: %s", l)
			}
		}
		for l := range b {
			if !a[l] {
				t.Errorf("new or changed: %s", l)
			}
		}
		t.Fatal("the 2.x source changed")
	}
}

func options(srv testfixture.TwoXServer, slug, to string) Options {
	return Options{Config: srv.Config, Slug: slug, To: to}
}

func rows(t *testing.T, path, query string, args ...any) int {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Acceptance 1: a copy of a synthetic 2.x signet migrates, verification
// passes against the 2.x reader, and the 2.x source is byte-identical
// afterwards, with and without a .mandalore folder.
func TestMigrationVerifiesAndLeavesTheSourceUntouched(t *testing.T) {
	for _, keepLocal := range []bool{false, true} {
		t.Run(fmt.Sprintf("local state %v", keepLocal), func(t *testing.T) {
			srv := testfixture.NewTwoXServer(t, keepLocal, "primary")
			sig := srv.Signets["primary"]
			// A tracked file with a new modification time makes git status
			// refresh .git/index unless optional locks are off.
			later := time.Now().Add(time.Hour)
			if err := os.Chtimes(filepath.Join(sig.Root, "signet.json"), later, later); err != nil {
				t.Fatal(err)
			}
			before := tree(t, sig.Root, srv.StateDir, sig.RemoteDir)
			to := t.TempDir()
			r, err := FromTwoX(ctx, options(srv, "primary", to))
			if err != nil {
				t.Fatalf("%v\n%+v", err, r)
			}
			sameTree(t, before, tree(t, sig.Root, srv.StateDir, sig.RemoteDir))
			if !keepLocal {
				if _, err := os.Lstat(filepath.Join(sig.Root, ".mandalore")); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("the migration created .mandalore in the source")
				}
			}
			if r.Result != signetdb.MigrationVerified || !r.Verification.OK || r.RemoteCheck != "matched" || r.SourceCommit == "" {
				t.Fatalf("receipt %+v", r)
			}
			for name, c := range r.Verification.Counts {
				if c[0] != c[1] || c[0] == 0 {
					t.Errorf("%s: 2.x %d, signet.db %d (the fixture must hold some of each)", name, c[0], c[1])
				}
			}
			v := r.Verification
			if v.RecordsChecked == 0 || v.ScopesChecked == 0 || len(v.SampleRevisions) != v.Counts["revisions"][0] || len(v.SampleJournal) == 0 || v.SearchChecked == 0 {
				t.Fatalf("verification checked too little: %+v", v)
			}
			db := SignetPath(to, "primary")
			// Conflicts the clones made survive the migration.
			for _, q := range []string{
				"SELECT count(*) FROM record_state WHERE content_conflict = 1",
				"SELECT count(*) FROM record_state WHERE move_conflict = 1",
				"SELECT count(*) FROM record_state WHERE visibility = 'conflict'",
				"SELECT count(*) FROM adoption_sources WHERE state = 'paused'",
				"SELECT count(*) FROM writes WHERE transport_session IS NOT NULL AND via = 'migration'",
				"SELECT count(*) FROM writes w JOIN evidence_sources s ON s.write_id = w.write_id WHERE w.actor IS NULL",
				"SELECT count(*) FROM import_files WHERE path LIKE 'state_dir/signets/primary/migration.json'",
			} {
				if rows(t, db, q) == 0 {
					t.Errorf("none: %s", q)
				}
			}
			if rows(t, db, "SELECT count(*) FROM writes WHERE via = 'migration' AND migration_id IS NULL") != 0 {
				t.Error("a migrated write doesn't name its migration")
			}
			// Nothing machine-local or secret is archived.
			if n := rows(t, db, "SELECT count(*) FROM import_files WHERE path LIKE '%oauth.json' OR path LIKE '%devices.json' OR path LIKE '%backup.json' OR path LIKE '.mandalore/%' OR path LIKE '.git/%'"); n != 0 {
				t.Errorf("%d machine-local or server-state files archived", n)
			}
			if report, err := memory.CheckDB(db); err != nil || !report.OK() {
				t.Fatalf("check: %+v %v", report, err)
			}
			results, ok, err := Verify(ctx, to)
			if err != nil || !ok || len(results) != 1 || results[0].State != signetdb.MigrationVerified {
				t.Fatalf("verify: %+v %v %v", results, ok, err)
			}
			svc, err := memory.OpenServiceDB(db, memory.Authorship{DeviceID: sig.DeviceID, Actor: "Synthetic owner", Harness: "test"}, memory.DBOptions{Via: signetdb.ViaCLI})
			if err != nil {
				t.Fatalf("a verified migration must open: %v", err)
			}
			svc.Close()
		})
	}
}

func TestServerStateMigrates(t *testing.T) {
	srv := testfixture.NewTwoXServer(t, false, "primary")
	to := t.TempDir()
	r, err := FromTwoX(ctx, options(srv, "primary", to))
	if err != nil {
		t.Fatal(err)
	}
	if r.ServerState == nil || !r.ServerState.OAuthImported || r.ServerState.ClientDevices != 3 {
		t.Fatalf("server state %+v", r.ServerState)
	}
	db := ServerPath(to)
	for q, want := range map[string]int{
		"SELECT count(*) FROM owner":                                     1,
		"SELECT count(*) FROM passkeys WHERE enrolled_at IS NULL":        1,
		"SELECT count(*) FROM owner_enrollments":                         1,
		"SELECT count(*) FROM oauth_clients":                             2,
		"SELECT count(*) FROM installations WHERE role = 'agent'":        2,
		"SELECT count(*) FROM grants":                                    2,
		"SELECT count(*) FROM tokens":                                    3,
		"SELECT count(*) FROM tokens WHERE used = 1":                     1,
		"SELECT count(*) FROM client_devices WHERE signet_slug = ?":      3,
		"SELECT count(*) FROM state_imports WHERE source = 'oauth.json'": 1,
	} {
		var got int
		if strings.Contains(q, "?") {
			got = rows(t, db, q, "primary")
		} else {
			got = rows(t, db, q)
		}
		if got != want {
			t.Errorf("%s: %d, want %d", q, got, want)
		}
	}
}

func TestPreflightRefusesAndWritesNothing(t *testing.T) {
	for name, spoil := range map[string]func(t *testing.T, srv testfixture.TwoXServer, sig testfixture.TwoXSignet) func(){
		"dirty worktree": func(t *testing.T, _ testfixture.TwoXServer, sig testfixture.TwoXSignet) func() {
			if err := os.WriteFile(filepath.Join(sig.Root, "memory", "stray.txt"), []byte("x"), 0600); err != nil {
				t.Fatal(err)
			}
			return nil
		},
		"not on main": func(t *testing.T, _ testfixture.TwoXServer, sig testfixture.TwoXSignet) func() {
			testfixture.Git(t, sig.Root, "checkout", "-q", "-b", "other")
			return nil
		},
		"remote ahead": func(t *testing.T, _ testfixture.TwoXServer, sig testfixture.TwoXSignet) func() {
			other := filepath.Join(t.TempDir(), "other")
			testfixture.Git(t, filepath.Dir(other), "clone", "-q", "file://"+sig.RemoteDir, other)
			testfixture.Git(t, other, "commit", "-q", "--allow-empty", "-m", "another writer")
			testfixture.Git(t, other, "push", "-q", "origin", "main")
			return nil
		},
		"backup pending": func(t *testing.T, srv testfixture.TwoXServer, sig testfixture.TwoXSignet) func() {
			p := filepath.Join(srv.StateDir, "signets", sig.Slug, "backup.json")
			if err := os.WriteFile(p, []byte(`{"state":"pending","pending_push":true}`), 0600); err != nil {
				t.Fatal(err)
			}
			return nil
		},
		"pending intent": func(t *testing.T, _ testfixture.TwoXServer, sig testfixture.TwoXSignet) func() {
			dir := filepath.Join(sig.Root, ".mandalore")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			intent := `{"digest":"` + strings.Repeat("a", 64) + `","journal":{"schema_version":1,"id":"event-pending","kind":"note","summary":"never published","recorded_at":"2026-11-01T12:00:00Z","authorship":{"device_id":"` + sig.DeviceID + `","actor":"x","harness":"x","model":null,"session_id":null}}}`
			if err := os.WriteFile(filepath.Join(dir, "operation-"+strings.Repeat("b", 64)+".json"), []byte(intent), 0600); err != nil {
				t.Fatal(err)
			}
			return nil
		},
		"writer lock held": func(t *testing.T, _ testfixture.TwoXServer, sig testfixture.TwoXSignet) func() {
			dir := filepath.Join(sig.Root, ".mandalore")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			f, err := os.OpenFile(filepath.Join(dir, "write.lock"), os.O_CREATE|os.O_RDWR, 0600)
			if err != nil {
				t.Fatal(err)
			}
			if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
				t.Fatal(err)
			}
			return func() { f.Close() }
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := testfixture.NewTwoXServer(t, false, "primary")
			sig := srv.Signets["primary"]
			if release := spoil(t, srv, sig); release != nil {
				defer release()
			}
			before := tree(t, sig.Root, srv.StateDir)
			to := t.TempDir()
			if _, err := FromTwoX(ctx, options(srv, "primary", to)); err == nil || !strings.Contains(err.Error(), "preflight") {
				t.Fatalf("not refused in preflight: %v", err)
			}
			sameTree(t, before, tree(t, sig.Root, srv.StateDir))
			if entries, _ := os.ReadDir(to); len(entries) != 0 {
				t.Fatalf("a refused migration wrote %v", entries)
			}
		})
	}
}

func TestFormatOneIsRefused(t *testing.T) {
	srv := testfixture.NewTwoXServer(t, false, "primary")
	sig := srv.Signets["primary"]
	raw, err := os.ReadFile(filepath.Join(sig.Root, "signet.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sig.Root, "signet.json"), []byte(strings.Replace(string(raw), `"schema_version": 2`, `"schema_version": 1`, 1)), 0600); err != nil {
		t.Fatal(err)
	}
	testfixture.Git(t, sig.Root, "commit", "-q", "-am", "format 1")
	testfixture.Git(t, sig.Root, "push", "-q", "file://"+sig.RemoteDir, "main")
	if _, err := FromTwoX(ctx, options(srv, "primary", t.TempDir())); err == nil || !strings.Contains(err.Error(), "format") {
		t.Fatalf("format 1: %v", err)
	}
}

func TestLateFailureMarksFailedAndRerunNeedsRemoval(t *testing.T) {
	srv := testfixture.NewTwoXServer(t, false, "primary")
	to := t.TempDir()
	afterMap = func() error { return errors.New("injected failure after mapping") }
	r, err := FromTwoX(ctx, options(srv, "primary", to))
	afterMap = nil
	if err == nil || r.Result != signetdb.MigrationFailed {
		t.Fatalf("late failure: %+v %v", r, err)
	}
	db := SignetPath(to, "primary")
	if rows(t, db, "SELECT count(*) FROM migrations WHERE state = 'failed' AND receipt LIKE '%injected failure%'") != 1 {
		t.Fatal("the migration isn't failed with its reason")
	}
	if _, err := os.Lstat(ServerPath(to)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("server.db written for a signet that didn't verify")
	}
	sig := srv.Signets["primary"]
	if _, err := memory.OpenServiceDB(db, memory.Authorship{DeviceID: sig.DeviceID, Actor: "x", Harness: "x"}, memory.DBOptions{Via: signetdb.ViaCLI}); err == nil || !strings.Contains(err.Error(), "not verified") {
		t.Fatalf("a failed migration opened for serving: %v", err)
	}
	if _, err := FromTwoX(ctx, options(srv, "primary", to)); err == nil || !strings.Contains(err.Error(), "remove it and rerun") || !strings.Contains(err.Error(), db) {
		t.Fatalf("rerun over a failed migration: %v", err)
	}
	if err := os.Remove(db); err != nil {
		t.Fatal(err)
	}
	if r, err := FromTwoX(ctx, options(srv, "primary", to)); err != nil || r.Result != signetdb.MigrationVerified {
		t.Fatalf("rerun after removal: %+v %v", r, err)
	}
	if _, err := FromTwoX(ctx, options(srv, "primary", to)); err == nil || !strings.Contains(err.Error(), "already migrated") {
		t.Fatalf("rerun over a verified migration: %v", err)
	}
}

func TestFailureAfterServerStateThenRerun(t *testing.T) {
	srv := testfixture.NewTwoXServer(t, false, "primary")
	to := t.TempDir()
	afterServerState = func() error { return errors.New("injected failure after server state") }
	r, err := FromTwoX(ctx, options(srv, "primary", to))
	afterServerState = nil
	if err == nil || r.Result != signetdb.MigrationFailed {
		t.Fatalf("failure after server state: %+v %v", r, err)
	}
	if rows(t, SignetPath(to, "primary"), "SELECT count(*) FROM migrations WHERE state = 'failed'") != 1 {
		t.Fatal("not failed")
	}
	if err := os.Remove(SignetPath(to, "primary")); err != nil {
		t.Fatal(err)
	}
	r, err = FromTwoX(ctx, options(srv, "primary", to))
	if err != nil || r.Result != signetdb.MigrationVerified || r.ServerState.OAuthImported {
		t.Fatalf("rerun: %+v %v", r, err)
	}
	if n := rows(t, ServerPath(to), "SELECT count(*) FROM client_devices WHERE signet_slug = 'primary'"); n != 3 {
		t.Fatalf("client devices after the rerun: %d", n)
	}
	if n := rows(t, ServerPath(to), "SELECT count(*) FROM tokens"); n != 3 {
		t.Fatalf("tokens imported twice: %d", n)
	}
}

func TestSecondSignetAddsItsDevicesOnly(t *testing.T) {
	srv := testfixture.NewTwoXServer(t, false, "primary", "second")
	to := t.TempDir()
	if r, err := FromTwoX(ctx, options(srv, "primary", to)); err != nil || !r.ServerState.OAuthImported {
		t.Fatalf("first: %+v %v", r, err)
	}
	r, err := FromTwoX(ctx, options(srv, "second", to))
	if err != nil || r.ServerState.OAuthImported || r.Result != signetdb.MigrationVerified {
		t.Fatalf("second: %+v %v", r, err)
	}
	for _, slug := range []string{"primary", "second"} {
		if n := rows(t, ServerPath(to), "SELECT count(*) FROM client_devices WHERE signet_slug = ?", slug); n != 3 {
			t.Errorf("%s client devices: %d", slug, n)
		}
	}
	if results, ok, err := Verify(ctx, to); err != nil || !ok || len(results) != 2 {
		t.Fatalf("verify both: %+v %v %v", results, ok, err)
	}
}

func TestChangedOAuthStateRefusesTheNextSignet(t *testing.T) {
	srv := testfixture.NewTwoXServer(t, false, "primary", "second")
	to := t.TempDir()
	if _, err := FromTwoX(ctx, options(srv, "primary", to)); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(srv.StateDir, "oauth.json")
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, append(raw, ' '), 0600); err != nil {
		t.Fatal(err)
	}
	r, err := FromTwoX(ctx, options(srv, "second", to))
	if err == nil || !strings.Contains(err.Error(), "oauth.json changed") || r.Result != signetdb.MigrationFailed {
		t.Fatalf("changed oauth.json: %+v %v", r, err)
	}
	if n := rows(t, ServerPath(to), "SELECT count(*) FROM client_devices WHERE signet_slug = 'second'"); n != 0 {
		t.Fatalf("refused signet's devices written: %d", n)
	}
}

// migrate verify needs no 2.x checkout, and finds a row changed later.
func TestVerifyWithoutTheCheckoutAndAfterTampering(t *testing.T) {
	srv := testfixture.NewTwoXServer(t, false, "primary")
	to := t.TempDir()
	if _, err := FromTwoX(ctx, options(srv, "primary", to)); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(srv.Signets["primary"].Root); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := Verify(ctx, to); err != nil || !ok {
		t.Fatalf("verify without the checkout: %v %v", ok, err)
	}
	raw, err := sql.Open("sqlite", "file:"+SignetPath(to, "primary"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec("DROP TRIGGER journal_entries_no_update; UPDATE journal_entries SET summary = 'tampered'"); err != nil {
		t.Fatal(err)
	}
	results, ok, err := Verify(ctx, to)
	if err != nil || ok || len(results[0].Receipt.SampleMismatches) == 0 {
		t.Fatalf("tampering not found: %+v %v %v", results, ok, err)
	}
}
