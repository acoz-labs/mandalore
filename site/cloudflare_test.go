package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

const (
	testAccount = "0123456789abcdef0123456789abcdef"
	testToken   = "test-cloudflare-token"
	testZone    = "fedcba9876543210fedcba9876543210"
)

type fakeVersion struct {
	files map[string]fakeFile
	tag   string
	body  map[string]any
}

type fakeFile struct {
	data []byte
	kind string
}

// fakeCloudflare keeps Workers, versions, deployments and domains as the real
// API answers them, and serves the active version of a Worker as a page.
type fakeCloudflare struct {
	t  *testing.T
	mu sync.Mutex

	api     *httptest.Server
	workers map[string]map[string]any // Settings by Worker.
	active  map[string]string
	version map[string]*fakeVersion
	domains []map[string]any
	store   map[string]fakeFile // By hash.
	pending map[string]string   // Manifest path to hash, for the open upload.
	changes []string            // Every request that isn't a GET.
	refuse  string              // "METHOD path-suffix" answered with 403.
	onServe func(http.ResponseWriter, *http.Request) bool
	// Whether an HTML answer of the production site gets Cloudflare's script.
	tagged func(*http.Request) bool
	gone   bool              // Answers nothing more.
	onDone func(call string) // After a change, before its answer.
}

func newFakeCloudflare(t *testing.T) *fakeCloudflare {
	f := &fakeCloudflare{
		t: t, workers: map[string]map[string]any{}, active: map[string]string{}, version: map[string]*fakeVersion{}, tagged: taggedAsLive, store: map[string]fakeFile{},
		domains: []map[string]any{{"id": "aa11", "hostname": "acoz.dev", "service": "acoz-dev", "zone_id": testZone, "zone_name": "acoz.dev"}},
	}
	f.api = httptest.NewServer(http.HandlerFunc(f.serveAPI))
	t.Cleanup(f.api.Close)
	return f
}

func (f *fakeCloudflare) client(worker string) *cloudflare {
	c, err := newCloudflare(f.api.URL+"/v4", testAccount, testToken, worker)
	if err != nil {
		f.t.Fatal(err)
	}
	return c
}

func (f *fakeCloudflare) serveAPI(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.gone {
		panic(http.ErrAbortHandler)
	}
	call := strings.TrimPrefix(r.URL.Path, "/v4/accounts/"+testAccount+"/workers/")
	answer := func(status int, result any, codes ...int) {
		errs := []any{}
		for _, code := range codes {
			errs = append(errs, map[string]any{"code": code, "message": "refused for account " + testAccount})
		}
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]any{"success": len(codes) == 0, "errors": errs, "result": result})
	}
	if r.Method != http.MethodGet {
		f.changes = append(f.changes, r.Method+" "+call)
	}
	if f.refuse != "" && f.refuse == r.Method+" "+call {
		answer(403, nil, 10000)
		return
	}
	bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if want := map[bool]string{true: "upload-token", false: testToken}[call == "assets/upload"]; bearer != want {
		answer(401, nil, 10001)
		return
	}
	var body map[string]any
	if r.Method != http.MethodGet && call != "assets/upload" {
		json.NewDecoder(r.Body).Decode(&body)
	}
	part := strings.Split(call, "/")
	switch {
	case r.Method == "GET" && call == "domains":
		answer(200, f.domains)
	case r.Method == "GET" && part[0] == "domains":
		for _, d := range f.domains {
			if d["id"] == part[1] {
				answer(200, d)
				return
			}
		}
		answer(404, nil, 100114)
	case r.Method == "PUT" && call == "domains":
		body["id"] = "bb22"
		f.domains = append(f.domains, body)
		answer(200, body)
	case r.Method == "DELETE" && part[0] == "domains":
		f.domains = slices.DeleteFunc(f.domains, func(d map[string]any) bool { return d["id"] == part[1] })
		answer(200, nil)
	case r.Method == "GET" && call == "subdomain":
		answer(200, map[string]any{"subdomain": "example"})
	case r.Method == "POST" && call == "workers":
		f.workers[body["name"].(string)] = body
		answer(200, body)
	case part[0] != "assets" && len(part) > 1 && f.workers[part[1]] == nil:
		answer(404, nil, 10007)
	case r.Method == "GET" && part[0] == "workers" && len(part) == 2:
		answer(200, f.workers[part[1]])
	case r.Method == "GET" && len(part) == 4 && part[2] == "versions":
		if v := f.version[part[3]]; v != nil {
			answer(200, map[string]any{"id": part[3], "annotations": map[string]any{"workers/tag": v.tag}})
			return
		}
		answer(404, nil, 10007)
	case r.Method == "POST" && strings.HasSuffix(call, "/assets-upload-session"):
		f.pending = map[string]string{}
		bucket := []string{}
		for path, entry := range body["manifest"].(map[string]any) {
			hash := entry.(map[string]any)["hash"].(string)
			f.pending[path] = hash
			if _, have := f.store[hash]; !have {
				bucket = append(bucket, hash)
			}
		}
		buckets := [][]string{}
		for len(bucket) > 0 {
			n := min(4, len(bucket))
			buckets, bucket = append(buckets, bucket[:n]), bucket[n:]
		}
		answer(201, map[string]any{"jwt": "upload-token", "buckets": buckets})
	case r.Method == "POST" && call == "assets/upload":
		_, options, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		form := multipart.NewReader(r.Body, options["boundary"])
		for {
			file, err := form.NextPart()
			if err != nil {
				break
			}
			raw, _ := io.ReadAll(base64.NewDecoder(base64.StdEncoding, file))
			f.store[file.FormName()] = fakeFile{raw, file.Header.Get("Content-Type")}
		}
		for _, hash := range f.pending {
			if _, have := f.store[hash]; !have {
				answer(202, map[string]any{})
				return
			}
		}
		answer(201, map[string]any{"jwt": "finished-token"})
	case r.Method == "POST" && strings.HasSuffix(call, "/versions"):
		v := &fakeVersion{files: map[string]fakeFile{}, body: body, tag: body["annotations"].(map[string]any)["workers/tag"].(string)}
		for path, hash := range f.pending {
			v.files[path] = f.store[hash]
		}
		id := fmt.Sprintf("%08x-0000-4000-8000-000000000000", len(f.version)+1)
		f.version[id] = v
		answer(200, map[string]any{"id": id})
	case strings.HasSuffix(call, "/deployments") && r.Method == "GET":
		list := []any{}
		if id := f.active[part[1]]; id != "" {
			list = append(list, map[string]any{"versions": []any{map[string]any{"version_id": id, "percentage": 100}}})
		}
		answer(200, map[string]any{"deployments": list})
	case strings.HasSuffix(call, "/deployments"):
		id := body["versions"].([]any)[0].(map[string]any)["version_id"].(string)
		if f.version[id] == nil {
			answer(400, nil, 10021)
			return
		}
		f.active[part[1]] = id
		if f.onDone != nil {
			f.onDone(call)
		}
		answer(200, nil)
	default:
		f.t.Errorf("unexpected call %s %s", r.Method, call)
		answer(404, nil, 7003)
	}
}

