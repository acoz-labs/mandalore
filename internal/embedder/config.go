// Package embedder runs meaning search's embedding model
// (docs/design/3.0/02-retrieval.md, meaning search): a llama-server
// process the server supervises, or a compatible endpoint on this machine,
// and the in-memory matrix of vectors searched by dot product. Mandalore
// chooses no hosted service.
package embedder

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Qwen3's settings and the llama.cpp build; each model's settings are in
// models.go.
const (
	// QueryInstruction goes in front of Qwen3's queries only, as the model
	// card prescribes; stored items are embedded as they are.
	QueryInstruction = "Instruct: Given a question or request from the user, retrieve the saved memory that answers it\nQuery:"
	// PinnedBuild is the llama.cpp build tested here: its llama-server
	// listens on a Unix socket (a --host ending in .sock) and reads
	// --api-key from LLAMA_API_KEY. Older builds can't be supervised.
	PinnedBuild = "b12909"
)

// Config is the server configuration's "embedder" object. Either Binary,
// Model and ModelSHA256 (a supervised llama-server) or Endpoint and
// ModelVersion (a compatible server already running on this machine).
type Config struct {
	Binary      string `json:"binary,omitempty"`
	Model       string `json:"model,omitempty"`
	ModelSHA256 string `json:"model_sha256,omitempty"`
	// Endpoint is http://127.0.0.1:PORT, http://[::1]:PORT,
	// http://localhost:PORT or unix:///ABSOLUTE/PATH.sock.
	Endpoint string `json:"endpoint,omitempty"`
	// ModelVersion names an endpoint's model (name, quantization and file
	// hash); a supervised model's version is derived from its file.
	ModelVersion string `json:"model_version,omitempty"`
}

var (
	hexDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)
	version   = regexp.MustCompile(`^[A-Za-z0-9._:@+-]{1,200}$`)
)

// Supervised reports whether the server starts the model itself.
func (c Config) Supervised() bool { return c.Endpoint == "" }

// Validate checks the configuration without touching the network or the
// model file.
func (c Config) Validate() error {
	switch {
	case c.Endpoint == "" && (c.Binary == "" || c.Model == "" || c.ModelSHA256 == ""):
		return errors.New("embedder needs binary, model and model_sha256, or endpoint and model_version")
	case c.Endpoint != "" && (c.Binary != "" || c.Model != "" || c.ModelSHA256 != ""):
		return errors.New("embedder takes either a supervised binary and model, or an endpoint, not both")
	case c.Endpoint != "" && !version.MatchString(c.ModelVersion):
		return errors.New("an embedder endpoint needs model_version: the model's name, quantization and file hash")
	case c.Endpoint == "" && c.ModelVersion != "":
		return errors.New("a supervised embedder's model_version comes from its model file; leave it out")
	case c.Endpoint == "" && !hexDigest.MatchString(c.ModelSHA256):
		return errors.New("embedder model_sha256 must be 64 lowercase hex digits")
	case c.Endpoint == "" && (!filepath.IsAbs(c.Binary) || !filepath.IsAbs(c.Model)):
		return errors.New("embedder binary and model must be absolute paths")
	}
	if c.Endpoint != "" {
		if _, err := parseEndpoint(c.Endpoint); err != nil {
			return err
		}
	}
	return nil
}

// Version is the model version every stored vector carries: the model
// file's name and hash for a supervised model, model_version for an
// endpoint.
func (c Config) Version() string {
	if c.Endpoint != "" {
		return c.ModelVersion
	}
	return strings.TrimSuffix(filepath.Base(c.Model), ".gguf") + "@sha256:" + c.ModelSHA256
}

// endpoint is a parsed Endpoint: a Unix socket path, or a loopback host
// and port.
type endpoint struct {
	socket     string
	host, port string
}

