package foundlings

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/memory"
)

func fixtureGit(t *testing.T, root string, args ...string) string {
	t.Helper()
	// Fixture creation must finish its writes before a source snapshot. In newer
	// Git versions commit can detach maintenance with a transient objects lock.
	cmd := exec.Command("git", append([]string{"-C", root, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "-c", "maintenance.auto=false"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("fixture Git %v: %s: %v", args, out, err)
	}
	return strings.TrimSpace(string(out))
}

func gitFixture(t *testing.T, format string) (memory.FoundlingSource, string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, root, "init", "--object-format="+format)
	fixtureGit(t, root, "remote", "add", "origin", "https://example.invalid/history.git")
	writeFixture(t, root, "notes/choice.md", "Historical choice: Copper Finch.\n")
	writeFixture(t, root, "image.png", "\x00binary")
	writeFixture(t, root, "session.jsonl", "excluded transcript")
	fixtureGit(t, root, "add", ".")
	fixtureGit(t, root, "commit", "-m", "Synthetic historical source")
	writeFixture(t, root, "untracked.md", "Not part of the selected commit")
	return memory.FoundlingSource{Kind: "git", Locator: "https://example.invalid/history.git"}, root
}

func TestGitFixtureDoesNotLaunchBackgroundMaintenance(t *testing.T) {
	trace := filepath.Join(t.TempDir(), "fixture-git.trace")
	t.Setenv("GIT_TRACE", trace)
	gitFixture(t, "sha1")
	data, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "maintenance run") || strings.Contains(string(data), "gc --auto") {
		t.Fatal("fixture creation launched automatic maintenance; source snapshots can race its cleanup")
	}
}

func TestGitObservationVerifiesTrackedTextWithoutSourceWrites(t *testing.T) {
	for _, format := range []string{"sha1", "sha256"} {
		t.Run(format, func(t *testing.T) {
			source, root := gitFixture(t, format)
			before := fileTree(t, root)
			s, err := observe(context.Background(), source, root)
			if err != nil {
				t.Fatal(err)
			}
			if s.View.Pin.Algorithm != "git-"+format || s.View.Pin.Value != fixtureGit(t, root, "rev-parse", "HEAD") || s.View.Files != 1 || len(s.Documents) != 1 {
				t.Fatal(s.View)
			}
			after := fileTree(t, root)
			if !reflect.DeepEqual(before, after) {
				for name, content := range before {
					if next, exists := after[name]; !exists || next != content {
						t.Logf("changed or removed fixture path: %s", name)
					}
				}
				for name := range after {
					if _, exists := before[name]; !exists {
						t.Logf("added fixture path: %s", name)
					}
				}
				t.Fatal("read changed source or Git metadata")
			}
			writeFixture(t, root, "notes/choice.md", "Edited but not committed")
			if _, err := observe(context.Background(), source, root); err == nil {
				t.Fatal("dirty tracked text accepted")
			}
		})
	}
}

func TestGitObservationRefusesWrongIdentityMissingObjectsAndRedirectedFiles(t *testing.T) {
	for _, kind := range []string{"identity", "missing tree", "missing blob", "symlink", "gitfile", "multiple origins"} {
		t.Run(kind, func(t *testing.T) {
			source, root := gitFixture(t, "sha1")
			switch kind {
			case "identity":
				source.Locator = "https://example.invalid/other.git"
			case "multiple origins":
				fixtureGit(t, root, "config", "--add", "remote.origin.url", source.Locator)
			case "missing tree":
				object := fixtureGit(t, root, "rev-parse", "HEAD^{tree}")
				if err := os.Remove(filepath.Join(root, ".git", "objects", object[:2], object[2:])); err != nil {
					t.Fatal(err)
				}
			case "missing blob":
				object := fixtureGit(t, root, "rev-parse", "HEAD:notes/choice.md")
				if err := os.Remove(filepath.Join(root, ".git", "objects", object[:2], object[2:])); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				if err := os.Remove(filepath.Join(root, "notes", "choice.md")); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(root, "untracked.md"), filepath.Join(root, "notes", "choice.md")); err != nil {
					t.Fatal(err)
				}
			case "gitfile":
				if err := os.Rename(filepath.Join(root, ".git"), filepath.Join(root, "metadata")); err != nil {
					t.Fatal(err)
				}
				writeFixture(t, root, ".git", "gitdir: metadata\n")
			}
			if _, err := observe(context.Background(), source, root); err == nil {
				t.Fatal("invalid source accepted")
			}
		})
	}
}