// taggedAsLive is what mandalore.acoz.dev did on 2026-12-31: every HTML answer
// has the script unless the request says Accept: */*, as curl does.
func taggedAsLive(r *http.Request) bool { return r.Header.Get("Accept") != "*/*" }

// site serves a Worker's active version. The production one stands behind the
// domain, as a zone with Cloudflare's additions.
func (f *fakeCloudflare) site(worker string) *httptest.Server {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		attached := worker == previewWorker || slices.ContainsFunc(f.domains, func(d map[string]any) bool {
			return d["hostname"] == domain && d["service"] == worker
		})
		v := f.version[f.active[worker]]
		if v == nil || !attached {
			w.WriteHeader(530)
			return
		}
		if f.onServe != nil && f.onServe(w, r) {
			return
		}
		if worker == previewWorker {
			w.Header().Set("X-Robots-Tag", "noindex")
		}
		path, status := r.URL.Path, 200
		if path == "/" {
			path = "/index.html"
		}
		file, ok := v.files[path]
		if !ok {
			file, status = v.files["/404.html"], 404
		}
		data := file.data
		if worker == productionWorker && path == "/robots.txt" {
			data = append([]byte("# Cloudflare's own rules\n\n"), data...)
		}
		if worker == productionWorker && strings.HasPrefix(file.kind, "text/html") && f.tagged(r) {
			data = bytes.Replace(data, []byte("</body>"), []byte(sampleTag(f.t)+"</body>"), 1)
		}
		w.Header().Set("Content-Type", file.kind)
		w.WriteHeader(status)
		w.Write(data)
	}))
	f.t.Cleanup(server.Close)
	return server
}

