// Command product-page builds Mandalore's product page, publishes it to
// Cloudflare and checks what is live. docs/product-page-closeout.md has the
// procedure. Run it as bin/product-page.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

const usage = `Usage: bin/product-page COMMAND [options]

  build --output DIR
      Write the page to a new folder. No network, no credential.
  verify [--receipt FILE]
      Check that ` + address + ` is this checkout's build
      and shows every published release. No credential.

These change Cloudflare. They need CLOUDFLARE_API_TOKEN and
CLOUDFLARE_ACCOUNT_ID in the environment, and write a receipt to a new file:

  preview --worker ` + previewWorker + ` --receipt FILE
  publish --worker ` + productionWorker + ` --commit SHA --receipt FILE
          [--attach-domain ` + domain + `]
  rollback --worker NAME --version ID --receipt FILE
  detach-domain --worker ` + productionWorker + ` --domain ` + domain + ` --receipt FILE

Exit status: 0 done; 1 refused or failed; 2 wrong usage; 3 rolled back, and a
published release is unfinished again.
`

const (
	roundEvery   = 10 * time.Second
	goodRounds   = 10 // They span 90 s, longer than old answers were seen after a deployment.
	waitForLive  = 5 * time.Minute
	waitForFirst = 30 * time.Minute // While the address has no certificate yet.
)

var (
	errUsage      = errors.New("usage")
	errUnfinished = errors.New("a published release is unfinished")
	errBehind     = errors.New("the page's releases aren't GitHub's published ones, so a release isn't finished")
	fullSHA       = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// program holds what a test replaces: the addresses, the clock and the
// environment.
type program struct {
	root          string
	out           io.Writer
	getenv        func(string) string
	cloudflareAPI string
	githubAPI     string
	production    target
	previewAt     func(context.Context, *cloudflare) (string, error)
	mainTip       func(context.Context) (string, error)
	sleep         func(context.Context, time.Duration) error
	now           func() time.Time
	waitLive      time.Duration
	waitFirst     time.Duration
}

// receipt records one run. It never holds the credential, the account or an
// upload token.
type receipt struct {
	Command         string            `json:"command"`
	State           string            `json:"state"`
	Error           string            `json:"error,omitempty"`
	StartedAt       string            `json:"started_at"`
	FinishedAt      string            `json:"finished_at,omitempty"`
	Commit          string            `json:"commit,omitempty"`
	Worker          string            `json:"worker,omitempty"`
	Domain          string            `json:"domain,omitempty"`
	Shows           string            `json:"shows,omitempty"`
	LatestPublished string            `json:"latest_published,omitempty"`
	PreviousVersion string            `json:"previous_version,omitempty"`
	Version         string            `json:"version,omitempty"`
	Deployed        string            `json:"deployed"` // no, yes or unknown
	Warnings        []string          `json:"warnings,omitempty"`
	Unfinished      []string          `json:"unfinished,omitempty"`
	AnalyticsScript string            `json:"analytics_script,omitempty"`
	Files           map[string]string `json:"files_sha256,omitempty"`

	path string
}

func (r *receipt) save() error {
	if r.path == "" {
		return nil
	}
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(r.path, append(b, '\n'), 0o600)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	p := &program{
		root: os.Getenv("PRODUCT_PAGE_ROOT"), out: os.Stdout, getenv: os.Getenv,
		cloudflareAPI: cloudflareAPI, githubAPI: githubAPI,
		production: target{https: address, http: "http://" + domain},
		previewAt:  func(ctx context.Context, c *cloudflare) (string, error) { return c.previewAddress(ctx) },
		mainTip:    mainTip,
		waitLive:   waitForLive, waitFirst: waitForFirst, now: time.Now,
		sleep: func(ctx context.Context, d time.Duration) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(d):
				return nil
			}
		},
	}
	err := p.run(ctx, os.Args[1:])
	switch {
	case err == nil:
	case errors.Is(err, errUsage):
		fmt.Fprintf(os.Stderr, "product-page: %v\n\n%s", err, usage)
		os.Exit(2)
	case errors.Is(err, errUnfinished):
		fmt.Fprintf(os.Stderr, "product-page: %v\n", err)
		os.Exit(3)
	default:
		fmt.Fprintf(os.Stderr, "product-page: %v\n", err)
		os.Exit(1)
	}
}

