package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func sampleTag(t *testing.T) string {
	tail, err := os.ReadFile("testdata/live-tail.html")
	if err != nil {
		t.Error(err)
	}
	return string(tail[:bytes.Index(tail, []byte("</body>"))])
}

// world is a repository, a fake Cloudflare and a fake GitHub.
type world struct {
	*program
	t       *testing.T
	f       *fakeCloudflare
	out     *bytes.Buffer
	github  []map[string]any
	reads   int // Of GitHub's releases.
	status  int
	env     map[string]string
	receipt string
	runs    int
	waits   int // Between rounds of the live check.
	onWait  func()
	clock   time.Time
	slow    time.Duration    // How long each round of checks takes.
	onHTTP  http.HandlerFunc // Answers http instead of the redirect.

	previewHost  string
	closePreview func()
}

func onGitHub(version, day string) map[string]any {
	return map[string]any{"tag_name": "v" + version, "draft": false, "prerelease": false, "published_at": day + "T10:00:00Z"}
}

func newWorld(t *testing.T) *world {
	w := &world{t: t, f: newFakeCloudflare(t), out: &bytes.Buffer{}, status: 200,
		env:    map[string]string{"CLOUDFLARE_API_TOKEN": testToken, "CLOUDFLARE_ACCOUNT_ID": testAccount},
		github: []map[string]any{onGitHub("1.1.0", "2026-01-02"), onGitHub("1.0.0", "2026-01-01")}}
	root := notes(t, map[string]string{"1.0.0.md": section("2026-01-01", "One."), "1.1.0.md": section("2026-01-02", "Two.")})
	github := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w.reads++
		if r.Header.Get("Authorization") != "" {
			t.Error("GitHub got a credential")
		}
		if w.status != 200 {
			rw.Header().Set("X-Ratelimit-Remaining", "0")
			rw.Header().Set("X-Ratelimit-Reset", "1767225600")
		}
		rw.WriteHeader(w.status)
		json.NewEncoder(rw).Encode(w.github)
	}))
	t.Cleanup(github.Close)
	live, preview := w.f.site(productionWorker), w.f.site(previewWorker)
	w.program = &program{
		root: root, out: w.out, getenv: func(name string) string { return w.env[name] },
		cloudflareAPI: w.f.api.URL + "/v4", githubAPI: github.URL,
		production: target{https: live.URL},
		previewAt:  func(context.Context, *cloudflare) (string, error) { return preview.URL, nil },
		mainTip:    func(context.Context) (string, error) { return w.head(), nil },
		waitLive:   100 * time.Second, waitFirst: 400 * time.Second,
		now: func() time.Time { w.clock = w.clock.Add(w.slow); return w.clock },
		sleep: func(ctx context.Context, d time.Duration) error {
			w.f.mu.Lock() // The fake site reads these too.
			defer w.f.mu.Unlock()
			w.clock = w.clock.Add(d)
			w.waits++
			if w.onWait != nil {
				w.onWait()
			}
			return ctx.Err()
		},
	}
	plain := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if w.onHTTP != nil {
			w.onHTTP(rw, r)
			return
		}
		rw.Header().Set("Location", live.URL+r.URL.Path)
		rw.WriteHeader(http.StatusMovedPermanently)
	}))
	t.Cleanup(plain.Close)
	w.production.http = plain.URL
	w.previewHost, w.closePreview = strings.TrimPrefix(preview.URL, "http://"), preview.Close
	w.sh("init", "-q", "-b", "main")
	w.commit()
	return w
}

func (w *world) sh(args ...string) string {
	w.t.Helper()
	c := exec.Command("git", append([]string{"-C", w.root, "-c", "maintenance.auto=false", "-c", "gc.auto=0", "-c", "commit.gpgsign=false", "-c", "user.name=Test", "-c", "user.email=test@example.com"}, args...)...)
	b, err := c.CombinedOutput()
	if err != nil {
		w.t.Fatalf("git %v: %v %s", args, err, b)
	}
	return strings.TrimSpace(string(b))
}

func (w *world) head() string { return w.sh("rev-parse", "HEAD") }

func (w *world) commit() string {
	w.t.Helper()
	w.sh("add", "-A")
	w.sh("commit", "-q", "--allow-empty", "-m", "test")
	return w.head()
}

func (w *world) write(name, text string) {
	w.t.Helper()
	path := filepath.Join(w.root, name)
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(text), 0o644)); err != nil {
		w.t.Fatal(err)
	}
}

