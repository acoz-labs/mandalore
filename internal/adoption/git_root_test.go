package adoption

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/memory"
)

// gitOut runs Git with stdin, isolated from the user's configuration, for
// building fixtures by plumbing.
func gitOut(t *testing.T, dir, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "protocol.file.allow=always", "-c", "core.precomposeUnicode=false"}, args...)...)
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "GIT_") {
			cmd.Env = append(cmd.Env, e)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v: %s", args[0], err, out)
	}
	return strings.TrimSpace(string(out))
}

// rootSource adds a git source read from a configured root at commit and
// syncs it.
func rootSource(t *testing.T, root, commit string) (*fixture, memory.AdoptionCounts, error) {
	t.Helper()
	f := newFixture(t, "unused")
	f.addSource(t, memory.AdoptionSource{ID: "docs", Adapter: "git", Mode: "legacy", Locator: "https://git.example.com/docs.git", PinAlgorithm: "git-sha1", Pin: commit})
	m := f.manager(t, gitAdapters(t), map[string]string{"docs": root})
	c, err := m.Sync(bg, "docs")
	return f, c, err
}

// A configured root that is a partial clone, its pinned blob held only by
// its promisor remote: plain Git fetches the blob lazily from the remote
// the root's own configuration names; the adapter fetches nothing and
// fails the run (#359 review: proved by a real Git run, not only the
// call recorder).
func TestPartialCloneRootIsNotLazilyFetched(t *testing.T) {
	allowFileRemotes(t) // so only GIT_NO_LAZY_FETCH stands between the read and the remote
	dir, commit := repo(t, map[string]string{"a.md": "the pinned text"})
	remote := bare(t, dir)
	remotePath := strings.TrimPrefix(remote, "file://")
	gitOut(t, remotePath, "", "config", "uploadpack.allowFilter", "true")
	gitOut(t, remotePath, "", "config", "uploadpack.allowAnySHA1InWant", "true")
	root := filepath.Join(t.TempDir(), "partial")
	gitOut(t, t.TempDir(), "", "clone", "--quiet", "--filter=blob:none", "--no-checkout", remote, root)
	blob := gitOut(t, root, "", "rev-parse", commit+":a.md")
	missing := func() bool {
		cmd := exec.Command("git", "-C", root, "cat-file", "-e", blob)
		cmd.Env = append(os.Environ(), "GIT_NO_LAZY_FETCH=1")
		return cmd.Run() != nil
	}
	if !missing() {
		t.Fatal("fixture: the partial clone already holds the blob")
	}
	f, c, err := rootSource(t, root, commit)
	if err == nil {
		t.Fatalf("a partial clone's missing blob was read: %+v", c)
	}
	if _, last, _ := f.store.AdoptionSummary("docs"); last.Error != CodeChanged {
		t.Fatalf("run: %+v", last)
	}
	if !missing() {
		t.Fatal("the adapter lazily fetched the blob from the root's promisor remote")
	}
	// Control: plain Git fetches it lazily from that remote.
	if out := gitOut(t, root, "", "cat-file", "-p", blob); out != "the pinned text" || missing() {
		t.Fatalf("control: plain Git didn't lazily fetch the blob: %q", out)
	}
}

// A configured root with a replace ref on the pinned commit: plain Git
// reads the replacement's content at the pin; the adapter adopts what is
// really at the pin.
func TestReplaceRefsAreIgnored(t *testing.T) {
	allowFileRemotes(t)
	root, pinned := repo(t, map[string]string{"a.md": "the pinned text"})
	replacement := commitFiles(t, root, map[string]string{"a.md": "replacement text"}, nil)
	gitOut(t, root, "", "replace", pinned, replacement)
	if out := gitOut(t, root, "", "show", pinned+":a.md"); out != "replacement text" {
		t.Fatalf("control: plain Git didn't read the replacement: %q", out)
	}
	f, c, err := rootSource(t, root, pinned)
	if err != nil || c.Upserted != 1 {
		t.Fatalf("%+v %v", c, err)
	}
	if got := f.items(t, "docs")["a.md"]; !strings.HasSuffix(got, "|the pinned text") {
		t.Fatalf("adopted %q, not the text at the pin", got)
	}
}

