package adoption

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/acoz-labs/mandalore/internal/memory"
)

// SSH credentials (08-adopting-foundlings.md, SSH credentials): a source
// with an SSH locator fetches with the deploy key and known-hosts file its
// local settings name, through an SSH command built here from those two
// paths alone. Nothing a source holds, and no user or system SSH or Git
// configuration, reaches the command.

// Credential kinds, as adopt list and signet_status show them.
const (
	CredentialNone       = "none"
	CredentialHTTPSToken = "https_token"
	CredentialSSHKey     = "ssh_key"
)

// The settings an SSH locator needs, by their configuration names.
const (
	SettingSSHKeyFile    = "ssh_key_file"
	SettingSSHKnownHosts = "ssh_known_hosts"
)

// SSHPath is the form an SSH setting's path takes, configured and
// resolved: absolute, in a character set that SSH's option parsing and
// token expansion, and the shell Git runs the command through, all read
// literally (no space, '%', '~', quote, '$' or backslash).
var SSHPath = regexp.MustCompile(`^/[A-Za-z0-9._+@/-]*$`)

// CheckSSHPath accepts a clean absolute path in SSHPath's character set.
func CheckSSHPath(p string) error {
	if len(p) > 1024 || !SSHPath.MatchString(p) || filepath.Clean(p) != p {
		return fmt.Errorf("must be a clean absolute path of letters, digits and . _ + @ - /")
	}
	return nil
}

// maxSSHFile bounds a key or known-hosts file.
const maxSSHFile = 1 << 20

// SSHLocator says whether a locator is fetched over SSH: an ssh:// URL or
// the scp-like user@host:path form.
func SSHLocator(locator string) bool {
	return strings.HasPrefix(locator, "ssh://") || !strings.Contains(locator, "://") && scpLike.MatchString(locator)
}

// Credential says which credential a source's fetch uses, from its stored
// locator and its local settings, and which settings its locator needs
// that the settings lack. A source read from a configured root fetches
// nothing, so uses none.
func Credential(src memory.AdoptionSource, local Local) (kind string, missing []string) {
	if src.Adapter != "git" && src.Adapter != "signet2" || local.Root != "" || src.Locator == "" {
		return CredentialNone, nil
	}
	if SSHLocator(src.Locator) {
		if local.SSHKeyFile == "" {
			missing = append(missing, SettingSSHKeyFile)
		}
		if local.SSHKnownHosts == "" {
			missing = append(missing, SettingSSHKnownHosts)
		}
		return CredentialSSHKey, missing
	}
	if strings.HasPrefix(src.Locator, "https://") && local.HTTPSTokenEnv != "" {
		return CredentialHTTPSToken, nil
	}
	return CredentialNone, nil
}

// sshFiles are a source's checked SSH files: the private copies the
// command uses, and every form of the paths the log must not show.
type sshFiles struct {
	key, knownHosts string
	redact          []string // old, new pairs for strings.NewReplacer
}

// sshMissing refuses an SSH locator's fetch when a setting is unset,
// before any file is read or connection tried.
func sshMissing(local Local) error {
	var missing []string
	if local.SSHKeyFile == "" {
		missing = append(missing, SettingSSHKeyFile)
	}
	if local.SSHKnownHosts == "" {
		missing = append(missing, SettingSSHKnownHosts)
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: an ssh locator needs %s", ErrUnavailable, strings.Join(missing, " and "))
	}
	return nil
}

// checkSSHFiles checks a source's SSH settings before a fetch and copies
// both files into dir, a directory the server made for this fetch, which
// is what SSH reads. Each path is followed through symlinks (a mounted
// secret is often one) and the target opened once; the open file is
// checked and its bytes copied, so nothing can change between the check
// and SSH's read, and SSH finds no sibling file (a -cert.pub) beside the
// copies. The target must be a regular file with one link, of at most
// 1 MiB, outside the server's own directories and every adoption root.
// The key must be the server user's, readable by it alone (a key anyone
// else can read is refused, though SSH accepts one it doesn't own); the
// known-hosts file the server user's or root's, writable by its owner
// alone (anyone who can write it can add a host key). Access control
// lists aren't read: Linux shows a POSIX ACL's grants in the group bits,
// which these rules refuse, but a macOS ACL sits beside the mode and
// isn't seen (docs/server.md says so). The error names the setting and
// the rule, never the path.
func checkSSHFiles(local Local, dir string) (sshFiles, error) {
	if err := sshMissing(local); err != nil {
		return sshFiles{}, err
	}
	if CheckSSHPath(dir) != nil {
		return sshFiles{}, fmt.Errorf("%w: the fetch stage's path has characters SSH can't take; give the signet a plainer path", ErrUnavailable)
	}
	out := sshFiles{key: filepath.Join(dir, "key"), knownHosts: filepath.Join(dir, "known_hosts")}
	pairs := [][2]string{{out.key, SettingSSHKeyFile}, {out.knownHosts, SettingSSHKnownHosts}}
	for _, f := range []struct {
		setting, path, copy string
		key                 bool
	}{{SettingSSHKeyFile, local.SSHKeyFile, out.key, true}, {SettingSSHKnownHosts, local.SSHKnownHosts, out.knownHosts, false}} {
		data, resolved, err := readSSHFile(f.setting, f.path, local.Protected, f.key)
		if err != nil {
			return sshFiles{}, err
		}
		if err := os.WriteFile(f.copy, data, 0o600); err != nil {
			return sshFiles{}, fmt.Errorf("%w: %s couldn't be copied for the fetch", ErrUnavailable, f.setting)
		}
		pairs = append(pairs, [2]string{f.path, f.setting}, [2]string{resolved, f.setting})
	}
	for _, p := range pairs {
		out.redact = append(out.redact, p[0], "<"+p[1]+">")
	}
	sortRedactions(out.redact)
	return out, nil
}