// do runs a command with a new receipt, which it returns.
func (w *world) do(args ...string) (receipt, error) {
	w.t.Helper()
	w.runs++
	w.receipt = filepath.Join(w.t.TempDir(), fmt.Sprintf("receipt-%d.json", w.runs))
	err := w.run(context.Background(), append(args, "--receipt", w.receipt))
	var r receipt
	raw, readErr := os.ReadFile(w.receipt)
	if readErr == nil {
		if err := json.Unmarshal(raw, &r); err != nil {
			w.t.Fatal(err)
		}
	}
	for _, text := range []string{string(raw), w.out.String(), fmt.Sprint(err)} {
		for _, secret := range []string{testToken, testAccount, "upload-token", "finished-token"} {
			if strings.Contains(text, secret) {
				w.t.Errorf("%v shows %s", args, secret)
			}
		}
	}
	return r, err
}

func (w *world) publishArgs(more ...string) []string {
	return append([]string{"publish", "--worker", productionWorker, "--commit", w.head()}, more...)
}

func (w *world) firstPublish() receipt {
	w.t.Helper()
	r, err := w.do(w.publishArgs("--attach-domain", domain)...)
	if err != nil {
		w.t.Fatal(err)
	}
	return r
}

func wantError(t *testing.T, name string, err error, words ...string) {
	t.Helper()
	if err == nil {
		t.Errorf("%s: no error", name)
		return
	}
	for _, word := range words {
		if !strings.Contains(err.Error(), word) {
			t.Errorf("%s: %q lacks %q", name, err, word)
		}
	}
}

func TestPublishFromNothingThenAgain(t *testing.T) {
	w := newWorld(t)
	_, err := w.do(w.publishArgs()...)
	wantError(t, "first publish without the domain", err, "--attach-domain")
	if len(w.f.changes) > 0 {
		t.Fatalf("it changed %v first", w.f.changes)
	}
	r := w.firstPublish()
	if r.State != "done" || r.Deployed != deployedYes || r.Shows != "1.1.0" || r.LatestPublished != "1.1.0" || r.Version == "" || r.PreviousVersion != "" || r.Commit != w.head() || r.AnalyticsScript == "" {
		t.Errorf("receipt %+v", r)
	}
	if _, err := w.do("verify"); err != nil {
		t.Errorf("verify: %v", err)
	}
	before := len(w.f.changes)
	if r, err := w.do(w.publishArgs()...); err != nil || r.Deployed != deployedNo || len(w.f.changes) != before {
		t.Errorf("a repeat changed something: %v %v", err, w.f.changes[before:])
	}
	w.write("docs/releases/1.2.0.md", section("2026-01-03", "Three."))
	w.commit()
	w.github = append(w.github, onGitHub("1.2.0", "2026-01-03"))
	next, err := w.do(w.publishArgs()...)
	if err != nil || next.PreviousVersion != r.Version || next.Shows != "1.2.0" {
		t.Errorf("next release: %v %+v", err, next)
	}
}

