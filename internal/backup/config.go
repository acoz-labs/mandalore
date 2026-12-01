package backup

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"

	"filippo.io/age"
	"github.com/acoz-labs/mandalore/internal/strictjson"
)

// Config is the backup's operator configuration. It names secrets only by
// the environment variables that hold them; the values never appear here.
type Config struct {
	SpoolDir string `json:"spool_dir"`
	// SpoolCapBytes caps each destination's backlog in the spool; 0 takes
	// the default, 1 GiB or 10% of the spool's free space at start,
	// whichever is smaller.
	SpoolCapBytes int64 `json:"spool_cap_bytes,omitempty"`
	// RetainGenerations is how many generations (one per daily snapshot and
	// per server start) to keep; 0 takes the default of 30.
	RetainGenerations int `json:"retain_generations,omitempty"`
	// Recipients are age X25519 recipients (age1…) every object is
	// encrypted to: the server's own, and the owner's offline one.
	Recipients []string `json:"recipients"`
	// VerificationKeys are base64 Ed25519 public keys. A rotation adds the
	// new key; an old one stays until no kept generation uses it.
	VerificationKeys []string `json:"verification_keys"`
	// IdentityEnv names the variable holding the server's age identity.
	IdentityEnv string `json:"identity_env"`
	// SigningKeyEnv names the variable holding the base64 Ed25519 seed.
	SigningKeyEnv string        `json:"signing_key_env"`
	Destinations  []Destination `json:"destinations"`
}

// Destination is where objects are shipped: a directory (a mounted
// volume), an S3-compatible bucket, or an SFTP server. Credentials are
// named by environment variable, never stored here.
type Destination struct {
	Name string `json:"name"`
	Kind string `json:"kind"` // directory, s3 or sftp
	// Path is the directory (directory) or the remote directory (sftp). It
	// must already exist, so a missing mount or folder fails rather than
	// quietly filling something else.
	Path string `json:"path,omitempty"`

	// S3: the endpoint's origin (https, or http on loopback only), the
	// bucket, its region, an optional key prefix, and the variables holding
	// the access key ID, the secret and, optionally, a session token.
	Endpoint        string `json:"endpoint,omitempty"`
	Bucket          string `json:"bucket,omitempty"`
	Region          string `json:"region,omitempty"`
	Prefix          string `json:"prefix,omitempty"`
	AccessKeyEnv    string `json:"access_key_env,omitempty"`
	SecretKeyEnv    string `json:"secret_key_env,omitempty"`
	SessionTokenEnv string `json:"session_token_env,omitempty"`

	// SFTP: host:port, the user, the server's public host key in
	// authorized_keys form (pinned: no other key is accepted), and the
	// variable holding the private key (OpenSSH PEM).
	Address       string `json:"address,omitempty"`
	User          string `json:"user,omitempty"`
	HostKey       string `json:"host_key,omitempty"`
	PrivateKeyEnv string `json:"private_key_env,omitempty"`
}

const (
	defaultRetain   = 30
	defaultSpoolCap = int64(1) << 30
	maxConfigBytes  = 64 << 10
)

var destName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

// LoadConfig reads and checks a backup configuration file.
func LoadConfig(file string) (Config, error) {
	var c Config
	raw, err := os.ReadFile(file)
	if err != nil {
		return c, errors.New("backup configuration unavailable")
	}
	if err := strictjson.Decode(raw, &c, maxConfigBytes); err != nil {
		return c, errors.New("invalid backup configuration: unknown, duplicate or mistyped field")
	}
	return c, c.Validate()
}

// Validate checks a configuration without reading any secret.
func (c Config) Validate() error {
	if !filepath.IsAbs(c.SpoolDir) {
		return errors.New("spool_dir must be an absolute path")
	}
	if c.SpoolCapBytes < 0 || c.RetainGenerations < 0 {
		return errors.New("spool_cap_bytes and retain_generations can't be negative")
	}
	if _, err := c.recipients(); err != nil {
		return err
	}
	if _, err := c.verificationKeys(); err != nil {
		return err
	}
	env := regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)
	if !env.MatchString(c.IdentityEnv) || !env.MatchString(c.SigningKeyEnv) || c.IdentityEnv == c.SigningKeyEnv {
		return errors.New("identity_env and signing_key_env must name two different environment variables")
	}
	if len(c.Destinations) == 0 {
		return errors.New("at least one destination is required")
	}
	seen := map[string]bool{}
	for _, d := range c.Destinations {
		if !destName.MatchString(d.Name) || seen[d.Name] {
			return errors.New("each destination needs a unique lowercase name")
		}
		seen[d.Name] = true
		if err := d.validate(); err != nil {
			return fmt.Errorf("destination %s: %w", d.Name, err)
		}
	}
	return nil
}

