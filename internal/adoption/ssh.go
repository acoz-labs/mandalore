package adoption

import (
	"fmt"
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

// sshFiles are a source's checked SSH files: the paths the command uses
// (resolved), and every form of them the log must not show.
type sshFiles struct {
	key, knownHosts string
	redact          []string // old, new pairs for strings.NewReplacer
}

// checkSSHFiles checks a source's SSH settings before a fetch. Each path
// is followed through symlinks (a mounted secret is often one) and the
// target checked: a regular file of at most 1 MiB, outside the server's
// own directories and every adoption root, its name still in SSHPath's
// set. The key must be the server user's, readable by it alone (a key
// anyone else can read is refused, though SSH accepts one it doesn't
// own); the known-hosts file the server user's or root's, writable by its
// owner alone (anyone who can write it can add a host key). The error
// names the setting and the rule, never the path.
func checkSSHFiles(local Local) (sshFiles, error) {
	var missing []string
	if local.SSHKeyFile == "" {
		missing = append(missing, SettingSSHKeyFile)
	}
	if local.SSHKnownHosts == "" {
		missing = append(missing, SettingSSHKnownHosts)
	}
	if len(missing) > 0 {
		return sshFiles{}, fmt.Errorf("%w: an ssh locator needs %s", ErrUnavailable, strings.Join(missing, " and "))
	}
	out := sshFiles{}
	var err error
	if out.key, err = checkSSHFile(SettingSSHKeyFile, local.SSHKeyFile, local.Protected, true); err != nil {
		return sshFiles{}, err
	}
	if out.knownHosts, err = checkSSHFile(SettingSSHKnownHosts, local.SSHKnownHosts, local.Protected, false); err != nil {
		return sshFiles{}, err
	}
	// Longer strings first, so a path that contains another is replaced
	// whole.
	for _, p := range [][2]string{{local.SSHKeyFile, "<" + SettingSSHKeyFile + ">"}, {out.key, "<" + SettingSSHKeyFile + ">"},
		{local.SSHKnownHosts, "<" + SettingSSHKnownHosts + ">"}, {out.knownHosts, "<" + SettingSSHKnownHosts + ">"}} {
		out.redact = append(out.redact, p[0], p[1])
	}
	sortRedactions(out.redact)
	return out, nil
}

// sortRedactions orders old, new pairs by the old string's length,
// longest first.
func sortRedactions(pairs []string) {
	for i := 0; i < len(pairs); i += 2 {
		for j := i + 2; j < len(pairs); j += 2 {
			if len(pairs[j]) > len(pairs[i]) {
				pairs[i], pairs[i+1], pairs[j], pairs[j+1] = pairs[j], pairs[j+1], pairs[i], pairs[i+1]
			}
		}
	}
}

func checkSSHFile(setting, path string, protected []string, key bool) (string, error) {
	refuse := func(rule string) (string, error) {
		return "", fmt.Errorf("%w: %s %s", ErrUnavailable, setting, rule)
	}
	if CheckSSHPath(path) != nil {
		return refuse("must be a clean absolute path of letters, digits and . _ + @ - /")
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return refuse("doesn't resolve to a file")
	}
	if CheckSSHPath(resolved) != nil {
		return refuse("resolves to a path outside the letters, digits and . _ + @ - / it may use")
	}
	for _, dir := range protected {
		if within(resolved, dir) || within(path, dir) {
			return refuse("may not be inside a signet's folder, the state directory or an adoption root")
		}
	}
	st, err := os.Stat(resolved)
	if err != nil || !st.Mode().IsRegular() {
		return refuse("must be a regular file")
	}
	if st.Size() > maxSSHFile {
		return refuse("is over 1 MiB")
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return refuse("has no owner to check")
	}
	uid, me := int(sys.Uid), os.Geteuid()
	mode := st.Mode().Perm()
	switch {
	case key && (uid != me || mode&0o077 != 0):
		return refuse("must be owned by the server's user, mode 0600 or 0400")
	case !key && (uid != me && uid != 0 || mode&0o022 != 0):
		return refuse("must be owned by the server's user or root, and writable by its owner only")
	}
	return resolved, nil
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
// through sh, so each argument is single-quoted; checkSSHFile has already
// limited the paths to characters that need no quoting.
func sshCommand(files sshFiles) string {
	args := append([]string{"ssh", "-F", "/dev/null", "-o", "IdentityFile=" + files.key, "-o", "UserKnownHostsFile=" + files.knownHosts}, sshOptions...)
	for i, a := range args {
		args[i] = "'" + a + "'"
	}
	return strings.Join(args, " ")
}
