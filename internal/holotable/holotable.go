// Package holotable renders a puck's page for the owner's browser and
// serves its assets (docs/design/3.0/07-pucks-and-holotable.md). A puck
// is one Excalidraw board (#419); signet text on the page (the title) is a
// text value the template escapes. The page runs only Mandalore's own
// script, loaded by nonce.
package holotable

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"path"
	"strings"
)

//go:embed assets
var assetFS embed.FS

// contentTypes is the fixed table an asset's Content-Type comes from, by
// extension; a file with any other extension is never embedded or served.
var contentTypes = map[string]string{
	".js":    "text/javascript; charset=utf-8",
	".css":   "text/css; charset=utf-8",
	".woff2": "font/woff2",
	".json":  "application/json",
	".png":   "image/png",
}

// Asset is one embedded file.
type Asset struct {
	Data        []byte
	ContentType string
}

// Assets are the page's files, by name, and their digest: the first 16 hex
// digits of the SHA-256 of SHA256SUMS, which names the path
// (/h/<digest>/<name>) so a changed asset gets a new URL.
type Assets struct {
	Files  map[string]Asset
	Digest string
}

// sumsFile lists every served asset with its SHA-256 (bin/vendor-holotable
// writes it; bin/check-holotable-assets checks it in bin/ci).
const sumsFile = "SHA256SUMS"

// LoadAssets reads the embedded assets: exactly the files SHA256SUMS
// lists, each matching its sum. It refuses a missing, changed or unlisted
// file, and an extension not in the content-type table.
func LoadAssets() (*Assets, error) { return loadAssets(assetFS, "assets") }

func loadAssets(fsys fs.FS, dir string) (*Assets, error) {
	sums, err := fs.ReadFile(fsys, dir+"/"+sumsFile)
	if err != nil {
		return nil, fmt.Errorf("assets: %w", err)
	}
	listed := map[string]string{}
	for _, line := range strings.Split(strings.TrimSuffix(string(sums), "\n"), "\n") {
		sum, name, ok := strings.Cut(line, "  ")
		if !ok || len(sum) != 64 || name == "" || listed[name] != "" {
			return nil, fmt.Errorf("assets: bad %s line %q", sumsFile, line)
		}
		listed[name] = sum
	}
	a := &Assets{Files: map[string]Asset{}}
	err = fs.WalkDir(fsys, dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		name := strings.TrimPrefix(p, dir+"/")
		if name == sumsFile {
			return nil
		}
		want, ok := listed[name]
		if !ok {
			return fmt.Errorf("assets: %s isn't in %s", name, sumsFile)
		}
		ct, ok := contentTypes[path.Ext(name)]
		if !ok {
			return fmt.Errorf("assets: %s: no content type for its extension", name)
		}
		data, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != want {
			return fmt.Errorf("assets: %s doesn't match %s", name, sumsFile)
		}
		a.Files[name] = Asset{Data: data, ContentType: ct}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for name := range listed {
		if _, ok := a.Files[name]; !ok {
			return nil, fmt.Errorf("assets: %s is listed but missing", name)
		}
	}
	sum := sha256.Sum256(sums)
	a.Digest = hex.EncodeToString(sum[:])[:16]
	return a, nil
}

// Base is the assets' path prefix.
func (a *Assets) Base() string { return "/h/" + a.Digest + "/" }

// Block is a board block as the page shows it.
type Block struct {
	ID, Type, Version, Position string
	// Elements is the board's count of live elements.
	Elements int
}

// Page is a puck page's data.
type Page struct {
	Nonce, CSRF, AssetBase string
	PuckID, Title          string
	Archived               bool
	Seq                    int64
	Blocks                 []Block
}

// ChaincodePage is the owner's page for one chain code: its metadata and
// captures, its text as text with a cited range marked, and its snapshot's
// download link. It carries no script.
type ChaincodePage struct {
	AssetBase          string
	ChaincodeID, Title string
	Kind, Origin       string
	OriginURL          string
	Claimed            bool
	Removed            bool
	Download           string
	Captures           []ChaincodeCapture
	CaptureCount       int
	HasText            bool
	TextSource         string
	// The text, split at the marked range (Marked empty when none is).
	Before, Marked, After string
	Quote                 string
}

// ChaincodeCapture is one capture line on the page.
type ChaincodeCapture struct {
	At, URL string
	Claimed bool
	Status  int
}

// RenderChaincode writes a chain-code page.
func RenderChaincode(w io.Writer, p ChaincodePage) error { return chaincodePage.Execute(w, p) }

// Render writes a puck page.
func Render(w io.Writer, p Page) error { return page.Execute(w, p) }

var chaincodePage = template.Must(template.New("chaincode").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}}</title>
<link rel="stylesheet" href="{{.AssetBase}}page.css">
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

var page = template.Must(template.New("page").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="csrf-token" content="{{.CSRF}}">
<title>{{.Title}}</title>
<link rel="stylesheet" href="{{.AssetBase}}page.css">
</head><body class="puck-page">
<main id="puck" data-puck="{{.PuckID}}" data-seq="{{.Seq}}">
<header><h1 id="title">{{.Title}}</h1>{{if .Archived}}<p class="archived" id="archived">Archived</p>{{end}}</header>
<div id="blocks">{{range .Blocks}}{{template "block" .}}{{end}}</div>
</main>
<p id="status" role="status"></p>
<script src="{{.AssetBase}}page.js" nonce="{{.Nonce}}"></script>
</body></html>
{{define "block"}}<section class="block block-{{.Type}}" data-block="{{.ID}}" data-type="{{.Type}}" data-version="{{.Version}}" data-position="{{.Position}}">
{{if eq .Type "board"}}<div class="board"><p class="board-note">Loading the board ({{.Elements}} elements)…</p></div>
{{end}}</section>{{end}}`))