func (c Config) recipients() ([]age.Recipient, error) {
	if len(c.Recipients) == 0 {
		return nil, errors.New("at least one age recipient is required")
	}
	var out []age.Recipient
	for _, r := range c.Recipients {
		p, err := age.ParseX25519Recipient(r)
		if err != nil {
			return nil, errors.New("invalid age recipient")
		}
		out = append(out, p)
	}
	return out, nil
}

func (c Config) verificationKeys() (map[string]ed25519.PublicKey, error) {
	if len(c.VerificationKeys) == 0 {
		return nil, errors.New("at least one verification key is required")
	}
	out := map[string]ed25519.PublicKey{}
	for _, k := range c.VerificationKeys {
		raw, err := base64.StdEncoding.DecodeString(k)
		if err != nil || len(raw) != ed25519.PublicKeySize {
			return nil, errors.New("invalid verification key")
		}
		out[KeyID(raw)] = raw
	}
	return out, nil
}

// Keys are the secrets and public keys a backup or restore needs.
type Keys struct {
	Recipients []age.Recipient
	Identities []age.Identity
	Signing    ed25519.PrivateKey // nil for a restore that only verifies
	Verify     map[string]ed25519.PublicKey
	// OnlyServer is set when no recipient but the server's own identity
	// can decrypt: a restore after losing the server would be impossible.
	OnlyServer bool
	// Credentials holds each destination's credentials, read once from the
	// environment by LoadKeys, so the server can take them out of its
	// environment and still reopen a store (the drill does weekly).
	Credentials map[string]string
}

// Lookup returns a destination credential LoadKeys read, by variable name.
func (k Keys) Lookup(name string) string { return k.Credentials[name] }

// LoadKeys reads the secrets from the environment the operator gives the
// process. signing is false for a restore, which needs no signing key.
func (c Config) LoadKeys(signing bool) (Keys, error) {
	var k Keys
	var err error
	k.Credentials = map[string]string{}
	for _, v := range c.SecretVariables()[2:] {
		if value, ok := os.LookupEnv(v); ok {
			k.Credentials[v] = value
		}
	}
	if k.Recipients, err = c.recipients(); err != nil {
		return k, err
	}
	if k.Verify, err = c.verificationKeys(); err != nil {
		return k, err
	}
	id, err := age.ParseX25519Identity(strings.TrimSpace(os.Getenv(c.IdentityEnv)))
	if err != nil {
		return k, fmt.Errorf("the age identity in %s is missing or invalid", c.IdentityEnv)
	}
	k.Identities = []age.Identity{id}
	own := id.Recipient().String()
	k.OnlyServer = true
	ownListed := false
	for _, r := range c.Recipients {
		if r != own {
			k.OnlyServer = false
		} else {
			ownListed = true
		}
	}
	if !ownListed {
		// The drill decrypts with this identity, so it must be a recipient.
		return k, fmt.Errorf("the age identity in %s isn't among the recipients", c.IdentityEnv)
	}
	if signing {
		seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(os.Getenv(c.SigningKeyEnv)))
		if err != nil || len(seed) != ed25519.SeedSize {
			return k, fmt.Errorf("the signing key in %s is missing or invalid", c.SigningKeyEnv)
		}
		k.Signing = ed25519.NewKeyFromSeed(seed)
		if _, ok := k.Verify[KeyID(k.Signing.Public().(ed25519.PublicKey))]; !ok {
			return k, errors.New("the signing key's public key isn't among verification_keys")
		}
	}
	return k, nil
}