func (p *program) say(format string, args ...any) { fmt.Fprintf(p.out, format+"\n", args...) }

type options struct {
	output, receipt, worker, commit, attach, domain, version string
}

func (p *program) run(ctx context.Context, args []string) (err error) {
	if len(args) == 0 {
		return fmt.Errorf("%w: name a command", errUsage)
	}
	var o options
	command, flags := args[0], flag.NewFlagSet(args[0], flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&o.receipt, "receipt", "", "")
	var act func(context.Context, options, *receipt) error
	changes := true
	switch command {
	case "build":
		flags.StringVar(&o.output, "output", "", "")
		act, changes = p.build, false
	case "verify":
		act, changes = p.verify, false
	case "preview":
		flags.StringVar(&o.worker, "worker", "", "")
		act = p.preview
	case "publish":
		flags.StringVar(&o.worker, "worker", "", "")
		flags.StringVar(&o.commit, "commit", "", "")
		flags.StringVar(&o.attach, "attach-domain", "", "")
		act = p.publish
	case "rollback":
		flags.StringVar(&o.worker, "worker", "", "")
		flags.StringVar(&o.version, "version", "", "")
		act = p.rollback
	case "detach-domain":
		flags.StringVar(&o.worker, "worker", "", "")
		flags.StringVar(&o.domain, "domain", "", "")
		act = p.detachDomain
	default:
		return fmt.Errorf("%w: unknown command %q", errUsage, command)
	}
	if err := flags.Parse(args[1:]); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("%w: unexpected %q", errUsage, flags.Arg(0))
	}
	// The target comes first: nothing else is read or sent for a wrong one.
	switch command {
	case "preview":
		err = checkWorker(o.worker, previewWorker)
	case "publish", "detach-domain":
		err = checkWorker(o.worker, productionWorker)
	case "rollback":
		err = checkWorker(o.worker, productionWorker, previewWorker)
	}
	if err == nil && command == "detach-domain" {
		err = checkDomain(o.domain)
	}
	if err == nil && o.attach != "" {
		err = checkDomain(o.attach)
	}
	if err != nil {
		return err
	}
	if p.root == "" {
		return errors.New("run this as bin/product-page")
	}
	r := &receipt{Command: command, State: "started", Deployed: deployedNo, StartedAt: time.Now().UTC().Format(time.RFC3339), Worker: o.worker}
	if o.receipt == "" && changes {
		return fmt.Errorf("%w: --receipt is required", errUsage)
	}
	if o.receipt != "" {
		if r.path, err = p.newReceipt(o.receipt); err != nil {
			return err
		}
	}
	defer func() {
		r.FinishedAt, r.State = time.Now().UTC().Format(time.RFC3339), "done"
		if err != nil {
			r.State, r.Error = "failed", err.Error()
			if errors.Is(err, errUnfinished) {
				r.State = "release unfinished"
			}
		}
		if saved := r.save(); saved != nil {
			err = errors.Join(err, fmt.Errorf("cannot write the receipt: %w", saved))
		}
	}()
	return act(ctx, o, r)
}

// newReceipt makes the receipt's file, which must be new and outside the
// checkout, so it neither hides an earlier one nor dirties the tree.
func (p *program) newReceipt(name string) (string, error) {
	path, err := filepath.Abs(name)
	if err != nil {
		return "", err
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return "", fmt.Errorf("the receipt's folder: %w", err)
	}
	root, err := filepath.EvalSymlinks(p.root)
	if err != nil {
		return "", err
	}
	if in, err := filepath.Rel(root, dir); err == nil && in != ".." && !strings.HasPrefix(in, "../") {
		return "", errors.New("write the receipt outside the checkout")
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", fmt.Errorf("the receipt must be a new file: %w", err)
	}
	return path, f.Close()
}

