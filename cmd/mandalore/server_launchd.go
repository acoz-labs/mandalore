package main

import (
	"bufio"
	"context"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/server"
)

const defaultLaunchdLabel = "dev.acoz.mandalore.server"

var launchdLabel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,127}$`)

// launchdSupported, launchctl and launchdSettle are replaced by tests; only
// macOS has launchd.
var launchdSupported = runtime.GOOS == "darwin"

var launchctl = func(ctx context.Context, args ...string) (string, error) {
	output, err := exec.CommandContext(ctx, "launchctl", args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("launchctl %s: %v: %s", args[0], err, strings.TrimSpace(string(output)))
	}
	return string(output), nil
}

// launchdSettle is how long install waits before checking that serve is still
// running on its first run, so a crash on startup isn't reported as running.
var launchdSettle = 2 * time.Second

var launchdRunning = regexp.MustCompile(`(?m)^\tstate = running$`)
var launchdFirstRun = regexp.MustCompile(`(?m)^\truns = 1$`)

// runLaunchd installs or removes the per-user launchd agent that runs
// `mandalore serve`. Both print what they will change and ask first; the plan
// and question go to errout, the result envelope to out.
func runLaunchd(ctx context.Context, install bool, args []string, input io.Reader, out, errout io.Writer) int {
	name := "server uninstall-launchd"
	usage := "Use server uninstall-launchd [--label LABEL]."
	if install {
		name, usage = "server install-launchd", "Use server install-launchd --config FILE [--label LABEL] [--secrets-wrapper PATH]."
	}
	f := flag.NewFlagSet(name, flag.ContinueOnError)
	f.SetOutput(io.Discard)
	config := f.String("config", "", "Server configuration file")
	label := f.String("label", defaultLaunchdLabel, "launchd label")
	wrapper := f.String("secrets-wrapper", "", "Executable that puts the backup secrets in the environment, then runs its arguments")
	ok := f.Parse(args) == nil && f.NArg() == 0 && (*config != "") == install && launchdLabel.MatchString(*label) && (install || *wrapper == "")
	if !ok {
		return bad(out, usage)
	}
	if !launchdSupported {
		return emit(out, api.Failure("launchd.unsupported", "launchd is macOS only; on Linux run mandalore serve under systemd or the Docker image (docs/deploy/local.md).", false))
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return emit(out, api.Failure("launchd.failed", "Cannot find the home directory.", false))
	}
	plist := filepath.Join(home, "Library", "LaunchAgents", *label+".plist")
	target := fmt.Sprintf("gui/%d", os.Getuid())
	if install {
		return installLaunchd(ctx, *config, *wrapper, *label, home, plist, target, input, out, errout)
	}
	if _, err := os.Lstat(plist); err != nil {
		return emit(out, api.Failure("launchd.not_installed", "No launchd agent "+*label+" is installed.", false))
	}
	fmt.Fprintf(errout, "Unload %s and remove %s.\n", *label, plist)
	if !confirmed(input, errout, "Unload and remove it?") {
		return emit(out, api.Failure("launchd.declined", "Nothing was unloaded or removed.", false))
	}
	if _, err := launchctl(ctx, "bootout", target+"/"+*label); err != nil {
		if _, loaded := launchctl(ctx, "print", target+"/"+*label); loaded == nil {
			return emit(out, api.Failure("launchd.failed", "The agent is still loaded and was kept: "+err.Error(), false))
		}
	}
	if err := os.Remove(plist); err != nil {
		return emit(out, api.Failure("launchd.failed", "The agent is unloaded but its plist could not be removed.", true))
	}
	return emit(out, api.Success(map[string]any{"label": *label, "plist": plist, "removed": true,
		"notice": "Unloaded and removed. Logs stay in ~/Library/Logs/mandalore/."}))
}

func installLaunchd(ctx context.Context, config, wrapper, label, home, plist, target string, input io.Reader, out, errout io.Writer) int {
	c, err := server.LoadConfig(config)
	if err != nil {
		return bad(out, err.Error())
	}
	// launchd starts the agent with no secrets. A backup's come from the
	// operator's wrapper, which fetches them from a secret store and execs
	// its arguments; the plist names only the wrapper, never a secret.
	if c.Backup != nil && wrapper == "" {
		return bad(out, "The configuration has a backup section, whose secrets launchd can't pass: give --secrets-wrapper PATH, an executable that puts "+
			c.Backup.IdentityEnv+" and "+c.Backup.SigningKeyEnv+" in the environment and runs its arguments (docs/server.md#launchd).")
	}
	if wrapper != "" {
		if wrapper, err = checkWrapper(wrapper); err != nil {
			return bad(out, err.Error())
		}
	}
	config, err = filepath.Abs(config)
	if err != nil {
		return bad(out, "Cannot resolve the configuration path.")
	}
	executable, err := os.Executable()
	if err != nil {
		return emit(out, api.Failure("launchd.failed", "Cannot find this mandalore executable.", false))
	}
	if _, err := os.Lstat(plist); err == nil {
		return emit(out, api.Failure("launchd.exists", "A launchd agent "+label+" is already installed; run server uninstall-launchd first.", false))
	}
	logs := filepath.Join(home, "Library", "Logs", "mandalore")
	log := filepath.Join(logs, label+".log")
	program := []string{executable, "serve", "--config", config}
	if wrapper != "" {
		program = append([]string{wrapper}, program...)
	}
	body := launchdPlist(label, program, log)
	fmt.Fprintf(errout, "%s\nWrite this to %s and load it with launchctl bootstrap %s.\n", body, plist, target)
	if !confirmed(input, errout, "Write and load it?") {
		return emit(out, api.Failure("launchd.declined", "Nothing was written or loaded.", false))
	}
	if err := errors.Join(os.MkdirAll(filepath.Dir(plist), 0755), os.MkdirAll(logs, 0700)); err != nil {
		return emit(out, api.Failure("launchd.failed", "Cannot create the LaunchAgents or log directory.", false))
	}
	if err := os.WriteFile(plist, []byte(body), 0644); err != nil {
		return emit(out, api.Failure("launchd.failed", "Cannot write the plist.", false))
	}
	if _, err := launchctl(ctx, "bootstrap", target, plist); err != nil {
		_ = os.Remove(plist)
		return emit(out, api.Failure("launchd.failed", "The agent did not load and its plist was removed: "+err.Error(), false))
	}
	select {
	case <-ctx.Done():
	case <-time.After(launchdSettle):
	}
	state, err := launchctl(ctx, "print", target+"/"+label)
	if err != nil || !launchdRunning.MatchString(state) || !launchdFirstRun.MatchString(state) {
		return emit(out, api.Failure("launchd.not_running", "The agent is loaded, but serve is not running on its first start; see "+log+
			". Fix the cause and run launchctl kickstart -k "+target+"/"+label+", or server uninstall-launchd.", true))
	}
	return emit(out, api.Success(map[string]any{"label": label, "plist": plist, "log": log, "loaded": true, "running": true,
		"notice": "Loaded and running. launchd restarts it if it exits; launchctl print " + target + "/" + label + " shows its state."}))
}

// checkWrapper accepts a secrets wrapper only if nobody but this user (or
// root) can change what launchd runs: an absolute regular file, not a
// symlink, that this user owns and may run and that nobody else may write,
// in folders that nobody else may write either, unless sticky, and with no
// ACL entry on any of them that allows a write. It returns the path with
// its folders resolved, which the plist names.
func checkWrapper(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", errors.New("--secrets-wrapper needs an absolute path")
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(filepath.Clean(path)))
	if err != nil {
		return "", errors.New("--secrets-wrapper must name an existing file")
	}
	path = filepath.Join(dir, filepath.Base(path))
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", errors.New("--secrets-wrapper must name an existing file, not a symlink")
	}
	if info.Mode().Perm()&0100 == 0 || info.Mode().Perm()&0022 != 0 || !ownedBy(info, false) {
		return "", errors.New("--secrets-wrapper must be yours, executable by you and writable by nobody else")
	}
	if err := aclRefusesWrites(path); err != nil {
		return "", err
	}
	for d := dir; ; d = filepath.Dir(d) {
		di, err := os.Lstat(d)
		if err != nil {
			return "", errors.New("--secrets-wrapper's folders must be readable")
		}
		if !ownedBy(di, true) || di.Mode().Perm()&0022 != 0 && di.Mode()&os.ModeSticky == 0 {
			return "", errors.New("--secrets-wrapper must be in folders only you or root can change")
		}
		if err := aclRefusesWrites(d); err != nil {
			return "", err
		}
		if d == filepath.Dir(d) {
			break
		}
	}
	return path, nil
}

// listACL prints a path's ACL entries as macOS's ls -le does; the binary
// has no cgo to read them directly. Tests replace it.
var listACL = func(path string) (string, error) {
	out, err := exec.Command("/bin/ls", "-led", "--", path).Output()
	return string(out), err
}

var (
	aclEntry = regexp.MustCompile(`^\s*\d+: (\S+) (?:inherited )?(allow|deny) ([a-z_,]+)$`)
	// writeRights are the ACL rights that let a holder change a file or
	// what a folder holds.
	writeRights = map[string]bool{"write": true, "append": true, "delete": true, "add_file": true, "add_subdirectory": true,
		"delete_child": true, "writeattr": true, "writeextattr": true, "writesecurity": true, "chown": true}
)

// aclRefusesWrites refuses a path with an ACL entry that allows a
// write-class right; deny entries (such as "group:everyone deny delete" on
// a home folder) pass. An entry it can't read fails closed. Only macOS has
// launchd, and its ACLs.
func aclRefusesWrites(path string) error {
	if !launchdSupported || runtime.GOOS != "darwin" {
		return nil
	}
	out, err := listACL(path)
	if err != nil {
		return errors.New("--secrets-wrapper's ACLs can't be read")
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	for _, line := range lines[1:] {
		m := aclEntry.FindStringSubmatch(line)
		if m == nil {
			return errors.New("--secrets-wrapper has an ACL entry that can't be read")
		}
		if m[2] != "allow" {
			continue
		}
		for _, right := range strings.Split(m[3], ",") {
			if writeRights[right] {
				return fmt.Errorf("--secrets-wrapper or one of its folders has an ACL entry allowing %s to %s", m[1], right)
			}
		}
	}
	return nil
}

// ownedBy reports whether this user owns a file, or root does when root may.
func ownedBy(info os.FileInfo, rootToo bool) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	return int(st.Uid) == os.Getuid() || rootToo && st.Uid == 0
}

// launchdPlist renders a KeepAlive agent that runs args and logs to log.
// ExitTimeOut gives a stop 60 seconds between SIGTERM and SIGKILL; without
// it launchd allows 5, and a clean stop can take about 20 (#451).
func launchdPlist(label string, args []string, log string) string {
	text := func(s string) string {
		var b strings.Builder
		_ = xml.EscapeText(&b, []byte(s))
		return b.String()
	}
	var program strings.Builder
	for _, arg := range args {
		program.WriteString("\t\t<string>" + text(arg) + "</string>\n")
	}
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>` + text(label) + `</string>
	<key>ProgramArguments</key>
	<array>
` + program.String() + `	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>ExitTimeOut</key>
	<integer>60</integer>
	<key>StandardOutPath</key>
	<string>` + text(log) + `</string>
	<key>StandardErrorPath</key>
	<string>` + text(log) + `</string>
</dict>
</plist>
`
}

// confirmed asks a default-No question and reads one answer line.
func confirmed(input io.Reader, errout io.Writer, question string) bool {
	fmt.Fprint(errout, question+" [y/N] ")
	answer, _ := bufio.NewReader(input).ReadString('\n')
	return slices.Contains([]string{"y", "yes"}, strings.ToLower(strings.TrimSpace(answer)))
}
