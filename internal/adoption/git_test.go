package adoption

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// allowFileRemotes lets a test fetch from file:// remotes, as 2.x's test
// transport did; production allows only https and ssh.
func allowFileRemotes(t *testing.T) {
	t.Helper()
	testAllowFile = true
	t.Cleanup(func() { testAllowFile = false })
}

// repo makes a Git repository (a work tree on main) with files, committed.
func repo(t *testing.T, files map[string]string) (dir, commit string) {
	t.Helper()
	dir = t.TempDir()
	testfixture.Git(t, dir, "init", "--quiet", "--initial-branch=main")
	return dir, commitFiles(t, dir, files, nil)
}

func commitFiles(t *testing.T, dir string, files map[string]string, remove []string) string {
	t.Helper()
	for name, text := range files {
		write(t, dir, name, text)
	}
	for _, name := range remove {
		testfixture.Git(t, dir, "rm", "--quiet", "--", name)
	}
	testfixture.Git(t, dir, "add", "-A")
	testfixture.Git(t, dir, "commit", "--quiet", "--allow-empty", "-m", "synthetic")
	return testfixture.Git(t, dir, "rev-parse", "HEAD")
}

// bare publishes a work tree's main branch to a new bare remote and
// returns its file:// URL.
func bare(t *testing.T, dir string) string {
	t.Helper()
	remote := filepath.Join(t.TempDir(), "remote.git")
	testfixture.Git(t, dir, "init", "--quiet", "--bare", "--initial-branch=main", remote)
	testfixture.Git(t, dir, "push", "--quiet", "file://"+remote, "main")
	return "file://" + remote
}

// plainGit runs Git as a person would, with none of the adapter's
// hardening and env added to the environment: the positive controls.
func plainGit(t *testing.T, dir string, env []string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "protocol.file.allow=always"}, args...)...)
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "GIT_") {
			cmd.Env = append(cmd.Env, e)
		}
	}
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// markerScript writes an executable script that creates marker and exits,
// reading nothing: a hook, an fsmonitor or an ssh command.
func markerScript(t *testing.T, path, marker string) {
	t.Helper()
	scriptFile(t, path, "#!/bin/sh\ntouch '"+marker+"'\nexit 0\n")
}

// filterScript writes a clean/smudge filter that creates marker and
// passes its input through.
func filterScript(t *testing.T, path, marker string) {
	t.Helper()
	scriptFile(t, path, "#!/bin/sh\ntouch '"+marker+"'\nexec cat\n")
}

func scriptFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o700); err != nil {
		t.Fatal(err)
	}
}

func fired(marker string) bool {
	_, err := os.Stat(marker)
	return err == nil
}

func gitAdapters(t *testing.T) map[string]Adapter {
	g := Git{Stage: t.TempDir(), Log: t.Logf}
	return map[string]Adapter{"git": GitDocuments{Git: g}, "signet2": Signet2{Git: g}}
}

