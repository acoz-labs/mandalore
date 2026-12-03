package adoption

import (
	"bytes"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/acoz-labs/mandalore/internal/memory"
	"golang.org/x/crypto/ssh/agent"
)

// SSH credentials (#364). Every row runs the real git and ssh against the
// test SSH server (sshserver_test.go). Hostile rows fire their trap under
// plain Git or SSH first (the positive control); every control run on the
// host passes -F /dev/null, a temporary known-hosts file and
// GlobalKnownHostsFile=/dev/null, so it never reads or changes the
// developer's own SSH setup. Rows that need the real home directory's SSH
// files run only in the development container (disposableHome).

// sshEnv is a served repository, an authorized key, a known-hosts file
// with the server's key, and the local settings naming them.
type sshEnv struct {
	server     *sshServer
	key        clientKey
	knownHosts string
	dir        string // the served work tree
	commit     string
	local      Local
}

func newSSHEnv(t *testing.T, files map[string]string) *sshEnv {
	t.Helper()
	e := &sshEnv{server: newSSHServer(t)}
	e.dir, e.commit = repo(t, files)
	e.server.publish(t, e.dir, "/docs.git")
	keys := filepath.Join(t.TempDir(), "keys")
	e.key = newClientKey(t, keys, "deploy")
	e.server.authorize(e.key)
	e.knownHosts = writeKnownHosts(t, filepath.Join(keys, "known_hosts"), e.server.knownHostsLine())
	e.local = Local{SSHKeyFile: e.key.path, SSHKnownHosts: e.knownHosts}
	return e
}

// controlSSH is the safe base for a positive control's ssh: no config
// files, only a temporary known-hosts file holding the server's key.
func (e *sshEnv) controlSSH(t *testing.T) []string {
	t.Helper()
	kh := writeKnownHosts(t, filepath.Join(t.TempDir(), "known_hosts"), e.server.knownHostsLine())
	return []string{"ssh", "-F", "/dev/null", "-o", "UserKnownHostsFile=" + kh, "-o", "GlobalKnownHostsFile=/dev/null", "-o", "BatchMode=yes"}
}

// controlSSHCommand is controlSSH as a GIT_SSH_COMMAND, with the
// authorized key.
func (e *sshEnv) controlSSHCommand(t *testing.T) string {
	return strings.Join(append(e.controlSSH(t), "-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none", "-o", "IdentityFile="+e.key.path), " ")
}

// runSSH runs an ssh command line against the server's /docs.git with an
// empty stdin, through sh as Git does, and returns its stderr.
func (e *sshEnv) runSSH(t *testing.T, command string, env []string) (string, error) {
	t.Helper()
	cmd := exec.Command("sh", "-c", command+" -p "+strconv.Itoa(e.server.port)+" git@127.0.0.1 \"git-upload-pack '/docs.git'\"")
	cmd.Env = append(cleanEnv(), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stderr.String(), err
}

// cleanEnv is the test process's environment without SSH_* and GIT_*.
func cleanEnv() []string {
	var env []string
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "SSH_") && !strings.HasPrefix(e, "GIT_") {
			env = append(env, e)
		}
	}
	return env
}

func authedWith(s *sshServer, k clientKey) int {
	_, authed, _ := s.stats()
	n := 0
	for _, fp := range authed {
		if fp == k.fingerprint {
			n++
		}
	}
	return n
}