func TestPublishRefusesBeforeAnyChange(t *testing.T) {
	for name, c := range map[string]struct {
		set   func(*world)
		args  func(*world) []string
		words string
	}{
		"acoz.dev's Worker":  {nil, func(w *world) []string { return []string{"publish", "--worker", "acoz-dev", "--commit", w.head()} }, "refusing"},
		"an unknown Worker":  {nil, func(w *world) []string { return []string{"publish", "--worker", "other", "--commit", w.head()} }, "refusing"},
		"the preview Worker": {nil, func(w *world) []string { return []string{"publish", "--worker", previewWorker, "--commit", w.head()} }, "refusing"},
		"no Worker":          {nil, func(w *world) []string { return []string{"publish", "--commit", w.head()} }, "--worker is required"},
		"another domain":     {nil, func(w *world) []string { return w.publishArgs("--attach-domain", "acoz.dev") }, "refusing"},
		"a short commit": {nil, func(w *world) []string {
			return []string{"publish", "--worker", productionWorker, "--commit", w.head()[:10]}
		}, "full SHA"},
		"a changed file":    {func(w *world) { w.write("docs/releases/1.0.0.md", "x") }, nil, "clean"},
		"an untracked file": {func(w *world) { w.write("new.txt", "x") }, nil, "clean"},
		"an ignored file":   {func(w *world) { w.write(".git/info/exclude", "*.tmp"); w.write("site/page/x.tmp", "x") }, nil, "clean"},
		"behind main": {func(w *world) {
			w.mainTip = func(context.Context) (string, error) { return strings.Repeat("b", 40), nil }
		}, nil, "main's tip"},
		"no token":           {func(w *world) { delete(w.env, "CLOUDFLARE_API_TOKEN") }, nil, "CLOUDFLARE_API_TOKEN isn't set"},
		"no account":         {func(w *world) { delete(w.env, "CLOUDFLARE_ACCOUNT_ID") }, nil, "CLOUDFLARE_ACCOUNT_ID isn't set"},
		"GitHub unreadable":  {func(w *world) { w.status = 403 }, nil, "run this again after 00:00 UTC"},
		"undated release":    {func(w *world) { w.github = append(w.github, onGitHub("1.2.0", "2026-01-03")) }, nil, "1.2.0"},
		"dated, unpublished": {func(w *world) { w.github = w.github[1:] }, nil, "no published release"},
		"still a draft":      {func(w *world) { w.github[0]["draft"] = true }, nil, "no published release"},
		"a prerelease":       {func(w *world) { w.github[0]["prerelease"] = true }, nil, "no published release"},
		"an odd tag":         {func(w *world) { w.github = append(w.github, onGitHub("1.2.0-x", "2026-01-03")) }, nil, "can't show"},
		"domain held by another": {func(w *world) {
			w.f.domains = append(w.f.domains, map[string]any{"id": "ff66", "hostname": domain, "service": "acoz-dev", "zone_name": zone, "zone_id": testZone})
		}, nil, "another Worker"},
	} {
		w := newWorld(t)
		args := w.publishArgs("--attach-domain", domain)
		if c.args != nil {
			args = c.args(w)
		}
		if c.set != nil {
			c.set(w)
		}
		_, err := w.do(args...)
		wantError(t, name, err, c.words)
		if len(w.f.changes) > 0 {
			t.Errorf("%s: it changed %v first", name, w.f.changes)
		}
	}
	w := newWorld(t)
	if err := w.run(context.Background(), w.publishArgs()); !errors.Is(err, errUsage) {
		t.Errorf("no receipt: %v", err)
	}
	inside := filepath.Join(w.root, "receipt.json")
	wantError(t, "a receipt in the checkout", w.run(context.Background(), w.publishArgs("--receipt", inside)), "outside")
	old := filepath.Join(t.TempDir(), "old.json")
	os.WriteFile(old, []byte("kept"), 0o600)
	wantError(t, "an old receipt", w.run(context.Background(), w.publishArgs("--receipt", old)), "new file")
	if b, _ := os.ReadFile(old); string(b) != "kept" {
		t.Error("the old receipt was overwritten")
	}
}

func TestAFailedPublishSaysWhatIsLive(t *testing.T) {
	w := newWorld(t)
	first := w.firstPublish()
	liveFrom := w.head()
	w.write("docs/releases/1.1.0.md", section("2026-01-02", "Two, reworded."))
	w.commit()
	w.f.refuse = "POST scripts/" + productionWorker + "/deployments"
	r, err := w.do(w.publishArgs()...)
	wantError(t, "refused deployment", err, "10000")
	if r.Deployed != deployedNo || r.State != "failed" || w.f.active[productionWorker] != first.Version {
		t.Errorf("after a refused deployment: %+v", r)
	}
	w.f.refuse = ""
	w.f.onServe = func(rw http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/" {
			fmt.Fprint(rw, "another page")
		}
		return r.URL.Path == "/"
	}
	r, err = w.do(w.publishArgs()...)
	wantError(t, "wrong live page", err, "isn't finished", "from a checkout of commit "+liveFrom, "rollback --worker "+productionWorker+" --version "+first.Version)
	if r.Deployed != deployedYes || r.PreviousVersion != first.Version {
		t.Errorf("after a wrong page: %+v", r)
	}
}

func TestVerifyNeedsTheHighestPublishedVersion(t *testing.T) {
	w := newWorld(t)
	w.firstPublish()
	published := w.github
	// This checkout and the live page agree, but both miss a release.
	w.github = append([]map[string]any{onGitHub("1.2.0", "2026-01-03")}, published...)
	r, err := w.do("verify")
	wantError(t, "a newer release", err, "1.2.0 is published but has no notes here")
	if len(r.Unfinished) != 1 || errors.Is(err, errUnfinished) {
		t.Errorf("receipt %+v, error %v", r, err)
	}
	w.github = append([]map[string]any{onGitHub("0.9.9", "2026-01-05")}, published...)
	_, err = w.do("verify")
	wantError(t, "an older line's later release", err, "0.9.9")
	w.github = published
	w.status = 500
	_, err = w.do("verify")
	wantError(t, "GitHub unreadable", err, "cannot read GitHub's releases")
	w.status = 200
}

// serveInstead answers one path of the production site with something else.
func (w *world) serveInstead(path string, status int, change func([]byte) []byte) {
	w.f.onServe = func(rw http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != path {
			return false
		}
		name := path
		if path == "/" {
			name = "/index.html"
		}
		file, ok := w.f.version[w.f.active[productionWorker]].files[name]
		if !ok {
			file = w.f.version[w.f.active[productionWorker]].files["/404.html"]
		}
		rw.Header().Set("Content-Type", file.kind)
		rw.WriteHeader(status)
		rw.Write(change(bytes.Clone(file.data)))
		return true
	}
}