// sortRedactions orders old, new pairs by the old string's length,
// longest first, so a path that contains another is replaced whole.
func sortRedactions(pairs []string) {
	for i := 0; i < len(pairs); i += 2 {
		for j := i + 2; j < len(pairs); j += 2 {
			if len(pairs[j]) > len(pairs[i]) {
				pairs[i], pairs[i+1], pairs[j], pairs[j+1] = pairs[j], pairs[j+1], pairs[i], pairs[i+1]
			}
		}
	}
}

// readSSHFile reads one SSH setting's file under checkSSHFiles' rules.
func readSSHFile(setting, path string, protected []string, key bool) (data []byte, resolved string, err error) {
	refuse := func(rule string) ([]byte, string, error) {
		return nil, "", fmt.Errorf("%w: %s %s", ErrUnavailable, setting, rule)
	}
	if CheckSSHPath(path) != nil {
		return refuse("must be a clean absolute path of letters, digits and . _ + @ - /")
	}
	resolved, err = filepath.EvalSymlinks(path)
	if err != nil {
		return refuse("doesn't resolve to a file")
	}
	if insideProtected(path, resolved, protected) {
		return refuse("may not be inside a signet's folder, the state directory or an adoption root")
	}
	// No symlink at the last step (resolved has none, unless one was just
	// put there), and no wait on a FIFO.
	f, err := os.OpenFile(resolved, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return refuse("doesn't resolve to a file")
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return refuse("must be a regular file")
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return refuse("has no owner to check")
	}
	if sys.Nlink != 1 {
		return refuse("must have one link (no hard links)")
	}
	if st.Size() > maxSSHFile {
		return refuse("is over 1 MiB")
	}
	uid, me := int(sys.Uid), os.Geteuid()
	mode := st.Mode().Perm()
	switch {
	case key && (uid != me || mode&0o077 != 0):
		return refuse("must be owned by the server's user, mode 0600 or 0400")
	case !key && (uid != me && uid != 0 || mode&0o022 != 0):
		return refuse("must be owned by the server's user or root, and writable by its owner only")
	}
	data, err = io.ReadAll(io.LimitReader(f, maxSSHFile+1))
	if err != nil || len(data) > maxSSHFile {
		return refuse("couldn't be read whole")
	}
	return data, resolved, nil
}

// insideProtected says whether a file is inside a protected directory:
// by path (configured and resolved), and by identity, walking the
// resolved path's parents, so another spelling of a directory (a case on
// a case-insensitive volume, a firmlink) doesn't hide it.
func insideProtected(path, resolved string, protected []string) bool {
	var dirs []os.FileInfo
	for _, d := range protected {
		if within(path, d) || within(resolved, d) {
			return true
		}
		if st, err := os.Stat(d); err == nil {
			dirs = append(dirs, st)
		}
	}
	for p := filepath.Dir(resolved); ; p = filepath.Dir(p) {
		if st, err := os.Stat(p); err == nil {
			for _, d := range dirs {
				if os.SameFile(st, d) {
					return true
				}
			}
		}
		if p == filepath.Dir(p) {
			return false
		}
	}
}

// within says whether path is dir or inside it, by both their cleaned and
// their resolved forms (a protected directory may be reached through a
// symlink, such as macOS's /var).
func within(path, dir string) bool {
	if dir == "" {
		return false
	}
	forms := []string{filepath.Clean(dir)}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		forms = append(forms, resolved)
	}
	for _, d := range forms {
		rel, err := filepath.Rel(d, path)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
			return true
		}
	}
	return false
}

// sshOptions are the options every SSH fetch runs with, after the key and
// known-hosts file. -F /dev/null reads no user or system configuration
// (so no Include, Match exec, ProxyCommand, LocalCommand or
// KnownHostsCommand from either); the rest set the safe values
// explicitly. An OpenSSH that doesn't know one refuses to start, so the
// fetch fails closed.
var sshOptions = []string{
	"-o", "IdentitiesOnly=yes",
	"-o", "IdentityAgent=none",
	"-o", "PubkeyAuthentication=yes",
	"-o", "PasswordAuthentication=no",
	"-o", "KbdInteractiveAuthentication=no",
	"-o", "BatchMode=yes",
	"-o", "StrictHostKeyChecking=yes",
	"-o", "GlobalKnownHostsFile=/dev/null",
	"-o", "UpdateHostKeys=no",
	"-o", "CheckHostIP=no",
	"-o", "VerifyHostKeyDNS=no",
	"-o", "ProxyCommand=none",
	"-o", "ProxyJump=none",
	"-o", "PermitLocalCommand=no",
	"-o", "ControlMaster=no",
	"-o", "ControlPath=none",
	"-o", "ForwardAgent=no",
	"-o", "ForwardX11=no",
	"-o", "ClearAllForwardings=yes",
	"-o", "ConnectTimeout=30",
	"-o", "LogLevel=ERROR",
}

// sshCommand is the GIT_SSH_COMMAND for a fetch: ssh with the key given
// as IdentityFile (an -i file missing at start is dropped and SSH falls
// back to the default identities; IdentityFile keeps it the only one),
// the known-hosts file as the only one, and sshOptions. Git runs it
// through sh, so each argument is single-quoted; checkSSHFiles has already
// limited the copies' paths to characters that need no quoting.
func sshCommand(files sshFiles) string {
	args := append([]string{"ssh", "-F", "/dev/null", "-o", "IdentityFile=" + files.key, "-o", "UserKnownHostsFile=" + files.knownHosts}, sshOptions...)
	for i, a := range args {
		args[i] = "'" + a + "'"
	}
	return strings.Join(args, " ")
}