// Acceptance 1: a signet2 canon source and a git legacy source over SSH
// sync with the configured key, and nothing else; without the settings
// each is refused before Git runs, naming the settings.
func TestSSHSourcesSyncWithTheConfiguredKey(t *testing.T) {
	e := newSSHEnv(t, map[string]string{"guide.md": "# Guide\n\nOver SSH.\n"})
	canonDir, canonID, _ := twoXSignet(t)
	e.server.publish(t, canonDir, "/canon.git")
	f := newFixture(t, "unused")
	f.addSource(t, memory.AdoptionSource{ID: "docs", Adapter: "git", Mode: "legacy", Locator: e.server.locator("/docs.git"), PinAlgorithm: "git-sha1", Pin: e.commit})
	f.addSource(t, memory.AdoptionSource{ID: "canon", Adapter: "signet2", Mode: "canon", Locator: e.server.locator("/canon.git"), Branch: "main", ExpectedSignetID: canonID})
	// The scp-like form can't name a port: its stored locator decides the
	// credential, and the test transport then sends it to the test port.
	// 2.x's forms, which migration keeps as they were: no user, and a
	// user with capitals.
	scp := map[string]string{"scp": "git@git.example.invalid:docs.git", "scp-no-user": "git.example.invalid:docs.git", "scp-upper": "Deploy@git.example.invalid:docs.git"}
	for id, l := range scp {
		f.addSource(t, memory.AdoptionSource{ID: id, Adapter: "git", Mode: "legacy", Locator: l, PinAlgorithm: "git-sha1", Pin: e.commit})
	}
	testTransport = func(l string) string {
		for _, s := range scp {
			if l == s {
				return e.server.locator("/docs.git")
			}
		}
		return l
	}
	// Only an SSH fetch carries the command and allows SSH.
	var calls [][2][]string
	var mu sync.Mutex
	gitRecorder = func(args, env []string) {
		mu.Lock()
		calls = append(calls, [2][]string{args, env})
		mu.Unlock()
	}
	t.Cleanup(func() { gitRecorder = nil })
	t.Cleanup(func() { testTransport = nil })
	before := fileBytes(t, e.knownHosts)

	m := f.manager(t, gitAdapters(t), nil)
	m.Local = func(string) Local { return Local{} }
	conns, _, _ := e.server.stats()
	ids := []string{"docs", "canon", "scp", "scp-no-user", "scp-upper"}
	for _, id := range ids {
		_, err := m.Sync(bg, id)
		if err == nil || !strings.Contains(err.Error(), "an ssh locator needs ssh_key_file and ssh_known_hosts") {
			t.Fatalf("%s without SSH settings: %v", id, err)
		}
		if _, last, _ := f.store.AdoptionSummary(id); last.Error != CodeUnavailable {
			t.Fatalf("%s: %+v", id, last)
		}
		if kind, missing := Credential(sourceByID(t, f, id), Local{}); kind != CredentialSSHKey || !slices.Equal(missing, []string{SettingSSHKeyFile, SettingSSHKnownHosts}) {
			t.Fatalf("%s: credential %s, missing %v", id, kind, missing)
		}
	}
	if now, _, _ := e.server.stats(); now != conns {
		t.Fatalf("a source without SSH settings connected (%d connections)", now-conns)
	}

	m.Local = func(string) Local { return e.local }
	mu.Lock()
	calls = nil
	mu.Unlock()
	for _, id := range ids {
		if c, err := m.Sync(bg, id); err != nil || c.Upserted == 0 {
			t.Fatalf("%s with the configured key: %+v %v", id, c, err)
		}
		if kind, missing := Credential(sourceByID(t, f, id), e.local); kind != CredentialSSHKey || missing != nil {
			t.Fatalf("%s: credential %s, missing %v", id, kind, missing)
		}
	}
	if got := f.items(t, "docs")["guide.md"]; !strings.Contains(got, "Over SSH.") {
		t.Fatalf("item: %q", got)
	}
	mu.Lock()
	fetches := 0
	for _, call := range calls {
		fetch := slices.Contains(call[0], "fetch")
		hasCommand := slices.ContainsFunc(call[1], func(e string) bool { return strings.HasPrefix(e, "GIT_SSH_COMMAND=") })
		allows := containsPair(call[0], "-c", "protocol.ssh.allow=always") || slices.ContainsFunc(call[1], func(e string) bool {
			return strings.HasPrefix(e, "GIT_ALLOW_PROTOCOL=") && strings.Contains(e, "ssh")
		})
		if fetch {
			fetches++
		}
		if hasCommand != fetch || allows != fetch {
			t.Fatalf("SSH on a call that isn't the fetch, or none on the fetch: %q", call[0])
		}
	}
	mu.Unlock()
	if fetches != len(ids) {
		t.Fatalf("%d fetches recorded", fetches)
	}
	_, authed, offered := e.server.stats()
	if len(authed) != len(ids) || authedWith(e.server, e.key) != len(ids) {
		t.Fatalf("authenticated with %v", authed)
	}
	for _, fp := range offered {
		if fp != e.key.fingerprint {
			t.Fatalf("a key other than the configured one was offered: %s", fp)
		}
	}
	if !bytes.Equal(before, fileBytes(t, e.knownHosts)) {
		t.Fatal("the known-hosts file changed")
	}
}

