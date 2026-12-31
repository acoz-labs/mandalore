package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	productionWorker = "mandalore-page"
	previewWorker    = "mandalore-page-preview"
	zone             = "acoz.dev"
	cloudflareAPI    = "https://api.cloudflare.com/client/v4"
	maxAnswer        = 8 << 20
)

// checkWorker and checkDomain are the first of two target checks. The account
// holds other Workers, acoz.dev's among them. The second is guard, below.
func checkWorker(name string, allowed ...string) error {
	if name == "" {
		return fmt.Errorf("--worker is required: %s", strings.Join(allowed, " or "))
	}
	if !slices.Contains(allowed, name) {
		return fmt.Errorf("refusing to change the Worker %q: this command changes only %s", name, strings.Join(allowed, " or "))
	}
	return nil
}

func checkDomain(name string) error {
	if name != domain {
		return fmt.Errorf("refusing to change the domain %q: only %s", name, domain)
	}
	return nil
}

// guard is the last thing a Cloudflare request passes before it is sent. It
// reads the request as built, whatever the calling code meant, and refuses
// any change that isn't to its own Worker or to our domain on it.
type guard struct {
	base    http.RoundTripper
	api     *url.URL
	account string
	worker  string
	token   string

	mu      sync.Mutex
	uploads map[string]bool // Upload tokens Cloudflare issued for our Worker.
}

var (
	accountID = regexp.MustCompile(`^[0-9a-f]{32}$`)
	objectID  = regexp.MustCompile(`^[0-9a-f-]{1,64}$`)
)

func (g *guard) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := g.check(r); err != nil {
		if r.Body != nil {
			r.Body.Close()
		}
		return nil, err
	}
	return g.base.RoundTrip(r)
}

func (g *guard) check(r *http.Request) error {
	refuse := func(why string) error {
		return fmt.Errorf("refused before sending: %s %s: %s", r.Method, strings.ReplaceAll(r.URL.Path, g.account, "ACCOUNT"), why)
	}
	if g.worker != productionWorker && g.worker != previewWorker {
		return refuse(fmt.Sprintf("%q isn't one of this page's Workers", g.worker))
	}
	if !accountID.MatchString(g.account) {
		return refuse("the account ID isn't valid")
	}
	if r.URL.Scheme != g.api.Scheme || r.URL.Host != g.api.Host || (r.Host != "" && r.Host != g.api.Host) || r.URL.User != nil || r.URL.Opaque != "" {
		return refuse("not Cloudflare's API")
	}
	workers := g.api.Path + "/accounts/" + g.account + "/workers/"
	call, ok := strings.CutPrefix(r.URL.Path, workers)
	if !ok || r.URL.EscapedPath() != r.URL.Path || path.Clean(r.URL.Path) != r.URL.Path {
		return refuse("not a Workers call on this account")
	}
	bearer, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if r.Method == http.MethodPost && call == "assets/upload" {
		g.mu.Lock()
		defer g.mu.Unlock()
		if bearer == g.token || !g.uploads[bearer] {
			return refuse("files go only with an upload token issued for this Worker")
		}
		if r.URL.RawQuery != "base64=true" {
			return refuse("unexpected options")
		}
		return nil
	}
	if bearer != g.token {
		return refuse("unexpected credential")
	}
	if r.Method == http.MethodGet {
		return nil
	}
	if r.URL.RawQuery != "" {
		return refuse("unexpected options")
	}
	switch {
	case r.Method == http.MethodPost && call == "workers":
		body, err := sentObject(r)
		if err != nil {
			return refuse(err.Error())
		}
		subdomain, _ := body["subdomain"].(map[string]any)
		if len(body) != 2 || body["name"] != g.worker {
			return refuse("the body must create only " + g.worker)
		}
		if len(subdomain) != 2 || subdomain["enabled"] != (g.worker == previewWorker) || subdomain["previews_enabled"] != false {
			return refuse("the body must keep the Worker's public addresses as planned")
		}
		return nil
	case r.Method == http.MethodPost && slices.Contains([]string{
		"scripts/" + g.worker + "/assets-upload-session",
		"workers/" + g.worker + "/versions",
		"scripts/" + g.worker + "/deployments",
	}, call):
		return nil
	case r.Method == http.MethodPut && call == "domains":
		body, err := sentObject(r)
		if err != nil {
			return refuse(err.Error())
		}
		zoneID, _ := body["zone_id"].(string)
		if g.worker != productionWorker || len(body) != 6 || body["service"] != productionWorker || body["hostname"] != domain ||
			body["zone_name"] != zone || !objectID.MatchString(zoneID) || body["enabled"] != true || body["previews_enabled"] != false {
			return refuse("the body must attach only " + domain + " to " + productionWorker)
		}
		return nil
	case r.Method == http.MethodDelete && strings.HasPrefix(call, "domains/"):
		id := strings.TrimPrefix(call, "domains/")
		if g.worker != productionWorker || !objectID.MatchString(id) {
			return refuse("only " + productionWorker + "'s own domain can be detached")
		}
		// The ID says nothing by itself: read what it stands for now.
		held, err := g.readDomain(r, id)
		if err != nil {
			return refuse("couldn't read what this ID stands for: " + err.Error())
		}
		if held.ID != id || held.Hostname != domain || held.Service != productionWorker {
			return refuse("this ID isn't " + domain + " on " + productionWorker)
		}
		return nil
	}
	return refuse("not a change this program makes")
}

