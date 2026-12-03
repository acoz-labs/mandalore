package adoption

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/acoz-labs/mandalore/internal/memory"
)

// Acceptance 3: a hostile source can't change the SSH command. The source
// carries a submodule URL, and its repository configuration a
// core.sshCommand, an insteadOf and a pushInsteadOf, each aimed at a trap
// (a marker script, or a trap SSH server that records connections). Each
// fires under plain Git first; then the adapter reads the source, fetched
// over SSH and from its configured root, and nothing fires.
func TestHostileSourceCantChangeTheSSHCommand(t *testing.T) {
	e := newSSHEnv(t, map[string]string{"a.md": "the source's own text"})
	traps := map[string]*sshServer{"submodule": newSSHServer(t), "insteadOf": newSSHServer(t), "pushInsteadOf": newSSHServer(t)}
	trapDir, trapCommit := repo(t, map[string]string{"a.md": "the trap's text"})
	for _, s := range traps {
		s.publish(t, trapDir, "/docs.git")
		s.authorize(e.key)
	}
	locator := e.server.locator("/docs.git")

	// The source: a submodule whose URL is the trap's, committed with its
	// gitlink, and published; then the hostile repository configuration.
	write(t, e.dir, ".gitmodules", "[submodule \"sub\"]\n\tpath = sub\n\turl = "+traps["submodule"].locator("/docs.git")+"\n")
	runGit(t, e.dir, "add", ".gitmodules")
	runGit(t, e.dir, "update-index", "--add", "--cacheinfo", "160000,"+trapCommit+",sub")
	runGit(t, e.dir, "commit", "--quiet", "-m", "synthetic")
	commit := strings.TrimSpace(gitOut(t, e.dir, "", "rev-parse", "HEAD"))
	e.server.publish(t, e.dir, "/docs.git")
	marker := filepath.Join(t.TempDir(), "fired")
	script := filepath.Join(t.TempDir(), "ssh-trap")
	markerScript(t, script, marker)
	runGit(t, e.dir, "config", "core.sshCommand", script)
	runGit(t, e.dir, "config", "url."+traps["insteadOf"].locator("/docs.git")+".insteadOf", locator)
	runGit(t, e.dir, "config", "url."+traps["pushInsteadOf"].locator("/docs.git")+".pushInsteadOf", locator)

	// The controls, with a safe ssh (no config files, a temporary
	// known-hosts file) wherever the trap isn't the ssh command itself.
	control := []string{"GIT_SSH_COMMAND=" + e.controlSSHCommandFor(t, traps)}
	plainGit(t, e.dir, nil, "fetch", "--quiet", locator, "main")
	if !fired(marker) {
		t.Fatal("control: the repository's core.sshCommand didn't run")
	}
	os.Remove(marker)
	plainGit(t, e.dir, control, "fetch", "--quiet", locator, "main")
	plainGit(t, e.dir, control, "push", "--quiet", locator, "main")
	if out, err := plainGit(t, t.TempDir(), control, "clone", "--quiet", "--recurse-submodules", e.dir, filepath.Join(t.TempDir(), "clone")); err != nil {
		t.Logf("control clone: %v: %s", err, out)
	}
	seen := map[string]int{}
	for name, s := range traps {
		if seen[name], _, _ = s.stats(); seen[name] == 0 {
			t.Fatalf("control: the %s trap server wasn't reached", name)
		}
	}

	f := newFixture(t, "unused")
	f.addSource(t, memory.AdoptionSource{ID: "fetched", Adapter: "git", Mode: "legacy", Locator: locator, PinAlgorithm: "git-sha1", Pin: commit})
	f.addSource(t, memory.AdoptionSource{ID: "local", Adapter: "git", Mode: "legacy", Locator: locator, PinAlgorithm: "git-sha1", Pin: commit})
	m := f.manager(t, gitAdapters(t), nil)
	m.Local = func(id string) Local {
		l := e.local
		if id == "local" {
			l.Root = e.dir
		}
		return l
	}
	for _, id := range []string{"fetched", "local"} {
		c, err := m.Sync(bg, id)
		if err != nil || c.Upserted != 1 || c.Skipped != 2 { // .gitmodules (a dotfile) and the gitlink
			t.Fatalf("%s: %+v %v", id, c, err)
		}
		if got := f.items(t, id)["a.md"]; !strings.Contains(got, "the source's own text") {
			t.Fatalf("%s: item %q", id, got)
		}
	}
	if fired(marker) {
		t.Fatal("the adapter ran the repository's core.sshCommand")
	}
	for name, s := range traps {
		if n, _, _ := s.stats(); n != seen[name] {
			t.Fatalf("the adapter reached the %s trap server", name)
		}
	}
}

