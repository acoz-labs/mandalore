package adoption

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// Acceptance 5, the Git rows. Each trap first fires under a plain Git
// command (the positive control: a fixture that can't fire proves
// nothing), then the adapter reads the same source, on the fetched and the
// configured-root paths, and the trap must not fire.

// syncBoth adds the repository as a git source fetched from remote and as
// one read from its configured root dir, both at commit, and syncs both.
func syncBoth(t *testing.T, dir, remote, commit string) (fetched, local memory.AdoptionCounts, f *fixture) {
	t.Helper()
	f = newFixture(t, "unused")
	for _, id := range []string{"fetched", "local"} {
		f.addSource(t, memory.AdoptionSource{ID: id, Adapter: "git", Mode: "legacy", Locator: remote, PinAlgorithm: "git-sha1", Pin: commit})
	}
	m := f.manager(t, gitAdapters(t), map[string]string{"local": dir})
	var err error
	if fetched, err = m.Sync(bg, "fetched"); err != nil {
		t.Fatalf("fetched: %v", err)
	}
	if local, err = m.Sync(bg, "local"); err != nil {
		t.Fatalf("local: %v", err)
	}
	return fetched, local, f
}

// hooksDir writes a hooks directory whose reference-transaction,
// post-checkout and post-merge hooks create marker.
func hooksDir(t *testing.T, marker string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "hooks")
	for _, h := range []string{"reference-transaction", "post-checkout", "post-merge"} {
		markerScript(t, filepath.Join(dir, h), marker)
	}
	return dir
}