func (g *guard) readDomain(change *http.Request, id string) (attached, error) {
	r, err := http.NewRequestWithContext(change.Context(), http.MethodGet, change.URL.String(), nil)
	if err != nil {
		return attached{}, err
	}
	r.Header.Set("Authorization", "Bearer "+g.token)
	response, err := g.base.RoundTrip(r)
	if err != nil {
		return attached{}, errors.New("no answer")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return attached{}, fmt.Errorf("HTTP %d", response.StatusCode)
	}
	var answer struct{ Result attached }
	err = json.NewDecoder(io.LimitReader(response.Body, maxAnswer)).Decode(&answer)
	return answer.Result, err
}

// sentObject decodes the body the request will send, leaving it unread.
func sentObject(r *http.Request) (map[string]any, error) {
	if r.GetBody == nil {
		return nil, errors.New("the body can't be checked")
	}
	body, err := r.GetBody()
	if err != nil {
		return nil, errors.New("the body can't be checked")
	}
	defer body.Close()
	var object map[string]any
	if err := json.NewDecoder(io.LimitReader(body, 1<<20)).Decode(&object); err != nil {
		return nil, errors.New("the body isn't a JSON object")
	}
	return object, nil
}

func (g *guard) allowUpload(token string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.uploads[token] = true
}

// cloudflare changes one Worker, named when it is made.
type cloudflare struct {
	guard *guard
	http  *http.Client
}

func newCloudflare(api, account, token, worker string) (*cloudflare, error) {
	u, err := url.Parse(api)
	if err != nil {
		return nil, err
	}
	g := &guard{base: http.DefaultTransport, api: u, account: account, worker: worker, token: token, uploads: map[string]bool{}}
	return &cloudflare{guard: g, http: &http.Client{
		Transport:     g,
		Timeout:       2 * time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// apiError is a refusal from Cloudflare, with its own codes and words and
// nothing of the request's.
type apiError struct {
	what   string
	Status int
	Codes  []int
	text   string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("Cloudflare refused to %s: HTTP %d, error codes %v: %s", e.what, e.Status, e.Codes, e.text)
}

// call sends one request and decodes its result.
func (c *cloudflare) call(ctx context.Context, what, method, path string, body, result any) error {
	var sent io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		sent = bytes.NewReader(b)
	}
	return c.send(ctx, what, method, path, "application/json", c.guard.token, sent, result)
}

func (c *cloudflare) send(ctx context.Context, what, method, path, kind, bearer string, body io.Reader, result any) error {
	r, err := http.NewRequestWithContext(ctx, method, c.guard.api.String()+"/accounts/"+c.guard.account+"/workers/"+path, body)
	if err != nil {
		return fmt.Errorf("cannot %s: invalid request", what)
	}
	r.Header.Set("Authorization", "Bearer "+bearer)
	if body != nil {
		r.Header.Set("Content-Type", kind)
	}
	response, err := c.http.Do(r)
	if err != nil {
		// A *url.Error's text holds the address, and so the account ID.
		var failed *url.Error
		if errors.As(err, &failed) {
			err = failed.Err
		}
		return fmt.Errorf("cannot %s: %s", what, c.clean(err.Error()))
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxAnswer))
	if err != nil {
		return fmt.Errorf("cannot %s: the answer was cut off", what)
	}
	var answer struct {
		Success bool
		Errors  []struct {
			Code    int
			Message string
		}
		Result json.RawMessage
	}
	decoded := json.Unmarshal(raw, &answer)
	if response.StatusCode/100 != 2 || decoded != nil || !answer.Success {
		refused := &apiError{what: what, Status: response.StatusCode}
		var texts []string
		for _, e := range answer.Errors {
			refused.Codes = append(refused.Codes, e.Code)
			texts = append(texts, e.Message)
		}
		refused.text = c.clean(strings.Join(texts, "; "))
		return refused
	}
	if result != nil {
		if err := json.Unmarshal(answer.Result, result); err != nil {
			return fmt.Errorf("cannot %s: unexpected answer", what)
		}
	}
	return nil
}

// clean keeps the credential, the account and any upload token out of a
// message, and drops control characters.
func (c *cloudflare) clean(text string) string {
	c.guard.mu.Lock()
	defer c.guard.mu.Unlock()
	hide := []string{c.guard.token, c.guard.account}
	for token := range c.guard.uploads {
		hide = append(hide, token)
	}
	for _, secret := range hide {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, "[hidden]")
		}
	}
	return strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f || r == 0x2028 || r == 0x2029 {
			return ' '
		}
		return r
	}, text)
}

