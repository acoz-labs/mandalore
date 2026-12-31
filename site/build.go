package main

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	domain  = "mandalore.acoz.dev"
	address = "https://" + domain
)

//go:embed page
var page embed.FS

// The owner's setup prompt, byte for byte (its sha256 is in build_test.go).
const setupPrompt = `Connect to my Mandalore memory server at <your MCP URL> (add it to this project's MCP configuration if it isn't there yet), then fit yourself to it. Call creed_get, read the Creed, look at how this harness can be configured (hooks, settings, instruction files), and wire each duty in the Creed to this harness's own mechanism, passing the Creed's version where it asks for it. Where a hook calls a Mandalore tool, use the harness's own way of calling MCP tools from hooks if it has one, so the hook shares this connection and its sign-in; write your own client only if it doesn't. Duties left to instructions should say exactly when to act: for example, prime the bounty as soon as the work is about one. Write all configuration at project level, not user level, unless I tell you otherwise. When you're done, call signet_status to check, then tell me what you set up for each duty, and what you couldn't set up and why.`

const migrateCommands = `mandalore migrate from-2x --config <your config> --slug <store name> --to <new folder>
mandalore migrate verify <new folder>`

// site is a whole build: every file by its path on the server.
type site struct {
	files    map[string][]byte
	releases []release
	undated  []string
}

func (s site) paths() []string { return slices.Sorted(maps.Keys(s.files)) }

func contentType(path string) string {
	switch filepath.Ext(path) {
	case ".html":
		return "text/html; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".png":
		return "image/png"
	case ".ttf":
		return "font/ttf"
	case ".xml":
		return "application/xml"
	case ".txt":
		return "text/plain; charset=utf-8"
	}
	return ""
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// buildSite makes the whole site from the release notes under root and the
// files compiled into this program. It uses no network, clock or environment,
// so one commit always gives the same bytes.
func buildSite(root string) (site, error) {
	dated, undated, err := readReleases(filepath.Join(root, "docs", "releases"))
	if err != nil {
		return site{}, err
	}
	s := site{files: map[string][]byte{}, releases: dated, undated: undated}
	current := dated[0].Version
	docs := repository + "/blob/v" + current + "/docs/"
	data := map[string]any{
		"Address": address, "Releases": dated, "SetupPrompt": setupPrompt, "MigrateCommands": migrateCommands,
		"Install": map[string]string{
			"Command":         "sh install.sh " + current,
			"Download":        repository + "/releases/download/v" + current + "/install.sh",
			"ServerDocs":      docs + "server.md",
			"TunnelGuide":     docs + "deploy/cloudflare-tunnel.md",
			"DockerGuide":     docs + "server.md#docker",
			"LocalPagesGuide": docs + "deploy/local.md#5-open-the-owners-pages",
			// The private address arrived in 3.8.0 and the 2.x move in 3.0.0;
			// later notes point back to those steps.
			"PrivateAddressSteps": docs + "releases/3.8.0.md#owner-steps-for-the-private-address",
			"OwnerSteps":          docs + "releases/3.0.0.md#owner-steps-at-rollout",
		},
	}
	templates, err := template.New("").Option("missingkey=error").ParseFS(page, "page/*.html.tmpl")
	if err != nil {
		return site{}, err
	}
	for name, path := range map[string]string{"page.html.tmpl": "/index.html"} {
		var out bytes.Buffer
		if err := templates.ExecuteTemplate(&out, name, data); err != nil {
			return site{}, err
		}
		s.files[path] = out.Bytes()
	}
	if s.files["/mandalore.css"], err = page.ReadFile("page/mandalore.css"); err != nil {
		return site{}, err
	}
	static, err := fs.Sub(page, "page/static")
	if err != nil {
		return site{}, err
	}
	err = fs.WalkDir(static, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		s.files["/"+name], err = fs.ReadFile(static, name)
		return err
	})
	if err != nil {
		return site{}, err
	}
	s.files["/robots.txt"] = []byte("User-agent: *\nAllow: /\n\nSitemap: " + address + "/sitemap.xml\n")
	s.files["/sitemap.xml"] = []byte(`<?xml version="1.0" encoding="UTF-8"?>` + "\n" +
		`<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9"><url><loc>` + address + "/</loc></url></urlset>\n")
	for path := range s.files {
		if contentType(path) == "" {
			return site{}, fmt.Errorf("%s has no known content type", path)
		}
	}
	return s, nil
}

// writeSite writes the build into a new folder.
func (s site) write(dir string) error {
	if err := os.Mkdir(dir, 0o755); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("%s already exists; name a new folder", dir)
		}
		return err
	}
	for path, data := range s.files {
		to := filepath.Join(dir, filepath.FromSlash(strings.TrimPrefix(path, "/")))
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(to, data, 0o644); err != nil {
			return err
		}
	}
	return nil
}
