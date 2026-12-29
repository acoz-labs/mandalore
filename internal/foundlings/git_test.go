package foundlings

import (
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io/fs"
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

// testGit runs Git in root for a test, with settings before the arguments.
// Automatic maintenance and gc are off in every command: a commit can start
// them in the background, and packing removes the loose object folders while
// a test copies the repository or takes a snapshot of it (#480).
func testGit(t *testing.T, root string, env, settings []string, args ...string) string {
	t.Helper()
	full := append([]string{"-C", root, "-c", "maintenance.auto=false", "-c", "gc.auto=0"}, settings...)
	cmd := exec.Command("git", append(full, args...)...)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("fixture Git %v: %s: %v", args, out, err)
	}
	return string(out)
}

func fixtureGit(t *testing.T, root string, args ...string) string {
	t.Helper()
	return strings.TrimSpace(testGit(t, root, []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"},
		[]string{"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...))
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
	for name, build := range map[string]func(*testing.T){
		"observed source": func(t *testing.T) { gitFixture(t, "sha1") },
		"canon source":    func(t *testing.T) { canonFixture(t) },
	} {
		t.Run(name, func(t *testing.T) {
			trace := filepath.Join(t.TempDir(), "fixture-git.trace")
			t.Setenv("GIT_TRACE", trace)
			build(t)
			data, err := os.ReadFile(trace)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(data), "commit") {
				t.Fatal("the trace shows no commit, so it can't show what one launched")
			}
			if strings.Contains(string(data), "maintenance run") || strings.Contains(string(data), "gc --auto") {
				t.Fatal("fixture creation launched automatic maintenance; source snapshots can race its cleanup")
			}
		})
	}
}

// commitDuringCopy commits to a repository between a copy's listing of
// .git/objects and its reads of the folders listed.
type commitDuringCopy struct {
	fs.FS
	commit func()
}

func (c commitDuringCopy) ReadDir(name string) ([]fs.DirEntry, error) {
	entries, err := fs.ReadDir(c.FS, name)
	if name == ".git/objects" {
		c.commit()
	}
	return entries, err
}

// A commit through either helper packs nothing, even in a repository whose
// own settings make automatic maintenance due at every commit and run it
// before the commit returns: the loose object folders a copy has listed are
// still there when it opens them. A plain commit there packs them, and the
// copy fails as TestCanonBulkBudgetExceededReportsPhase's once did (#480).
func TestFixtureCommitsPackNothingDuringACopy(t *testing.T) {
	plainGit := func(t *testing.T, root string, args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s: %v", args, out, err)
		}
		return string(out)
	}
	for _, c := range []struct {
		name  string
		git   func(t *testing.T, root string, args ...string) string
		packs bool
	}{{"fixtureGit", fixtureGit, false}, {"gitTest", gitTest, false}, {"plain Git", plainGit, true}} {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			fixtureGit(t, root, "init")
			for _, setting := range [][2]string{
				{"user.name", "Synthetic"}, {"user.email", "synthetic@example.invalid"}, {"commit.gpgsign", "false"},
				{"maintenance.auto", "true"}, {"maintenance.autoDetach", "false"}, {"gc.autoDetach", "false"},
				{"gc.auto", "1"}, {"maintenance.geometric-repack.auto", "1"},
			} {
				fixtureGit(t, root, "config", setting[0], setting[1])
			}
			// Git estimates the loose objects from .git/objects/17 alone, and
			// at these thresholds two objects there make maintenance due.
			for i, found := 0, 0; found < 2; i++ {
				content := fmt.Sprintf("Synthetic file %d", i)
				if sum := sha1.Sum([]byte(fmt.Sprintf("blob %d\x00%s", len(content), content))); sum[0] == 0x17 {
					writeFixture(t, root, fmt.Sprintf("file-%d.md", i), content)
					found++
				}
			}
			fixtureGit(t, root, "add", ".")
			fixtureGit(t, root, "commit", "-m", "Loose objects")
			err := os.CopyFS(filepath.Join(t.TempDir(), "copy"), commitDuringCopy{os.DirFS(root), func() {
				c.git(t, root, "commit", "--allow-empty", "-m", "During the copy")
			}})
			if c.packs != errors.Is(err, fs.ErrNotExist) || !c.packs && err != nil {
				t.Fatalf("the copy: %v; want a missing folder: %v", err, c.packs)
			}
		})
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