// A configured root that borrows objects from another repository through
// alternates is refused (a deviation from 2.x): plain Git reads the other
// repository's objects through it.
func TestAlternatesRootIsRefused(t *testing.T) {
	allowFileRemotes(t)
	other, commit := repo(t, map[string]string{"a.md": "text from another repository"})
	root := filepath.Join(t.TempDir(), "shared")
	gitOut(t, t.TempDir(), "", "clone", "--quiet", "--shared", "--no-checkout", other, root)
	if _, err := os.Stat(filepath.Join(root, ".git", "objects", "info", "alternates")); err != nil {
		t.Fatal("fixture: no alternates file")
	}
	if out := gitOut(t, root, "", "show", commit+":a.md"); out != "text from another repository" {
		t.Fatalf("control: plain Git didn't read through alternates: %q", out)
	}
	f, _, err := rootSource(t, root, commit)
	if !errors.Is(err, ErrChanged) {
		t.Fatalf("got %v", err)
	}
	if _, last, _ := f.store.AdoptionSummary("docs"); last.Error != CodeChanged {
		t.Fatalf("run: %+v", last)
	}
}

// A signet2 tree whose paths differ only in case, or only in NFC against
// NFD form, would write one file twice on a filesystem that folds them:
// refused. The control shows Git holds both names.
func TestSignet2RefusesFoldingCollisions(t *testing.T) {
	allowFileRemotes(t)
	for name, pair := range map[string][2]string{
		"case":          {"memory/notes.json", "memory/NOTES.json"},
		"normalization": {"memory/café.json", "memory/café.json"},
	} {
		t.Run(name, func(t *testing.T) {
			dir, id, _ := twoXSignet(t)
			blob := gitOut(t, dir, "{}", "hash-object", "-w", "--stdin")
			for _, p := range pair {
				gitOut(t, dir, "", "update-index", "--add", "--cacheinfo", "100644,"+blob+","+p)
			}
			tree := gitOut(t, dir, "", "write-tree")
			commit := gitOut(t, dir, "", "commit-tree", tree, "-p", "HEAD", "-m", "colliding names")
			gitOut(t, dir, "", "update-ref", "refs/heads/main", commit)
			if listed := gitOut(t, dir, "", "-c", "core.quotePath=false", "ls-tree", "-r", "--name-only", commit, "--", "memory/"); !strings.Contains(listed, pair[0]) || !strings.Contains(listed, pair[1]) {
				t.Fatal("control: the tree doesn't hold both names")
			}
			f := newFixture(t, "unused")
			f.addSource(t, memory.AdoptionSource{ID: "canon", Adapter: "signet2", Mode: "canon", Locator: bare(t, dir), Branch: "main", ExpectedSignetID: id})
			m := f.manager(t, gitAdapters(t), nil)
			if _, err := m.Sync(bg, "canon"); !errors.Is(err, ErrChanged) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

// The adapters refuse a Git older than 2.44, which ignores
// GIT_NO_LAZY_FETCH, as source.unavailable with the reason in the log.
func TestGitVersionMinimum(t *testing.T) {
	for text, want := range map[string]bool{
		"git version 2.44.0":                 true,
		"git version 2.56.0\n":               true,
		"git version 3.0.1":                  true,
		"git version 2.47.3.windows.1":       true,
		"git version 2.43.5":                 false,
		"git version 2.39.5 (Apple Git-154)": false,
		"git version 1.99.0":                 false,
		"not git":                            false,
	} {
		saved := gitVersionText
		gitVersionText = func(context.Context) (string, error) { return text, nil }
		gitVersionChecked.Lock()
		gitVersionChecked.ok = false
		gitVersionChecked.Unlock()
		err := checkGitVersion(bg)
		gitVersionText = saved
		if (err == nil) != want || err != nil && !errors.Is(err, ErrUnavailable) {
			t.Errorf("%q: %v", text, err)
		}
	}
	gitVersionChecked.Lock()
	gitVersionChecked.ok = false
	gitVersionChecked.Unlock()
	saved := gitVersionText
	gitVersionText = func(context.Context) (string, error) { return "git version 2.39.5 (Apple Git-154)", nil }
	t.Cleanup(func() {
		gitVersionText = saved
		gitVersionChecked.Lock()
		gitVersionChecked.ok = false
		gitVersionChecked.Unlock()
	})
	allowFileRemotes(t)
	f := newFixture(t, "unused")
	dir, commit := repo(t, map[string]string{"a.md": "apple"})
	f.addSource(t, memory.AdoptionSource{ID: "docs", Adapter: "git", Mode: "legacy", Locator: bare(t, dir), PinAlgorithm: "git-sha1", Pin: commit})
	m := f.manager(t, gitAdapters(t), nil)
	if _, err := m.Sync(bg, "docs"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("an old Git ran: %v", err)
	}
	if _, last, _ := f.store.AdoptionSummary("docs"); last.Error != CodeUnavailable {
		t.Fatalf("run: %+v", last)
	}
}
