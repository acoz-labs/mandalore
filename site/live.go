package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// Cloudflare adds its Web Analytics script to this zone's HTML, the 404 page
// included, for some requests and not for others. It is the one difference
// allowed between the build and what a reader gets. The host, file name,
// attributes and place are fixed; Cloudflare changes the rest when it updates
// the script.
var analyticsScript = regexp.MustCompile(`<script type="module" src="https://static\.cloudflareinsights\.com/beacon\.min\.js/[A-Za-z0-9]+" integrity="sha512-[A-Za-z0-9+/]+={0,2}" data-cf-beacon='\{[^'<>]*\}' crossorigin="anonymous"></script>\n$`)

// withoutAnalytics takes out one such script standing right before </body>,
// with the newline Cloudflare puts after it. The caller compares the rest
// with the build, so anything else added still shows.
func withoutAnalytics(html []byte) (rest []byte, script string) {
	end := bytes.LastIndex(html, []byte("</body>"))
	if end < 0 {
		return html, ""
	}
	at := analyticsScript.FindIndex(html[:end])
	if at == nil {
		return html, ""
	}
	return append(bytes.Clone(html[:at[0]]), html[end:]...), strings.TrimSpace(string(html[at[0]:at[1]]))
}

// target is where a Worker answers.
type target struct {
	https   string
	http    string // The address without TLS; empty for the preview.
	preview bool
}

// pageSamples is how often a round asks for the page itself.
const pageSamples = 20

type liveClient struct{ http *http.Client }

// newLiveClient opens a connection a request. For about a minute after a
// deployment Cloudflare answers some connections with the version before it,
// and one kept connection would hide that.
func newLiveClient() *liveClient {
	return &liveClient{&http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (l *liveClient) get(ctx context.Context, url string, browser bool) (*http.Response, []byte, error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, nil, err
	}
	if browser {
		r.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Safari/537.36")
		r.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	}
	response, err := l.http.Do(r)
	if err != nil {
		return nil, nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, maxAnswer))
	return response, body, err
}

// checkLive compares what the address serves with the build, once. It returns
// Cloudflare's script as last found, or "".
func (l *liveClient) checkLive(ctx context.Context, at target, s site) (script string, err error) {
	var wrong []error
	fail := func(format string, args ...any) { wrong = append(wrong, fmt.Errorf(format, args...)) }
	fetch := func(path string, status int, browser bool) (*http.Response, []byte) {
		response, body, err := l.get(ctx, at.https+path, browser)
		if err != nil {
			fail("%s: %w", path, err)
			return nil, nil
		}
		if response.StatusCode != status {
			fail("%s: HTTP %d, not %d", path, response.StatusCode, status)
			return nil, nil
		}
		if noindex := response.Header.Get("X-Robots-Tag"); (noindex == "noindex") != at.preview {
			fail("%s: X-Robots-Tag is %q", path, noindex)
		}
		return response, body
	}
	// ours takes Cloudflare's script out of an answer that may hold it, whatever
	// the request looked like, and says whether the rest is the build's file.
	ours := func(path string, body []byte) ([]byte, bool) {
		if !at.preview && contentType(path) == "text/html" {
			rest, found := withoutAnalytics(body)
			if found != "" {
				body, script = rest, found
			}
		}
		return body, bytes.Equal(body, s.files[path])
	}
	for _, path := range s.paths() {
		want, ask, status := s.files[path], path, http.StatusOK
		switch path {
		case "/index.html":
			ask = "/"
		case "/404.html":
			ask, status = "/no-such-page", http.StatusNotFound
		}
		response, body := fetch(ask, status, false)
		if response == nil {
			continue
		}
		// Cloudflare names the charset for some files and not for others.
		if got := response.Header.Get("Content-Type"); strings.TrimSuffix(got, "; charset=utf-8") != contentType(path) {
			fail("%s: the content type is %q, not %q", ask, got, contentType(path))
		}
		// Cloudflare puts its own rules before ours in this zone's robots.txt.
		if path == "/robots.txt" && !at.preview {
			if !bytes.Contains(body, bytes.TrimSpace(want)) {
				fail("/robots.txt doesn't hold this build's")
			}
		} else if rest, same := ours(path, body); !same {
			fail("%s isn't this build's: %d bytes with sha256 %s, not %d with %s", ask, len(rest), sum(rest), len(want), sum(want))
		}
	}
	if response, body := fetch("/", http.StatusOK, true); response != nil {
		if _, same := ours("/index.html", body); !same {
			fail("a browser gets another page than this build's, beyond Cloudflare's analytics script")
		}
	}
	if at.http != "" {
		response, _, err := l.get(ctx, at.http+"/", false)
		if err != nil {
			fail("http: %w", err)
		} else if response.StatusCode != http.StatusMovedPermanently || response.Header.Get("Location") != at.https+"/" {
			fail("http doesn't redirect to %s/: HTTP %d", at.https, response.StatusCode)
		}
	}
	if len(wrong) > 0 {
		return "", errors.Join(wrong...)
	}
	for n := range pageSamples {
		if response, body := fetch("/", http.StatusOK, false); response != nil {
			if _, same := ours("/index.html", body); !same {
				fail("request %d of %d in a row got another page than this build's", n+1, pageSamples)
			}
		}
		if len(wrong) > 0 {
			return "", errors.Join(wrong...)
		}
	}
	return script, nil
}

// answers says whether the address gives any HTTP answer at all, as it
// doesn't before its certificate is ready.
func (l *liveClient) answers(ctx context.Context, at target) bool {
	_, _, err := l.get(ctx, at.https+"/", false)
	return err == nil
}