func TestUploadAndDeploy(t *testing.T) {
	ctx, f := context.Background(), newFakeCloudflare(t)
	s, err := buildSite("..")
	if err != nil {
		t.Fatal(err)
	}
	for _, worker := range []string{previewWorker, productionWorker} {
		c := f.client(worker)
		before := len(f.changes)
		if err := errors.Join(c.ensureWorker(ctx), c.ensureWorker(ctx)); err != nil || len(f.changes) != before+1 {
			t.Fatalf("create, then find: %v, %v", err, f.changes[before:])
		}
		id, err := c.upload(ctx, s, strings.Repeat("a", 40))
		if err != nil {
			t.Fatal(err)
		}
		if f.active[worker] != "" {
			t.Fatal("an upload alone went live")
		}
		if _, err := c.deploy(ctx, id, "", "test"); err != nil {
			t.Fatal(err)
		}
		if got, err := c.active(ctx); got != id || err != nil {
			t.Fatalf("active: %q %v", got, err)
		}
		if deployed, err := c.deploy(ctx, id, "", "test"); err == nil || deployed != deployedNo {
			t.Fatal("deployed over a version that appeared meanwhile")
		}
		v := f.version[id]
		for path, data := range s.files {
			if !bytes.Equal(v.files[path].data, data) || v.files[path].kind != contentType(path) {
				t.Errorf("%s: %s arrived changed", worker, path)
			}
		}
		if _, noindex := v.body["modules"]; noindex != (worker == previewWorker) {
			t.Errorf("%s: noindex rule present: %v", worker, noindex)
		}
		if public := f.workers[worker]["subdomain"].(map[string]any)["enabled"]; public != (worker == previewWorker) {
			t.Errorf("%s: workers.dev address enabled: %v", worker, public)
		}
	}
	f.workers[productionWorker]["subdomain"].(map[string]any)["enabled"] = true
	if err := f.client(productionWorker).ensureWorker(ctx); err == nil {
		t.Error("accepted a production Worker with a workers.dev address")
	}
}

// Whatever the calling code asks, no change leaves for another Worker or
// another domain. Each request here goes straight to the client.
func TestNoChangeLeavesForAnotherTarget(t *testing.T) {
	ctx := context.Background()
	domainBody := func(change func(map[string]any)) map[string]any {
		b := map[string]any{"hostname": domain, "service": productionWorker, "zone_id": testZone, "zone_name": zone, "enabled": true, "previews_enabled": false}
		change(b)
		return b
	}
	create := func(name any, workersDev, previews any) map[string]any {
		return map[string]any{"name": name, "subdomain": map[string]any{"enabled": workersDev, "previews_enabled": previews}}
	}
	type request struct {
		worker, method, path string
		body                 any
	}
	cases := map[string]request{
		"create, production address":          {productionWorker, "POST", "workers", create(productionWorker, true, false)},
		"create, preview addresses":           {productionWorker, "POST", "workers", create(productionWorker, false, true)},
		"create, no address settings":         {productionWorker, "POST", "workers", map[string]any{"name": productionWorker}},
		"create, more settings":               {productionWorker, "POST", "workers", map[string]any{"name": productionWorker, "subdomain": map[string]any{"enabled": false, "previews_enabled": false}, "tags": []string{"x"}}},
		"create, no body":                     {productionWorker, "POST", "workers", nil},
		"delete our Worker":                   {productionWorker, "DELETE", "scripts/" + productionWorker, nil},
		"replace our script":                  {productionWorker, "PUT", "scripts/" + productionWorker, nil},
		"climb out":                           {productionWorker, "POST", "scripts/" + productionWorker + "/../acoz-dev/deployments", nil},
		"escaped climb":                       {productionWorker, "POST", "scripts/" + productionWorker + "%2f..%2facoz-dev/deployments", nil},
		"extra option":                        {productionWorker, "POST", "workers/" + productionWorker + "/versions?deploy=true", nil},
		"files with the main token":           {productionWorker, "POST", "assets/upload?base64=true", nil},
		"another hostname":                    {productionWorker, "PUT", "domains", domainBody(func(b map[string]any) { b["hostname"] = "acoz.dev" })},
		"a hostname beside ours":              {productionWorker, "PUT", "domains", domainBody(func(b map[string]any) { b["hostname"] = "www.mandalore.acoz.dev" })},
		"domain to another Worker":            {productionWorker, "PUT", "domains", domainBody(func(b map[string]any) { b["service"] = "acoz-dev" })},
		"domain, another zone":                {productionWorker, "PUT", "domains", domainBody(func(b map[string]any) { b["zone_name"] = "example.com" })},
		"domain over a DNS record":            {productionWorker, "PUT", "domains", domainBody(func(b map[string]any) { b["override_existing_origin"] = true })},
		"domain from the preview":             {previewWorker, "PUT", "domains", domainBody(func(map[string]any) {})},
		"detach acoz.dev by ID":               {productionWorker, "DELETE", "domains/aa11", nil},
		"detach another domain of our Worker": {productionWorker, "DELETE", "domains/ab77", nil},
		"detach an unknown ID":                {productionWorker, "DELETE", "domains/cc33", nil},
		"detach our domain elsewhere":         {productionWorker, "DELETE", "domains/dd44", nil},
		"detach from the preview":             {previewWorker, "DELETE", "domains/ee55", nil},
		"a client for acoz-dev":               {"acoz-dev", "POST", "scripts/acoz-dev/deployments", nil},
		"a client for no Worker":              {"", "POST", "scripts//deployments", nil},
	}
	for _, own := range []string{productionWorker, previewWorker} {
		for _, other := range []string{"acoz-dev", "unknown", productionWorker, previewWorker} {
			if own == other {
				continue
			}
			cases[own+" client, create "+other] = request{own, "POST", "workers", create(other, own == previewWorker, false)}
			cases[own+" client, upload to "+other] = request{own, "POST", "scripts/" + other + "/assets-upload-session", nil}
			cases[own+" client, version of "+other] = request{own, "POST", "workers/" + other + "/versions", nil}
			cases[own+" client, deploy "+other] = request{own, "POST", "scripts/" + other + "/deployments", nil}
		}
	}
	f := newFakeCloudflare(t)
	f.domains = append(f.domains,
		map[string]any{"id": "ab77", "hostname": "www.mandalore.acoz.dev", "service": productionWorker, "zone_id": testZone, "zone_name": zone},
		map[string]any{"id": "dd44", "hostname": domain, "service": "acoz-dev", "zone_id": testZone, "zone_name": zone},
		map[string]any{"id": "ee55", "hostname": domain, "service": productionWorker, "zone_id": testZone, "zone_name": zone})
	for name, c := range cases {
		if err := f.client(c.worker).call(ctx, "test", c.method, c.path, c.body, nil); err == nil || !strings.Contains(err.Error(), "refused before sending") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(f.changes) > 0 {
		t.Errorf("these left: %v", f.changes)
	}
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("a request left for another host") }))
	defer other.Close()
	r, _ := http.NewRequest("GET", other.URL+"/v4/accounts/"+testAccount+"/workers/domains", nil)
	r.Header.Set("Authorization", "Bearer "+testToken)
	if _, err := f.client(productionWorker).http.Do(r); err == nil {
		t.Error("a request to another host: sent")
	}
	// Go sends Opaque instead of the path when both are set.
	hidden, _ := http.NewRequest("POST", f.api.URL+"/v4/accounts/"+testAccount+"/workers/scripts/"+productionWorker+"/deployments", nil)
	hidden.URL.Opaque = "/v4/accounts/" + testAccount + "/workers/scripts/acoz-dev/deployments"
	hidden.Header.Set("Authorization", "Bearer "+testToken)
	if _, err := f.client(productionWorker).http.Do(hidden); err == nil || len(f.changes) > 0 {
		t.Errorf("another Worker behind our path: %v, %v", err, f.changes)
	}
	// The right one is let through.
	if err := f.client(productionWorker).detach(ctx, "ee55"); err != nil {
		t.Error(err)
	}
}

