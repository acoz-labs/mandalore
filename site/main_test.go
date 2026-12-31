package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
		sleep:      func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
	}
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
	if r.State != "done" || !r.Deployed || r.Shows != "1.1.0" || r.LatestPublished != "1.1.0" || r.Version == "" || r.PreviousVersion != "" || r.Commit != w.head() || r.AnalyticsScript == "" {
		t.Errorf("receipt %+v", r)
	}
	if _, err := w.do("verify"); err != nil {
		t.Errorf("verify: %v", err)
	}
	before := len(w.f.changes)
	if r, err := w.do(w.publishArgs()...); err != nil || r.Deployed || len(w.f.changes) != before {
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
	w.write("docs/releases/1.1.0.md", section("2026-01-02", "Two, reworded."))
	w.commit()
	w.f.refuse = "POST scripts/" + productionWorker + "/deployments"
	r, err := w.do(w.publishArgs()...)
	wantError(t, "refused deployment", err, "10000")
	if r.Deployed || r.State != "failed" || w.f.active[productionWorker] != first.Version {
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
	wantError(t, "wrong live page", err, "isn't finished", "rollback --worker "+productionWorker+" --version "+first.Version)
	if !r.Deployed || r.PreviousVersion != first.Version {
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
	for name, serve := range map[string]func(http.ResponseWriter, *http.Request) bool{
		"a script of another host": func(rw http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != "/" || !strings.HasPrefix(r.Header.Get("User-Agent"), "Mozilla/") {
				return false
			}
			page := w.f.version[w.f.active[productionWorker]].files["/index.html"]
			rw.Header().Set("Content-Type", page.kind)
			rw.Write(bytes.Replace(page.data, []byte("</body>"), []byte(`<script src="https://example.com/x.js"></script></body>`), 1))
			return true
		},
		"a missing file": func(rw http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == "/favicon.svg" {
				rw.WriteHeader(404)
			}
			return r.URL.Path == "/favicon.svg"
		},
		"another content type": func(rw http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != "/favicon.svg" {
				return false
			}
			rw.Header().Set("Content-Type", "text/plain")
			rw.Write(w.f.version[w.f.active[productionWorker]].files["/favicon.svg"].data)
			return true
		},
		"noindex on the real page": func(rw http.ResponseWriter, _ *http.Request) bool {
			rw.Header().Set("X-Robots-Tag", "noindex")
			return false
		},
	} {
		w.f.onServe = serve
		_, err = w.do("verify")
		wantError(t, name, err, "isn't this build")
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
