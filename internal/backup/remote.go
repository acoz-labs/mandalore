package backup

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

var (
	envName    = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)
	bucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	regionName = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)
	keyPrefix  = regexp.MustCompile(`^([A-Za-z0-9._-]+/)*$`)
)

// validate checks a destination's own fields; it reads no secret.
func (d Destination) validate() error {
	switch d.Kind {
	case "directory":
		if !strings.HasPrefix(d.Path, "/") || path.Clean(d.Path) != d.Path {
			return errors.New("kind directory needs a clean absolute path")
		}
	case "s3":
		u, err := url.Parse(d.Endpoint)
		if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
			return errors.New("s3 needs an endpoint that is a bare origin, such as https://s3.example.com")
		}
		if u.Scheme != "https" && !(u.Scheme == "http" && loopback(u.Hostname())) {
			return errors.New("s3's endpoint must use https, unless it is on loopback")
		}
		if !bucketName.MatchString(d.Bucket) || !regionName.MatchString(d.Region) {
			return errors.New("s3 needs a bucket and a region")
		}
		if !keyPrefix.MatchString(d.Prefix) || strings.Contains(d.Prefix, "..") {
			return errors.New("s3's prefix is empty or a relative path ending in /")
		}
		if !envName.MatchString(d.AccessKeyEnv) || !envName.MatchString(d.SecretKeyEnv) || (d.SessionTokenEnv != "" && !envName.MatchString(d.SessionTokenEnv)) {
			return errors.New("s3 needs access_key_env and secret_key_env naming environment variables")
		}
	case "sftp":
		host, port, err := net.SplitHostPort(d.Address)
		if err != nil || host == "" || port == "" {
			return errors.New("sftp needs an address host:port")
		}
		if d.User == "" || strings.ContainsAny(d.User, "\x00\r\n@:") {
			return errors.New("sftp needs a user")
		}
		if !strings.HasPrefix(d.Path, "/") || path.Clean(d.Path) != d.Path {
			return errors.New("sftp needs a clean absolute remote path")
		}
		if _, _, _, _, err := ssh.ParseAuthorizedKey([]byte(d.HostKey)); err != nil {
			return errors.New("sftp needs the server's host key in authorized_keys form")
		}
		if !envName.MatchString(d.PrivateKeyEnv) {
			return errors.New("sftp needs private_key_env naming an environment variable")
		}
	default:
		return fmt.Errorf("kind %q isn't directory, s3 or sftp", d.Kind)
	}
	return nil
}

func loopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

// errNotFound marks an object that isn't there.
var errNotFound = fmt.Errorf("object not found: %w", os.ErrNotExist)

// Deadlines for one remote operation; tests shorten them. An object
// transfer gets the base plus a second per MiB, so a slow link still
// finishes a large snapshot while a stalled one is let go.
var (
	remoteOpTimeout   = time.Minute
	remoteDialTimeout = 30 * time.Second
)

// opTimeout saturates at about 136 years, so a declared size near the
// largest int64 (which --max-object allows) can't wrap it negative (#300).
func opTimeout(size int) time.Duration {
	return remoteOpTimeout + time.Duration(min(size>>20, 1<<32))*time.Second
}

// Response bodies other than an object's are capped at maxSmallBody. An
// object is capped by the limit its reader passes to Get, and a larger one
// is refused before it is read, never cut short.
const maxSmallBody = 1 << 20

var errTooLarge = errors.New("object larger than this stream's limit")

// ---- S3 -------------------------------------------------------------------

// s3Store talks to an S3-compatible bucket with path-style requests signed
// with AWS Signature Version 4. Objects live at prefix + name.
type s3Store struct {
	d                       Destination
	endpoint                *url.URL
	access, secret, session string
	client                  *http.Client
	now                     func() time.Time
}