func TestOnlyOurCredentialAndNoRedirects(t *testing.T) {
	ctx, reached := context.Background(), 0
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached++
		w.Header().Set("Location", r.URL.Path+"/again")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer api.Close()
	c, err := newCloudflare(api.URL, testAccount, testToken, productionWorker)
	if err != nil {
		t.Fatal(err)
	}
	own := "scripts/" + productionWorker + "/deployments"
	for _, bearer := range []string{"another-token", ""} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			err := c.send(ctx, "test", method, own, "application/json", bearer, nil, nil)
			if err == nil || !strings.Contains(err.Error(), "unexpected credential") || reached != 0 {
				t.Errorf("%s with %q: %v, sent %d", method, bearer, err, reached)
			}
		}
	}
	if err := c.call(ctx, "test", http.MethodGet, own, nil, nil); err == nil || !strings.Contains(err.Error(), "HTTP 307") || reached != 1 {
		t.Errorf("a redirect from Cloudflare: %v after %d requests", err, reached)
	}
	reached = 0
	if _, err := readPublished(ctx, api.URL); err == nil || !strings.Contains(err.Error(), "HTTP 307") || reached != 1 {
		t.Errorf("a redirect from GitHub: %v after %d requests", err, reached)
	}
}

func TestErrorsShowCodesAndNoSecret(t *testing.T) {
	f := newFakeCloudflare(t)
	f.refuse = "POST workers"
	err := f.client(productionWorker).ensureWorker(context.Background())
	if err == nil || !strings.Contains(err.Error(), "HTTP 403") || !strings.Contains(err.Error(), "10000") {
		t.Fatalf("got %v", err)
	}
	f.api.Close()
	_, down := f.client(productionWorker).active(context.Background())
	if down == nil {
		t.Fatal("no error from a closed server")
	}
	for _, text := range []string{err.Error(), down.Error()} {
		if strings.Contains(text, testAccount) || strings.Contains(text, testToken) {
			t.Errorf("a secret shows: %s", text)
		}
	}
}
