package adoption

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/memory"
)

// Production allows only https and ssh: a file:// or local-path remote is
// refused by Git, with protocol.file.allow=never and GIT_ALLOW_PROTOCOL
// without file on the call (#349 PR 4 attacker pass). The stored locators
// here are valid https ones that the test transport rewrites, so Git's own
// refusal is what's tested; a file:// locator stored in the signet is
// refused before Git runs (#364), shown last.
func TestProductionRefusesFileRemotes(t *testing.T) {
	var fetches [][2][]string
	gitRecorder = func(args, env []string) {
		if slices.Contains(args, "fetch") {
			fetches = append(fetches, [2][]string{args, env})
		}
	}
	t.Cleanup(func() { gitRecorder = nil })
	f := newFixture(t, "unused")
	dir, commit := repo(t, map[string]string{"a.md": "apple"})
	remote := bare(t, dir)
	rewrite := map[string]string{
		"https://git.example.invalid/docs.git": remote,
		"https://git.example.invalid/path.git": strings.TrimPrefix(remote, "file://"),
	}
	testTransport = func(l string) string { return rewrite[l] }
	t.Cleanup(func() { testTransport = nil })
	f.addSource(t, memory.AdoptionSource{ID: "docs", Adapter: "git", Mode: "legacy", Locator: "https://git.example.invalid/docs.git", PinAlgorithm: "git-sha1", Pin: commit})
	f.addSource(t, memory.AdoptionSource{ID: "path", Adapter: "git", Mode: "legacy", Locator: "https://git.example.invalid/path.git", PinAlgorithm: "git-sha1", Pin: commit})
	f.addSource(t, memory.AdoptionSource{ID: "stored", Adapter: "git", Mode: "legacy", Locator: remote, PinAlgorithm: "git-sha1", Pin: commit})
	m := f.manager(t, gitAdapters(t), nil)
	for _, id := range []string{"docs", "path", "stored"} {
		if _, err := m.Sync(bg, id); err == nil {
			t.Fatalf("%s: a local remote was fetched", id)
		}
		if _, last, _ := f.store.AdoptionSummary(id); last.Error != CodeUnavailable {
			t.Fatalf("%s: %+v", id, last)
		}
	}
	if len(fetches) != 2 {
		t.Fatalf("%d fetches recorded, want 2 (none for the stored file locator)", len(fetches))
	}
	for _, call := range fetches {
		if !containsPair(call[0], "-c", "protocol.file.allow=never") || !slices.Contains(call[1], "GIT_ALLOW_PROTOCOL=https") {
			t.Fatalf("a production fetch allows file: %q", call[0])
		}
	}
}