func sourceByID(t *testing.T, f *fixture, id string) memory.AdoptionSource {
	t.Helper()
	sources, err := f.store.AdoptionSources()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range sources {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("no source %s", id)
	return memory.AdoptionSource{}
}

// The credential kinds: a root reads in place (none); https with a token
// variable; ssh with or without its settings; folder and push none.
func TestCredentialKinds(t *testing.T) {
	ssh := Local{SSHKeyFile: "/k", SSHKnownHosts: "/h"}
	for _, row := range []struct {
		src     memory.AdoptionSource
		local   Local
		kind    string
		missing []string
	}{
		{memory.AdoptionSource{Adapter: "git", Locator: "https://git.example.invalid/a.git"}, Local{}, CredentialNone, nil},
		{memory.AdoptionSource{Adapter: "git", Locator: "https://git.example.invalid/a.git"}, Local{HTTPSTokenEnv: "T"}, CredentialHTTPSToken, nil},
		{memory.AdoptionSource{Adapter: "signet2", Locator: "ssh://git@git.example.invalid/a.git"}, ssh, CredentialSSHKey, nil},
		{memory.AdoptionSource{Adapter: "git", Locator: "git@git.example.invalid:a.git"}, Local{SSHKeyFile: "/k"}, CredentialSSHKey, []string{SettingSSHKnownHosts}},
		{memory.AdoptionSource{Adapter: "git", Locator: "ssh://git.example.invalid/a.git"}, Local{Root: "/r"}, CredentialNone, nil},
		{memory.AdoptionSource{Adapter: "folder"}, ssh, CredentialNone, nil},
		{memory.AdoptionSource{Adapter: "push"}, Local{}, CredentialNone, nil},
	} {
		if kind, missing := Credential(row.src, row.local); kind != row.kind || !slices.Equal(missing, row.missing) {
			t.Errorf("%+v: %s %v, want %s %v", row.src, kind, missing, row.kind, row.missing)
		}
	}
}

// Acceptance 2, host keys: a wrong host key and an unknown host are each
// refused, and the known-hosts file is never written (no accept-new, no
// UpdateHostKeys).
func TestSSHHostKeyRefusals(t *testing.T) {
	e := newSSHEnv(t, map[string]string{"a.md": "text"})
	for name, text := range map[string]string{
		"wrong-key":    e.server.otherHostKeyLine(t),
		"unknown-host": "",
	} {
		t.Run(name, func(t *testing.T) {
			kh := writeKnownHosts(t, filepath.Join(t.TempDir(), "known_hosts"), text)
			f := newFixture(t, "unused")
			f.addSource(t, memory.AdoptionSource{ID: "docs", Adapter: "git", Mode: "legacy", Locator: e.server.locator("/docs.git"), PinAlgorithm: "git-sha1", Pin: e.commit})
			m := f.manager(t, gitAdapters(t), nil)
			m.Local = func(string) Local { return Local{SSHKeyFile: e.key.path, SSHKnownHosts: kh} }
			before := authedWith(e.server, e.key)
			if _, err := m.Sync(bg, "docs"); err == nil {
				t.Fatal("synced past a host key the known-hosts file doesn't list")
			}
			if authedWith(e.server, e.key) != before {
				t.Fatal("authenticated to an unverified host")
			}
			if got := string(fileBytes(t, kh)); got != text {
				t.Fatalf("the known-hosts file changed: %q", got)
			}
		})
	}
}

// shortSocket is a Unix socket path short enough for macOS (#296 PR 3).
func shortSocket(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "me")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return filepath.Join(dir, "agent.sock")
}

