package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// launchdRunningState is what launchctl print shows for an agent on its first,
// still-running start.
const launchdRunningState = "gui/501/dev.example = {\n\tstate = running\n\truns = 1\n\tpid = 4242\n\tendpoints = {\n\t\tstate = active\n\t}\n}\n"

// stubLaunchd pretends to be macOS with HOME in a temp dir, records launchctl
// calls, answers print with launchdRunningState and fails the subcommands
// named in fail.
func stubLaunchd(t *testing.T, fail ...string) (home string, calls *[][]string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	supported, run, settle := launchdSupported, launchctl, launchdSettle
	t.Cleanup(func() { launchdSupported, launchctl, launchdSettle = supported, run, settle })
	launchdSupported, launchdSettle = true, 0
	calls = &[][]string{}
	launchctl = func(_ context.Context, args ...string) (string, error) {
		*calls = append(*calls, args)
		if slices.Contains(fail, args[0]) {
			return "", errors.New("launchctl " + args[0] + ": exit status 5")
		}
		if args[0] == "print" {
			return launchdRunningState, nil
		}
		return "", nil
	}
	return home, calls
}

func launchdConfig(t *testing.T) string {
	t.Helper()
	s := testfixture.NewServerSignet(t, "launchd")
	raw, _ := json.Marshal(map[string]any{"listen": "127.0.0.1:8730", "public_url": "http://127.0.0.1:8730", "state_dir": filepath.Join(t.TempDir(), "state"), "owner": map[string]any{"name": "Example"},
		"auth": "loopback-trust", "local_scope": "read",
		"signets": []any{map[string]any{"slug": "primary", "database": s.Database, "signet_id": s.SignetID}}})
	path := filepath.Join(t.TempDir(), "a&b", "config.json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func launchdCLI(t *testing.T, answer string, args ...string) (int, map[string]any, string) {
	t.Helper()
	var out, errout bytes.Buffer
	code := run(context.Background(), append([]string{"server"}, args...), strings.NewReader(answer), &out, &errout)
	var v map[string]any
	if err := json.Unmarshal(out.Bytes(), &v); err != nil {
		t.Fatalf("%v: not JSON: %s", args, out.String())
	}
	return code, v, errout.String()
}

func TestLaunchdInstallPrintsAsksThenLoads(t *testing.T) {
	home, calls := stubLaunchd(t)
	config := launchdConfig(t)
	plist := filepath.Join(home, "Library", "LaunchAgents", "dev.example.mandalore-test.plist")
	target := fmt.Sprintf("gui/%d", os.Getuid())

	for _, answer := range []string{"", "n\n", "no\n"} {
		code, v, shown := launchdCLI(t, answer, "install-launchd", "--config", config, "--label", "dev.example.mandalore-test")
		if code == 0 || v["error"].(map[string]any)["code"] != "launchd.declined" || !strings.Contains(shown, "<key>KeepAlive</key>") || !strings.HasSuffix(shown, "[y/N] ") {
			t.Fatalf("decline %q: %d %v %s", answer, code, v, shown)
		}
		if _, err := os.Lstat(plist); !os.IsNotExist(err) || len(*calls) != 0 {
			t.Fatal("a declined install wrote or loaded something", err, *calls)
		}
	}

	code, v, shown := launchdCLI(t, "y\n", "install-launchd", "--config", config, "--label", "dev.example.mandalore-test")
	if code != 0 || v["result"].(map[string]any)["running"] != true {
		t.Fatalf("install: %d %v", code, v)
	}
	written, err := os.ReadFile(plist)
	if err != nil || !strings.Contains(shown, string(written)) {
		t.Fatal("installed plist differs from the one shown", err)
	}
	// launchd waits 60 seconds for a clean stop, not its default 5 (#451).
	if !strings.Contains(string(written), "<key>ExitTimeOut</key>\n\t<integer>60</integer>") {
		t.Fatalf("the plist sets no 60-second ExitTimeOut:\n%s", written)
	}
	if info, _ := os.Stat(plist); info.Mode().Perm() != 0644 {
		t.Fatal("plist mode", info.Mode())
	}
	if !slices.EqualFunc(*calls, [][]string{{"bootstrap", target, plist}, {"print", target + "/dev.example.mandalore-test"}}, slices.Equal) {
		t.Fatal("launchctl calls", *calls)
	}
	// The plist is well-formed XML and runs this executable against the
	// absolute config path, escaped.
	if err := xml.Unmarshal(written, new(struct{})); err != nil {
		t.Fatal("plist is not XML", err)
	}
	executable, _ := os.Executable()
	for _, want := range []string{"<string>dev.example.mandalore-test</string>", "<string>" + executable + "</string>", "<string>serve</string>",
		"a&amp;b", filepath.Join(home, "Library", "Logs", "mandalore", "dev.example.mandalore-test.log")} {
		if !strings.Contains(string(written), want) {
			t.Fatalf("plist lacks %q:\n%s", want, written)
		}
	}

	if code, v, _ := launchdCLI(t, "y\n", "install-launchd", "--config", config, "--label", "dev.example.mandalore-test"); code == 0 || v["error"].(map[string]any)["code"] != "launchd.exists" {
		t.Fatal("second install was not refused", v)
	}

	if code, v, _ := launchdCLI(t, "\n", "uninstall-launchd", "--label", "dev.example.mandalore-test"); code == 0 || v["error"].(map[string]any)["code"] != "launchd.declined" {
		t.Fatal("uninstall did not default to No", v)
	}
	if code, v, _ := launchdCLI(t, "yes\n", "uninstall-launchd", "--label", "dev.example.mandalore-test"); code != 0 || v["result"].(map[string]any)["removed"] != true {
		t.Fatal("uninstall", code, v)
	}
	if _, err := os.Lstat(plist); !os.IsNotExist(err) || !slices.Equal((*calls)[len(*calls)-1], []string{"bootout", target + "/dev.example.mandalore-test"}) {
		t.Fatal("uninstall left the plist or skipped bootout", err, *calls)
	}
	if code, v, _ := launchdCLI(t, "y\n", "uninstall-launchd", "--label", "dev.example.mandalore-test"); code == 0 || v["error"].(map[string]any)["code"] != "launchd.not_installed" {
		t.Fatal("uninstall of a missing agent", v)
	}
}

func TestLaunchdFailuresLeaveNoHalfInstall(t *testing.T) {
	home, _ := stubLaunchd(t, "bootstrap")
	config := launchdConfig(t)
	if code, v, _ := launchdCLI(t, "y\n", "install-launchd", "--config", config); code == 0 || v["error"].(map[string]any)["code"] != "launchd.failed" {
		t.Fatal("failed bootstrap reported success", v)
	}
	plist := filepath.Join(home, "Library", "LaunchAgents", defaultLaunchdLabel+".plist")
	if _, err := os.Lstat(plist); !os.IsNotExist(err) {
		t.Fatal("a plist that did not load was kept", err)
	}

	// bootout fails and print still finds the agent: keep the plist.
	_, calls := stubLaunchd(t, "bootout")
	plist = filepath.Join(os.Getenv("HOME"), "Library", "LaunchAgents", defaultLaunchdLabel+".plist")
	if err := os.MkdirAll(filepath.Dir(plist), 0755); err != nil || os.WriteFile(plist, []byte("<plist/>"), 0644) != nil {
		t.Fatal(err)
	}
	if code, v, _ := launchdCLI(t, "y\n", "uninstall-launchd"); code == 0 || v["error"].(map[string]any)["code"] != "launchd.failed" {
		t.Fatal("uninstall of a still-loaded agent reported success", v)
	}
	if _, err := os.Lstat(plist); err != nil || len(*calls) != 2 || (*calls)[1][0] != "print" {
		t.Fatal("still-loaded agent's plist removed", err, *calls)
	}

	// bootout fails because the agent is not loaded: remove the plist.
	_, _ = stubLaunchd(t, "bootout", "print")
	plist = filepath.Join(os.Getenv("HOME"), "Library", "LaunchAgents", defaultLaunchdLabel+".plist")
	if err := os.MkdirAll(filepath.Dir(plist), 0755); err != nil || os.WriteFile(plist, []byte("<plist/>"), 0644) != nil {
		t.Fatal(err)
	}
	if code, v, _ := launchdCLI(t, "y\n", "uninstall-launchd"); code != 0 {
		t.Fatal("uninstall of an unloaded agent", v)
	}
}

// A serve that exits on startup is loaded but not running: install says so,
// and keeps the plist so the log and uninstall-launchd still apply.
func TestLaunchdInstallReportsAServeThatIsNotRunning(t *testing.T) {
	for name, state := range map[string]string{
		"spawn scheduled":   "gui/501/dev.example = {\n\tstate = spawn scheduled\n\truns = 2\n\tlast exit code = 1\n}\n",
		"restarted":         "gui/501/dev.example = {\n\tstate = running\n\truns = 3\n}\n",
		"only nested state": "gui/501/dev.example = {\n\tstate = not running\n\truns = 1\n\tendpoints = {\n\t\tstate = running\n\t}\n}\n",
		"print fails":       "",
	} {
		t.Run(name, func(t *testing.T) {
			home, _ := stubLaunchd(t)
			stub := launchctl
			launchctl = func(ctx context.Context, args ...string) (string, error) {
				if args[0] == "print" {
					if state == "" {
						return "", errors.New("launchctl print: exit status 113")
					}
					return state, nil
				}
				return stub(ctx, args...)
			}
			code, v, _ := launchdCLI(t, "y\n", "install-launchd", "--config", launchdConfig(t))
			failure, _ := v["error"].(map[string]any)
			if code == 0 || failure["code"] != "launchd.not_running" || failure["write_may_have_occurred"] != true {
				t.Fatalf("not-running serve reported as installed: %d %v", code, v)
			}
			if _, err := os.Lstat(filepath.Join(home, "Library", "LaunchAgents", defaultLaunchdLabel+".plist")); err != nil {
				t.Fatal("loaded agent's plist removed", err)
			}
		})
	}
}

func TestLaunchdRefusesBadInputBeforeAsking(t *testing.T) {
	_, calls := stubLaunchd(t)
	config := launchdConfig(t)
	for _, args := range [][]string{
		{"install-launchd"},
		{"install-launchd", "--config", config, "--label", "../escape"},
		{"install-launchd", "--config", config, "--label", ""},
		{"install-launchd", "--config", config, "extra"},
		{"install-launchd", "--config", "/fixture/private/missing-config"},
		{"uninstall-launchd", "--config", config},
		{"uninstall-launchd", "--label", "a/b"},
	} {
		code, v, shown := launchdCLI(t, "y\n", args...)
		if code == 0 || v["error"].(map[string]any)["code"] != "input.invalid" || shown != "" || strings.Contains(fmt.Sprint(v), "/fixture/private/") {
			t.Fatalf("%v: %d %v %q", args, code, v, shown)
		}
	}
	launchdSupported = false
	if code, v, _ := launchdCLI(t, "y\n", "install-launchd", "--config", config); code == 0 || v["error"].(map[string]any)["code"] != "launchd.unsupported" {
		t.Fatal("install off macOS", v)
	}
	if len(*calls) != 0 {
		t.Fatal("launchctl ran", *calls)
	}
}

// launchdBackupConfig is launchdConfig with a backup section.
func launchdBackupConfig(t *testing.T) string {
	t.Helper()
	s := testfixture.NewServerSignet(t, "launchd")
	dir := t.TempDir()
	raw, _ := json.Marshal(map[string]any{"listen": "127.0.0.1:8730", "public_url": "http://127.0.0.1:8730", "state_dir": filepath.Join(dir, "state"), "owner": map[string]any{"name": "Example"},
		"auth": "loopback-trust", "local_scope": "read", "signets": []any{map[string]any{"slug": "primary", "database": s.Database, "signet_id": s.SignetID}},
		"backup": map[string]any{"spool_dir": filepath.Join(dir, "spool"), "recipients": []string{"age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p"},
			"verification_keys": []string{"11qYAYKxCrfVS/7TyWQHOg7hcvPapiMlrwIaaPcHURo="}, "identity_env": "EXAMPLE_BACKUP_IDENTITY", "signing_key_env": "EXAMPLE_BACKUP_SIGNING",
			"destinations": []map[string]string{{"name": "local", "kind": "directory", "path": filepath.Join(dir, "dest")}}}})
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

// A backed-up server's agent gets its secrets through the operator's
// wrapper: the plist runs the wrapper with serve as its arguments, and
// holds no secret. Without a wrapper, or with an unsafe one, install
// refuses before asking.
func TestLaunchdBackupSecretsComeThroughAWrapper(t *testing.T) {
	home, calls := stubLaunchd(t)
	config := launchdBackupConfig(t)
	t.Setenv("EXAMPLE_BACKUP_SIGNING", "never-in-the-plist")
	dir := t.TempDir()
	wrapper := filepath.Join(dir, "with-secrets")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nexec \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	loose := filepath.Join(dir, "loose")
	if err := os.WriteFile(loose, []byte("#!/bin/sh\nexec \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(loose, 0777); err != nil {
		t.Fatal(err)
	}
	unsafe := func(name string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexec \"$@\"\n"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	groupWritable, notExecutable := unsafe("group-writable", 0770), unsafe("not-executable", 0600)
	link := filepath.Join(dir, "link")
	if err := os.Symlink(wrapper, link); err != nil {
		t.Fatal(err)
	}
	open := filepath.Join(t.TempDir(), "open")
	if err := os.Mkdir(open, 0700); err != nil {
		t.Fatal(err)
	}
	inOpen := filepath.Join(open, "with-secrets")
	if err := os.WriteFile(inOpen, []byte("#!/bin/sh\nexec \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0777); err != nil { // anyone may swap the file
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"install-launchd", "--config", config},
		{"install-launchd", "--config", config, "--secrets-wrapper", "relative/wrapper"},
		{"install-launchd", "--config", config, "--secrets-wrapper", filepath.Join(dir, "missing")},
		{"install-launchd", "--config", config, "--secrets-wrapper", loose},
		{"install-launchd", "--config", config, "--secrets-wrapper", groupWritable},
		{"install-launchd", "--config", config, "--secrets-wrapper", notExecutable},
		{"install-launchd", "--config", config, "--secrets-wrapper", link},
		{"install-launchd", "--config", config, "--secrets-wrapper", inOpen},
		{"uninstall-launchd", "--secrets-wrapper", wrapper},
	} {
		if code, v, shown := launchdCLI(t, "y\n", args...); code == 0 || v["error"].(map[string]any)["code"] != "input.invalid" || shown != "" {
			t.Fatalf("%v: %d %v %q", args, code, v, shown)
		}
	}
	if len(*calls) != 0 {
		t.Fatal("launchctl ran", *calls)
	}
	code, v, _ := launchdCLI(t, "y\n", "install-launchd", "--config", config, "--label", "dev.example.mandalore-backup", "--secrets-wrapper", wrapper)
	if code != 0 {
		t.Fatalf("install: %d %v", code, v)
	}
	written, err := os.ReadFile(filepath.Join(home, "Library", "LaunchAgents", "dev.example.mandalore-backup.plist"))
	if err != nil {
		t.Fatal(err)
	}
	executable, _ := os.Executable()
	// The plist names the wrapper with its folders resolved.
	resolved, err := filepath.EvalSymlinks(wrapper)
	if err != nil {
		t.Fatal(err)
	}
	program := "\t\t<string>" + resolved + "</string>\n\t\t<string>" + executable + "</string>\n\t\t<string>serve</string>"
	if !strings.Contains(string(written), program) || strings.Contains(string(written), "never-in-the-plist") || strings.Contains(string(written), "EnvironmentVariables") {
		t.Fatalf("plist:\n%s", written)
	}
}

// The wrapper and its folders may carry no ACL entry that allows anyone a
// write; deny entries, like a home folder's "group:everyone deny delete",
// pass. Real ACLs, on macOS.
func TestLaunchdWrapperRefusesWriteACLs(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("ACLs are checked on macOS, where launchd runs")
	}
	stubLaunchd(t)
	// An inherited entry (chmod +ai) lists as "N: who inherited allow …".
	wrapper := func(t *testing.T, acl string, onFolder, inherited bool) string {
		dir := filepath.Join(t.TempDir(), "wrap")
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, "with-secrets")
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexec \"$@\"\n"), 0700); err != nil {
			t.Fatal(err)
		}
		if acl != "" {
			target := p
			if onFolder {
				target = dir
			}
			flag := "+a"
			if inherited {
				flag = "+ai"
			}
			if out, err := exec.Command("/bin/chmod", flag, acl, target).CombinedOutput(); err != nil {
				t.Fatalf("chmod +a: %v %s", err, out)
			}
			// The test's folder is removed after; a deny-delete entry
			// would stop that, so the ACL goes first.
			t.Cleanup(func() { exec.Command("/bin/chmod", "-N", target).Run() })
		}
		return p
	}
	for name, c := range map[string]struct {
		acl                 string
		onFolder, inherited bool
		ok                  bool
	}{
		"no ACL":                           {"", false, false, true},
		"deny delete on the wrapper":       {"group:everyone deny delete", false, false, true},
		"deny delete on its folder":        {"group:everyone deny delete", true, false, true},
		"allow write on the wrapper":       {"everyone allow write,append", false, false, false},
		"allow add_file on its folder":     {"everyone allow add_file", true, false, false},
		"allow delete_child on its folder": {"group:staff allow delete_child", true, false, false},
		"allow read only on the wrapper":   {"everyone allow read", false, false, true},
		"inherited deny delete":            {"group:everyone deny delete", true, true, true},
		"inherited allow write":            {"everyone allow write", false, true, false},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := checkWrapper(wrapper(t, c.acl, c.onFolder, c.inherited))
			if (err == nil) != c.ok {
				t.Fatalf("checkWrapper: %v, want ok %v", err, c.ok)
			}
		})
	}
}

// An ACL listing the check can't read is refused, not passed.
func TestLaunchdWrapperRefusesUnreadableACLs(t *testing.T) {
	stubLaunchd(t)
	if runtime.GOOS != "darwin" {
		t.Skip("ACLs are checked on macOS, where launchd runs")
	}
	saved := listACL
	t.Cleanup(func() { listACL = saved })
	listACL = func(string) (string, error) {
		return "drwx------+ 2 owner staff 64 Dec 1 12:00 x\n 0: something unexpected\n", nil
	}
	if err := aclRefusesWrites("/synthetic"); err == nil {
		t.Fatal("an unreadable ACL entry passed")
	}
	listACL = func(string) (string, error) { return "", errors.New("ls failed") }
	if err := aclRefusesWrites("/synthetic"); err == nil {
		t.Fatal("an unlistable ACL passed")
	}
}
