package fetch

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Limits (note 12, "Fetching a URL safely" and Limits).
const (
	MaxBytes     = 10 << 20
	Timeout      = 15 * time.Second
	MaxRedirects = 5
	// MaxConcurrent is how many fetches run at once, server-wide.
	MaxConcurrent  = 4
	maxHeaderBytes = 64 << 10
)

// Types is the media-type allow-list.
var Types = []string{"text/html", "application/xhtml+xml", "text/plain", "text/markdown", "application/json",
	"application/xml", "text/xml", "application/pdf", "image/png", "image/jpeg", "image/webp", "image/gif"}

// Error is a fetch that didn't produce a page. Refused means retrying
// can't help (the URL, an address, the type, the status); otherwise it
// failed and may work later (a timeout, a connection error, a busy
// fetcher).
type Error struct {
	Refused bool
	// Limit marks a refusal for size (over MaxBytes), which the tool
	// answers as limit.exceeded.
	Limit  bool
	Reason string
}

func (e *Error) Error() string {
	if e.Refused {
		return "fetch refused: " + e.Reason
	}
	return "fetch failed: " + e.Reason
}

func refused(format string, args ...any) *Error {
	return &Error{Refused: true, Reason: fmt.Sprintf(format, args...)}
}

func failed(format string, args ...any) *Error {
	return &Error{Reason: fmt.Sprintf(format, args...)}
}

// Resolver looks names up; net.DefaultResolver is one. Tests pass their
// own, so no test reaches a real resolver or the internet.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// Config sets up a Fetcher. The zero value fetches with the system's
// resolver, roots and dialer.
type Config struct {
	Resolver Resolver
	// Ports are allowed beside 80 and 443 (the operator's setting).
	Ports     []int
	UserAgent string
	// RootCAs replaces the system's roots (tests).
	RootCAs *x509.CertPool
	// dial connects to an address already checked; tests route it to a
	// local listener. The default dials with the Control hook.
	dial func(ctx context.Context, ap netip.AddrPort) (net.Conn, error)
	// timeout replaces Timeout (tests).
	timeout time.Duration
}

// Response is a fetched page: the URL after redirects, its status, its
// media type (parameters kept) and the body, at most MaxBytes.
type Response struct {
	URL       string
	Status    int
	MediaType string
	Body      []byte
}

// Fetcher fetches pages one URL at a time, at most MaxConcurrent at once.
type Fetcher struct {
	cfg  Config
	slot chan struct{}
}

// New returns a Fetcher.
func New(cfg Config) *Fetcher {
	if cfg.Resolver == nil {
		cfg.Resolver = net.DefaultResolver
	}
	if cfg.UserAgent == "" {
		cfg.UserAgent = "Mandalore"
	}
	if cfg.timeout == 0 {
		cfg.timeout = Timeout
	}
	if cfg.dial == nil {
		d := &net.Dialer{Control: control}
		cfg.dial = func(ctx context.Context, ap netip.AddrPort) (net.Conn, error) {
			return d.DialContext(ctx, "tcp", ap.String())
		}
	}
	return &Fetcher{cfg: cfg, slot: make(chan struct{}, MaxConcurrent)}
}

// control runs as each socket connects and refuses any address that isn't
// public: the last layer, under the dialer's own check.
func control(network, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil || !Public(ap.Addr()) {
		return refused("a connection to %s, which isn't a public address", address)
	}
	return nil
}

// checkURL refuses a URL the fetcher may not request: another scheme,
// user info, a port off the list, or a host that names this machine or an
// address in a non-canonical form.
func (f *Fetcher) checkURL(u *url.URL) *Error {
	if u.Scheme != "http" && u.Scheme != "https" {
		return refused("the scheme %q (only http and https)", u.Scheme)
	}
	if u.User != nil {
		return refused("a URL with a user name or password")
	}
	port := 80
	if u.Scheme == "https" {
		port = 443
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return refused("the port %q", p)
		}
		port = n
	}
	if port != 80 && port != 443 && !slices.Contains(f.cfg.Ports, port) {
		return refused("the port %d (80 and 443 only, unless the operator allows more)", port)
	}
	host := u.Host
	if p := u.Port(); p != "" {
		host = strings.TrimSuffix(host, ":"+p)
	}
	if _, _, reason := checkHost(host); reason != "" {
		return refused("%s", reason)
	}
	return nil
}

// dialChecked resolves the host of address, checks every answer, and
// connects to a checked address. A name with any non-public answer is
// refused whole. It resolves once, and never dials the name, so a DNS
// answer that changes after the check is never used.
func (f *Fetcher) dialChecked(ctx context.Context, network, address string) (net.Conn, error) {
	host, portText, err := net.SplitHostPort(address)
	if err != nil {
		return nil, refused("the address %q", address)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		return nil, refused("the port %q", portText)
	}
	bracketed := host
	if strings.Contains(host, ":") {
		bracketed = "[" + host + "]"
	}
	kind, literal, reason := checkHost(bracketed)
	if reason != "" {
		return nil, refused("%s", reason)
	}
	addrs := []netip.Addr{literal}
	if kind == hostName {
		addrs, err = f.cfg.Resolver.LookupNetIP(ctx, "ip", host)
		if err != nil || len(addrs) == 0 {
			return nil, failed("%s didn't resolve", host)
		}
	}
	for _, a := range addrs {
		if !Public(a) {
			return nil, refused("%s resolves to %s, which isn't a public address", host, a)
		}
	}
	var last error
	for _, a := range addrs {
		conn, err := f.cfg.dial(ctx, netip.AddrPortFrom(a, uint16(port)))
		if err == nil {
			return conn, nil
		}
		var e *Error
		if errors.As(err, &e) {
			return nil, e
		}
		last = err
	}
	return nil, failed("couldn't connect to %s: %v", host, last)
}

