package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/signetdb/signettest"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// pageAgent is an MCP client writing records and sources in page tests.
var pageAgent = Client{ID: "page-agent", Name: "Synthetic Agent", Kind: "claude-code", Scope: ScopeReadWrite}

// tool calls a tool on the first signet as pageAgent and returns its result.
func tool(t *testing.T, e *oauthEnv, name string, args any) map[string]any {
	t.Helper()
	raw, _ := json.Marshal(args)
	res := e.server.signets["/mcp"].call(context.Background(), pageAgent, name, raw)
	ok, r, code := envelope(t, textOf(res))
	if !ok {
		t.Fatalf("%s: %s (%s)", name, code, textOf(res))
	}
	return r
}

func get(t *testing.T, c *http.Client, path string, header ...string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, publicURL+path, nil)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(body)
}

func orchard() memory.Scope { return memory.Scope{Kind: "project", ID: "orchard"} }

// A chain code's title and text holding script payloads show as literal
// text on its page (rows 53–56 of the hostile table).
func TestHostileTextOnThePage(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "pagehostile")
	e := startOAuth(t, sig)
	payload := `<script>fetch('/canary/s/53')</script><img src=x onerror="fetch('/canary/s/53')"><a href="javascript:fetch(1)">x</a>`
	r := tool(t, e, "chaincode_capture", map[string]any{"request_id": "page-hostile-000002", "content": base64.StdEncoding.EncodeToString([]byte(payload)),
		"media_type": "text/plain", "title": payload})
	e.enrollOwner(t)
	_, page := get(t, e.browser, "/c/"+r["chaincode_id"].(string))
	if strings.Contains(page, "<script>fetch") || strings.Contains(page, "<img") || strings.Contains(page, `href="javascript`) || strings.Count(page, "&lt;script&gt;fetch") < 2 {
		t.Fatalf("hostile text reached the page as markup")
	}
}

// A revoked session is refused on every page: the source page shows the
// sign-in page again, and a stored file answers 401.
func TestRevokedSessionIsRefused(t *testing.T) {
	sig := testfixture.NewServerSignet(t, "pagerevoke")
	e := startOAuth(t, sig)
	c := tool(t, e, "chaincode_capture", map[string]any{"request_id": "page-revoke-0000001", "content": base64.StdEncoding.EncodeToString([]byte("Graft in spring.")),
		"media_type": "text/plain"})
	page, file := "/c/"+c["chaincode_id"].(string), "/b/"+c["sha256"].(string)
	e.enrollOwner(t)
	if _, body := get(t, e.browser, page); strings.Contains(body, `id="login"`) {
		t.Fatal("control: the source page didn't open signed in")
	}
	if r, _ := get(t, e.browser, file); r.StatusCode != http.StatusOK {
		t.Fatalf("control: the stored file: %d", r.StatusCode)
	}
	if _, err := e.server.state.DB.Writer.Exec("DELETE FROM owner_sessions"); err != nil {
		t.Fatal(err)
	}
	if _, body := get(t, e.browser, page); !strings.Contains(body, `id="login"`) {
		t.Error("the source page opened with a revoked session")
	}
	if r, _ := get(t, e.browser, file); r.StatusCode != http.StatusUnauthorized {
		t.Errorf("the stored file with a revoked session: %d", r.StatusCode)
	}
}

// Stored files: the four raster types inline by their own bytes; anything
// else, SVG included, is a download; every response is inert.
func TestBlobDownloads(t *testing.T) {
	signettest.PlantsWrites(t)
	sig := testfixture.NewServerSignet(t, "pageblobs")
	e := startOAuth(t, sig)
	e.enrollOwner(t)
	store, _ := e.server.signets["/mcp"].memory.Store()
	put := func(data []byte) string {
		var hash string
		actor := "Synthetic Owner"
		if _, err := store.DB().Write(context.Background(), signetdb.Provenance{DeviceID: e.server.signets["/mcp"].device, Actor: &actor, Via: signetdb.ViaCLI}, func(w *signetdb.Tx) error {
			var err error
			hash, err = w.PutBlob(data)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return hash
	}
	for name, c := range map[string]struct {
		data   []byte
		inline string
	}{
		"png":  {[]byte("\x89PNG\r\n\x1a\nrest"), "image/png"},
		"jpeg": {[]byte("\xff\xd8\xffrest"), "image/jpeg"},
		"gif":  {[]byte("GIF89arest"), "image/gif"},
		"webp": {[]byte("RIFF\x00\x00\x00\x00WEBPrest"), "image/webp"},
		"svg":  {[]byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`), ""},
		"html": {[]byte(`<html><script>alert(1)</script>`), ""},
	} {
		r, _ := get(t, e.browser, "/b/"+put(c.data))
		h := r.Header
		if r.StatusCode != 200 || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Content-Security-Policy") != filePolicy || h.Get("Cross-Origin-Resource-Policy") != "same-origin" {
			t.Errorf("%s: %d %v", name, r.StatusCode, h)
		}
		if c.inline != "" && (h.Get("Content-Type") != c.inline || h.Get("Content-Disposition") != "") {
			t.Errorf("%s inline: %v", name, h)
		}
		if c.inline == "" && (h.Get("Content-Type") != "application/octet-stream" || !strings.HasPrefix(h.Get("Content-Disposition"), "attachment")) {
			t.Errorf("%s download: %v", name, h)
		}
	}
	if r, _ := get(t, e.browser, "/b/"+strings.Repeat("0", 64)); r.StatusCode != http.StatusNotFound {
		t.Errorf("unknown blob: %d", r.StatusCode)
	}
}