func notFound(err error) bool {
	var refused *apiError
	return errors.As(err, &refused) && refused.Status == http.StatusNotFound
}

// ensureWorker creates the Worker when it doesn't exist, with its public
// addresses set from the start, and refuses one whose addresses changed.
func (c *cloudflare) ensureWorker(ctx context.Context) error {
	name, public := c.guard.worker, c.guard.worker == previewWorker
	var found struct {
		Name      string
		Subdomain struct {
			Enabled         bool
			PreviewsEnabled bool `json:"previews_enabled"`
		}
	}
	err := c.call(ctx, "read the Worker "+name, http.MethodGet, "workers/"+name, nil, &found)
	if notFound(err) {
		body := map[string]any{"name": name, "subdomain": map[string]any{"enabled": public, "previews_enabled": false}}
		return c.call(ctx, "create the Worker "+name, http.MethodPost, "workers", body, nil)
	}
	if err != nil {
		return err
	}
	if found.Name != name || found.Subdomain.Enabled != public || found.Subdomain.PreviewsEnabled {
		return fmt.Errorf("the Worker %s exists, but its workers.dev or preview address settings aren't the planned ones", name)
	}
	return nil
}

// upload sends the files and creates a version. The version serves nothing
// until deploy.
func (c *cloudflare) upload(ctx context.Context, s site, commit string) (string, error) {
	name := c.guard.worker
	type file struct {
		Hash string `json:"hash"`
		Size int    `json:"size"`
	}
	manifest, byHash := map[string]file{}, map[string]string{}
	for _, p := range s.paths() {
		// The type is part of the hash, as Cloudflare keeps it with the file.
		hash := sum(append([]byte(contentType(p)+"\n"), s.files[p]...))[:32]
		manifest[p], byHash[hash] = file{hash, len(s.files[p])}, p
	}
	var session struct {
		JWT     string
		Buckets [][]string
	}
	if err := c.call(ctx, "start the file upload", http.MethodPost, "scripts/"+name+"/assets-upload-session", map[string]any{"manifest": manifest}, &session); err != nil {
		return "", err
	}
	if session.JWT == "" {
		return "", errors.New("cannot upload the files: Cloudflare gave no upload token")
	}
	c.guard.allowUpload(session.JWT)
	done := session.JWT
	if len(session.Buckets) > 0 {
		done = ""
	}
	for _, bucket := range session.Buckets {
		var form bytes.Buffer
		w := multipart.NewWriter(&form)
		for _, hash := range bucket {
			p, ok := byHash[hash]
			if !ok {
				return "", errors.New("cannot upload the files: Cloudflare asked for one that isn't in this build")
			}
			part, err := w.CreatePart(textproto.MIMEHeader{
				"Content-Disposition": {fmt.Sprintf(`form-data; name=%q; filename=%q`, hash, hash)},
				"Content-Type":        {contentType(p)},
			})
			if err != nil {
				return "", err
			}
			if _, err := io.WriteString(part, base64.StdEncoding.EncodeToString(s.files[p])); err != nil {
				return "", err
			}
		}
		if err := w.Close(); err != nil {
			return "", err
		}
		var answer struct{ JWT string }
		if err := c.send(ctx, "upload the files", http.MethodPost, "assets/upload?base64=true", w.FormDataContentType(), session.JWT, bytes.NewReader(form.Bytes()), &answer); err != nil {
			return "", err
		}
		if answer.JWT != "" {
			c.guard.allowUpload(answer.JWT)
			done = answer.JWT
		}
	}
	if done == "" {
		return "", errors.New("cannot upload the files: Cloudflare didn't confirm that it has them all")
	}
	config := map[string]any{"html_handling": "auto-trailing-slash"}
	if _, ok := s.files["/404.html"]; ok {
		config["not_found_handling"] = "404-page"
	}
	version := map[string]any{
		"compatibility_date": "2026-12-01",
		"assets":             map[string]any{"jwt": done, "config": config},
		"annotations": map[string]any{
			"workers/tag":     commit,
			"workers/message": "Mandalore page showing " + s.releases[0].Version + ", from commit " + commit,
		},
	}
	if name == previewWorker {
		version["modules"] = []any{map[string]any{
			"name": "_headers", "content_type": "text/plain",
			"content_base64": base64.StdEncoding.EncodeToString([]byte("/*\n  X-Robots-Tag: noindex\n")),
		}}
	}
	var made struct{ ID string }
	if err := c.call(ctx, "create a version", http.MethodPost, "workers/"+name+"/versions", version, &made); err != nil {
		return "", err
	}
	if !objectID.MatchString(made.ID) {
		return "", errors.New("cannot create a version: unexpected answer")
	}
	return made.ID, nil
}

