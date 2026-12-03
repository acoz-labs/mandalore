package adoption

import (
	"errors"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// Adapters and the modes each may take (08-adopting-foundlings.md).
var Modes = map[string][]string{
	"signet2": {"canon"},
	"git":     {"legacy"},
	"folder":  {"legacy", "canon"},
	"push":    {"canon"},
}

// sshUser is a plain user name; 2.x also took capitals, and migration
// keeps 2.x locators as they were (#364 review).
var sshUser = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,63}$`)

// scpLike is [user@]host:path; 2.x took it without a user (SSH then sends
// the server user's name).
var scpLike = regexp.MustCompile(`^([A-Za-z0-9_][A-Za-z0-9._-]{0,63}@)?[A-Za-z0-9][A-Za-z0-9.-]{0,252}:[A-Za-z0-9._~/-]+$`)

// CheckLocator accepts only a portable, credential-free Git locator: an
// https URL with no user, query or fragment, an ssh URL with at most a
// user name, or the scp-like user@host:path form. A local path, a file
// URL, a password or a token is refused, so none can enter a signet.
func CheckLocator(locator string) error {
	bad := errors.New("locator must be a credential-free https or ssh Git URL, or user@host:path")
	if locator == "" || len(locator) > 2048 || strings.IndexFunc(locator, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) >= 0 {
		return bad
	}
	if scpLike.MatchString(locator) && !strings.Contains(locator, "://") {
		if strings.Contains(locator, "..") {
			return bad
		}
		return nil
	}
	// The scheme as Git matches it: lowercase (url.Parse lowercases it).
	if !strings.HasPrefix(locator, "https://") && !strings.HasPrefix(locator, "ssh://") {
		return bad
	}
	u, err := url.Parse(locator)
	if err != nil || u.Host == "" || u.Hostname() == "" || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" || u.Path == "" || u.Path == "/" {
		return bad
	}
	switch u.Scheme {
	case "https":
		if u.User != nil {
			return bad
		}
	case "ssh":
		// At most a plain user name: no password, no escapes, nothing an
		// ssh configuration's %u could carry into a command.
		if u.User != nil {
			_, hasPassword := u.User.Password()
			raw, _, _ := strings.Cut(strings.TrimPrefix(locator, "ssh://"), "@")
			if hasPassword || !sshUser.MatchString(u.User.Username()) || raw != u.User.Username() {
				return bad
			}
		}
	default:
		return bad
	}
	host := u.Hostname()
	if strings.HasPrefix(host, "-") || strings.Contains(host, "%") || strings.ContainsAny(u.Host, "%") ||
		strings.Contains(u.Path, "/../") || strings.HasSuffix(u.Path, "/..") || strings.Contains(u.Path, "/./") ||
		strings.IndexFunc(u.Path, unprintable) >= 0 {
		return bad
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
			return bad
		}
	}
	return nil
}

var (
	branchPattern = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,255}$`)
	commitPattern = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
	digestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// CheckBranch accepts a plain branch name Git would accept.
func CheckBranch(b string) error {
	if !branchPattern.MatchString(b) || strings.Contains(b, "..") || strings.Contains(b, "//") || strings.HasPrefix(b, "-") ||
		strings.HasPrefix(b, "/") || strings.HasSuffix(b, "/") || strings.HasSuffix(b, ".lock") || strings.HasSuffix(b, ".") {
		return errors.New("branch must be a plain Git branch name")
	}
	return nil
}

// CommitPin returns a Git commit pin's algorithm: git-sha1 for 40 hex
// digits, git-sha256 for 64.
func CommitPin(v string) (string, error) {
	if !commitPattern.MatchString(v) {
		return "", errors.New("pin must be a full lowercase commit hash")
	}
	if len(v) == 40 {
		return "git-sha1", nil
	}
	return "git-sha256", nil
}

// DigestPin checks a folder's content digest pin.
func DigestPin(v string) error {
	if !digestPattern.MatchString(v) {
		return errors.New("pin must be a lowercase SHA-256 digest")
	}
	return nil
}