func TestHostileGitGlobalAndSystemConfig(t *testing.T) {
	allowFileRemotes(t)
	dir, commit := repo(t, map[string]string{"a.md": "the source's own text"})
	remote := bare(t, dir)
	trapDir, _ := repo(t, map[string]string{"a.md": "the trap remote's text"})
	trapRemote := bare(t, trapDir)
	for _, kind := range []string{"global", "system"} {
		t.Run(kind, func(t *testing.T) {
			// The trap: user or system configuration (directly and through
			// an include) that rewrites the source's locator to another
			// remote and sets a hook path. Our command line overrides the
			// hook path, so the rewrite is what shows whether the file
			// loaded at all.
			marker := filepath.Join(t.TempDir(), "fired")
			hooks := hooksDir(t, marker)
			included := filepath.Join(t.TempDir(), "included.config")
			if err := os.WriteFile(included, []byte("[url \""+trapRemote+"\"]\n\tinsteadOf = "+remote+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			config := "[core]\n\thooksPath = " + hooks + "\n[include]\n\tpath = " + included + "\n"
			var env []string
			switch kind {
			case "global": // ~/.gitconfig and the XDG file
				home := t.TempDir()
				write(t, home, ".gitconfig", config)
				write(t, home, ".config/git/config", config)
				env = []string{"HOME=" + home, "XDG_CONFIG_HOME=" + filepath.Join(home, ".config")}
			case "system":
				file := filepath.Join(t.TempDir(), "gitconfig")
				if err := os.WriteFile(file, []byte(config), 0o600); err != nil {
					t.Fatal(err)
				}
				env = []string{"GIT_CONFIG_SYSTEM=" + file}
			}
			// Control: a plain fetch of the locator reaches the trap remote
			// and fires the hook.
			control := t.TempDir()
			if out, err := plainGit(t, control, env, "init", "--quiet"); err != nil {
				t.Fatal(out)
			}
			if out, err := plainGit(t, control, env, "fetch", "--quiet", remote, "main:refs/heads/copy"); err != nil {
				t.Fatal(out)
			}
			if !fired(marker) {
				t.Fatal("control: the hook didn't fire under a plain fetch")
			}
			if out, _ := plainGit(t, control, env, "show", "copy:a.md"); !strings.Contains(out, "trap remote") {
				t.Fatalf("control: the rewrite didn't reach the trap remote: %q", out)
			}
			if err := os.Remove(marker); err != nil {
				t.Fatal(err)
			}
			for _, e := range env {
				k, v, _ := strings.Cut(e, "=")
				t.Setenv(k, v)
			}
			fetched, local, f := syncBoth(t, dir, remote, commit)
			if fired(marker) {
				t.Fatal("the adapter ran the trap's hook")
			}
			for _, id := range []string{"fetched", "local"} {
				if got := f.items(t, id)["a.md"]; !strings.Contains(got, "the source's own text") {
					t.Fatalf("%s adopted %q: the trap's configuration loaded", id, got)
				}
			}
			if fetched.Upserted != 1 || local.Upserted != 1 {
				t.Fatalf("%+v %+v", fetched, local)
			}
		})
	}
}

func TestHostileGitRepositoryHooksFiltersAndConfig(t *testing.T) {
	allowFileRemotes(t)
	marker := filepath.Join(t.TempDir(), "fired")
	dir, commit := repo(t, map[string]string{"a.md": "the committed bytes", ".gitattributes": "*.md filter=trap\n"})
	// Set after committing, so setting the fixture up fires nothing.
	hooks := hooksDir(t, marker)
	script := filepath.Join(t.TempDir(), "trap.sh")
	markerScript(t, script, marker)
	filter := filepath.Join(t.TempDir(), "filter.sh")
	filterScript(t, filter, marker)
	included := filepath.Join(t.TempDir(), "included.config")
	if err := os.WriteFile(included, []byte("[core]\n\tfsmonitor = "+script+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	trapDir, trapCommit := repo(t, map[string]string{"a.md": "the trap remote's text"})
	trapRemote := bare(t, trapDir)
	for _, kv := range [][2]string{
		{"core.hooksPath", hooks},
		{"filter.trap.smudge", filter},
		{"filter.trap.clean", filter},
		{"include.path", included},
		{"url." + trapRemote + ".insteadOf", "https://git.example.com/a"}, // fires only under plain Git in this repository
		{"core.sshCommand", script},
	} {
		testfixture.Git(t, dir, "config", kv[0], kv[1])
	}
	// Controls: each trap fires under plain Git in that repository.
	for _, args := range [][]string{
		{"checkout", "--quiet", "-b", "control"},        // post-checkout
		{"status"},                                      // fsmonitor, from the include
		{"fetch", "--quiet", "ssh://example.invalid/x"}, // core.sshCommand
	} {
		if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		plainGit(t, dir, nil, args...) // the ssh fetch fails after running the command
		if !fired(marker) {
			t.Fatalf("control: git %s didn't fire the trap", args[0])
		}
	}
	if err := os.Remove(filepath.Join(dir, "a.md")); err != nil {
		t.Fatal(err)
	}
	os.Remove(marker)
	if out, err := plainGit(t, dir, nil, "checkout", "--", "a.md"); err != nil || !fired(marker) {
		t.Fatalf("control: the smudge filter didn't fire: %s", out)
	}
	if out, err := plainGit(t, dir, nil, "fetch", "--quiet", "https://git.example.com/a", "main"); err != nil {
		t.Fatalf("control: insteadOf fetch: %s", out)
	}
	if got, _ := plainGit(t, dir, nil, "rev-parse", "FETCH_HEAD"); strings.TrimSpace(got) != trapCommit {
		t.Fatal("control: insteadOf didn't redirect the fetch to the trap remote")
	}
	testfixture.Git(t, dir, "checkout", "--quiet", "main")
	os.Remove(marker)

	// The adapter reads this configured root with object reads only, and
	// fetches into a repository it creates, so none of these settings can
	// apply; the call recorder (TestEveryGitCallIsHardened) proves each
	// override is on every call. This row shows the traps are real and stay
	// unfired, and that the committed bytes, not a filter's, are adopted.
	fetched, local, f := syncBoth(t, dir, bare(t, dir), commit)
	if fired(marker) {
		t.Fatal("a hook, filter or configured command ran")
	}
	for _, id := range []string{"fetched", "local"} {
		var body string
		if err := f.store.DB().Reader().QueryRow("SELECT body FROM adopted_items WHERE source_id = ? AND external_id = 'a.md'", id).Scan(&body); err != nil || body != "the committed bytes" {
			t.Fatalf("%s: %q %v", id, body, err)
		}
	}
	if fetched.Upserted != 1 || local.Upserted != 1 {
		t.Fatalf("%+v %+v", fetched, local)
	}
}

func TestHostileGitSubmoduleLFSAndSymlink(t *testing.T) {
	allowFileRemotes(t)
	subDir, _ := repo(t, map[string]string{"inside-submodule.md": "submodule text that must never be adopted"})
	subRemote := bare(t, subDir)
	outside := t.TempDir()
	write(t, outside, "secret.md", "outside text that must never be adopted")
	dir, _ := repo(t, map[string]string{"a.md": "apple",
		"pointer.md": "version https://git-lfs.github.com/spec/v1\noid sha256:" + strings.Repeat("a", 64) + "\nsize 12\n"})
	testfixture.Git(t, dir, "-c", "protocol.file.allow=always", "submodule", "--quiet", "add", subRemote, "vendored")
	if err := os.Symlink(filepath.Join(outside, "secret.md"), filepath.Join(dir, "link.md")); err != nil {
		t.Fatal(err)
	}
	commit := commitFiles(t, dir, nil, nil)
	remote := bare(t, dir)
	// Controls: a recursive clone reads the submodule, and the symlink in
	// a checkout reads the outside file.
	clone := filepath.Join(t.TempDir(), "clone")
	if out, err := plainGit(t, t.TempDir(), nil, "clone", "--quiet", "--recurse-submodules", remote, clone); err != nil {
		t.Fatalf("control clone: %s", out)
	}
	if _, err := os.Stat(filepath.Join(clone, "vendored", "inside-submodule.md")); err != nil {
		t.Fatal("control: a recursive clone didn't read the submodule")
	}
	if b, err := os.ReadFile(filepath.Join(clone, "link.md")); err != nil || !strings.Contains(string(b), "outside text") {
		t.Fatal("control: the checked-out symlink didn't read the outside file")
	}
	fetched, local, f := syncBoth(t, dir, remote, commit)
	for _, c := range []memory.AdoptionCounts{fetched, local} {
		// a.md adopted; .gitmodules, the gitlink, the symlink and the LFS
		// pointer skipped and counted.
		if c.Upserted != 1 || c.Skipped != 4 {
			t.Fatalf("%+v", c)
		}
	}
	for _, id := range []string{"fetched", "local"} {
		for name, v := range f.items(t, id) {
			if name != "a.md" || strings.Contains(v, "must never be adopted") {
				t.Fatalf("%s adopted %s", id, name)
			}
		}
	}
}