// Acceptance 1, the pinned repository row: a git source syncs at its pin,
// an edit and a deletion show after a repin, and it is removed in one
// step. Both the fetched and the configured-root paths are covered.
func TestGitSourceSyncsChangesAndIsRemoved(t *testing.T) {
	allowFileRemotes(t)
	for _, local := range []bool{false, true} {
		name := map[bool]string{false: "fetched", true: "configured root"}[local]
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, "unused")
			dir, first := repo(t, map[string]string{"guide/prune.md": "# Pruning\n\nCut in winter.\n", "notes.txt": "Birch loop.", "image.png": "binary"})
			remote := bare(t, dir)
			src := memory.AdoptionSource{ID: "docs", Adapter: "git", Mode: "legacy", Locator: remote, PinAlgorithm: "git-sha1", Pin: first}
			roots := map[string]string{}
			if local {
				roots["docs"] = dir
			}
			f.addSource(t, src)
			m := f.manager(t, gitAdapters(t), roots)
			c, err := m.Sync(bg, "docs")
			if err != nil || c.Upserted != 2 || c.Skipped != 1 {
				t.Fatalf("first sync: %+v %v", c, err)
			}
			if got := f.items(t, "docs")["guide/prune.md"]; got != "Pruning|# Pruning\n\nCut in winter.\n" {
				t.Fatalf("item: %q", got)
			}
			second := commitFiles(t, dir, map[string]string{"guide/prune.md": "# Pruning\n\nCut in late winter.\n"}, []string{"notes.txt"})
			if !local {
				testfixture.Git(t, dir, "push", "--quiet", remote, "main")
			}
			// Unchanged until re-pinned: a legacy source stays at its pin.
			if c, err := m.Sync(bg, "docs"); err != nil || c.Upserted != 0 || c.Deleted != 0 {
				t.Fatalf("sync at the old pin: %+v %v", c, err)
			}
			alg := "git-sha1"
			if _, err := f.store.ChangeAdoptionSource("docs", memory.SourceChange{Pin: &second, PinAlgorithm: &alg}, owner); err != nil {
				t.Fatal(err)
			}
			if c, err := m.Sync(bg, "docs"); err != nil || c.Upserted != 1 || c.Deleted != 1 {
				t.Fatalf("sync at the new pin: %+v %v", c, err)
			}
			if got := f.search(t, "late"); len(got) != 1 {
				t.Fatalf("the edit isn't found: %v", got)
			}
			if got := f.search(t, "birch"); len(got) != 0 {
				t.Fatalf("the deletion is still found: %v", got)
			}
			if n, err := f.store.RemoveAdoptionSource("docs", owner); err != nil || n != 1 {
				t.Fatalf("removed %d: %v", n, err)
			}
		})
	}
}