func openS3(d Destination, lookup func(string) string) (Store, error) {
	if err := d.validate(); err != nil {
		return nil, configError{err}
	}
	u, _ := url.Parse(d.Endpoint)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	s := &s3Store{d: d, endpoint: u, access: lookup(d.AccessKeyEnv), secret: lookup(d.SecretKeyEnv), now: time.Now,
		client: &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	if d.SessionTokenEnv != "" {
		s.session = lookup(d.SessionTokenEnv)
	}
	if s.access == "" || s.secret == "" {
		return nil, credentialsError{fmt.Sprintf("the s3 credentials in %s and %s are missing", d.AccessKeyEnv, d.SecretKeyEnv)}
	}
	return s, nil
}

func (s *s3Store) key(name string) (string, error) {
	if name == "" || strings.Contains(name, "..") || strings.HasPrefix(name, "/") {
		return "", errInvalidName
	}
	return s.d.Prefix + name, nil
}

// do sends one signed request for an object key (or the bucket, when key is
// empty), within ctx and the operation's deadline, and returns the status
// and body. The deadline starts at opTimeout of the request body and, once
// the response headers arrive, is set again from opTimeout of the response
// body's length, so a download gets the same time per MiB as an upload.
// limit caps the body: a longer one is refused, before it is read when the
// length is declared.
func (s *s3Store) do(ctx context.Context, method, key string, query url.Values, body []byte, limit int64) (int, []byte, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var expired atomic.Bool
	deadline := time.AfterFunc(opTimeout(len(body)), func() { expired.Store(true); cancel() })
	defer deadline.Stop()
	status, data, err := s.send(ctx, deadline, method, key, query, body, limit)
	if err != nil && expired.Load() {
		err = fmt.Errorf("s3: no answer within the operation's deadline: %w", context.DeadlineExceeded)
	}
	return status, data, err
}

func (s *s3Store) send(ctx context.Context, deadline *time.Timer, method, key string, query url.Values, body []byte, limit int64) (int, []byte, error) {
	u := *s.endpoint
	u.Path = "/" + s.d.Bucket
	if key != "" {
		u.Path += "/" + key
	}
	u.RawPath = s3Escape(u.Path)
	u.RawQuery = canonicalQuery(query)
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	sum := sha256.Sum256(body)
	signS3(req, hex.EncodeToString(sum[:]), s.access, s.secret, s.session, s.d.Region, s.now())
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		limit = maxSmallBody
	}
	if resp.ContentLength > limit {
		return resp.StatusCode, nil, errTooLarge
	}
	if resp.ContentLength > 0 && !deadline.Reset(opTimeout(int(resp.ContentLength))) {
		return resp.StatusCode, nil, context.DeadlineExceeded // it had already fired
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err == nil && int64(len(data)) > limit {
		err = errTooLarge
	}
	return resp.StatusCode, data, err
}

// s3Failure reports a status and S3's error code, never the response body,
// which can echo request details.
func s3Failure(op string, status int, body []byte) error {
	return &s3StatusError{op: op, status: status, code: s3Code(body)}
}

var s3CodePattern = regexp.MustCompile(`^[A-Za-z]{1,64}$`)

func s3Code(body []byte) string {
	var e struct {
		Code string `xml:"Code"`
	}
	if xml.Unmarshal(body, &e) != nil || !s3CodePattern.MatchString(e.Code) {
		return ""
	}
	return e.Code
}

func (s *s3Store) Put(ctx context.Context, name string, data []byte) error {
	key, err := s.key(name)
	if err != nil {
		return err
	}
	status, body, err := s.do(ctx, http.MethodPut, key, nil, data, maxSmallBody)
	if err != nil {
		return err
	}
	if status/100 != 2 {
		return s3Failure("put", status, body)
	}
	return nil
}

func (s *s3Store) Get(ctx context.Context, name string, limit int64) ([]byte, error) {
	key, err := s.key(name)
	if err != nil {
		return nil, err
	}
	status, body, err := s.do(ctx, http.MethodGet, key, nil, nil, limit)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound && s3Code(body) != "NoSuchBucket" {
		return nil, errNotFound
	}
	if status/100 != 2 {
		return nil, s3Failure("get", status, body)
	}
	return body, nil
}

// Delete treats a missing object as deleted; a missing bucket is an error.
func (s *s3Store) Delete(ctx context.Context, name string) error {
	key, err := s.key(name)
	if err != nil {
		return err
	}
	status, body, err := s.do(ctx, http.MethodDelete, key, nil, nil, maxSmallBody)
	if err != nil {
		return err
	}
	if status/100 == 2 || status == http.StatusNotFound && s3Code(body) != "NoSuchBucket" {
		return nil
	}
	return s3Failure("delete", status, body)
}

// List pages through ListObjectsV2 and returns names under prefix, sorted.
// A page marked truncated without a continuation token is an error, never
// a short listing.
func (s *s3Store) List(ctx context.Context, prefix string) ([]string, error) {
	var out []string
	token := ""
	for page := 0; ; page++ {
		if page > 100000 {
			return nil, fmt.Errorf("%w: too many pages", errUnreadableList)
		}
		q := url.Values{"list-type": {"2"}, "prefix": {s.d.Prefix + prefix}}
		if token != "" {
			q.Set("continuation-token", token)
		}
		status, body, err := s.do(ctx, http.MethodGet, "", q, nil, 16<<20)
		if err != nil {
			return nil, err
		}
		if status/100 != 2 {
			return nil, s3Failure("list", status, body)
		}
		var r struct {
			Contents []struct {
				Key string `xml:"Key"`
			} `xml:"Contents"`
			IsTruncated           bool   `xml:"IsTruncated"`
			NextContinuationToken string `xml:"NextContinuationToken"`
		}
		if err := xml.Unmarshal(body, &r); err != nil {
			return nil, errUnreadableList
		}
		for _, c := range r.Contents {
			if name, ok := strings.CutPrefix(c.Key, s.d.Prefix); ok {
				out = append(out, name)
			}
		}
		if !r.IsTruncated {
			break
		}
		if r.NextContinuationToken == "" {
			return nil, fmt.Errorf("%w: truncated without a continuation token (the service needs ListObjectsV2)", errUnreadableList)
		}
		token = r.NextContinuationToken
	}
	sort.Strings(out)
	return out, nil
}

func (s *s3Store) Close() error {
	s.client.CloseIdleConnections()
	return nil
}

// s3Escape encodes a path as S3's canonical URI does: every byte but the
// unreserved characters and '/' is percent-encoded, once.
func s3Escape(p string) string {
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c == '/' || unreserved(c) {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func unreserved(c byte) bool {
	return 'A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '-' || c == '_' || c == '.' || c == '~'
}

func queryEscape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if c := s[i]; unreserved(c) {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// canonicalQuery sorts and encodes a query as Signature Version 4 requires;
// the same string is sent, so what is signed is what arrives.
func canonicalQuery(q url.Values) string {
	var parts []string
	for k, vs := range q {
		for _, v := range vs {
			parts = append(parts, queryEscape(k)+"="+queryEscape(v))
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, "&")
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

// signS3 signs a request with AWS Signature Version 4 for service s3,
// signing host, x-amz-content-sha256, x-amz-date and, with a session token,
// x-amz-security-token.
func signS3(req *http.Request, payloadHash, access, secret, session, region string, now time.Time) {
	amzDate := now.UTC().Format("20060102T150405Z")
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if session != "" {
		req.Header.Set("X-Amz-Security-Token", session)
	}
	signV4(req, payloadHash, access, secret, region, "s3", amzDate)
}

// signedHeader reports whether a header is signed: host is always, and
// content-type, date, range and every x-amz-* header when set.
func signedHeader(lower string) bool {
	return lower == "content-type" || lower == "date" || lower == "range" || strings.HasPrefix(lower, "x-amz-")
}

// signV4 adds the Authorization header.
func signV4(req *http.Request, payloadHash, access, secret, region, service, amzDate string) {
	headers := map[string]string{"host": req.URL.Host}
	for k, v := range req.Header {
		if lk := strings.ToLower(k); signedHeader(lk) {
			headers[lk] = strings.Join(strings.Fields(strings.Join(v, ",")), " ")
		}
	}
	names := make([]string, 0, len(headers))
	for k := range headers {
		names = append(names, k)
	}
	sort.Strings(names)
	var canonHeaders strings.Builder
	for _, k := range names {
		canonHeaders.WriteString(k + ":" + headers[k] + "\n")
	}
	signed := strings.Join(names, ";")
	uri := req.URL.EscapedPath()
	if uri == "" {
		uri = "/"
	}
	canonical := strings.Join([]string{req.Method, uri, req.URL.RawQuery, canonHeaders.String(), signed, payloadHash}, "\n")
	date := amzDate[:8]
	scope := date + "/" + region + "/" + service + "/aws4_request"
	sum := sha256.Sum256([]byte(canonical))
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(sum[:])
	key := hmacSHA256([]byte("AWS4"+secret), date)
	key = hmacSHA256(key, region)
	key = hmacSHA256(key, service)
	key = hmacSHA256(key, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(key, toSign))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+access+"/"+scope+", SignedHeaders="+signed+", Signature="+signature)
}

// ---- SFTP -----------------------------------------------------------------

// sftpStore keeps one SSH connection, made on first use and again after a
// failure. The server's host key is pinned; no other is accepted. Each
// operation runs under a deadline on the connection, and ends when its ctx
// does: the connection is closed, and the next operation reconnects.
type sftpStore struct {
	d       Destination
	signer  ssh.Signer
	hostKey ssh.PublicKey

	mu       sync.Mutex
	raw      net.Conn
	conn     *ssh.Client
	client   *sftp.Client
	deadline time.Time // the running operation's

	retries atomic.Uint64
}

func openSFTP(d Destination, lookup func(string) string) (Store, error) {
	if err := d.validate(); err != nil {
		return nil, configError{err}
	}
	hostKey, _, _, _, _ := ssh.ParseAuthorizedKey([]byte(d.HostKey))
	signer, err := ssh.ParsePrivateKey([]byte(lookup(d.PrivateKeyEnv)))
	if err != nil {
		return nil, credentialsError{fmt.Sprintf("the sftp private key in %s is missing or invalid", d.PrivateKeyEnv)}
	}
	return &sftpStore{d: d, signer: signer, hostKey: hostKey}, nil
}

// hostKeyAlgorithms asks the server for the pinned key's type, so a server
// with several host keys presents the one pinned.
func hostKeyAlgorithms(k ssh.PublicKey) []string {
	if k.Type() == ssh.KeyAlgoRSA {
		return []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256}
	}
	return []string{k.Type()}
}

func (s *sftpStore) connect() error {
	raw, err := net.DialTimeout("tcp", s.d.Address, remoteDialTimeout)
	if err != nil {
		return fmt.Errorf("sftp connect: %w", err)
	}
	raw.SetDeadline(time.Now().Add(remoteDialTimeout)) // the handshake
	// A handshake that fails after the pinned host key was accepted with
	// x/crypto's authentication failure is the server refusing the key; a
	// disconnect for another reason (too many connections) is not.
	var accepted bool
	pinned := ssh.FixedHostKey(s.hostKey)
	hostKey := func(host string, remote net.Addr, key ssh.PublicKey) error {
		if err := pinned(host, remote, key); err != nil {
			return errHostKeyMismatch
		}
		accepted = true
		return nil
	}
	cc, chans, reqs, err := ssh.NewClientConn(raw, s.d.Address, &ssh.ClientConfig{User: s.d.User, Auth: []ssh.AuthMethod{ssh.PublicKeys(s.signer)},
		HostKeyCallback: hostKey, HostKeyAlgorithms: hostKeyAlgorithms(s.hostKey)})
	if err != nil {
		raw.Close()
		if accepted && strings.Contains(err.Error(), "ssh: unable to authenticate") {
			err = authError{err}
		}
		return fmt.Errorf("sftp connect: %w", err)
	}
	conn := ssh.NewClient(cc, chans, reqs)
	client, err := sftp.NewClient(conn)
	if err != nil {
		conn.Close()
		if class, _ := classify(err); class != ClassNetwork && class != ClassTimeout {
			err = fmt.Errorf("%w: %w", errNoSFTP, err)
		}
		return fmt.Errorf("sftp session: %w", err)
	}
	raw.SetDeadline(time.Time{})
	s.raw, s.conn, s.client = raw, conn, client
	return nil
}

// with runs fn on a connected client, within ctx and a deadline of
// opTimeout(size). The connection is kept between calls with no deadline
// on it: a deadline left set after a success closed it about a minute
// later, and the next upload failed (#391). An error other than a missing
// file drops the connection, so the next call reconnects.
//
// A connection kept from an earlier call can have been closed meanwhile
// by a hop that drops idle flows. When fn fails on one for a network
// reason, with runs it exactly once more on a fresh connection; never after
// a timeout (a stalled destination would hold twice as long), a status,
// a cancellation, or a failure on a connection this call made.
func (s *sftpStore) with(ctx context.Context, size int, fn func(c *sftp.Client) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	kept := s.client != nil
	err := s.attempt(ctx, size, fn)
	if class, _ := classify(err); kept && class == ClassNetwork && ctx.Err() == nil {
		if err = s.attempt(ctx, size, fn); err == nil {
			s.retries.Add(1)
		}
	}
	return err
}

func (s *sftpStore) attempt(ctx context.Context, size int, fn func(c *sftp.Client) error) error {
	if s.client == nil {
		if err := s.connect(); err != nil {
			return err
		}
	}
	// fn may move the deadline (Get does, by the object's size); deadline
	// tells when a failure means the deadline cut the connection.
	s.deadline = time.Now().Add(opTimeout(size))
	s.raw.SetDeadline(s.deadline)
	stop := context.AfterFunc(ctx, func() { s.raw.Close() })
	err := fn(s.client)
	if !stop() && err == nil {
		err = ctx.Err() // cancelled as fn finished: the connection is gone
	}
	if err != nil && ctx.Err() != nil {
		s.drop()
		return ctx.Err()
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		if !time.Now().Before(s.deadline) {
			err = deadlineError{err}
		}
		s.drop()
		return err
	}
	s.raw.SetDeadline(time.Time{})
	return err
}

// setDeadline moves the running operation's deadline.
func (s *sftpStore) setDeadline(t time.Time) {
	s.deadline = t
	s.raw.SetDeadline(t)
}

// Retries counts operations that succeeded on a fresh connection after a
// kept one was found closed.
func (s *sftpStore) Retries() uint64 { return s.retries.Load() }

func (s *sftpStore) drop() {
	if s.client != nil {
		s.client.Close()
		s.conn.Close()
		s.client, s.conn, s.raw = nil, nil, nil
	}
}

func (s *sftpStore) path(name string) (string, error) {
	if name == "" || strings.Contains(name, "..") || strings.HasPrefix(name, "/") {
		return "", errInvalidName
	}
	return path.Join(s.d.Path, name), nil
}

// rootExists refuses a missing remote root, as a directory destination
// refuses an unmounted volume. Any other failure, such as a lost
// connection, is returned as it is.
func (s *sftpStore) rootExists(c *sftp.Client) error {
	info, err := c.Stat(s.d.Path)
	if errors.Is(err, os.ErrNotExist) || err == nil && !info.IsDir() {
		return errRootMissing
	}
	return err
}

// Put writes a temporary file and renames it over the name (the server
// needs the posix-rename@openssh.com extension, as OpenSSH has), so a
// reader never sees half an object.
func (s *sftpStore) Put(ctx context.Context, name string, data []byte) error {
	p, err := s.path(name)
	if err != nil {
		return err
	}
	return s.with(ctx, len(data), func(c *sftp.Client) error {
		if err := s.rootExists(c); err != nil {
			return err
		}
		if err := c.MkdirAll(path.Dir(p)); err != nil {
			return err
		}
		var suffix [8]byte
		if _, err := rand.Read(suffix[:]); err != nil {
			return err
		}
		tmp := path.Join(path.Dir(p), tempPrefix+hex.EncodeToString(suffix[:]))
		f, err := c.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
		if err != nil {
			return err
		}
		_, werr := f.Write(data)
		// fsync@openssh.com where the server has it; a server without it
		// makes the file durable on its own terms.
		if serr := f.Sync(); serr != nil && !unsupported(serr) && werr == nil {
			werr = serr
		}
		if err := errors.Join(werr, f.Close()); err != nil {
			c.Remove(tmp)
			return err
		}
		if err := c.PosixRename(tmp, p); err != nil {
			c.Remove(tmp)
			return err
		}
		return nil
	})
}

// tempPrefix names a put's temporary file; staleTemp is the age at which
// one is a dropped connection's leftover, which a listing removes.
const (
	tempPrefix = ".put-"
	staleTemp  = 24 * time.Hour
)

// unsupported reports a server that lacks an extension, such as fsync.
func unsupported(err error) bool {
	var se *sftp.StatusError
	return errors.As(err, &se) && se.FxCode() == sftp.ErrSSHFxOpUnsupported
}

func (s *sftpStore) Get(ctx context.Context, name string, limit int64) ([]byte, error) {
	p, err := s.path(name)
	if err != nil {
		return nil, err
	}
	var out []byte
	err = s.with(ctx, 0, func(c *sftp.Client) error {
		info, err := c.Stat(p)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return errNotFound
			}
			return err
		}
		if info.Size() > limit {
			return errTooLarge
		}
		s.setDeadline(time.Now().Add(opTimeout(int(info.Size()))))
		f, err := c.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		out, err = io.ReadAll(io.LimitReader(f, info.Size()+1))
		if err == nil && int64(len(out)) != info.Size() {
			err = errChangedWhileRead
		}
		return err
	})
	return out, err
}

// List returns names under prefix, sorted. It removes a put's temporary
// file older than staleTemp, which a dropped connection left behind.
func (s *sftpStore) List(ctx context.Context, prefix string) ([]string, error) {
	var out []string
	root := strings.TrimSuffix(s.d.Path, "/") + "/"
	err := s.with(ctx, 0, func(c *sftp.Client) error {
		if err := s.rootExists(c); err != nil {
			return err
		}
		start := path.Join(s.d.Path, prefix)
		if _, err := c.Stat(start); errors.Is(err, os.ErrNotExist) {
			return nil
		}
		w := c.Walk(start)
		for w.Step() {
			if err := w.Err(); err != nil {
				return err
			}
			info := w.Stat()
			if info.IsDir() {
				continue
			}
			if strings.HasPrefix(info.Name(), tempPrefix) {
				if time.Since(info.ModTime()) > staleTemp {
					c.Remove(w.Path())
				}
				continue
			}
			if rel, ok := strings.CutPrefix(w.Path(), root); ok {
				out = append(out, rel)
			}
		}
		return nil
	})
	sort.Strings(out)
	return out, err
}

func (s *sftpStore) Delete(ctx context.Context, name string) error {
	p, err := s.path(name)
	if err != nil {
		return err
	}
	err = s.with(ctx, 0, func(c *sftp.Client) error { return c.Remove(p) })
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (s *sftpStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.drop()
	return nil
}