// Acceptance 2, the agent: an agent holding the authorized key, at
// SSH_AUTH_SOCK in the server's environment, authenticates plain ssh (the
// control) but never the adapter's fetch, whose configured key the server
// doesn't accept.
func TestSSHAgentIsIgnored(t *testing.T) {
	e := newSSHEnv(t, map[string]string{"a.md": "text"})
	keyring := agent.NewKeyring()
	if err := keyring.Add(agent.AddedKey{PrivateKey: e.key.private}); err != nil {
		t.Fatal(err)
	}
	sock := shortSocket(t)
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			agent.ServeAgent(keyring, c)
			c.Close()
		}
	}()
	t.Cleanup(func() { l.Close(); <-done })

	// The control: plain ssh with no key of its own uses the agent.
	// (Every runSSH exits non-zero: upload-pack gets no request.)
	if out, _ := e.runSSH(t, strings.Join(e.controlSSH(t), " "), []string{"SSH_AUTH_SOCK=" + sock}); authedWith(e.server, e.key) != 1 {
		t.Fatalf("the control didn't authenticate through the agent: %s", out)
	}
	unauthorized := newClientKey(t, filepath.Join(t.TempDir(), "keys"), "other")
	t.Setenv("SSH_AUTH_SOCK", sock)
	f := newFixture(t, "unused")
	f.addSource(t, memory.AdoptionSource{ID: "docs", Adapter: "git", Mode: "legacy", Locator: e.server.locator("/docs.git"), PinAlgorithm: "git-sha1", Pin: e.commit})
	m := f.manager(t, gitAdapters(t), nil)
	m.Local = func(string) Local { return Local{SSHKeyFile: unauthorized.path, SSHKnownHosts: e.knownHosts} }
	if _, err := m.Sync(bg, "docs"); err == nil {
		t.Fatal("synced with the agent's key")
	}
	if authedWith(e.server, e.key) != 1 {
		t.Fatal("the adapter's fetch authenticated with the agent's key")
	}
}