// The Git bounds, each at its edge (plan, Proof).
func TestGitBounds(t *testing.T) {
	allowFileRemotes(t)
	t.Run("text limit", func(t *testing.T) {
		f := newFixture(t, "unused")
		f.run.limits.TextPerItem = 10
		dir, commit := repo(t, map[string]string{"ok.md": "ten bytes!", "over.md": "eleven byte", "far.md": strings.Repeat("x", 100),
			"latin.md": "caf\xe9 au lait"})
		f.addSource(t, memory.AdoptionSource{ID: "docs", Adapter: "git", Mode: "legacy", Locator: bare(t, dir), PinAlgorithm: "git-sha1", Pin: commit})
		g := Git{Stage: t.TempDir()}
		m := f.manager(t, map[string]Adapter{"git": GitDocuments{Git: g, MaxText: 10}}, nil)
		c, err := m.Sync(bg, "docs")
		// ok.md adopted; over.md read and refused; far.md not read
		// (skipped); latin.md not UTF-8 (skipped).
		if err != nil || c.Upserted != 1 || c.Refused != 1 || c.Skipped != 2 {
			t.Fatalf("%+v %v", c, err)
		}
	})
	t.Run("output cap", func(t *testing.T) {
		f := newFixture(t, "unused")
		dir, commit := repo(t, map[string]string{"a.md": "apple", "b.md": "birch", "c.md": "cedar"})
		f.addSource(t, memory.AdoptionSource{ID: "docs", Adapter: "git", Mode: "legacy", Locator: bare(t, dir), PinAlgorithm: "git-sha1", Pin: commit})
		m := f.manager(t, gitAdapters(t), nil)
		saved := maxGitOutput
		maxGitOutput = 100 // ls-tree of three entries is longer
		t.Cleanup(func() { maxGitOutput = saved })
		if _, err := m.Sync(bg, "docs"); err == nil {
			t.Fatal("synced over the output cap")
		}
		if _, last, _ := f.store.AdoptionSummary("docs"); last.Error != CodeLimit {
			t.Fatalf("%+v", last)
		}
	})
	t.Run("deadline", func(t *testing.T) {
		f := newFixture(t, "unused")
		dir, commit := repo(t, map[string]string{"a.md": "apple"})
		f.addSource(t, memory.AdoptionSource{ID: "docs", Adapter: "git", Mode: "legacy", Locator: bare(t, dir), PinAlgorithm: "git-sha1", Pin: commit})
		f.run.limits.PullDeadline = time.Nanosecond
		m := f.manager(t, gitAdapters(t), nil)
		if _, err := m.Sync(bg, "docs"); err == nil {
			t.Fatal("synced past its deadline")
		}
		if _, last, _ := f.store.AdoptionSummary("docs"); last.Error != CodeDeadline {
			t.Fatalf("%+v", last)
		}
	})
	t.Run("canon file over 4 MiB", func(t *testing.T) {
		f := newFixture(t, "unused")
		dir, id, _ := twoXSignet(t)
		commitFiles(t, dir, map[string]string{"memory/oversized.json": strings.Repeat("x", canonMaxFile+1)}, nil)
		f.addSource(t, memory.AdoptionSource{ID: "canon", Adapter: "signet2", Mode: "canon", Locator: bare(t, dir), Branch: "main", ExpectedSignetID: id})
		m := f.manager(t, gitAdapters(t), nil)
		if _, err := m.Sync(bg, "canon"); err == nil {
			t.Fatal("synced a canon file over 4 MiB")
		}
		if _, last, _ := f.store.AdoptionSummary("canon"); last.Error != CodeLimit {
			t.Fatalf("%+v", last)
		}
	})
	t.Run("corrupt 2.x signet", func(t *testing.T) {
		f := newFixture(t, "unused")
		dir, id, _ := twoXSignet(t)
		var revision string
		filepath.WalkDir(filepath.Join(dir, "memory", "records"), func(p string, d os.DirEntry, err error) error {
			if err == nil && revision == "" && strings.HasSuffix(p, ".json") {
				revision = p
			}
			return nil
		})
		rel, _ := filepath.Rel(dir, revision)
		commitFiles(t, dir, map[string]string{filepath.ToSlash(rel): `{"schema_version": 2}`}, nil)
		f.addSource(t, memory.AdoptionSource{ID: "canon", Adapter: "signet2", Mode: "canon", Locator: bare(t, dir), Branch: "main", ExpectedSignetID: id})
		m := f.manager(t, gitAdapters(t), nil)
		if _, err := m.Sync(bg, "canon"); err == nil {
			t.Fatal("synced a signet the 2.x reader refuses")
		}
		if _, last, _ := f.store.AdoptionSummary("canon"); last.Error != CodeChanged {
			t.Fatalf("%+v", last)
		}
	})
}

// A configured root whose .git is a symlink or a gitdir file is refused,
// as 2.x refused it; a root needs no token, set or not.
func TestConfiguredRootChecks(t *testing.T) {
	allowFileRemotes(t)
	dir, commit := repo(t, map[string]string{"a.md": "apple"})
	other, _ := repo(t, map[string]string{"a.md": "another repository"})
	linked := t.TempDir()
	if err := os.Symlink(filepath.Join(other, ".git"), filepath.Join(linked, ".git")); err != nil {
		t.Fatal(err)
	}
	pointer := t.TempDir()
	write(t, pointer, ".git", "gitdir: "+filepath.Join(other, ".git")+"\n")
	f := newFixture(t, "unused")
	for _, id := range []string{"plain", "linked", "pointer"} {
		f.addSource(t, memory.AdoptionSource{ID: id, Adapter: "git", Mode: "legacy", Locator: "https://git.example.com/docs.git", PinAlgorithm: "git-sha1", Pin: commit})
	}
	m := f.manager(t, gitAdapters(t), nil)
	roots := map[string]string{"plain": dir, "linked": linked, "pointer": pointer}
	m.Local = func(id string) Local { return Local{Root: roots[id], HTTPSTokenEnv: "UNSET_SYNTHETIC_TOKEN"} }
	if _, err := m.Sync(bg, "plain"); err != nil {
		t.Fatalf("a configured root needed the token: %v", err)
	}
	for _, id := range []string{"linked", "pointer"} {
		if _, err := m.Sync(bg, id); err == nil {
			t.Fatalf("%s: a .git that isn't a directory was read", id)
		}
		if _, last, _ := f.store.AdoptionSummary(id); last.Error != CodeChanged {
			t.Fatalf("%s: %+v", id, last)
		}
	}
}

// The server sweeps Git stages a crash left behind, and nothing else.
func TestGitStageSweep(t *testing.T) {
	stage := t.TempDir()
	for _, name := range []string{"fetch-left", "snapshot-left", "keep"} {
		if err := os.MkdirAll(filepath.Join(stage, name, "objects"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := (Git{Stage: stage}).Sweep(); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(stage)
	if len(entries) != 1 || entries[0].Name() != "keep" {
		t.Fatalf("left: %v", entries)
	}
	if err := (Git{Stage: filepath.Join(stage, "missing")}).Sweep(); err != nil {
		t.Fatalf("a missing stage: %v", err)
	}
}