func TestLiveCheckCatches(t *testing.T) {
	w := newWorld(t)
	w.firstPublish()
	same := func(b []byte) []byte { return b }
	oneByte := func(b []byte) []byte { b[len(b)/2] ^= 1; return b }
	for name, c := range map[string]struct {
		set  func()
		want string
	}{
		"another font":       {func() { w.serveInstead("/mandalore/BarlowCondensed-Bold.ttf", 200, oneByte) }, "BarlowCondensed-Bold.ttf isn't this build's"},
		"another stylesheet": {func() { w.serveInstead("/mandalore.css", 200, oneByte) }, "/mandalore.css isn't this build's"},
		"another share card": {func() { w.serveInstead("/mandalore/social.png", 200, oneByte) }, "social.png isn't this build's"},
		"only Cloudflare's robots.txt": {func() {
			w.serveInstead("/robots.txt", 200, func([]byte) []byte { return []byte("# Cloudflare's own rules\n") })
		}, "/robots.txt doesn't hold this build's"},
		"a missing page that says 200": {func() { w.serveInstead("/no-such-page", 200, same) }, "/no-such-page: HTTP 200, not 404"},
		"a missing file":               {func() { w.serveInstead("/favicon.svg", 404, same) }, "/favicon.svg: HTTP 404"},
		"http that serves the page":    {func() { w.onHTTP = func(rw http.ResponseWriter, _ *http.Request) {} }, "http doesn't redirect"},
		"http that redirects elsewhere": {func() {
			w.onHTTP = func(rw http.ResponseWriter, _ *http.Request) {
				rw.Header().Set("Location", "https://example.com/")
				rw.WriteHeader(301)
			}
		}, "http doesn't redirect"},
		"another content type": {func() {
			w.f.onServe = func(rw http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path == "/favicon.svg" {
					rw.Header().Set("Content-Type", "text/plain")
					rw.Write(w.f.version[w.f.active[productionWorker]].files["/favicon.svg"].data)
				}
				return r.URL.Path == "/favicon.svg"
			}
		}, "the content type is"},
		"noindex on the real page": {func() {
			w.f.onServe = func(rw http.ResponseWriter, _ *http.Request) bool {
				rw.Header().Set("X-Robots-Tag", "noindex")
				return false
			}
		}, "X-Robots-Tag"},
		"a script of another host": {func() {
			w.f.onServe = func(rw http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != "/" || !strings.HasPrefix(r.Header.Get("User-Agent"), "Mozilla/") {
					return false
				}
				page := w.f.version[w.f.active[productionWorker]].files["/index.html"]
				rw.Header().Set("Content-Type", page.kind)
				rw.Write(bytes.Replace(page.data, []byte("</body>"), []byte(`<script src="https://example.com/x.js"></script></body>`), 1))
				return true
			}
		}, "beyond Cloudflare's analytics script"},
	} {
		w.f.onServe, w.onHTTP = nil, nil
		c.set()
		_, err := w.do("verify")
		wantError(t, name, err, "isn't this build after", c.want)
	}
	w.f.onServe, w.onHTTP = nil, nil
	if _, err := w.do("verify"); err != nil {
		t.Errorf("the right page: %v", err)
	}
}

// Cloudflare chooses the requests whose HTML gets its script, so every
// comparison with the live page allows it, there or not.
func TestCloudflaresScriptOnAnyPage(t *testing.T) {
	requests := 0
	for name, tagged := range map[string]func(*http.Request) bool{
		"no Accept header":     func(r *http.Request) bool { return r.Header.Get("Accept") == "" },
		"only the page":        func(r *http.Request) bool { return r.URL.Path == "/" },
		"only the 404 page":    func(r *http.Request) bool { return r.URL.Path != "/" },
		"every other request":  func(*http.Request) bool { requests++; return requests%2 == 0 },
		"every request":        func(*http.Request) bool { return true },
		"no request":           func(*http.Request) bool { return false },
		"as the live page did": taggedAsLive,
	} {
		w := newWorld(t)
		w.f.tagged = tagged
		first := w.firstPublish()
		if want := name != "no request"; (first.AnalyticsScript != "") != want {
			t.Errorf("%s: the receipt has the script %q", name, first.AnalyticsScript)
		}
		if _, err := w.do("verify"); err != nil {
			t.Errorf("%s: verify: %v", name, err)
		}
		before := len(w.f.changes)
		if r, err := w.do(w.publishArgs()...); err != nil || r.Deployed != deployedNo || len(w.f.changes) != before {
			t.Errorf("%s: a rerun changed %v: %v", name, w.f.changes[before:], err)
		}
		if _, err := w.do("rollback", "--worker", productionWorker, "--version", first.Version); err != nil || len(w.f.changes) != before {
			t.Errorf("%s: rollback to the live version: %v", name, err)
		}
		w.write("README.md", "Not part of the page.")
		w.commit()
		if r, err := w.do(w.publishArgs()...); err != nil || r.Deployed != deployedNo || len(w.f.changes) != before {
			t.Errorf("%s: a new commit with the same page changed %v: %v", name, w.f.changes[before:], err)
		}
	}
}