func parseEndpoint(raw string) (endpoint, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return endpoint{}, errors.New("embedder endpoint isn't a URL")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return endpoint{}, errors.New("embedder endpoint takes no user, query or fragment")
	}
	switch u.Scheme {
	case "unix":
		if u.Host != "" || !filepath.IsAbs(u.Path) || !strings.HasSuffix(u.Path, ".sock") {
			return endpoint{}, errors.New("a unix embedder endpoint is unix:///ABSOLUTE/PATH.sock")
		}
		return endpoint{socket: u.Path}, nil
	case "http":
		if u.Path != "" && u.Path != "/" {
			return endpoint{}, errors.New("an http embedder endpoint has no path")
		}
		host, port := u.Hostname(), u.Port()
		if port == "" {
			return endpoint{}, errors.New("an http embedder endpoint needs a port")
		}
		if ip := net.ParseIP(host); ip != nil && !ip.IsLoopback() {
			return endpoint{}, errors.New("an embedder endpoint must be on this machine (a loopback address)")
		}
		if net.ParseIP(host) == nil && host != "localhost" {
			return endpoint{}, errors.New("an embedder endpoint's host must be 127.0.0.1, ::1 or localhost")
		}
		return endpoint{host: host, port: port}, nil
	}
	return endpoint{}, errors.New("an embedder endpoint is http (loopback) or unix")
}

// loopbackAddr resolves host and returns a loopback address for it,
// refusing a name that resolves anywhere else (a hosts file pointing
// "localhost" away, say). It runs at every dial, so a changed resolution
// can't redirect a later request.
func loopbackAddr(ctx context.Context, lookup func(context.Context, string) ([]net.IPAddr, error), host, port string) (string, error) {
	if ip := net.ParseIP(host); ip != nil {
		if !ip.IsLoopback() {
			return "", errors.New("embedder endpoint isn't a loopback address")
		}
		return net.JoinHostPort(ip.String(), port), nil
	}
	addrs, err := lookup(ctx, host)
	if err != nil {
		return "", fmt.Errorf("embedder endpoint: %w", err)
	}
	if len(addrs) == 0 {
		return "", errors.New("embedder endpoint resolves to nothing")
	}
	for _, a := range addrs {
		if !a.IP.IsLoopback() {
			return "", fmt.Errorf("embedder endpoint %s resolves to %s, which isn't on this machine", host, a.IP)
		}
	}
	return net.JoinHostPort(addrs[0].IP.String(), port), nil
}

// MaxSocketPath is the longest Unix socket path every supported platform
// accepts (sun_path is 104 bytes on macOS, 108 on Linux, with a NUL).
const MaxSocketPath = 103

// JudgeContext is the second stage's context per question, in tokens.
const JudgeContext = 2048

// SocketTooLong is a model's socket path over MaxSocketPath. Its text is the
// server's; mandalore eval, which has no state_dir, gives its own advice.
type SocketTooLong struct {
	Model string
	Bytes int
}

func (e *SocketTooLong) Error() string {
	return fmt.Sprintf("the %s's socket path is %d bytes, over the %d a Unix socket allows; use a shorter state_dir", e.Model, e.Bytes, MaxSocketPath)
}

// judgeSocketPath is the second stage's socket under state_dir.
func judgeSocketPath(stateDir string) (string, error) {
	p := filepath.Join(stateDir, "judge", "judge.sock")
	if len(p) > MaxSocketPath {
		return "", &SocketTooLong{"second stage", len(p)}
	}
	return p, nil
}

// SocketPath is where a supervised llama-server listens: a 0700 directory
// under the server's state directory. A state directory too deep for a
// socket path is refused at start rather than failing inside the child.
func SocketPath(stateDir string) (string, error) {
	p := filepath.Join(stateDir, "embedder", "embed.sock")
	if len(p) > MaxSocketPath {
		return "", &SocketTooLong{"embedder", len(p)}
	}
	return p, nil
}

// privateDir creates dir with mode 0700, or checks an existing one is a
// real directory owned by this user and private.
func privateDir(dir string) error {
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("%s must be a private directory (0700), not a link", dir)
	}
	return ownedByMe(info)
}
