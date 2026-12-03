package adoption

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"
)

// The Git runner: the only way adoption runs Git (08-adopting-foundlings.md,
// Untrusted content). Every call carries the same hardening, so a source's
// hooks, filters, attributes, fsmonitor, includes, replace objects, lazy
// fetches and submodules never run, and no global or system Git
// configuration loads. Only five subcommands exist here, none of which
// checks out content: init and fetch in a repository the server creates,
// and rev-parse, ls-tree and cat-file to read objects by hash.

// gitSubcommands are the only subcommands the runner runs.
var gitSubcommands = []string{"init", "fetch", "rev-parse", "ls-tree", "cat-file"}

// gitFlags are the configuration every call sets on its command line,
// above any repository configuration.
var gitFlags = []string{
	"-c", "core.hooksPath=/dev/null",
	"-c", "core.fsmonitor=false",
	"-c", "core.attributesFile=/dev/null",
	"-c", "core.askPass=",
	"-c", "core.sshCommand=ssh -oBatchMode=yes",
	"-c", "credential.interactive=false",
	"-c", "credential.helper=",
	"-c", "protocol.allow=never",
	"-c", "protocol.https.allow=always",
	"-c", "protocol.ssh.allow=always",
	"-c", "protocol.ext.allow=never",
	"-c", "fetch.recurseSubmodules=false",
	"-c", "submodule.recurse=false",
	"-c", "http.followRedirects=false",
}

// gitEnvFixed are the environment entries every call sets; inherited GIT_*
// variables and SSH_ASKPASS are removed first.
var gitEnvFixed = []string{
	"GIT_CONFIG_NOSYSTEM=1",
	"GIT_CONFIG_SYSTEM=/dev/null",
	"GIT_CONFIG_GLOBAL=/dev/null",
	"GIT_ATTR_NOSYSTEM=1",
	"GIT_TERMINAL_PROMPT=0",
	"GIT_OPTIONAL_LOCKS=0",
	"GIT_NO_LAZY_FETCH=1",
	"GIT_NO_REPLACE_OBJECTS=1",
}

// Test seams: testAllowFile admits file:// remotes (2.x's test transport
// did the same), testTransport rewrites a locator to a local test remote,
// and gitRecorder sees every call's arguments and environment.
var (
	testAllowFile bool
	testTransport func(locator string) string
	gitRecorder   func(args, env []string)
	// testFlags add configuration for one test (a test server's CA).
	testFlags []string
)

// maxGitOutput bounds one call's output: ls-tree of the largest tree, or
// one cat-file batch. A variable only so a test can lower it.
var maxGitOutput = 64 << 20

const maxGitStderr = 64 << 10

// gitCall is one repository's runner: dir is where Git runs, gitDir the
// repository, and header an Authorization header for an HTTPS fetch (never
// in arguments or logs).
type gitCall struct {
	gitDir string
	header string
}

// basicHeader is the HTTPS credential header Git hosts accept for an
// access token: Basic with a token user.
func basicHeader(local Local) (string, error) {
	if local.HTTPSTokenEnv == "" {
		return "", nil
	}
	token := os.Getenv(local.HTTPSTokenEnv)
	if token == "" {
		return "", fmt.Errorf("%w: the source's token variable is unset", ErrUnavailable)
	}
	user := local.HTTPSTokenUser
	if user == "" {
		user = "x-access-token"
	}
	return "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+token)), nil
}

func gitEnvironment(header string) []string {
	var env []string
	for _, e := range os.Environ() {
		key, _, _ := strings.Cut(e, "=")
		if !strings.HasPrefix(key, "GIT_") && key != "SSH_ASKPASS" {
			env = append(env, e)
		}
	}
	env = append(env, gitEnvFixed...)
	protocols := "https:ssh"
	if testAllowFile {
		protocols += ":file"
	}
	env = append(env, "GIT_ALLOW_PROTOCOL="+protocols)
	if header != "" {
		env = append(env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0="+header)
	}
	return env
}

type capped struct {
	buf      bytes.Buffer
	limit    int
	overflow bool
	cancel   context.CancelFunc
}

func (c *capped) Write(p []byte) (int, error) {
	if len(p) > c.limit-c.buf.Len() {
		c.overflow = true
		c.cancel()
		return 0, errors.New("git output over its bound")
	}
	return c.buf.Write(p)
}

// run runs one Git subcommand under ctx (the pull's deadline), in its own
// process group, killed whole when ctx ends, with stdout and stderr capped.
// The stderr text is returned for the log only.
func (g gitCall) run(ctx context.Context, input string, sub string, args ...string) (string, string, error) {
	if !slices.Contains(gitSubcommands, sub) {
		return "", "", fmt.Errorf("git %s isn't a subcommand adoption runs", sub)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	full := append([]string{"--git-dir=" + g.gitDir}, gitFlags...)
	if testAllowFile {
		full = append(full, "-c", "protocol.file.allow=always")
	} else {
		full = append(full, "-c", "protocol.file.allow=never")
	}
	full = append(full, testFlags...)
	full = append(append(full, sub), args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Dir = os.TempDir() // never a source's directory
	header := ""
	if sub == "fetch" {
		header = g.header
	}
	cmd.Env = gitEnvironment(header)
	if gitRecorder != nil {
		gitRecorder(slices.Clone(full), slices.Clone(cmd.Env))
	}
	cmd.Stdin = strings.NewReader(input)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return nil
	}
	cmd.WaitDelay = time.Second
	out := &capped{limit: maxGitOutput, cancel: cancel}
	errOut := &capped{limit: maxGitStderr, cancel: cancel}
	cmd.Stdout, cmd.Stderr = out, errOut
	err := cmd.Run()
	switch {
	case out.overflow || errOut.overflow:
		return "", errOut.buf.String(), &LimitError{"Git output"}
	case ctx.Err() != nil:
		return "", errOut.buf.String(), ctx.Err()
	case err != nil:
		return "", errOut.buf.String(), fmt.Errorf("git %s failed", sub)
	}
	return out.buf.String(), errOut.buf.String(), nil
}