// A pin the repository doesn't have, or a fetch that fails, fails the run
// with a generic code and leaves the previous generation.
func TestGitSourceFailures(t *testing.T) {
	allowFileRemotes(t)
	f := newFixture(t, "unused")
	dir, first := repo(t, map[string]string{"a.md": "apple"})
	remote := bare(t, dir)
	f.addSource(t, memory.AdoptionSource{ID: "docs", Adapter: "git", Mode: "legacy", Locator: remote, PinAlgorithm: "git-sha1", Pin: first})
	m := f.manager(t, gitAdapters(t), nil)
	if _, err := m.Sync(bg, "docs"); err != nil {
		t.Fatal(err)
	}
	before := f.dump(t)
	missing := strings.Repeat("b", 40)
	alg := "git-sha1"
	if _, err := f.store.ChangeAdoptionSource("docs", memory.SourceChange{Pin: &missing, PinAlgorithm: &alg}, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Sync(bg, "docs"); err == nil {
		t.Fatal("a missing pin synced")
	}
	if _, last, _ := f.store.AdoptionSummary("docs"); last.State != "failed" || last.Error != CodeUnavailable {
		t.Fatalf("run: %+v", last)
	}
	if got := f.dump(t); got != before {
		t.Fatal("a failed pull changed items")
	}
}

// twoXSignet is the repository's synthetic format-2 2.x signet (labels,
// moves, withdrawals and a content conflict among its records), in a Git
// work tree on main, with its ID and a 2.x service on it.
func twoXSignet(t *testing.T) (dir, signetID string, svc *memory.Service) {
	t.Helper()
	srv := testfixture.NewTwoXServer(t, false, "canon")
	sig := srv.Signets["canon"]
	svc, err := memory.OpenService(sig.Root, memory.Authorship{DeviceID: sig.DeviceID, Actor: "Canon author", Harness: "synthetic"})
	if err != nil {
		t.Fatal(err)
	}
	return sig.Root, sig.SignetID, svc
}

// Acceptance 1, the canon 2.x signet row: a signet2 source syncs its
// current visible heads, an edit and a withdrawal show after the next
// sync, and it is removed in one step.
func TestSignet2SourceSyncsChangesAndIsRemoved(t *testing.T) {
	allowFileRemotes(t)
	f := newFixture(t, "unused")
	dir, id, svc := twoXSignet(t)
	remote := bare(t, dir)
	f.addSource(t, memory.AdoptionSource{ID: "canon", Adapter: "signet2", Mode: "canon", Locator: remote, Branch: "main", ExpectedSignetID: id})
	m := f.manager(t, gitAdapters(t), nil)
	c, err := m.Sync(bg, "canon")
	if err != nil || c.Upserted < 3 {
		t.Fatalf("first sync: %+v %v", c, err)
	}
	first := c.Upserted
	var topic string
	if err := f.store.DB().Reader().QueryRow("SELECT source_scope FROM adopted_items WHERE source_id = 'canon' AND title LIKE 'Garden uses raised beds%' LIMIT 1").Scan(&topic); err != nil || topic != "Kitchen garden" {
		t.Fatalf("topic %q: %v", topic, err)
	}
	var conflicts int
	if err := f.store.DB().Reader().QueryRow("SELECT count(*) FROM adopted_items WHERE source_id = 'canon' AND external_id LIKE '%#%'").Scan(&conflicts); err != nil || conflicts < 2 {
		t.Fatalf("records in content conflict give %d items, want one per head: %v", conflicts, err)
	}
	// An edit (a new revision) and a withdrawal on the 2.x side.
	heads, err := svc.RecallableRecordsAll()
	if err != nil {
		t.Fatal(err)
	}
	for recordID, head := range heads {
		switch head.Summary {
		case "Seeds come from the co-op":
			garden := head.Scope
			if _, err := svc.Remember(memory.Write{Kind: head.Kind, Summary: "Seeds come from the co-op, zinnia too", Body: "Heirloom seeds, zinnia too.", Basis: "observation",
				Reason: "measured", Scope: &garden, RecordID: recordID, Supersedes: []string{head.ID}}); err != nil {
				t.Fatal(err)
			}
		case "Bank branch closes Fridays at noon":
			h, err := svc.VisibilityHistory(recordID, 0, 10)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := svc.ChangeVisibility(t.Context(), "withdraw", memory.VisibilityWrite{RecordID: recordID, ContentHeads: h.State.ContentHeads, VisibilityHeads: h.State.VisibilityHeads, Reason: "outdated"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	commitFiles(t, dir, nil, nil)
	testfixture.Git(t, dir, "push", "--quiet", remote, "main")
	if c, err = m.Sync(bg, "canon"); err != nil || c.Upserted != 1 || c.Deleted != 1 {
		t.Fatalf("second sync: %+v %v", c, err)
	}
	if got := f.search(t, "zinnia"); len(got) != 1 {
		t.Fatalf("the edit isn't found: %v", got)
	}
	if got := f.search(t, "noon"); len(got) != 0 {
		t.Fatalf("the withdrawn record is still found: %v", got)
	}
	if n, err := f.store.RemoveAdoptionSource("canon", owner); err != nil || n != first-1 {
		t.Fatalf("removed %d, want %d: %v", n, first-1, err)
	}
}

// A signet2 source whose repository holds another signet is refused.
func TestSignet2RefusesAnotherSignet(t *testing.T) {
	allowFileRemotes(t)
	f := newFixture(t, "unused")
	dir, _, _ := twoXSignet(t)
	f.addSource(t, memory.AdoptionSource{ID: "canon", Adapter: "signet2", Mode: "canon", Locator: bare(t, dir), Branch: "main", ExpectedSignetID: "signet-someone-else"})
	m := f.manager(t, gitAdapters(t), nil)
	if _, err := m.Sync(bg, "canon"); err == nil {
		t.Fatal("synced another signet")
	}
	if _, last, _ := f.store.AdoptionSummary("canon"); last.State != "failed" || last.Error != CodeChanged {
		t.Fatalf("run: %+v", last)
	}
}

// Every Git call carries the whole hardening set, no inherited GIT_*
// variable, and only init, fetch, rev-parse, ls-tree or cat-file, on
// every adapter path: fetched and local, git and signet2, success and
// failure. Dropping any one flag fails this test.
func TestEveryGitCallIsHardened(t *testing.T) {
	allowFileRemotes(t)
	t.Setenv("GIT_DIR", "/nonexistent-inherited-git-dir")
	t.Setenv("GIT_CONFIG_PARAMETERS", "'core.hooksPath'='/tmp'")
	var mu sync.Mutex
	var calls [][2][]string
	gitRecorder = func(args, env []string) {
		mu.Lock()
		calls = append(calls, [2][]string{args, env})
		mu.Unlock()
	}
	t.Cleanup(func() { gitRecorder = nil })
	resetGitVersionCheck() // so the version check runs, and is recorded
	f := newFixture(t, "unused")
	dir, commit := repo(t, map[string]string{"a.md": "apple"})
	remote := bare(t, dir)
	canonDir, canonID, _ := twoXSignet(t)
	canonRemote := bare(t, canonDir)
	for _, src := range []memory.AdoptionSource{
		{ID: "fetched", Adapter: "git", Mode: "legacy", Locator: remote, PinAlgorithm: "git-sha1", Pin: commit},
		{ID: "local", Adapter: "git", Mode: "legacy", Locator: remote, PinAlgorithm: "git-sha1", Pin: commit},
		{ID: "missing", Adapter: "git", Mode: "legacy", Locator: remote, PinAlgorithm: "git-sha1", Pin: strings.Repeat("c", 40)},
		{ID: "canon", Adapter: "signet2", Mode: "canon", Locator: canonRemote, Branch: "main", ExpectedSignetID: canonID},
		{ID: "canon-local", Adapter: "signet2", Mode: "canon", Locator: canonRemote, Branch: "main", ExpectedSignetID: canonID},
		{ID: "no-branch", Adapter: "signet2", Mode: "canon", Locator: canonRemote, Branch: "absent", ExpectedSignetID: canonID},
	} {
		f.addSource(t, src)
	}
	m := f.manager(t, gitAdapters(t), map[string]string{"local": dir, "canon-local": canonDir})
	for _, id := range []string{"fetched", "local", "missing", "canon", "canon-local", "no-branch"} {
		_, err := m.Sync(bg, id)
		if (err == nil) != (id != "missing" && id != "no-branch") {
			t.Fatalf("%s: %v", id, err)
		}
	}
	if len(calls) < 20 {
		t.Fatalf("only %d Git calls recorded", len(calls))
	}
	// The expected hardening, written out here rather than read from the
	// runner, so dropping anything from the runner fails this test.
	wantFlags := []string{"core.hooksPath=/dev/null", "core.fsmonitor=false", "core.attributesFile=/dev/null", "core.askPass=",
		"core.sshCommand=false", "ssh.variant=ssh", "credential.interactive=false", "credential.helper=", "protocol.allow=never",
		"protocol.https.allow=always", "protocol.ssh.allow=never", "protocol.ext.allow=never", "fetch.recurseSubmodules=false",
		"submodule.recurse=false", "http.followRedirects=false"}
	wantEnv := []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_SYSTEM=/dev/null", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_ATTR_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "GIT_NO_LAZY_FETCH=1", "GIT_NO_REPLACE_OBJECTS=1", "GIT_ALLOW_PROTOCOL=https:file"}
	subs := map[string]bool{}
	for _, call := range calls {
		args, env := call[0], call[1]
		for _, flag := range wantFlags {
			if !containsPair(args, "-c", flag) {
				t.Fatalf("a call lacks -c %s: %q", flag, args)
			}
		}
		for _, want := range wantEnv {
			if !slices.Contains(env, want) {
				t.Fatalf("a call's environment lacks %s", want)
			}
		}
		for _, e := range env {
			key, _, _ := strings.Cut(e, "=")
			if strings.HasPrefix(key, "SSH_") || strings.HasPrefix(key, "GIT_") && !slices.Contains(wantEnv, e) {
				t.Fatalf("a call's environment carries %s", e)
			}
		}
		sub := ""
		for i := 1; i < len(args); i++ {
			if args[i-1] != "-c" && !strings.HasPrefix(args[i], "-") && !strings.Contains(args[i], "=") {
				sub = args[i]
				break
			}
		}
		if !slices.Contains(gitSubcommands, sub) {
			t.Fatalf("a call runs %q: %q", sub, args)
		}
		subs[sub] = true
	}
	for _, sub := range gitSubcommands {
		if !subs[sub] {
			t.Errorf("no recorded call ran %s", sub)
		}
	}
}

func containsPair(args []string, a, b string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == a && args[i+1] == b {
			return true
		}
	}
	return false
}

// resetGitVersionCheck forgets a passed Git version check.
func resetGitVersionCheck() {
	gitVersionChecked.Lock()
	gitVersionChecked.ok = false
	gitVersionChecked.Unlock()
}