// spoolCap is the per-destination backlog cap.
func (c Config) spoolCap() int64 {
	if c.SpoolCapBytes > 0 {
		return c.SpoolCapBytes
	}
	cap := defaultSpoolCap
	var st syscall.Statfs_t
	if err := syscall.Statfs(c.SpoolDir, &st); err == nil {
		if tenth := int64(st.Bavail) * int64(st.Bsize) / 10; tenth < cap {
			cap = tenth
		}
	}
	return cap
}

func (c Config) retain() int {
	if c.RetainGenerations > 0 {
		return c.RetainGenerations
	}
	return defaultRetain
}

// Store is a destination's object store. Every operation ends when ctx
// does, and a remote one also within its own deadline. Close releases any
// connection.
type Store interface {
	Put(ctx context.Context, name string, data []byte) error
	// Get refuses an object larger than limit before reading it.
	Get(ctx context.Context, name string, limit int64) ([]byte, error)
	List(ctx context.Context, prefix string) ([]string, error)
	Delete(ctx context.Context, name string) error
	Close() error
}

// Open returns a destination's store with its credentials read from the
// environment now; OpenWith takes them from a lookup instead. No
// connection is made: a remote store connects on first use, and again
// after a failure.
func (d Destination) Open() (Store, error) { return d.OpenWith(os.Getenv) }

// OpenWith opens a store whose credentials come from lookup, keyed by the
// variable names the destination gives.
func (d Destination) OpenWith(lookup func(string) string) (Store, error) {
	switch d.Kind {
	case "directory":
		return dirStore{root: d.Path}, nil
	case "s3":
		return openS3(d, lookup)
	case "sftp":
		return openSFTP(d, lookup)
	}
	return nil, fmt.Errorf("destination kind %q isn't supported", d.Kind)
}

// SecretVariables names every environment variable the configuration reads
// a secret from: the identity, the signing key and each destination's
// credentials.
func (c Config) SecretVariables() []string {
	out := []string{c.IdentityEnv, c.SigningKeyEnv}
	for _, d := range c.Destinations {
		for _, v := range []string{d.AccessKeyEnv, d.SecretKeyEnv, d.SessionTokenEnv, d.PrivateKeyEnv} {
			if v != "" {
				out = append(out, v)
			}
		}
	}
	return out
}

// dirStore is a directory destination, such as a mounted volume. A put
// writes a temporary file and renames it, so a reader never sees half an
// object.
type dirStore struct{ root string }

func (d dirStore) path(name string) (string, error) {
	if name == "" || strings.Contains(name, "..") || strings.HasPrefix(name, "/") {
		return "", errors.New("invalid object name")
	}
	return filepath.Join(d.root, filepath.FromSlash(name)), nil
}

func (d dirStore) Put(_ context.Context, name string, data []byte) error {
	p, err := d.path(name)
	if err != nil {
		return err
	}
	// The root must already exist: an unmounted volume must fail, not
	// quietly receive backups on the local disk.
	if info, err := os.Stat(d.root); err != nil || !info.IsDir() {
		return errors.New("destination root missing")
	}
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(p), ".put-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := io.Copy(f, bytes.NewReader(data)); err != nil {
		f.Close()
		return err
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), p)
}

func (d dirStore) Get(_ context.Context, name string, limit int64) ([]byte, error) {
	p, err := d.path(name)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() > limit {
		return nil, errTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && int64(len(data)) > limit {
		err = errTooLarge
	}
	return data, err
}

func (d dirStore) List(_ context.Context, prefix string) ([]string, error) {
	if info, err := os.Stat(d.root); err != nil || !info.IsDir() {
		return nil, errors.New("destination root missing")
	}
	var out []string
	root := filepath.Join(d.root, filepath.FromSlash(prefix))
	err := filepath.WalkDir(root, func(p string, e os.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if e.IsDir() || strings.HasPrefix(e.Name(), ".put-") {
			return nil
		}
		rel, err := filepath.Rel(d.root, p)
		if err != nil {
			return err
		}
		out = append(out, filepath.ToSlash(rel))
		return nil
	})
	sort.Strings(out)
	return out, err
}

func (dirStore) Close() error { return nil }

func (d dirStore) Delete(_ context.Context, name string) error {
	p, err := d.path(name)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