func TestGitProcessCancellationOutputLimitsAndSanitizedErrors(t *testing.T) {
	bin := t.TempDir()
	program := filepath.Join(bin, "git")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	// The fake Git leaves a child in its process group and records the
	// child's PID. Cancellation must kill the whole group, not just the leader
	// (#319 review). The test cancels once the PID is recorded, so a busy
	// machine can't cancel before the child exists.
	pidFile := filepath.Join(bin, "child.pid")
	script := "#!/bin/sh\nsleep 30 &\necho $! > '" + pidFile + ".tmp'\nmv '" + pidFile + ".tmp' '" + pidFile + "'\nwait\n"
	if err := os.WriteFile(program, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := sourceGit(ctx, bin, "", "version")
		done <- err
	}()
	child := 0
	for tripwire := time.Now().Add(5 * time.Second); child == 0; time.Sleep(10 * time.Millisecond) {
		if data, err := os.ReadFile(pidFile); err == nil {
			if child, err = strconv.Atoi(strings.TrimSpace(string(data))); err != nil {
				t.Fatal(err)
			}
		} else if time.Now().After(tripwire) {
			t.Fatal("fake Git never recorded its child", err)
		}
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		_ = syscall.Kill(child, syscall.SIGKILL)
		t.Fatal("Git call outlived cancellation")
	}
	for tripwire := time.Now().Add(5 * time.Second); syscall.Kill(child, 0) == nil; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(tripwire) {
			_ = syscall.Kill(child, syscall.SIGKILL)
			t.Fatal("process group child outlived cancellation")
		}
	}
	// The output cases write a fixed amount past the cap and exit 0, so only
	// the cap can fail them and no deadline races the machine's speed (#319).
	over := fmt.Sprintf("yes PRIVATE-CANARY-OUTPUT-BOUND | head -c %d", maxGitOutput+1)
	for _, script := range []string{
		"#!/bin/sh\n" + over + "\n",
		"#!/bin/sh\n" + over + " >&2\n",
		"#!/bin/sh\nprintf 'PRIVATE-CANARY-FAILURE' >&2\nexit 1\n",
	} {
		if err := os.WriteFile(program, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		out, err := sourceGit(context.Background(), bin, "", "version")
		if err == nil || out != "" || strings.Contains(err.Error(), "PRIVATE-CANARY") || errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("unbounded/reflected subprocess output", err)
		}
	}
}

func TestGitObservationDoesNotExecuteSourceConfiguration(t *testing.T) {
	source, root := gitFixture(t, "sha1")
	canary := filepath.Join(t.TempDir(), "executed")
	program := filepath.Join(root, "canary.sh")
	writeFixture(t, root, "canary.sh", "#!/bin/sh\ntouch '"+canary+"'\nexit 99\n")
	if err := os.Chmod(program, 0700); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"core.fsmonitor", "filter.canary.clean", "filter.canary.smudge", "core.sshCommand", "core.askPass"} {
		fixtureGit(t, root, "config", key, program)
	}
	fixtureGit(t, root, "config", "core.hooksPath", filepath.Dir(program))
	writeFixture(t, root, ".gitattributes", "*.md filter=canary\n")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "core.fsmonitor")
	t.Setenv("GIT_CONFIG_VALUE_0", program)
	t.Setenv("GIT_DIR", filepath.Join(root, "not-the-repository"))
	before := fileTree(t, root)
	if _, err := observe(context.Background(), source, root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(canary); !os.IsNotExist(err) {
		t.Fatal("source program executed", err)
	}
	if !reflect.DeepEqual(before, fileTree(t, root)) {
		t.Fatal("read changed source")
	}
}