func TestOnlyOneScriptAndOnlyInHTML(t *testing.T) {
	w := newWorld(t)
	w.firstPublish()
	tag := sampleTag(t)
	add := func(text string) func([]byte) []byte {
		return func(b []byte) []byte { return bytes.Replace(b, []byte("</body>"), []byte(text+"</body>"), 1) }
	}
	end := func(b []byte) []byte { return append(b, tag...) }
	other := `<script src="https://example.com/x.js"></script>`
	for name, c := range map[string]struct {
		path   string
		status int
		change func([]byte) []byte
	}{
		"two on the page":              {"/", 200, add(tag + tag)},
		"two on the 404 page":          {"/no-such-page", 404, add(tag + tag)},
		"another script on the page":   {"/", 200, add(other)},
		"another script on the 404":    {"/no-such-page", 404, add(other)},
		"another script before it":     {"/", 200, add(other + tag)},
		"another before it on the 404": {"/no-such-page", 404, add(other + tag)},
		"on the stylesheet":            {"/mandalore.css", 200, end},
		"on the sitemap":               {"/sitemap.xml", 200, end},
		"on an image":                  {"/favicon.svg", 200, end},
	} {
		w.serveInstead(c.path, c.status, c.change)
		_, err := w.do("verify")
		wantError(t, name, err, "isn't this build after", c.path+" isn't this build's")
	}
	// Each comparison refuses by itself: the browser's request, and one of the
	// repeated ones.
	for name, c := range map[string]struct {
		nth  int // Of a round's requests for the page.
		want string
	}{"the browser's request": {2, "a browser gets another page"}, "a repeated request": {7, "in a row got another page"}} {
		w.serveInstead("/", 200, add(tag+tag))
		twice, asked := w.f.onServe, 0
		w.f.onServe = func(rw http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != "/" {
				return false
			}
			asked++
			return asked == c.nth && twice(rw, r)
		}
		s, err := buildSite(w.root)
		if err != nil {
			t.Fatal(err)
		}
		_, err = newLiveClient().checkLive(context.Background(), w.production, s)
		wantError(t, name, err, c.want)
	}
	// A stylesheet that holds </body>, with the script right before it as in a page.
	styled, err := buildSite(w.root)
	if err != nil {
		t.Fatal(err)
	}
	styled.files["/mandalore.css"] = append(styled.files["/mandalore.css"], "/* </body> */"...)
	w.serveInstead("/mandalore.css", 200, func([]byte) []byte { return add(tag)(styled.files["/mandalore.css"]) })
	_, err = newLiveClient().checkLive(context.Background(), w.production, styled)
	wantError(t, "the script in a stylesheet, as in a page", err, "/mandalore.css isn't this build's")
	// The preview's address is outside the zone, so nothing is allowed there.
	w.f.onServe = nil
	if _, err := w.do("preview", "--worker", previewWorker); err != nil {
		t.Fatal(err)
	}
	w.serveInstead("/", 200, add(tag))
	serve := w.f.onServe
	w.f.onServe = func(rw http.ResponseWriter, r *http.Request) bool {
		rw.Header().Set("X-Robots-Tag", "noindex")
		return serve(rw, r)
	}
	s, err := buildSite(w.root)
	if err != nil {
		t.Fatal(err)
	}
	_, err = newLiveClient().checkLive(context.Background(), target{https: "http://" + w.previewHost, preview: true}, s)
	wantError(t, "the script on the preview", err, "/ isn't this build's")
}