// Fetch gets rawURL. It fails rather than return a partial page: past the
// deadline, past MaxBytes, or on a refused redirect.
func (f *Fetcher) Fetch(ctx context.Context, rawURL string) (*Response, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, refused("the URL doesn't parse")
	}
	if e := f.checkURL(u); e != nil {
		return nil, e
	}
	ctx, cancel := context.WithTimeout(ctx, f.cfg.timeout)
	defer cancel()
	select {
	case f.slot <- struct{}{}:
		defer func() { <-f.slot }()
	case <-ctx.Done():
		return nil, failed("the fetcher stayed busy")
	}
	transport := &http.Transport{
		Proxy:                  nil,
		DialContext:            f.dialChecked,
		TLSClientConfig:        &tls.Config{RootCAs: f.cfg.RootCAs, MinVersion: tls.VersionTLS12},
		DisableKeepAlives:      true,
		DisableCompression:     true,
		MaxResponseHeaderBytes: maxHeaderBytes,
		ForceAttemptHTTP2:      true,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		Jar:       nil,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > MaxRedirects {
				return refused("more than %d redirects", MaxRedirects)
			}
			if e := f.checkURL(req.URL); e != nil {
				return e
			}
			req.Header.Del("Authorization")
			req.Header.Del("Cookie")
			return nil
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, refused("the URL can't be requested")
	}
	req.Header.Set("User-Agent", f.cfg.UserAgent)
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/pdf,text/plain,text/markdown,application/json,application/xml,image/png,image/jpeg,image/webp,image/gif;q=0.9,*/*;q=0.1")
	resp, err := client.Do(req)
	if err != nil {
		var e *Error
		if errors.As(err, &e) {
			return nil, e
		}
		if ctx.Err() != nil {
			return nil, failed("past the %v deadline", f.cfg.timeout)
		}
		return nil, failed("%v", err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests:
		return nil, failed("HTTP %d", resp.StatusCode)
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		return nil, refused("HTTP %d", resp.StatusCode)
	}
	if enc := resp.Header.Get("Content-Encoding"); enc != "" && !strings.EqualFold(enc, "identity") {
		return nil, refused("the content coding %q (nothing is decompressed)", enc)
	}
	if resp.ContentLength > MaxBytes {
		return nil, &Error{Refused: true, Limit: true, Reason: fmt.Sprintf("%d bytes, over the %d-byte limit", resp.ContentLength, MaxBytes)}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, failed("past the %v deadline", f.cfg.timeout)
		}
		return nil, failed("reading the body: %v", err)
	}
	if len(body) > MaxBytes {
		return nil, &Error{Refused: true, Limit: true, Reason: fmt.Sprintf("over the %d-byte limit", MaxBytes)}
	}
	mediaType, e := allowedType(resp.Header.Get("Content-Type"), body)
	if e != nil {
		return nil, e
	}
	return &Response{URL: resp.Request.URL.String(), Status: resp.StatusCode, MediaType: mediaType, Body: body}, nil
}

// magic is each binary type's leading bytes.
var magic = map[string]func([]byte) bool{
	"application/pdf": func(b []byte) bool { return bytes.HasPrefix(b, []byte("%PDF-")) },
	"image/png":       func(b []byte) bool { return bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")) },
	"image/jpeg":      func(b []byte) bool { return bytes.HasPrefix(b, []byte("\xff\xd8\xff")) },
	"image/gif": func(b []byte) bool {
		return bytes.HasPrefix(b, []byte("GIF87a")) || bytes.HasPrefix(b, []byte("GIF89a"))
	},
	"image/webp": func(b []byte) bool {
		return len(b) >= 12 && bytes.Equal(b[:4], []byte("RIFF")) && bytes.Equal(b[8:12], []byte("WEBP"))
	},
}

// AllowedType checks a supplied file's declared type against the same
// allow-list and leading bytes as a fetched one.
func AllowedType(declared string, body []byte) (string, error) {
	t, e := allowedType(declared, body)
	if e != nil {
		return "", e
	}
	return t, nil
}

// allowedType checks the declared type against the allow-list and the
// leading bytes: a PDF or image must start with its magic, and a text type
// must not look like a binary one. With no declared type, the sniffed one
// is used if it's allowed.
func allowedType(declared string, body []byte) (string, *Error) {
	if declared == "" {
		declared = http.DetectContentType(body)
	}
	t, params, err := mime.ParseMediaType(declared)
	if err != nil {
		return "", refused("the media type %q", declared)
	}
	t = strings.ToLower(t)
	if !slices.Contains(Types, t) {
		return "", refused("the media type %q", t)
	}
	if check, ok := magic[t]; ok {
		if !check(body) {
			return "", refused("the body isn't %s", t)
		}
		return t, nil
	}
	for _, check := range magic {
		if check(body) {
			return "", refused("the body is binary, declared as %s", t)
		}
	}
	if sniffed := http.DetectContentType(body); sniffed == "application/octet-stream" && len(body) > 0 {
		return "", refused("the body is binary, declared as %s", t)
	}
	if cs := params["charset"]; cs != "" {
		return mime.FormatMediaType(t, map[string]string{"charset": cs}), nil
	}
	return t, nil
}