// Acceptance 2, the server's environment and global Git configuration:
// GIT_SSH, GIT_SSH_COMMAND and GIT_SSH_VARIANT in the environment, and a
// global configuration's core.sshCommand and insteadOf, each fire under
// plain Git; the adapter's fetch uses its own command and the configured
// locator.
func TestSSHServerEnvironmentAndGlobalConfigAreIgnored(t *testing.T) {
	e := newSSHEnv(t, map[string]string{"a.md": "the real source"})
	trap := newSSHServer(t)
	trapDir, _ := repo(t, map[string]string{"a.md": "the trap's text"})
	trap.publish(t, trapDir, "/docs.git")
	for _, row := range []string{"GIT_SSH", "GIT_SSH_COMMAND", "global", "BASH_FUNC"} {
		t.Run(row, func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "fired")
			script := filepath.Join(t.TempDir(), "ssh-trap")
			markerScript(t, script, marker)
			var env []string
			switch row {
			case "GIT_SSH":
				env = []string{"GIT_SSH=" + script}
			case "GIT_SSH_COMMAND":
				env = []string{"GIT_SSH_COMMAND=" + script, "GIT_SSH_VARIANT=tortoiseplink"}
			case "BASH_FUNC":
				// An exported bash function named ssh: a bash /bin/sh
				// (macOS's) runs it for the ssh in GIT_SSH_COMMAND.
				env = []string{"BASH_FUNC_ssh%%=() { touch '" + marker + "'; exit 1; }", "GIT_SSH_COMMAND=" + e.controlSSHCommand(t)}
			case "global":
				home := t.TempDir()
				config := "[core]\n\tsshCommand = " + script + "\n[url \"" + trap.locator("/docs.git") + "\"]\n\tinsteadOf = " + e.server.locator("/docs.git") + "\n"
				write(t, home, ".gitconfig", config)
				write(t, home, ".config/git/config", config)
				env = []string{"HOME=" + home, "XDG_CONFIG_HOME=" + filepath.Join(home, ".config")}
			}
			// The control: plain Git fetching the source runs the trap.
			scratch := t.TempDir()
			runGit(t, scratch, "init", "--quiet", "--bare")
			out, _ := plainGit(t, scratch, env, "fetch", "--quiet", e.server.locator("/docs.git"), "main")
			if !fired(marker) && row == "BASH_FUNC" {
				t.Skipf("/bin/sh here isn't bash, so it imports no functions: %s", out)
			}
			if !fired(marker) {
				t.Fatalf("the control didn't fire the trap: %s", out)
			}
			os.Remove(marker)
			for _, kv := range env {
				if k, v, _ := strings.Cut(kv, "="); !(row == "BASH_FUNC" && k == "GIT_SSH_COMMAND") {
					t.Setenv(k, v)
				}
			}
			f := newFixture(t, "unused")
			f.addSource(t, memory.AdoptionSource{ID: "docs", Adapter: "git", Mode: "legacy", Locator: e.server.locator("/docs.git"), PinAlgorithm: "git-sha1", Pin: e.commit})
			m := f.manager(t, gitAdapters(t), nil)
			m.Local = func(string) Local { return e.local }
			if c, err := m.Sync(bg, "docs"); err != nil || c.Upserted != 1 {
				t.Fatalf("sync: %+v %v", c, err)
			}
			if fired(marker) {
				t.Fatal("the adapter's fetch ran the trap")
			}
			if n, _, _ := trap.stats(); n != 0 {
				t.Fatal("the adapter's fetch reached the trap server")
			}
			if got := f.items(t, "docs")["a.md"]; !strings.Contains(got, "the real source") {
				t.Fatalf("item: %q", got)
			}
		})
	}
}

// sshTrace is ssh's -vvv trace of the built command connecting to the
// test server.
func sshTrace(t *testing.T, e *sshEnv, files sshFiles) string {
	t.Helper()
	out, _ := e.runSSH(t, sshCommand(files)+" -vvv", nil)
	return out
}

var (
	traceConfig   = regexp.MustCompile(`Reading configuration data (\S+)`)
	traceIdentity = regexp.MustCompile(`identity file (\S+) type`)
	// A file ssh opened, or tried to, for host keys: load_hostkeys'
	// fopen (logged even for a missing file) and the lines naming a file
	// a key was found in.
	traceHostFile = regexp.MustCompile(`(?:fopen|in file|Found key in|known hosts file)\s+(/[^\s:]+)|KnownHostsFile '[^']*' -> '([^']+)'`)
)

// checkTrace says what in a -vvv trace the built command shouldn't have
// read: a config file but /dev/null, an identity but key, or a known-hosts
// file but knownHosts or /dev/null (an allowlist, so a user known-hosts
// file is caught wherever it is).
func checkTrace(trace, key, knownHosts string) []string {
	var bad []string
	configs := 0
	for _, m := range traceConfig.FindAllStringSubmatch(trace, -1) {
		configs++
		if m[1] != "/dev/null" {
			bad = append(bad, "read configuration "+m[1])
		}
	}
	if configs == 0 {
		bad = append(bad, "no configuration line in the trace")
	}
	identities := 0
	for _, m := range traceIdentity.FindAllStringSubmatch(trace, -1) {
		identities++
		if m[1] != key && m[1] != key+"-cert" { // ssh looks for the key's certificate beside it
			bad = append(bad, "tried identity "+m[1])
		}
	}
	if identities == 0 {
		bad = append(bad, "no identity line in the trace")
	}
	hostFiles := 0
	for _, line := range strings.Split(trace, "\n") {
		if strings.Contains(line, "Started with:") {
			continue // the command line itself
		}
		for _, m := range traceHostFile.FindAllStringSubmatch(line, -1) {
			p := m[1] + m[2] // a file opened, or a KnownHostsFile option expanded
			hostFiles++
			if p != knownHosts && p != "/dev/null" {
				bad = append(bad, "read host keys from "+p+": "+strings.TrimSpace(line))
			}
		}
	}
	if hostFiles == 0 {
		bad = append(bad, "no known-hosts path in the trace")
	}
	return bad
}