// Cloudflare goes on answering some requests with the version before for
// about a minute. One such answer starts the count of good rounds again.
func TestOldAnswersHoldThePassBack(t *testing.T) {
	w := newWorld(t)
	w.firstPublish()
	stale := func(every, until int) {
		n := 0
		w.waits = 0
		w.f.onServe = func(rw http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != "/" || w.waits >= until {
				return false
			}
			if n++; n%every != 0 {
				return false
			}
			rw.Header().Set("Content-Type", "text/html")
			fmt.Fprint(rw, "the version before")
			return true
		}
	}
	// One old answer in 20 requests, for six rounds.
	stale(20, 6)
	if _, err := w.do("verify"); err != nil {
		t.Fatal(err)
	}
	if want := 6 + goodRounds - 1; w.waits != want {
		t.Errorf("it passed after %d waits, not %d", w.waits, want)
	}
	if span := (goodRounds - 1) * roundEvery; span < 75*time.Second {
		t.Errorf("the good rounds span only %s", span)
	}
	// A single old answer, late among good rounds.
	w.waits = 0
	spoiled := false
	w.f.onServe = func(rw http.ResponseWriter, r *http.Request) bool {
		if spoiled || w.waits != goodRounds-2 || r.URL.Path != "/" {
			return false
		}
		spoiled = true
		fmt.Fprint(rw, "the version before")
		return true
	}
	if _, err := w.do("verify"); err != nil || w.waits != goodRounds-2+goodRounds {
		t.Errorf("after one old answer: %d waits, %v", w.waits, err)
	}
	stale(20, 1<<30)
	_, err := w.do("verify")
	wantError(t, "old answers that never stop", err, "in a row got another page")
}

// An address without its certificate gives no answer: connections break.
func TestAFirstPublishCutOffBeforeItsCertificate(t *testing.T) {
	w := newWorld(t)
	ready := false
	w.f.onServe = func(rw http.ResponseWriter, _ *http.Request) bool {
		if !ready {
			panic(http.ErrAbortHandler)
		}
		return false
	}
	ctx, cancel := context.WithCancel(context.Background())
	w.onWait = cancel
	file := filepath.Join(t.TempDir(), "cut-off.json")
	if err := w.run(ctx, w.publishArgs("--attach-domain", domain, "--receipt", file)); err == nil {
		t.Fatal("the interrupted publish passed")
	}
	before := len(w.f.changes)
	w.waits = 0
	w.onWait = func() { ready = time.Duration(w.waits)*roundEvery > w.waitLive+50*time.Second }
	r, err := w.do(w.publishArgs()...)
	if err != nil || r.Deployed != deployedNo || r.Version == "" || len(w.f.changes) != before {
		t.Errorf("rerun: %v, %+v, changes %v", err, r, w.f.changes[before:])
	}
	// Once it has answered, a wrong page gets only the usual wait.
	w.waits, w.onWait = 0, nil
	w.serveInstead("/", 200, func([]byte) []byte { return []byte("another page") })
	_, err = w.do(w.publishArgs()...)
	wantError(t, "a wrong page", err, "isn't this build after "+w.waitLive.String())
	w.f.onServe = func(http.ResponseWriter, *http.Request) bool { panic(http.ErrAbortHandler) }
	_, err = w.do(w.publishArgs()...)
	wantError(t, "an address that never answers", err, "take it down", "detach-domain")
}

// A run can lose Cloudflare's answer after the version took over.
func TestALostDeploymentAnswer(t *testing.T) {
	w := newWorld(t)
	first := w.firstPublish()
	old := w.head()
	w.write("docs/releases/1.1.0.md", section("2026-01-02", "Two, reworded."))
	w.commit()
	way := "from a checkout of commit " + old + ": bin/product-page rollback --worker " + productionWorker + " --version " + first.Version
	run := func(ctx context.Context, args ...string) (receipt, error) {
		file := filepath.Join(t.TempDir(), "receipt.json")
		err := w.run(ctx, append(args, "--receipt", file))
		var r receipt
		raw, _ := os.ReadFile(file)
		if err := json.Unmarshal(raw, &r); err != nil {
			t.Fatal(err)
		}
		return r, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w.f.onDone = func(string) { cancel(); time.Sleep(50 * time.Millisecond) }
	r, err := run(ctx, w.publishArgs()...)
	wantError(t, "stopped as it deployed", err, "is deployed", way)
	if r.Deployed != deployedYes || r.State != "failed" || r.PreviousVersion != first.Version {
		t.Errorf("stopped as it deployed: %+v", r)
	}
	again, cancelAgain := context.WithCancel(context.Background())
	defer cancelAgain()
	w.f.onDone = func(string) { cancelAgain(); time.Sleep(50 * time.Millisecond) }
	w.sh("checkout", "-q", old)
	r, err = run(again, "rollback", "--worker", productionWorker, "--version", first.Version)
	wantError(t, "a rollback stopped as it deployed", err, "is deployed")
	if r.Deployed != deployedYes {
		t.Errorf("a rollback stopped as it deployed: %+v", r)
	}
	// Neither the answer nor the state after it can be read.
	w.sh("checkout", "-q", "main")
	w.f.onDone = func(string) { w.f.gone = true; panic(http.ErrAbortHandler) }
	r, err = run(context.Background(), w.publishArgs()...)
	wantError(t, "Cloudflare gone", err, "may be deployed", way)
	if r.Deployed != deployedUnknown {
		t.Errorf("Cloudflare gone: %+v", r)
	}
}

// One kept connection can go on getting a single version, old or new, so each
// request of the live check opens its own.
func TestEachLiveRequestOpensAConnection(t *testing.T) {
	var opened atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "page") }))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			opened.Add(1)
		}
	}
	server.Start()
	defer server.Close()
	live := newLiveClient()
	for range 5 {
		if _, body, err := live.get(context.Background(), server.URL, false); err != nil || string(body) != "page" {
			t.Fatalf("%q, %v", body, err)
		}
	}
	if n := opened.Load(); n != 5 {
		t.Errorf("5 requests opened %d connections", n)
	}
}

