package adoption

import (
	"encoding/base64"
	"encoding/pem"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// An HTTPS source's token reaches the server as the Basic header Git
// hosts accept (the token user and the token), from the variable the
// configuration names; a redirect is never followed, so the header never
// reaches another host (plan, deviation on Git credentials).
func TestHTTPSTokenHeaderAndNoRedirects(t *testing.T) {
	// Git's own HTTP backend, installed with Git: without it this proof
	// would be missing, so the test fails rather than skips.
	execPath, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Fatalf("git --exec-path: %v", err)
	}
	backend := filepath.Join(strings.TrimSpace(string(execPath)), "git-http-backend")
	if _, err := os.Stat(backend); err != nil {
		t.Fatalf("git-http-backend isn't installed: %v", err)
	}
	dir, commit := repo(t, map[string]string{"a.md": "served over HTTPS"})
	project := t.TempDir()
	testfixture.Git(t, dir, "init", "--quiet", "--bare", "--initial-branch=main", filepath.Join(project, "docs.git"))
	testfixture.Git(t, dir, "push", "--quiet", "file://"+filepath.Join(project, "docs.git"), "main")
	testfixture.Git(t, filepath.Join(project, "docs.git"), "config", "uploadpack.allowAnySHA1InWant", "true")

	var mu sync.Mutex
	var headers []string
	git := &cgi.Handler{Path: backend, Env: []string{"GIT_PROJECT_ROOT=" + project, "GIT_HTTP_EXPORT_ALL=1"}}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		headers = append(headers, r.Header.Get("Authorization"))
		mu.Unlock()
		git.ServeHTTP(w, r)
	}))
	defer srv.Close()
	redirect := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+r.URL.RequestURI(), http.StatusFound)
	}))
	defer redirect.Close()
	// Trust the test servers' certificate, for this test only.
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	testFlags = []string{"-c", "http.sslCAInfo=" + ca}
	t.Cleanup(func() { testFlags = nil })
	t.Setenv("SYNTHETIC_DOCS_TOKEN", "synthetic-token-value")

	f := newFixture(t, "unused")
	f.addSource(t, memory.AdoptionSource{ID: "docs", Adapter: "git", Mode: "legacy", Locator: srv.URL + "/docs.git", PinAlgorithm: "git-sha1", Pin: commit})
	f.addSource(t, memory.AdoptionSource{ID: "moved", Adapter: "git", Mode: "legacy", Locator: redirect.URL + "/docs.git", PinAlgorithm: "git-sha1", Pin: commit})
	m := f.manager(t, gitAdapters(t), nil)
	m.Local = func(string) Local { return Local{HTTPSTokenEnv: "SYNTHETIC_DOCS_TOKEN"} }
	if c, err := m.Sync(bg, "docs"); err != nil || c.Upserted != 1 {
		t.Fatalf("sync over HTTPS: %+v %v", c, err)
	}
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:synthetic-token-value"))
	mu.Lock()
	if len(headers) == 0 {
		t.Fatal("the server saw no request")
	}
	for _, h := range headers {
		if h != want {
			t.Fatalf("Authorization %q, want %q", h, want)
		}
	}
	seen := len(headers)
	mu.Unlock()
	if _, err := m.Sync(bg, "moved"); err == nil {
		t.Fatal("a redirected fetch succeeded")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(headers) != seen {
		t.Fatalf("the redirect was followed: %d more requests reached its target", len(headers)-seen)
	}
	if _, last, _ := f.store.AdoptionSummary("moved"); last.Error != CodeUnavailable {
		t.Fatalf("run: %+v", last)
	}
	// A token user from the configuration replaces the default.
	m.Local = func(string) Local { return Local{HTTPSTokenEnv: "SYNTHETIC_DOCS_TOKEN", HTTPSTokenUser: "oauth2"} }
	h, err := basicHeader(m.Local("docs"))
	if err != nil || h != "Authorization: Basic "+base64.StdEncoding.EncodeToString([]byte("oauth2:synthetic-token-value")) {
		t.Fatalf("%q %v", h, err)
	}
	t.Setenv("SYNTHETIC_DOCS_TOKEN", "")
	if _, err := basicHeader(m.Local("docs")); err == nil {
		t.Fatal("an unset token variable was accepted")
	}
}