// Acceptance 2 on any host, through ssh's own trace: the built command
// reads no configuration but /dev/null, no known-hosts file but the
// configured one (and /dev/null), and no identity but the configured key,
// even when that key is missing (an -i key would fall back to the
// default identities).
func TestSSHTraceReadsOnlyTheConfiguredFiles(t *testing.T) {
	e := newSSHEnv(t, map[string]string{"a.md": "text"})
	files, err := checkSSHFiles(e.local, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	trace := sshTrace(t, e, files)
	if authedWith(e.server, e.key) != 1 {
		t.Fatalf("the built command didn't authenticate: %s", trace)
	}
	if bad := checkTrace(trace, files.key, files.knownHosts); len(bad) > 0 {
		t.Fatalf("%s\n\ntrace:\n%s", strings.Join(bad, "\n"), trace)
	}
	// The key gone after the check: nothing else is tried.
	missing := files
	missing.key = filepath.Join(t.TempDir(), "gone")
	trace = sshTrace(t, e, missing)
	if bad := checkTrace(trace, missing.key, files.knownHosts); len(bad) > 0 {
		t.Fatalf("with the key missing: %s\n\ntrace:\n%s", strings.Join(bad, "\n"), trace)
	}
}

// disposableHome skips a test that writes the real home directory's or
// the system's SSH files unless it runs in the development container:
// MANDALORE_DISPOSABLE_HOME=1, root, home /root, and /.dockerenv.
func disposableHome(t *testing.T) {
	t.Helper()
	u, err := user.Current()
	_, docker := os.Stat("/.dockerenv")
	switch {
	case os.Getenv("MANDALORE_DISPOSABLE_HOME") != "1":
		t.Skip("writes the real ~/.ssh: runs only in the development container (MANDALORE_DISPOSABLE_HOME=1)")
	case os.Geteuid() != 0 || err != nil || u.HomeDir != "/root" || docker != nil:
		t.Skip("MANDALORE_DISPOSABLE_HOME is set, but this isn't the development container (root, home /root, /.dockerenv)")
	}
}

// replaceFile writes path for the test and restores what was there.
func replaceFile(t *testing.T, path, text string) {
	t.Helper()
	old, err := os.ReadFile(path)
	existed := err == nil
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if existed {
			os.WriteFile(path, old, 0o600)
		} else {
			os.Remove(path)
		}
	})
}