// The limits are of time passed, not of the pauses between rounds.
func TestSlowRoundsCount(t *testing.T) {
	w := newWorld(t)
	w.firstPublish()
	w.serveInstead("/", 200, func([]byte) []byte { return []byte("another page") })
	w.waits, w.slow = 0, time.Minute
	_, err := w.do("verify")
	wantError(t, "slow and wrong", err, "isn't this build after")
	if w.waits > 2 {
		t.Errorf("it went on for %d rounds", w.waits)
	}
}

// Stopping the script stops the program and waits for it.
func TestTheScriptPassesASignalOn(t *testing.T) {
	root := t.TempDir()
	script, err := os.ReadFile("../bin/product-page")
	if err != nil {
		t.Fatal(err)
	}
	program := `package main
import ("os"; "os/signal"; "syscall"; "time")
func main() {
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGTERM)
	os.WriteFile(os.Args[1], nil, 0o600)
	select {
	case <-c:
		time.Sleep(300 * time.Millisecond)
		os.WriteFile(os.Args[2], nil, 0o600)
		os.Exit(7)
	case <-time.After(20 * time.Second):
	}
}`
	os.Mkdir(filepath.Join(root, "bin"), 0o755)
	os.Mkdir(filepath.Join(root, "site"), 0o755)
	if err := errors.Join(os.WriteFile(filepath.Join(root, "bin/product-page"), script, 0o755),
		os.WriteFile(filepath.Join(root, "site/go.mod"), []byte("module standin\n\ngo 1.26.0\n"), 0o644),
		os.WriteFile(filepath.Join(root, "site/main.go"), []byte(program), 0o644)); err != nil {
		t.Fatal(err)
	}
	ready, stopped := filepath.Join(root, "ready"), filepath.Join(root, "stopped")
	c := exec.Command(filepath.Join(root, "bin/product-page"), ready, stopped)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Since(start) > time.Minute {
			c.Process.Kill()
			t.Fatal("the program didn't start")
		}
	}
	c.Process.Signal(syscall.SIGTERM)
	c.Wait()
	if _, err := os.Stat(stopped); err != nil || c.ProcessState.ExitCode() != 7 {
		t.Errorf("exit %d before the program stopped (%v)", c.ProcessState.ExitCode(), err)
	}
}

func TestRollback(t *testing.T) {
	w := newWorld(t)
	first := w.firstPublish()
	old := w.head()
	w.write("docs/releases/1.2.0.md", section("2026-01-03", "Three."))
	w.commit()
	w.github = append(w.github, onGitHub("1.2.0", "2026-01-03"))
	second, err := w.do(w.publishArgs()...)
	if err != nil {
		t.Fatal(err)
	}
	back := []string{"rollback", "--worker", productionWorker, "--version", first.Version}
	_, err = w.do(back...)
	wantError(t, "from the wrong commit", err, "check that commit out")
	_, err = w.do("rollback", "--worker", "acoz-dev", "--version", first.Version)
	wantError(t, "of acoz.dev", err, "refusing")
	_, err = w.do("rollback", "--worker", productionWorker, "--version", "../x")
	wantError(t, "to a bad ID", err, "isn't a version ID")
	if w.f.active[productionWorker] != second.Version {
		t.Fatal("a refused rollback switched the version")
	}
	w.sh("checkout", "-q", old)
	r, err := w.do(back...)
	if !errors.Is(err, errUnfinished) || r.State != "release unfinished" || len(r.Unfinished) != 1 || !strings.Contains(r.Unfinished[0], "1.2.0") {
		t.Errorf("rollback past a release: %v %+v", err, r)
	}
	if w.f.active[productionWorker] != first.Version {
		t.Error("it didn't switch the version")
	}
	w.status = 500
	r, err = w.do(back...)
	wantError(t, "rollback with GitHub unreadable", err, "couldn't be checked", "cannot read GitHub's releases")
	if errors.Is(err, errUnfinished) || r.State != "failed" {
		t.Errorf("GitHub unreadable counts as unfinished: %+v", r)
	}
}