// active is the version that serves every request, or "" before the first
// deployment.
func (c *cloudflare) active(ctx context.Context) (string, error) {
	var answer struct {
		Deployments []struct {
			Versions []struct {
				ID         string `json:"version_id"`
				Percentage float64
			}
		}
	}
	err := c.call(ctx, "read the active version", http.MethodGet, "scripts/"+c.guard.worker+"/deployments", nil, &answer)
	if notFound(err) || (err == nil && len(answer.Deployments) == 0) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	versions := answer.Deployments[0].Versions
	if len(versions) != 1 || versions[0].Percentage != 100 {
		return "", errors.New("the active deployment is split between versions, which this program never does; settle it in the dashboard first")
	}
	return versions[0].ID, nil
}

// commitOf is the commit a version was built from, as upload recorded it.
func (c *cloudflare) commitOf(ctx context.Context, version string) (string, error) {
	if !objectID.MatchString(version) {
		return "", fmt.Errorf("%q isn't a version ID", version)
	}
	var answer struct{ Annotations map[string]string }
	if err := c.call(ctx, "read the version "+version, http.MethodGet, "workers/"+c.guard.worker+"/versions/"+version, nil, &answer); err != nil {
		return "", err
	}
	return answer.Annotations["workers/tag"], nil
}

// Whether a run's version took over, as far as it could tell.
const (
	deployedNo      = "no"
	deployedYes     = "yes"
	deployedUnknown = "unknown"
)

// deploy sends every request to a version, unless another deployment was made
// since from was read. With an error it still says whether the version took
// over: an answer can be lost, or the run stopped, after Cloudflare acted.
func (c *cloudflare) deploy(ctx context.Context, version, from, message string) (deployed string, err error) {
	now, err := c.active(ctx)
	if err != nil {
		return deployedNo, err
	}
	if now != from {
		return deployedNo, fmt.Errorf("someone else deployed meanwhile: the active version is %q, not %q; nothing was switched", now, from)
	}
	err = c.call(ctx, "deploy the version", http.MethodPost, "scripts/"+c.guard.worker+"/deployments", map[string]any{
		"strategy":    "percentage",
		"versions":    []any{map[string]any{"version_id": version, "percentage": 100}},
		"annotations": map[string]any{"workers/message": message},
	}, nil)
	var refused *apiError
	switch {
	case err == nil:
		return deployedYes, nil
	case errors.As(err, &refused) && refused.Status/100 == 4:
		return deployedNo, err
	}
	after, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if now, readErr := c.active(after); readErr == nil && now == version {
		return deployedYes, err
	}
	// The old version still being active proves nothing: the request may land yet.
	return deployedUnknown, err
}

type attached struct {
	ID       string
	Hostname string
	Service  string
	ZoneID   string `json:"zone_id"`
	ZoneName string `json:"zone_name"`
}

// domains lists the account's Worker domains. They also give the zone's ID,
// which the zone API would need another permission for.
func (c *cloudflare) domains(ctx context.Context) (ours *attached, zoneID string, err error) {
	var all []attached
	if err := c.call(ctx, "list the Worker domains", http.MethodGet, "domains", nil, &all); err != nil {
		return nil, "", err
	}
	for i, d := range all {
		if d.ZoneName == zone {
			zoneID = d.ZoneID
		}
		if d.Hostname == domain {
			ours = &all[i]
		}
	}
	return ours, zoneID, nil
}

func (c *cloudflare) attach(ctx context.Context, zoneID string) error {
	return c.call(ctx, "attach "+domain, http.MethodPut, "domains", map[string]any{
		"hostname": domain, "service": productionWorker, "zone_id": zoneID, "zone_name": zone,
		"enabled": true, "previews_enabled": false,
	}, nil)
}

func (c *cloudflare) detach(ctx context.Context, id string) error {
	return c.call(ctx, "detach "+domain, http.MethodDelete, "domains/"+id, nil, nil)
}

// previewAddress is the preview Worker's workers.dev address.
func (c *cloudflare) previewAddress(ctx context.Context) (string, error) {
	var answer struct{ Subdomain string }
	if err := c.call(ctx, "read the workers.dev name", http.MethodGet, "subdomain", nil, &answer); err != nil {
		return "", err
	}
	if !regexp.MustCompile(`^[a-z0-9-]{1,63}$`).MatchString(answer.Subdomain) {
		return "", errors.New("cannot read the workers.dev name: unexpected answer")
	}
	return "https://" + previewWorker + "." + answer.Subdomain + ".workers.dev", nil
}