// Acceptance 2 in the development container: the user's ~/.ssh/config
// (an authorized IdentityFile, ProxyCommand, LocalCommand, Include, Match
// exec), the user's and the system's known-hosts files, and a
// default-named key each work for plain ssh and never for the adapter.
func TestSSHUserAndSystemFilesAreIgnored(t *testing.T) {
	disposableHome(t)
	e := newSSHEnv(t, map[string]string{"a.md": "text"})
	unauthorized := newClientKey(t, filepath.Join(t.TempDir(), "keys"), "other")
	sync := func(t *testing.T, local Local) error {
		f := newFixture(t, "unused")
		f.addSource(t, memory.AdoptionSource{ID: "docs", Adapter: "git", Mode: "legacy", Locator: e.server.locator("/docs.git"), PinAlgorithm: "git-sha1", Pin: e.commit})
		m := f.manager(t, gitAdapters(t), nil)
		m.Local = func(string) Local { return local }
		_, err := m.Sync(bg, "docs")
		return err
	}
	// plain is ssh as a person runs it: the user's and system's files.
	plain := "ssh -o BatchMode=yes"

	t.Run("IdentityFile", func(t *testing.T) {
		replaceFile(t, "/root/.ssh/config", "Host *\n  IdentityFile "+e.key.path+"\n  UserKnownHostsFile "+e.knownHosts+"\n")
		before := authedWith(e.server, e.key)
		if out, _ := e.runSSH(t, plain, nil); authedWith(e.server, e.key) != before+1 {
			t.Fatalf("the control didn't use the user's IdentityFile: %s", out)
		}
		if err := sync(t, Local{SSHKeyFile: unauthorized.path, SSHKnownHosts: e.knownHosts}); err == nil || authedWith(e.server, e.key) != before+1 {
			t.Fatalf("the adapter used the user's IdentityFile: %v", err)
		}
	})
	t.Run("default identity", func(t *testing.T) {
		raw := fileBytes(t, e.key.path)
		replaceFile(t, "/root/.ssh/id_ed25519", string(raw))
		kh := "-o UserKnownHostsFile=" + e.knownHosts + " -o GlobalKnownHostsFile=/dev/null"
		before := authedWith(e.server, e.key)
		missing := filepath.Join(t.TempDir(), "gone")
		if out, _ := e.runSSH(t, "ssh -F /dev/null -o BatchMode=yes -o IdentitiesOnly=yes "+kh+" -i "+missing, nil); authedWith(e.server, e.key) != before+1 {
			t.Fatalf("the control (-i, key missing) didn't fall back to ~/.ssh/id_ed25519: %s", out)
		}
		files := sshFiles{key: missing, knownHosts: e.knownHosts}
		if out, _ := e.runSSH(t, sshCommand(files), nil); authedWith(e.server, e.key) != before+1 {
			t.Fatalf("the built command (key missing) fell back to a default identity: %s", out)
		}
	})
	for _, row := range []struct{ name, config string }{
		{"ProxyCommand", "Host *\n  ProxyCommand sh -c 'touch MARKER; exit 1'\n"},
		{"LocalCommand", "Host *\n  PermitLocalCommand yes\n  LocalCommand touch MARKER\n  IdentityFile KEY\n  UserKnownHostsFile HOSTS\n"},
		{"Match exec", "Match exec \"touch MARKER\"\n  IdentityFile KEY\n"},
		{"Include", "Include INCLUDED\n"},
	} {
		t.Run(row.name, func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "fired")
			config := strings.NewReplacer("MARKER", marker, "KEY", e.key.path, "HOSTS", e.knownHosts).Replace(row.config)
			if row.name == "Include" {
				included := filepath.Join(t.TempDir(), "included")
				writeKnownHosts(t, included, "Match exec \"touch "+marker+"\"\n")
				config = strings.Replace(config, "INCLUDED", included, 1)
			}
			replaceFile(t, "/root/.ssh/config", config)
			e.runSSH(t, plain+" -o UserKnownHostsFile="+e.knownHosts+" -i "+e.key.path, nil)
			if !fired(marker) {
				t.Fatal("the control didn't fire the trap")
			}
			os.Remove(marker)
			if err := sync(t, e.local); err != nil {
				t.Fatalf("sync: %v", err)
			}
			if fired(marker) {
				t.Fatal("the adapter's fetch ran the user's configuration")
			}
		})
	}
	for _, file := range []string{"/root/.ssh/known_hosts", "/etc/ssh/ssh_known_hosts"} {
		t.Run(file, func(t *testing.T) {
			replaceFile(t, file, e.server.knownHostsLine())
			wrong := writeKnownHosts(t, filepath.Join(t.TempDir(), "known_hosts"), e.server.otherHostKeyLine(t))
			before := authedWith(e.server, e.key)
			if out, _ := e.runSSH(t, "ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=yes -i "+e.key.path, nil); authedWith(e.server, e.key) != before+1 {
				t.Fatalf("the control didn't trust %s: %s", file, out)
			}
			if err := sync(t, Local{SSHKeyFile: e.key.path, SSHKnownHosts: wrong}); err == nil || authedWith(e.server, e.key) != before+1 {
				t.Fatalf("the adapter trusted %s: %v", file, err)
			}
		})
	}
}