func TestPreviewNeverReadsGitHub(t *testing.T) {
	w := newWorld(t)
	for _, worker := range []string{productionWorker, "acoz-dev", "other", ""} {
		_, err := w.do("preview", "--worker", worker)
		wantError(t, "preview to "+worker, err)
	}
	if len(w.f.changes) > 0 {
		t.Fatalf("a refused preview changed %v", w.f.changes)
	}
	first, err := w.do("preview", "--worker", previewWorker)
	if err != nil {
		t.Fatal(err)
	}
	old := w.head()
	w.write("docs/releases/1.1.0.md", section("2026-01-02", "Two, reworded."))
	w.commit()
	if _, err := w.do("preview", "--worker", previewWorker); err != nil {
		t.Fatal(err)
	}
	w.sh("checkout", "-q", old)
	if _, err := w.do("rollback", "--worker", previewWorker, "--version", first.Version); err != nil {
		t.Fatal(err)
	}
	w.f.onServe = func(rw http.ResponseWriter, r *http.Request) bool { rw.WriteHeader(500); return true }
	r, err := w.do("rollback", "--worker", previewWorker, "--version", first.Version)
	wantError(t, "a broken preview", err, "HTTP 500")
	w.closePreview()
	down, err2 := w.do("rollback", "--worker", previewWorker, "--version", first.Version)
	wantError(t, "a preview that doesn't answer", err2, "PREVIEW")
	for _, text := range []string{r.Error, down.Error, err.Error(), err2.Error()} {
		if strings.Contains(text, w.previewHost) {
			t.Errorf("the preview's address shows: %s", text)
		}
	}
	if w.reads > 0 {
		t.Errorf("read GitHub %d times", w.reads)
	}
	if len(w.f.domains) != 1 || w.f.workers[productionWorker] != nil {
		t.Error("a preview touched production")
	}
}

func TestEarlyCopyWarns(t *testing.T) {
	w := newWorld(t)
	w.write("site/page/page.html.tmpl", "one")
	w.commit()
	w.firstPublish()
	w.write("docs/releases/1.2.0.md", section("", "Three."))
	w.commit()
	if r, err := w.do(w.publishArgs()...); err != nil || r.Warnings != nil {
		t.Errorf("same copy: %v %v", err, r.Warnings)
	}
	w.write("site/page/page.html.tmpl", "two")
	w.commit()
	if r, err := w.do(w.publishArgs()...); err != nil || len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], "1.2.0") {
		t.Errorf("changed copy: %v %v", err, r.Warnings)
	}
}

func TestDetachDomain(t *testing.T) {
	w := newWorld(t)
	w.firstPublish()
	before := len(w.f.changes)
	for _, args := range [][]string{
		{"--worker", "acoz-dev", "--domain", domain}, {"--worker", "other", "--domain", domain}, {"--worker", previewWorker, "--domain", domain},
		{"--worker", productionWorker, "--domain", "acoz.dev"}, {"--worker", productionWorker, "--domain", "www.acoz.dev"}, {"--worker", productionWorker},
	} {
		_, err := w.do(append([]string{"detach-domain"}, args...)...)
		wantError(t, fmt.Sprint(args), err, "refusing")
	}
	if len(w.f.changes) != before {
		t.Fatalf("a refused detach changed %v", w.f.changes[before:])
	}
	right := []string{"detach-domain", "--worker", productionWorker, "--domain", domain}
	if _, err := w.do(right...); err != nil {
		t.Fatal(err)
	}
	if len(w.f.domains) != 1 || w.f.domains[0]["hostname"] != "acoz.dev" {
		t.Errorf("domains left: %v", w.f.domains)
	}
	if _, err := w.do(right...); err != nil {
		t.Errorf("again: %v", err)
	}
}

func TestReadPublishedReadsEveryPage(t *testing.T) {
	list := make([]map[string]any, 0, 150)
	for i := range 150 {
		list = append(list, onGitHub(fmt.Sprintf("1.0.%d", i), "2026-01-01"))
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "1" {
			json.NewEncoder(w).Encode(list[:100])
			return
		}
		json.NewEncoder(w).Encode(list[100:])
	}))
	defer server.Close()
	all, err := readPublished(context.Background(), server.URL)
	if err != nil || len(all) != 150 || all[0].Version != "1.0.149" {
		t.Fatalf("%d releases, %v", len(all), err)
	}
}