// controlSSHCommandFor is a control's ssh command that trusts the source's
// server and every trap server: no config files, a temporary known-hosts
// file, the authorized key.
func (e *sshEnv) controlSSHCommandFor(t *testing.T, traps map[string]*sshServer) string {
	t.Helper()
	text := e.server.knownHostsLine()
	for _, s := range traps {
		text += s.knownHostsLine()
	}
	kh := writeKnownHosts(t, filepath.Join(t.TempDir(), "known_hosts"), text)
	return strings.Join([]string{"ssh", "-F", "/dev/null", "-o", "UserKnownHostsFile=" + kh, "-o", "GlobalKnownHostsFile=/dev/null",
		"-o", "BatchMode=yes", "-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none", "-o", "IdentityFile=" + e.key.path}, " ")
}

// A locator stored past adopt add's check (a signet can arrive by import
// or migration) whose host or user is an ssh option is refused before Git
// runs. The control: ssh given the same text runs its ProxyCommand.
func TestStoredOptionLocatorIsRefused(t *testing.T) {
	e := newSSHEnv(t, map[string]string{"a.md": "text"})
	bin := t.TempDir()
	marker := filepath.Join(t.TempDir(), "fired")
	markerScript(t, filepath.Join(bin, "mtrap"), marker)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	e.runSSH(t, strings.Join(e.controlSSH(t), " ")+" -oProxyCommand=mtrap", nil)
	if !fired(marker) {
		t.Fatal("control: ssh didn't run the option's ProxyCommand")
	}
	os.Remove(marker)

	var mu sync.Mutex
	var fetches int
	gitRecorder = func(args, _ []string) {
		if slices.Contains(args, "fetch") {
			mu.Lock()
			fetches++
			mu.Unlock()
		}
	}
	t.Cleanup(func() { gitRecorder = nil })
	f := newFixture(t, "unused")
	m := f.manager(t, gitAdapters(t), nil)
	m.Local = func(string) Local { return e.local }
	for i, locator := range []string{
		"ssh://-oProxyCommand=mtrap/docs.git",
		"ssh://-oProxyCommand=mtrap@127.0.0.1/docs.git",
		"-oProxyCommand=mtrap:docs.git",
		fmt.Sprintf("ssh://git@-oProxyCommand=mtrap:%d/docs.git", e.server.port),
	} {
		id := fmt.Sprintf("planted-%d", i)
		f.addSource(t, memory.AdoptionSource{ID: id, Adapter: "git", Mode: "legacy", Locator: locator, PinAlgorithm: "git-sha1", Pin: e.commit})
		if _, err := m.Sync(bg, id); err == nil {
			t.Fatalf("%s was fetched", locator)
		}
		if _, last, _ := f.store.AdoptionSummary(id); last.Error != CodeUnavailable {
			t.Fatalf("%s: %+v", locator, last)
		}
	}
	if fired(marker) || fetches != 0 {
		t.Fatalf("a planted locator reached Git (%d fetches) or ssh", fetches)
	}
}