func (p *program) git(ctx context.Context, args ...string) (string, error) {
	c := exec.CommandContext(ctx, "git", append([]string{"-C", p.root}, args...)...)
	// Git gets no credential of ours, and no setting that names another repository.
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "GIT_") && !strings.HasPrefix(v, "CLOUDFLARE_") {
			c.Env = append(c.Env, v)
		}
	}
	c.Env = append(c.Env, "GIT_TERMINAL_PROMPT=0")
	b, err := c.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return strings.TrimSpace(string(b)), nil
}

func mainTip(ctx context.Context) (string, error) {
	c := exec.CommandContext(ctx, "git", "ls-remote", repository+".git", "refs/heads/main")
	c.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "GIT_TERMINAL_PROMPT=0"}
	b, err := c.Output()
	if err != nil {
		return "", errors.New("cannot read main's tip from GitHub")
	}
	sha, _, _ := strings.Cut(string(b), "\t")
	if !fullSHA.MatchString(sha) {
		return "", errors.New("cannot read main's tip from GitHub: unexpected answer")
	}
	return sha, nil
}

// cleanHead is HEAD, once the checkout holds nothing HEAD doesn't.
func (p *program) cleanHead(ctx context.Context) (string, error) {
	changed, err := p.git(ctx, "status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return "", err
	}
	// An ignored file here would still be compiled in or read.
	ignored, err := p.git(ctx, "status", "--porcelain", "--ignored", "--untracked-files=all", "--", "site/page", "docs/releases")
	if err != nil {
		return "", err
	}
	if changed != "" || ignored != "" {
		return "", errors.New("the checkout has changed or untracked files; publish from a clean one")
	}
	return p.git(ctx, "rev-parse", "HEAD")
}

func (p *program) made(r *receipt) (site, error) {
	s, err := buildSite(p.root)
	if err != nil {
		return s, err
	}
	r.Shows, r.Files = s.releases[0].Version, map[string]string{}
	for path, b := range s.files {
		r.Files[path] = sum(b)
	}
	for _, version := range s.undated {
		p.say("Not shown: %s has no publication date in its notes.", version)
	}
	return s, nil
}

func (p *program) connect(worker string) (*cloudflare, error) {
	token, account := p.getenv("CLOUDFLARE_API_TOKEN"), p.getenv("CLOUDFLARE_ACCOUNT_ID")
	switch {
	case token == "":
		return nil, errors.New("CLOUDFLARE_API_TOKEN isn't set")
	case account == "":
		return nil, errors.New("CLOUDFLARE_ACCOUNT_ID isn't set")
	case !accountID.MatchString(account):
		return nil, errors.New("CLOUDFLARE_ACCOUNT_ID isn't an account ID")
	}
	return newCloudflare(p.cloudflareAPI, account, token, worker)
}

