package adoption_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/adoption"
	"github.com/acoz-labs/mandalore/internal/foundlings"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/migrate2x"
	"github.com/acoz-labs/mandalore/internal/server"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// Acceptance 4: a 2.x signet with foundling registrations of each kind (a
// canon signet, a pinned Git repository, a local folder) migrates, and
// the sources the 2.x server served sync under 3.0 with no re-registration,
// from the 2.x configuration's roots; the ones it didn't serve stay paused
// and fetch nothing until resumed; and the migration still verifies.
func TestMigratedFoundlingsSync(t *testing.T) {
	ctx := context.Background()
	srv := testfixture.NewTwoXServer(t, false, "primary")
	sig := srv.Signets["primary"]

	// The sources: another 2.x signet, a repository of documents, a folder.
	canon := testfixture.NewTwoXServer(t, false, "canon").Signets["canon"]
	canonHead := testfixture.Git(t, canon.Root, "rev-parse", "HEAD")
	docs := t.TempDir()
	testfixture.Git(t, docs, "init", "--quiet", "--initial-branch=main")
	if err := os.WriteFile(filepath.Join(docs, "guide.md"), []byte("# Guide\n\nPinned document text.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	testfixture.Git(t, docs, "add", "-A")
	testfixture.Git(t, docs, "commit", "--quiet", "-m", "synthetic")
	docsCommit := testfixture.Git(t, docs, "rev-parse", "HEAD")
	folder := t.TempDir()
	if err := os.WriteFile(filepath.Join(folder, "notes.md"), []byte("# Notes\n\nFolder text.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	obs, err := foundlings.Observe(ctx, memory.FoundlingSource{Kind: "local", Locator: "synthetic-folder"}, folder)
	if err != nil {
		t.Fatal(err)
	}

	// Register them through the 2.x engine, then publish the signet.
	svc, err := memory.OpenService(sig.Root, memory.Authorship{DeviceID: sig.DeviceID, Actor: "Synthetic owner", Harness: "synthetic"})
	if err != nil {
		t.Fatal(err)
	}
	canonPin := memory.SourcePin{Algorithm: "git-sha1", Value: canonHead}
	reg := func(w memory.FoundlingWrite) string {
		t.Helper()
		w.State, w.Reason, w.Description = "active", "added", "Synthetic source"
		r, err := svc.WriteFoundling(w)
		if err != nil {
			t.Fatal(err)
		}
		return r.FoundlingID
	}
	canonServed := reg(memory.FoundlingWrite{Name: "Canon", Mode: "canon", Branch: "main", SourceSignetID: canon.SignetID,
		Source: memory.FoundlingSource{Kind: "git", Locator: "https://git.example.com/canon.git"}, Pin: canonPin})
	canonUnserved := reg(memory.FoundlingWrite{Name: "Other canon", Mode: "canon", Branch: "main", SourceSignetID: canon.SignetID,
		Source: memory.FoundlingSource{Kind: "git", Locator: "https://git.example.com/canon-unserved.git"}, Pin: canonPin})
	gitServed := reg(memory.FoundlingWrite{Name: "Docs", Source: memory.FoundlingSource{Kind: "git", Locator: "https://git.example.com/docs.git"},
		Pin: memory.SourcePin{Algorithm: "git-sha1", Value: docsCommit}})
	gitUnserved := reg(memory.FoundlingWrite{Name: "Other docs", Source: memory.FoundlingSource{Kind: "git", Locator: "https://git.example.com/docs-unserved.git"},
		Pin: memory.SourcePin{Algorithm: "git-sha1", Value: docsCommit}})
	folderServed := reg(memory.FoundlingWrite{Name: "Notes", Source: memory.FoundlingSource{Kind: "local", Locator: "synthetic-folder"},
		Pin: memory.SourcePin{Algorithm: "sha256", Value: obs.ContentSHA256}})
	testfixture.Git(t, sig.Root, "add", "-A")
	testfixture.Git(t, sig.Root, "commit", "--quiet", "-m", "registrations")
	testfixture.Git(t, sig.Root, "push", "--quiet", "file://"+sig.RemoteDir, "main")

	// The 2.x server served the first of each kind.
	var cfg map[string]any
	raw, err := os.ReadFile(srv.Config)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	legacy := map[string]string{gitServed: docs, folderServed: folder}
	s0 := cfg["signets"].([]any)[0].(map[string]any)
	s0["canon"], s0["legacy"] = []string{canonServed}, legacy
	raw, _ = json.Marshal(cfg)
	if err := os.WriteFile(srv.Config, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	to := t.TempDir()
	r, err := migrate2x.FromTwoX(ctx, migrate2x.Options{Config: srv.Config, Slug: "primary", To: to})
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	for _, id := range []string{canonUnserved, gitUnserved} {
		if !slices.Contains(r.PausedSources, id) {
			t.Fatalf("%s wasn't paused: %v", id, r.PausedSources)
		}
	}
	for _, id := range []string{canonServed, gitServed, folderServed} {
		if slices.Contains(r.PausedSources, id) {
			t.Fatalf("served %s was paused", id)
		}
	}

	// 3.0, with the 2.x configuration's roots and nothing re-registered.
	path := migrate2x.SignetPath(to, "primary")
	m30, err := memory.OpenServiceDB(path, memory.Authorship{DeviceID: sig.DeviceID, Actor: "Synthetic owner", Harness: "test"}, memory.DBOptions{Via: signetdb.ViaMCP})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m30.Close() })
	store, err := m30.Store()
	if err != nil {
		t.Fatal(err)
	}
	runner, err := adoption.Open(store, m30.LocalDir(), adoption.DefaultLimits, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { runner.Close() })
	runner.Sleep = func(time.Duration) {}
	// Every locator resolves to a local remote, so a regression fails
	// here instead of reaching the network; the unserved ones get their
	// own remotes, so the recorder can tell whether they were fetched.
	publish := func(dir string) string {
		remote := filepath.Join(t.TempDir(), "remote.git")
		testfixture.Git(t, dir, "init", "--quiet", "--bare", "--initial-branch=main", remote)
		testfixture.Git(t, dir, "push", "--quiet", "file://"+remote, "main")
		return "file://" + remote
	}
	remotes := map[string]string{
		"https://git.example.com/canon.git": "file://" + canon.RemoteDir, "https://git.example.com/canon-unserved.git": publish(canon.Root),
		"https://git.example.com/docs.git": publish(docs), "https://git.example.com/docs-unserved.git": publish(docs),
	}
	adoption.UseTestRemotes(t, func(loc string) string {
		if r, ok := remotes[loc]; ok {
			return r
		}
		t.Errorf("a fetch of an unknown locator: %s", loc)
		return "file:///nonexistent"
	})
	var fetched []string
	adoption.RecordGit(t, func(args []string) {
		if slices.Contains(args, "fetch") {
			fetched = append(fetched, strings.Join(args, " "))
		}
	})
	unservedFetched := func() bool {
		for _, f := range fetched {
			if strings.Contains(f, strings.TrimPrefix(remotes["https://git.example.com/canon-unserved.git"], "file://")) ||
				strings.Contains(f, strings.TrimPrefix(remotes["https://git.example.com/docs-unserved.git"], "file://")) {
				return true
			}
		}
		return false
	}
	g := adoption.Git{Stage: t.TempDir()}
	m := &adoption.Manager{Runner: runner, Store: store, Slots: make(chan struct{}, adoption.MaxConcurrentPulls), CanonEvery: adoption.DefaultLimits.PullDeadline,
		Log: log.New(io.Discard, "", 0), Local: func(id string) adoption.Local { return adoption.Local{Root: legacy[id]} },
		Adapters: map[string]adoption.Adapter{"folder": adoption.Folder{}, "git": adoption.GitDocuments{Git: g}, "signet2": adoption.Signet2{Git: g}}}
	m.Tick(ctx)
	m.Wait()
	for id, want := range map[string]int{canonServed: 3, gitServed: 1, folderServed: 1, canonUnserved: 0, gitUnserved: 0} {
		n, err := store.AdoptedCount(id)
		if err != nil || (want == 0) != (n == 0) || n < want {
			t.Errorf("%s: %d items (want %d or more): %v", id, n, want, err)
		}
	}
	for _, id := range []string{canonUnserved, gitUnserved} {
		if src, err := store.AdoptionSourceByID(id); err != nil || src.State != "paused" {
			t.Fatalf("%s: %+v %v", id, src, err)
		}
	}
	if unservedFetched() {
		t.Fatal("a paused source was fetched")
	}
	// migrate verify still compares a source the migration paused, in
	// every field but its state.
	if _, ok, err := migrate2x.Verify(ctx, to, nil); err != nil || !ok {
		t.Fatalf("migrate verify after the pauses: %v", err)
	}
	raw30, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw30.Close()
	if _, err := raw30.Exec("UPDATE adoption_sources SET locator = 'https://elsewhere.example.com/x.git' WHERE source_id = ?", gitUnserved); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := migrate2x.Verify(ctx, to, nil); ok {
		t.Fatal("migrate verify missed a changed locator on a paused source")
	}
	if _, err := raw30.Exec("UPDATE adoption_sources SET locator = 'https://git.example.com/docs-unserved.git' WHERE source_id = ?", gitUnserved); err != nil {
		t.Fatal(err)
	}
	// Resuming each unserved source with `adopt repin --resume` (the
	// command's server function, on a 3.0 configuration naming the
	// migrated signet) syncs it.
	c30 := server.Config{Listen: "127.0.0.1:8730", PublicURL: "https://memory.example.com", StateDir: to, Owner: server.Owner{Name: "Synthetic owner"},
		Signets: []server.SignetConfig{{Slug: "primary", Database: path, SignetID: sig.SignetID, Legacy: legacy}}}
	for _, id := range []string{canonUnserved, gitUnserved} {
		if src, err := server.AdoptRepin(c30, "primary", id, server.AdoptRepinInput{Resume: true}); err != nil || src.State != "active" {
			t.Fatalf("resume %s: %+v %v", id, src, err)
		}
		if c, err := m.Sync(ctx, id); err != nil || c.Upserted == 0 {
			t.Fatalf("resumed %s: %+v %v", id, c, err)
		}
	}
	if !unservedFetched() {
		t.Fatal("the recorder saw no fetch of the resumed sources")
	}
	// The migration still verifies, its 2.x registrations compared.
	v, ok, err := migrate2x.Verify(ctx, to, nil)
	if err != nil || !ok {
		t.Fatalf("migrate verify: %+v %v", v, err)
	}
}