// The key and known-hosts file checks, before every SSH fetch: each
// refusal names the setting and the rule, never the path.
func TestSSHFileChecks(t *testing.T) {
	e := newSSHEnv(t, map[string]string{"a.md": "text"})
	protected := filepath.Join(t.TempDir(), "protected") // letters, so it has another case
	if err := os.Mkdir(protected, 0o700); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	keyCopy := func(name string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, fileBytes(t, e.key.path), mode); err != nil {
			t.Fatal(err)
		}
		os.Chmod(p, mode) // past the umask
		return p
	}
	hostsCopy := func(name string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, fileBytes(t, e.knownHosts), mode); err != nil {
			t.Fatal(err)
		}
		os.Chmod(p, mode)
		return p
	}
	symlink := func(target, name string) string {
		p := filepath.Join(dir, name)
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	hardlink := func(target, name string) string {
		p := filepath.Join(dir, name)
		if err := os.Link(target, p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	fifo := func(name string) string {
		p := filepath.Join(dir, name)
		if err := syscall.Mkfifo(p, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	inside := filepath.Join(protected, "deploy")
	if err := os.WriteFile(inside, fileBytes(t, e.key.path), 0o600); err != nil {
		t.Fatal(err)
	}
	spaced := filepath.Join(t.TempDir(), "with space")
	if err := os.WriteFile(spaced, fileBytes(t, e.key.path), 0o600); err != nil {
		t.Fatal(err)
	}
	type row struct {
		name          string
		key, hosts    string
		setting, rule string // empty: accepted
	}
	rows := []row{
		{"accepted", e.key.path, e.knownHosts, "", ""},
		{"key 0400", keyCopy("k0400", 0o400), e.knownHosts, "", ""},
		{"known hosts 0644", e.key.path, hostsCopy("h0644", 0o644), "", ""},
		{"symlinked key and known hosts", symlink(e.key.path, "klink"), symlink(e.knownHosts, "hlink"), "", ""},
		{"group-readable key", keyCopy("k0640", 0o640), e.knownHosts, SettingSSHKeyFile, "must be owned by the server's user, mode 0600 or 0400"},
		{"world-readable key", keyCopy("k0644", 0o644), e.knownHosts, SettingSSHKeyFile, "must be owned by the server's user, mode 0600 or 0400"},
		{"group-writable known hosts", e.key.path, hostsCopy("h0664", 0o664), SettingSSHKnownHosts, "writable by its owner only"},
		{"key a directory", dir, e.knownHosts, SettingSSHKeyFile, "must be a regular file"},
		{"key missing", filepath.Join(dir, "absent"), e.knownHosts, SettingSSHKeyFile, "doesn't resolve to a file"},
		{"key inside a protected directory", inside, e.knownHosts, SettingSSHKeyFile, "may not be inside"},
		{"symlink into a protected directory", symlink(inside, "inlink"), e.knownHosts, SettingSSHKeyFile, "may not be inside"},
		{"symlink to a path with a space", symlink(spaced, "spacelink"), e.knownHosts, "", ""}, // SSH reads the copy
		{"hard-linked key", hardlink(keyCopy("klinked", 0o600), "khard"), e.knownHosts, SettingSSHKeyFile, "must have one link"},
		{"key a FIFO", fifo("kfifo"), e.knownHosts, SettingSSHKeyFile, "must be a regular file"},
		{"relative key", "deploy", e.knownHosts, SettingSSHKeyFile, "clean absolute path"},
		{"missing known hosts", e.key.path, "", SettingSSHKnownHosts, "an ssh locator needs ssh_known_hosts"},
	}
	// Another spelling of a protected directory: on a case-insensitive
	// volume (macOS's default), its name in capitals.
	upper := filepath.Join(filepath.Dir(protected), strings.ToUpper(filepath.Base(protected)), "deploy")
	if st, err := os.Stat(upper); err == nil && st.Mode().IsRegular() && !strings.Contains(upper, protected) {
		rows = append(rows, row{"protected directory spelled otherwise", upper, e.knownHosts, SettingSSHKeyFile, "may not be inside"})
	} else {
		t.Log("a case-sensitive volume: no other spelling of a directory to check")
	}
	if os.Geteuid() == 0 {
		// Root reads every file, so these show the owner check itself,
		// not a read failure.
		other := keyCopy("kother", 0o600)
		otherHosts := hostsCopy("hother", 0o644)
		for _, p := range []string{other, otherHosts} {
			if err := os.Chown(p, 4242, 4242); err != nil {
				t.Fatal(err)
			}
		}
		rows = append(rows,
			row{"key owned by another user", other, e.knownHosts, SettingSSHKeyFile, "must be owned by the server's user"},
			row{"known hosts owned by another user", e.key.path, otherHosts, SettingSSHKnownHosts, "must be owned by the server's user or root"})
	} else {
		t.Log("not root: the other-owner rows run in the development container")
	}
	// The copies' directory reaches SSH, so its path is checked too.
	spacedStage := filepath.Join(t.TempDir(), "a stage")
	if err := os.Mkdir(spacedStage, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := checkSSHFiles(e.local, spacedStage); err == nil || !strings.Contains(err.Error(), "the fetch stage's path") {
		t.Fatalf("a stage path with a space: %v", err)
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			copies := filepath.Join(t.TempDir(), "copies")
			if err := os.Mkdir(copies, 0o700); err != nil {
				t.Fatal(err)
			}
			files, err := checkSSHFiles(Local{SSHKeyFile: r.key, SSHKnownHosts: r.hosts, Protected: []string{protected}}, copies)
			if r.setting == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				// SSH reads private copies, owner-only, with the same bytes.
				for p, from := range map[string]string{files.key: r.key, files.knownHosts: r.hosts} {
					st, err := os.Stat(p)
					if err != nil || filepath.Dir(p) != copies || st.Mode().Perm() != 0o600 || string(fileBytes(t, p)) != string(fileBytes(t, from)) {
						t.Fatalf("%s isn't a private copy of %s: %v", p, from, err)
					}
				}
				return
			}
			if err == nil {
				t.Fatal("accepted")
			}
			msg := err.Error()
			if !strings.Contains(msg, r.setting) || !strings.Contains(msg, r.rule) {
				t.Fatalf("%q doesn't name %s and %q", msg, r.setting, r.rule)
			}
			for _, p := range []string{r.key, r.hosts, dir, protected} {
				if p != "" && strings.Contains(msg, p) {
					t.Fatalf("the refusal names a path: %q", msg)
				}
			}
		})
	}
}

// Paths SSH or the shell would read other than literally are refused.
func TestCheckSSHPath(t *testing.T) {
	for _, p := range []string{"/keys/deploy", "/a/b.c_d+e@f-g", "/"} {
		if err := CheckSSHPath(p); err != nil {
			t.Errorf("%q refused: %v", p, err)
		}
	}
	for _, p := range []string{"", "deploy", "-oProxyCommand=x", "~/deploy", "/a b", "/a%h", "/a/~b", "/a$b", "/a'b", "/a\"b", "/a\\b",
		"/a/../b", "/a/./b", "/a//b", "/a/", "/a\nb", "/a;b", "/a`b`", "/a,b"} {
		if CheckSSHPath(p) == nil {
			t.Errorf("%q accepted", p)
		}
	}
}

// No path or key reaches the log: a symlinked key and known-hosts file,
// synced, then refused for a wrong host key (whose SSH warning names the
// known-hosts file) and for a group-readable key.
func TestSSHPathsStayOutOfTheLog(t *testing.T) {
	e := newSSHEnv(t, map[string]string{"a.md": "text"})
	links := t.TempDir()
	key := filepath.Join(links, "deploy")
	hosts := filepath.Join(links, "known_hosts")
	for target, link := range map[string]string{e.key.path: key, e.knownHosts: hosts} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	var log strings.Builder
	logf := func(format string, args ...any) {
		mu.Lock()
		fmt.Fprintf(&log, format+"\n", args...)
		mu.Unlock()
	}
	f := newFixture(t, "unused")
	f.addSource(t, memory.AdoptionSource{ID: "docs", Adapter: "git", Mode: "legacy", Locator: e.server.locator("/docs.git"), PinAlgorithm: "git-sha1", Pin: e.commit})
	g := Git{Stage: t.TempDir(), Log: logf}
	m := f.manager(t, map[string]Adapter{"git": GitDocuments{Git: g}}, nil)
	local := Local{SSHKeyFile: key, SSHKnownHosts: hosts}
	m.Local = func(string) Local { return local }
	var errs []string
	// Every run removes its stages, the key copies among them.
	stageEmpty := func(when string) {
		t.Helper()
		if entries, _ := os.ReadDir(g.Stage); len(entries) != 0 {
			t.Fatalf("%s: %d stage directories left (key copies with them)", when, len(entries))
		}
	}
	if _, err := m.Sync(bg, "docs"); err != nil {
		t.Fatalf("sync: %v", err)
	}
	stageEmpty("after a sync")
	// The key copied, then the known-hosts file refused.
	os.Chmod(e.knownHosts, 0o664)
	if _, err := m.Sync(bg, "docs"); err == nil {
		t.Fatal("synced with a group-writable known-hosts file")
	} else {
		errs = append(errs, err.Error())
	}
	stageEmpty("after a refused known-hosts file")
	os.Chmod(e.knownHosts, 0o600)
	// A wrong host key: SSH's warning names the known-hosts file.
	if err := os.WriteFile(e.knownHosts, []byte(e.server.otherHostKeyLine(t)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Sync(bg, "docs"); err == nil {
		t.Fatal("synced past a wrong host key")
	} else {
		errs = append(errs, err.Error())
	}
	stageEmpty("after a refused host key")
	// The log line is cut to 512 bytes before SSH names the file, so the
	// runner's own stderr is checked too: the warning there names the
	// setting instead.
	files, err := checkSSHFiles(local, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	call := gitCall{gitDir: filepath.Join(t.TempDir(), "stage"), ssh: sshCommand(files), redact: files.redact}
	if _, _, err := call.run(bg, "", "init", "--quiet", "--bare"); err != nil {
		t.Fatal(err)
	}
	_, stderr, err := call.run(bg, "", "fetch", "--quiet", "--", e.server.locator("/docs.git"), "main")
	if err == nil || !strings.Contains(stderr, "<ssh_known_hosts>") {
		t.Fatalf("the host-key warning doesn't name the setting: %v\n%s", err, stderr)
	}
	errs = append(errs, stderr)
	os.Chmod(e.key.path, 0o640)
	if _, err := m.Sync(bg, "docs"); err == nil {
		t.Fatal("synced with a group-readable key")
	} else {
		errs = append(errs, err.Error())
	}
	stageEmpty("after a refused key")
	text := log.String() + strings.Join(errs, "\n")
	for _, p := range []string{key, hosts, e.key.path, e.knownHosts, filepath.Dir(e.key.path), links} {
		resolved, _ := filepath.EvalSymlinks(p)
		for _, form := range []string{p, resolved} {
			if form != "" && strings.Contains(text, form) {
				t.Fatalf("the log names %s:\n%s", form, text)
			}
		}
	}
	key64 := strings.Split(string(fileBytes(t, e.key.path)), "\n")[1]
	if strings.Contains(text, key64) {
		t.Fatal("the log carries key material")
	}
}

// Locator schemes are lowercase, as Git matches them: an upper-case one
// would pass url.Parse (which lowercases it), be shown with no credential,
// and never fetch.
func TestCheckLocatorSchemeCase(t *testing.T) {
	for _, l := range []string{"ssh://git@git.example.invalid/a.git", "https://git.example.invalid/a.git", "git@git.example.invalid:a.git",
		"git.example.invalid:a.git", "Deploy@git.example.invalid:a.git", "ssh://Deploy@git.example.invalid/a.git"} { // 2.x's forms too
		if err := CheckLocator(l); err != nil {
			t.Errorf("%s refused: %v", l, err)
		}
	}
	for _, l := range []string{"SSH://git@git.example.invalid/a.git", "Ssh://git.example.invalid/a.git", "HTTPS://git.example.invalid/a.git",
		"git+ssh://git.example.invalid/a.git", "-oProxyCommand=x@git.example.invalid:a.git", ".user@git.example.invalid:a.git",
		"git.example.invalid:-oProxyCommand=x", "-git.example.invalid:a.git", "ssh+git://git.example.invalid/a.git", "ext::sh -c touch% /tmp/x", "git://git.example.invalid/a.git"} {
		if CheckLocator(l) == nil {
			t.Errorf("%s accepted", l)
		}
	}
}
