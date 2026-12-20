package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"html/template"
	"io"
	"net/http"

	"github.com/acoz-labs/mandalore/internal/memory"
)

// chaincodeView is the owner's page for one chain code: its metadata and
// captures, its text as text with a cited range marked, and its snapshot's
// download link. It carries no script.
type chaincodeView struct {
	Style              template.CSS
	ChaincodeID, Title string
	Kind, Origin       string
	OriginURL          string
	Claimed            bool
	Removed            bool
	Download           string
	Captures           []chaincodeCapture
	CaptureCount       int
	HasText            bool
	TextSource         string
	// The text, split at the marked range (Marked empty when none is).
	Before, Marked, After string
	Quote                 string
}

// chaincodeCapture is one capture line on the page.
type chaincodeCapture struct {
	At, URL string
	Claimed bool
	Status  int
}

// chaincodeStyle is the page's whole stylesheet, inlined and allowed by
// its hash, so the page loads nothing else.
const chaincodeStyle = `body{font:16px/1.55 system-ui,sans-serif;max-width:52rem;margin:2rem auto;padding:0 1rem;color:#1d1d1f;background:#fff}
@media (prefers-color-scheme:dark){body{color:#f2f2f2;background:#161616}a{color:#8ab4ff}}
h1{font-size:1.6rem;margin:0 0 1rem}`

// chaincodePolicy allows no script, no connection and nothing loaded:
// only the inline stylesheet, by its hash.
var chaincodePolicy = func() string {
	sum := sha256.Sum256([]byte(chaincodeStyle))
	return "default-src 'none'; script-src 'none'; style-src 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'; " +
		"connect-src 'none'; frame-src 'none'; object-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'"
}()

var chaincodeTemplate = template.Must(template.New("chaincode").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}}</title>
<style>{{.Style}}</style>
</head><body class="chaincode-page"><main>
<h1>{{.Title}}</h1>
<p class="meta"><code>{{.ChaincodeID}}</code> · {{.Kind}} · {{.Origin}}{{if .OriginURL}} from <span class="origin-url">{{.OriginURL}}</span>{{if .Claimed}} (claimed, not verified){{end}}{{end}}</p>
{{if .Removed}}<p class="removed">Content removed. The citations stay; the text and snapshot are gone.</p>
{{else if .Download}}<p><a href="{{.Download}}" download>Download the snapshot</a></p>{{end}}
<h2>Captures ({{.CaptureCount}})</h2>
<ul class="captures">{{range .Captures}}<li>{{.At}}{{if .URL}} · <span class="origin-url">{{.URL}}</span>{{if .Claimed}} (claimed, not verified){{end}}{{end}}{{if .Status}} · HTTP {{.Status}}{{end}}</li>{{end}}</ul>
{{if .HasText}}<h2>{{if eq .TextSource "agent"}}Description (written by an agent){{else}}Extracted text{{end}}</h2>
{{if .Marked}}<p><a href="#cited">Go to the cited passage</a>{{if .Quote}}: “{{.Quote}}”{{end}}</p>{{end}}
<pre class="chaincode-text">{{.Before}}{{if .Marked}}<mark id="cited">{{.Marked}}</mark>{{end}}{{.After}}</pre>{{end}}
</main></body></html>
`))

func renderChaincode(w io.Writer, p chaincodeView) error {
	p.Style = chaincodeStyle
	return chaincodeTemplate.Execute(w, p)
}

// chaincodePage serves /c/<chaincode-id>: the chain code's metadata,
// captures and text as escaped text, with the range of ?cit=<citation-id>
// marked when that citation is of this chain code, and its snapshot's
// download link. Owner session required; no script runs on it.
func (s *Server) chaincodePage(w http.ResponseWriter, r *http.Request, session *ownerSession, id string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if session == nil {
		s.owner.page(w, http.StatusOK, loginPage{})
		return
	}
	g, err := s.findItem(id, "chaincode")
	switch {
	case errors.Is(err, errDuplicateItem):
		http.Error(w, "this chain code ID is in more than one signet this server serves; its page can't be chosen", http.StatusConflict)
		return
	case err != nil:
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	case g == nil:
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	v, err := g.memory.GetChaincode(id, 50, 0, memory.MaxChaincodeTextBytes)
	if err != nil {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	p := chaincodeView{ChaincodeID: id, Title: v.Title, Kind: v.Kind, Origin: v.Origin,
		Removed: v.Removed, CaptureCount: v.CaptureCount, TextSource: v.TextSource}
	if v.OriginURL != nil {
		p.OriginURL = *v.OriginURL
	}
	if v.SHA256 != nil && !v.Removed {
		p.Download = "/b/" + *v.SHA256
	}
	for _, c := range v.Captures {
		line := chaincodeCapture{At: c.At, Claimed: c.Claimed}
		if c.URL != nil {
			line.URL = *c.URL
		}
		if c.Status != nil {
			line.Status = *c.Status
		}
		p.Claimed = p.Claimed || (c.Claimed && line.URL == p.OriginURL)
		p.Captures = append(p.Captures, line)
	}
	if v.Text != nil {
		p.HasText, p.After = true, *v.Text
		if cit := r.URL.Query().Get("cit"); cit != "" && len(cit) <= 64 {
			if c, err := g.memory.CitationByID(cit); err == nil && c.ChaincodeID == id && c.Locator.Start != nil {
				runes := []rune(*v.Text)
				if start, end := *c.Locator.Start, *c.Locator.End; start >= 0 && start < end && end <= len(runes) {
					p.Before, p.Marked, p.After = string(runes[:start]), string(runes[start:end]), string(runes[end:])
					if c.Quote != nil {
						p.Quote = *c.Quote
					}
				}
			}
		}
	}
	var body bytes.Buffer
	if err := renderChaincode(&body, p); err != nil {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", chaincodePolicy)
	s.owner.isolate(h)
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "same-origin")
	_, _ = w.Write(body.Bytes())
}