// settle checks the live address until it is right goodRounds times in a row. With
// first, it waits longer for as long as the address gives no answer at all.
func (p *program) settle(ctx context.Context, at target, s site, first bool) (script string, err error) {
	live, good, limit, start := newLiveClient(), 0, p.waitLive, p.now()
	if first {
		limit = p.waitFirst
	}
	for {
		script, err = live.checkLive(ctx, at, s)
		waited := p.now().Sub(start)
		if err == nil {
			good++
		} else {
			good = 0
		}
		if good == goodRounds {
			return script, nil
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if first && (err == nil || live.answers(ctx, at)) {
			first, limit = false, min(limit, waited+p.waitLive)
		}
		if waited >= limit && good == 0 {
			text := err.Error()
			if at.preview {
				// The preview's address holds the account's name.
				text = strings.ReplaceAll(text, strings.TrimPrefix(strings.TrimPrefix(at.https, "https://"), "http://"), "PREVIEW")
			}
			return "", fmt.Errorf("the live page isn't this build after %s:\n%s", waited.Round(time.Second), text)
		}
		if err := p.sleep(ctx, roundEvery); err != nil {
			return "", err
		}
	}
}

func (p *program) build(ctx context.Context, o options, r *receipt) error {
	if o.output == "" {
		return fmt.Errorf("%w: --output is required", errUsage)
	}
	s, err := p.made(r)
	if err != nil {
		return err
	}
	if err := s.write(o.output); err != nil {
		return err
	}
	p.say("Built the page showing Mandalore %s, %d files.", s.releases[0].Version, len(s.files))
	return nil
}

// upToDate checks the page's releases against GitHub's and names each
// published release the page doesn't show.
func (p *program) upToDate(ctx context.Context, s site, r *receipt) error {
	all, err := readPublished(ctx, p.githubAPI)
	if err != nil {
		return err
	}
	last := latestPublished(all)
	r.LatestPublished = last.Version
	p.say("Highest published release: %s. Most recently published: %s, on %s.", all[0].Version, last.Version, last.Date)
	if problems := compareReleases(s.releases, s.undated, all); len(problems) > 0 {
		r.Unfinished = problems
		return fmt.Errorf("%w:\n- %s", errBehind, strings.Join(problems, "\n- "))
	}
	return nil
}

func (p *program) verify(ctx context.Context, o options, r *receipt) error {
	commit, err := p.cleanHead(ctx)
	if err != nil {
		return err
	}
	r.Commit, r.Domain = commit, domain
	s, err := p.made(r)
	if err != nil {
		return err
	}
	return p.confirm(ctx, s, r, false)
}

func (p *program) confirm(ctx context.Context, s site, r *receipt, first bool) error {
	script, err := p.settle(ctx, p.production, s, first)
	if err != nil {
		return err
	}
	r.AnalyticsScript = script
	if err := p.upToDate(ctx, s, r); err != nil {
		return err
	}
	p.say("%s shows Mandalore %s and every published release. Built from %s.", address, s.releases[0].Version, r.Commit)
	return nil
}

// put uploads a build and deploys it to the client's Worker. back says how to
// undo that.
func (p *program) put(ctx context.Context, c *cloudflare, s site, r *receipt, back string) error {
	version, err := c.upload(ctx, s, r.Commit)
	if err != nil {
		return err
	}
	r.Version = version
	if err := errors.Join(r.save(), ctx.Err()); err != nil {
		return err
	}
	if err := p.switchTo(ctx, c, r, "Mandalore page "+s.releases[0].Version+" from "+r.Commit, back); err != nil {
		return err
	}
	p.say("Deployed version %s to %s. The version before it: %s.", version, c.guard.worker, orNone(r.PreviousVersion))
	return nil
}

// switchTo deploys the receipt's version and records whether it took over.
func (p *program) switchTo(ctx context.Context, c *cloudflare, r *receipt, message, back string) error {
	var err error
	r.Deployed, err = c.deploy(ctx, r.Version, r.PreviousVersion, message)
	switch {
	case err == nil:
		return r.save()
	case r.Deployed == deployedNo:
		return err
	case r.Deployed == deployedYes:
		return fmt.Errorf("version %s is deployed, though the run stopped there: %w\nRun the same command again to check it, or %s", r.Version, err, back)
	}
	return fmt.Errorf("version %s may be deployed or may still be: %w\nRun the same command again to settle it, or %s", r.Version, err, back)
}

// goBack is the advice for undoing a deployment: first when there was no
// working page before it. from is the commit the version before was built from.
func goBack(first bool, r *receipt, from string) string {
	switch {
	case first && r.Worker == productionWorker:
		return "if the address has never worked, take it down: bin/product-page detach-domain --worker " + productionWorker + " --domain " + domain + " --receipt FILE"
	case r.PreviousVersion == "" || from == r.Commit:
		return "see an earlier receipt for a version to go back to"
	}
	return "go back, from a checkout of commit " + from + ": bin/product-page rollback --worker " + r.Worker + " --version " + r.PreviousVersion + " --receipt FILE"
}

func orNone(version string) string {
	if version == "" {
		return "none"
	}
	return version
}

func (p *program) preview(ctx context.Context, o options, r *receipt) error {
	commit, err := p.cleanHead(ctx)
	if err != nil {
		return err
	}
	r.Commit = commit
	s, err := p.made(r)
	if err != nil {
		return err
	}
	c, err := p.connect(o.worker)
	if err != nil {
		return err
	}
	if err := c.ensureWorker(ctx); err != nil {
		return err
	}
	if r.PreviousVersion, err = c.active(ctx); err != nil {
		return err
	}
	url, err := p.previewAt(ctx, c)
	if err != nil {
		return err
	}
	at := target{https: url, preview: true}
	if r.PreviousVersion != "" {
		if _, err := newLiveClient().checkLive(ctx, at, s); err == nil {
			p.say("Nothing to deploy: %s already serves this build.", url)
			_, err := p.settle(ctx, at, s, false)
			return err
		}
	}
	from := ""
	if r.PreviousVersion != "" {
		if from, err = c.commitOf(ctx, r.PreviousVersion); err != nil {
			return err
		}
	}
	if err := p.put(ctx, c, s, r, goBack(false, r, from)); err != nil {
		return err
	}
	if _, err := p.settle(ctx, at, s, false); err != nil {
		return err
	}
	p.say("%s serves this build.", url)
	return nil
}

func (p *program) publish(ctx context.Context, o options, r *receipt) error {
	head, err := p.cleanHead(ctx)
	if err != nil {
		return err
	}
	if !fullSHA.MatchString(o.commit) || o.commit != head {
		return fmt.Errorf("--commit must be the full SHA of this checkout's HEAD, %s", head)
	}
	tip, err := p.mainTip(ctx)
	if err != nil {
		return err
	}
	if head != tip {
		return fmt.Errorf("HEAD %s isn't main's tip on GitHub, %s", head, tip)
	}
	r.Commit, r.Domain = head, domain
	s, err := p.made(r)
	if err != nil {
		return err
	}
	if err := p.upToDate(ctx, s, r); err != nil {
		return err
	}
	c, err := p.connect(o.worker)
	if err != nil {
		return err
	}
	ours, zoneID, err := c.domains(ctx)
	if err != nil {
		return err
	}
	if ours != nil && ours.Service != productionWorker {
		return fmt.Errorf("%s is attached to another Worker, %q", domain, ours.Service)
	}
	if ours == nil && o.attach == "" {
		return fmt.Errorf("%s isn't attached yet; the first publish needs --attach-domain %s", domain, domain)
	}
	if ours == nil && zoneID == "" {
		return fmt.Errorf("cannot find the %s zone among the account's Worker domains", zone)
	}
	if err := c.ensureWorker(ctx); err != nil {
		return err
	}
	if r.PreviousVersion, err = c.active(ctx); err != nil {
		return err
	}
	from := ""
	if r.PreviousVersion != "" {
		if from, err = c.commitOf(ctx, r.PreviousVersion); err != nil {
			return err
		}
	}
	p.warnOfEarlyCopy(ctx, from, s, r)
	if ours != nil && r.PreviousVersion != "" {
		if _, err := newLiveClient().checkLive(ctx, p.production, s); err == nil {
			p.say("Nothing to publish: the live page is already this build.")
			return p.confirm(ctx, s, r, false)
		}
	}
	// A first publish cut off while the certificate was pending: this commit is
	// deployed already, and there is only the address to wait for.
	pending := ours != nil && r.PreviousVersion != "" && from == head && !newLiveClient().answers(ctx, p.production)
	back := goBack(ours == nil || pending, r, from)
	if pending {
		r.Version = r.PreviousVersion
		p.say("Nothing to upload: version %s, from this commit, is deployed already. Waiting for the address to answer.", r.Version)
	} else if err := p.put(ctx, c, s, r, back); err != nil {
		return err
	}
	if ours == nil {
		if err := c.attach(ctx, zoneID); err != nil {
			return err
		}
		p.say("Attached %s. Waiting up to %s for its certificate.", domain, p.waitFirst)
		// Asked too soon, a resolver can remember for long that the name doesn't exist.
		if err := p.sleep(ctx, time.Minute); err != nil {
			return err
		}
	}
	if err := p.confirm(ctx, s, r, true); err != nil {
		return fmt.Errorf("deployed, but not confirmed, so the release isn't finished: %w\nRun bin/product-page verify to check again, or %s", err, back)
	}
	return nil
}

// warnOfEarlyCopy says when page copy may describe a release that isn't out:
// a newer release's notes are on main, undated, and the copy changed since
// the commit that is live.
func (p *program) warnOfEarlyCopy(ctx context.Context, live string, s site, r *receipt) {
	waiting := slices.DeleteFunc(slices.Clone(s.undated), func(version string) bool {
		parts, _ := versionParts(version)
		return newestFirst(parts, s.releases[0].parts) >= 0
	})
	if len(waiting) == 0 || r.PreviousVersion == "" {
		return
	}
	warning := ""
	if !fullSHA.MatchString(live) {
		warning = "the live version doesn't say which commit it was built from, so the page's copy couldn't be compared"
	} else if changed, err := p.git(ctx, "diff", "--name-only", live, "HEAD", "--", "site/page", "site/build.go"); err != nil {
		warning = "this clone doesn't have the live commit " + live + ", so the page's copy couldn't be compared"
	} else if changed != "" {
		warning = "the page's copy changed since the live commit " + live
	}
	if warning != "" {
		warning = "Check that the page doesn't describe " + strings.Join(waiting, ", ") + ", which isn't published: " + warning + "."
		r.Warnings = append(r.Warnings, warning)
		p.say("Warning: %s", warning)
	}
}

func (p *program) rollback(ctx context.Context, o options, r *receipt) error {
	if o.version == "" {
		return fmt.Errorf("%w: --version is required", errUsage)
	}
	commit, err := p.cleanHead(ctx)
	if err != nil {
		return err
	}
	r.Commit, r.Version = commit, o.version
	s, err := p.made(r)
	if err != nil {
		return err
	}
	c, err := p.connect(o.worker)
	if err != nil {
		return err
	}
	from, err := c.commitOf(ctx, o.version)
	if err != nil {
		return err
	}
	if from != commit {
		return fmt.Errorf("version %s was built from commit %q; check that commit out first, so the live page can be compared with it", o.version, from)
	}
	at := p.production
	if o.worker == previewWorker {
		url, err := p.previewAt(ctx, c)
		if err != nil {
			return err
		}
		at = target{https: url, preview: true}
	} else {
		r.Domain = domain
	}
	if r.PreviousVersion, err = c.active(ctx); err != nil {
		return err
	}
	if r.PreviousVersion != o.version {
		back := "see an earlier receipt for the version to return to"
		if err := p.switchTo(ctx, c, r, "Rollback to "+o.version+", built from "+commit, back); err != nil {
			return err
		}
	}
	if r.AnalyticsScript, err = p.settle(ctx, at, s, false); err != nil {
		return fmt.Errorf("version %s is deployed, but not confirmed: %w", o.version, err)
	}
	p.say("%s serves version %s again, showing Mandalore %s.", at.https, o.version, s.releases[0].Version)
	if at.preview {
		return nil
	}
	switch err := p.upToDate(ctx, s, r); {
	case errors.Is(err, errBehind):
		return fmt.Errorf("the older page is live, but %w: %w", errUnfinished, err)
	case err != nil:
		return fmt.Errorf("the older page is live, but whether it lacks a published release couldn't be checked: %w", err)
	}
	return nil
}

func (p *program) detachDomain(ctx context.Context, o options, r *receipt) error {
	r.Domain = domain
	c, err := p.connect(o.worker)
	if err != nil {
		return err
	}
	ours, _, err := c.domains(ctx)
	if err != nil {
		return err
	}
	if ours == nil {
		p.say("%s isn't attached to anything.", domain)
		return nil
	}
	if ours.Service != productionWorker {
		return fmt.Errorf("%s is attached to another Worker, %q", domain, ours.Service)
	}
	if err := c.detach(ctx, ours.ID); err != nil {
		return err
	}
	if ours, _, err = c.domains(ctx); err != nil {
		return err
	}
	if ours != nil {
		return fmt.Errorf("Cloudflare still lists %s as attached", domain)
	}
	p.say("Detached %s. The page is down until it is attached again.", domain)
	return nil
}
