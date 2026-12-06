package backup

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
	"encoding/xml"
	"errors"
	"fmt"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// The AWS Signature Version 4 example from AWS's documentation ("Create a
// signed AWS API request"): IAM ListUsers with the example credentials. The
// signer must give AWS's published signature.
func TestSignatureV4MatchesAWSExample(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, "https://iam.amazonaws.com/?Action=ListUsers&Version=2010-05-08", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	req.Header.Set("X-Amz-Date", "20150830T123600Z")
	empty := sha256.Sum256(nil)
	signV4(req, hex.EncodeToString(empty[:]), "AKIDEXAMPLE", "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY", "us-east-1", "iam", "20150830T123600Z")
	want := "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/iam/aws4_request, SignedHeaders=content-type;host;x-amz-date, Signature=5d672d79c15b13162d9279b0855cfba6789a8edb4c82c400e06b5924a6f2b5d7"
	if got := req.Header.Get("Authorization"); got != want {
		t.Fatalf("authorization\n got %s\nwant %s", got, want)
	}
}

const (
	fakeAccess = "AKIASYNTHETIC0000000"
	fakeSecret = "synthetic-secret-key-for-a-local-fake"
	fakeBucket = "synthetic-backups"
)

// fakeS3Destination serves an S3-compatible bucket on loopback that keeps
// objects as files under a folder, checks every request's signature with
// the fake's own credentials and its payload hash, and pages listings two
// keys at a time. It returns the destination and the bucket's folder.
func fakeS3Destination(t *testing.T) (Destination, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), fakeBucket)
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_S3_ACCESS", fakeAccess)
	t.Setenv("TEST_S3_SECRET", fakeSecret)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sum := sha256.Sum256(body)
		if r.Header.Get("X-Amz-Content-Sha256") != hex.EncodeToString(sum[:]) {
			http.Error(w, "<Error><Code>XAmzContentSHA256Mismatch</Code></Error>", http.StatusBadRequest)
			return
		}
		// Independently of the signer: the payload hash, the date and any
		// session token are among the signed headers.
		auth := r.Header.Get("Authorization")
		_, signedPart, _ := strings.Cut(auth, "SignedHeaders=")
		signed, _, _ := strings.Cut(signedPart, ",")
		want := []string{"host", "x-amz-content-sha256", "x-amz-date"}
		if r.Header.Get("X-Amz-Security-Token") != "" {
			want = append(want, "x-amz-security-token")
		}
		for _, h := range want {
			if !slices.Contains(strings.Split(signed, ";"), h) {
				http.Error(w, "<Error><Code>AccessDenied</Code></Error>", http.StatusForbidden)
				return
			}
		}
		if tok := r.Header.Get("X-Amz-Security-Token"); tok != "" && tok != os.Getenv("TEST_S3_TOKEN") {
			http.Error(w, "<Error><Code>InvalidToken</Code></Error>", http.StatusForbidden)
			return
		}
		check := r.Clone(r.Context())
		check.URL.Host = r.Host
		check.Header = http.Header{}
		for _, h := range []string{"X-Amz-Date", "X-Amz-Content-Sha256", "X-Amz-Security-Token"} {
			if v := r.Header.Get(h); v != "" {
				check.Header.Set(h, v)
			}
		}
		signV4(check, r.Header.Get("X-Amz-Content-Sha256"), fakeAccess, fakeSecret, "us-east-1", "s3", r.Header.Get("X-Amz-Date"))
		if check.Header.Get("Authorization") != r.Header.Get("Authorization") {
			http.Error(w, "<Error><Code>SignatureDoesNotMatch</Code></Error>", http.StatusForbidden)
			return
		}
		bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		if bucket != fakeBucket {
			http.Error(w, "<Error><Code>NoSuchBucket</Code></Error>", http.StatusNotFound)
			return
		}
		file := filepath.Join(root, filepath.FromSlash(key))
		switch {
		case r.Method == http.MethodPut && key != "":
			os.MkdirAll(filepath.Dir(file), 0700)
			if err := os.WriteFile(file, body, 0600); err != nil {
				http.Error(w, "", http.StatusInternalServerError)
			}
		case r.Method == http.MethodGet && key != "":
			data, err := os.ReadFile(file)
			if err != nil {
				http.Error(w, "<Error><Code>NoSuchKey</Code></Error>", http.StatusNotFound)
				return
			}
			w.Write(data)
		case r.Method == http.MethodDelete && key != "":
			os.Remove(file)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2":
			var keys []string
			filepath.WalkDir(root, func(p string, e os.DirEntry, err error) error {
				if err == nil && !e.IsDir() {
					rel, _ := filepath.Rel(root, p)
					if k := filepath.ToSlash(rel); strings.HasPrefix(k, r.URL.Query().Get("prefix")) {
						keys = append(keys, k)
					}
				}
				return nil
			})
			sort.Strings(keys)
			start := 0
			if tok := r.URL.Query().Get("continuation-token"); tok != "" {
				start = sort.SearchStrings(keys, tok)
			}
			end := min(start+2, len(keys))
			type content struct {
				Key string `xml:"Key"`
			}
			out := struct {
				XMLName     xml.Name  `xml:"ListBucketResult"`
				Contents    []content `xml:"Contents"`
				IsTruncated bool      `xml:"IsTruncated"`
				Next        string    `xml:"NextContinuationToken,omitempty"`
			}{IsTruncated: end < len(keys)}
			for _, k := range keys[start:end] {
				out.Contents = append(out.Contents, content{k})
			}
			if out.IsTruncated {
				out.Next = keys[end]
			}
			xml.NewEncoder(w).Encode(out)
		default:
			http.Error(w, "", http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(srv.Close)
	return Destination{Name: "local", Kind: "s3", Endpoint: srv.URL, Bucket: fakeBucket, Region: "us-east-1",
		AccessKeyEnv: "TEST_S3_ACCESS", SecretKeyEnv: "TEST_S3_SECRET"}, root
}

// fakeSFTP is an SSH server on loopback with its own host key, accepting
// one client key, that serves SFTP over the real file system.
type fakeSFTP struct {
	addr      string
	hostKey   ssh.PublicKey
	clientPEM []byte
	// handshakes counts completed SSH handshakes, accepts TCP connections.
	handshakes, accepts *atomic.Int64
	// refuseKey makes the server refuse the client's key from now on.
	refuseKey *atomic.Bool
	// dropAll closes every open connection, as a hop dropping idle flows.
	dropAll func()
}

// sftpOptions vary the fake: a server that also holds an ECDSA host key
// (which x/crypto/ssh would otherwise ask for first), and one that serves
// an in-memory file system rooted at /, as a chrooted account sees.
type sftpOptions struct {
	ecdsaToo, inMemory bool
	// refuseWrites serves an in-memory file system whose writes fail with
	// this status message (permission denied).
	refuseWrites string
	// noSubsystem refuses the SFTP subsystem.
	noSubsystem bool
	// penalty drops every new connection for this long after a refused
	// key, alternating a reset and a close, as OpenSSH 9.8 and later do
	// (PerSourcePenalties).
	penalty time.Duration
}

func newFakeSFTP(t *testing.T, opts ...sftpOptions) fakeSFTP {
	t.Helper()
	var o sftpOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	_, hostPriv, _ := ed25519.GenerateKey(rand.Reader)
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	clientPub, clientPriv, _ := ed25519.GenerateKey(rand.Reader)
	allowed, _ := ssh.NewPublicKey(clientPub)
	block, err := ssh.MarshalPrivateKey(clientPriv, "")
	if err != nil {
		t.Fatal(err)
	}
	handshakes, accepts, refuseKey := &atomic.Int64{}, &atomic.Int64{}, &atomic.Bool{}
	var penalisedUntil atomic.Int64
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
		if string(key.Marshal()) == string(allowed.Marshal()) && !refuseKey.Load() {
			return nil, nil
		}
		penalisedUntil.Store(time.Now().Add(o.penalty).UnixNano())
		return nil, os.ErrPermission
	}}
	cfg.AddHostKey(hostSigner)
	if o.ecdsaToo {
		ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		ecSigner, err := ssh.NewSignerFromKey(ecKey)
		if err != nil {
			t.Fatal(err)
		}
		cfg.AddHostKey(ecSigner)
	}
	var mem sftp.Handlers
	if o.inMemory || o.refuseWrites != "" {
		mem = sftp.InMemHandler()
	}
	if o.refuseWrites != "" {
		mem.FilePut = refusingWriter{o.refuseWrites}
		mem.FileCmd = refusingCmd{mem.FileCmd, o.refuseWrites}
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var open []net.Conn
	dropAll := func() {
		mu.Lock()
		for _, c := range open {
			c.Close()
		}
		open = nil
		mu.Unlock()
	}
	// Cleanup closes any connection a client left open, so a leak can't
	// hang the test, then waits for every server goroutine.
	t.Cleanup(func() {
		l.Close()
		dropAll()
		wg.Wait()
	})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			n := accepts.Add(1)
			if time.Now().UnixNano() < penalisedUntil.Load() {
				if n%2 == 0 {
					c.(*net.TCPConn).SetLinger(0) // a reset
				}
				c.Close()
				continue
			}
			mu.Lock()
			open = append(open, c)
			mu.Unlock()
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer c.Close()
				conn, chans, reqs, err := ssh.NewServerConn(c, cfg)
				if err != nil {
					return
				}
				handshakes.Add(1)
				defer conn.Close()
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					if nc.ChannelType() != "session" {
						nc.Reject(ssh.UnknownChannelType, "")
						continue
					}
					ch, in, err := nc.Accept()
					if err != nil {
						continue
					}
					go func() {
						for req := range in {
							ok := req.Type == "subsystem" && len(req.Payload) > 4 && string(req.Payload[4:]) == "sftp" && !o.noSubsystem
							req.Reply(ok, nil)
							if ok {
								if o.inMemory || o.refuseWrites != "" {
									sftp.NewRequestServer(ch, mem).Serve()
								} else if s, err := sftp.NewServer(ch); err == nil {
									s.Serve()
								}
								ch.Close()
							}
						}
					}()
				}
			}()
		}
	}()
	return fakeSFTP{addr: l.Addr().String(), hostKey: hostSigner.PublicKey(), clientPEM: pem.EncodeToMemory(block),
		handshakes: handshakes, accepts: accepts, refuseKey: refuseKey, dropAll: dropAll}
}

// refusingWriter and refusingCmd fail every write with a status whose
// message the test chooses, as a server's own text.
type refusingWriter struct{ msg string }

func (r refusingWriter) Filewrite(*sftp.Request) (io.WriterAt, error) {
	return nil, &os.PathError{Op: "open", Path: r.msg, Err: syscall.EACCES}
}

type refusingCmd struct {
	sftp.FileCmder
	msg string
}

func (r refusingCmd) Filecmd(req *sftp.Request) error {
	if req.Method == "Mkdir" {
		return r.FileCmder.Filecmd(req)
	}
	return &os.PathError{Op: req.Method, Path: r.msg, Err: syscall.EACCES}
}

// fakeSFTPDestination serves dir over a fake SFTP server.
func fakeSFTPDestination(t *testing.T, dir string) Destination {
	t.Helper()
	f := newFakeSFTP(t)
	t.Setenv("TEST_SFTP_KEY", string(f.clientPEM))
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return Destination{Name: "local", Kind: "sftp", Address: f.addr, User: "backup", Path: dir,
		HostKey: string(ssh.MarshalAuthorizedKey(f.hostKey)), PrivateKeyEnv: "TEST_SFTP_KEY"}
}

// The plan's PR 8 proof: an encrypted backup round-trips through the drill
// and refuses every tampered object, on a fake S3 bucket and a fake SFTP
// server as on a directory.
func TestRemoteDestinationsDrillAndTampering(t *testing.T) {
	for _, kind := range []string{"s3", "sftp"} {
		t.Run(kind, func(t *testing.T) {
			saved := rigKind
			rigKind = kind
			t.Cleanup(func() { rigKind = saved })
			t.Run("drill", TestEncryptedBackupRestoresInTheDrill)
			t.Run("tampering", TestRestoreRefusesTamperedObjects)
			t.Run("store", testStoreContract)
		})
	}
}

// testStoreContract checks one store's operations: put replaces, get of a
// missing object is not-found, list is sorted and complete across pages,
// delete is idempotent, and names can't escape.
func testStoreContract(t *testing.T) {
	r := newRig(t, true)
	s := r.store()
	defer s.Close()
	for i, n := range []string{"a/1", "a/2", "a/3", "b/1", "a/sub/4"} {
		if err := s.Put(ctx, n, []byte{byte(i)}); err != nil {
			t.Fatal(n, err)
		}
	}
	if err := s.Put(ctx, "a/1", []byte("replaced")); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Get(ctx, "a/1", 1<<20); err != nil || string(got) != "replaced" {
		t.Fatalf("get after a replacing put: %q %v", got, err)
	}
	if _, err := s.Get(ctx, "a/1", 7); !errors.Is(err, errTooLarge) {
		t.Fatalf("get of an object over the limit: %v", err)
	}
	if _, err := s.Get(ctx, "a/missing", 1<<20); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("get of a missing object: %v", err)
	}
	got, err := s.List(ctx, "a/")
	if err != nil || strings.Join(got, ",") != "a/1,a/2,a/3,a/sub/4" {
		t.Fatalf("list: %v %v", got, err)
	}
	if err := s.Delete(ctx, "a/2"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "a/2"); err != nil {
		t.Fatalf("second delete: %v", err)
	}
	for _, bad := range []string{"", "../escape", "/absolute"} {
		if err := s.Put(ctx, bad, []byte("x")); err == nil {
			t.Errorf("put %q accepted", bad)
		}
	}
}

// Missing credentials, a wrong secret and a wrong host key fail: the store
// never ships to a server it can't authenticate, or that can't
// authenticate it.
func TestRemoteDestinationsRefuseWrongCredentials(t *testing.T) {
	d, _ := fakeS3Destination(t)
	t.Setenv("TEST_S3_SECRET", "")
	if _, err := d.Open(); err == nil {
		t.Fatal("s3 opened without its secret")
	}
	t.Setenv("TEST_S3_SECRET", "a-wrong-secret")
	s, err := d.Open()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Put(ctx, "x/1", []byte("x")); err == nil || !strings.Contains(err.Error(), "SignatureDoesNotMatch") {
		t.Fatalf("s3 put with a wrong secret: %v", err)
	}

	sd := fakeSFTPDestination(t, t.TempDir())
	other := newFakeSFTP(t)
	sd.HostKey = string(ssh.MarshalAuthorizedKey(other.hostKey))
	ss, err := sd.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	if err := ss.Put(ctx, "x/1", []byte("x")); err == nil {
		t.Fatal("sftp shipped to a server with another host key")
	}
	t.Setenv("TEST_SFTP_KEY", "")
	if _, err := sd.Open(); err == nil {
		t.Fatal("sftp opened without its private key")
	}
}

// A missing remote root fails rather than being created, as an unmounted
// volume does for a directory destination.
func TestSFTPMissingRootFails(t *testing.T) {
	root := filepath.Join(t.TempDir(), "never-made")
	d := fakeSFTPDestination(t, root)
	os.Remove(root)
	s, err := d.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Put(ctx, "x/1", []byte("x")); err == nil {
		t.Fatal("put into a missing root succeeded")
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatal("the missing root was created")
	}
}

// Destinations validate their own fields, and secrets never appear in a
// configuration: only the variables' names.
func TestRemoteDestinationValidation(t *testing.T) {
	hostKey := string(ssh.MarshalAuthorizedKey(newFakeSFTP(t).hostKey))
	good := map[string]Destination{
		"s3":   {Name: "s3", Kind: "s3", Endpoint: "https://s3.example.com", Bucket: "synthetic-backups", Region: "eu-west-1", Prefix: "mandalore/", AccessKeyEnv: "S3_ACCESS", SecretKeyEnv: "S3_SECRET"},
		"sftp": {Name: "sftp", Kind: "sftp", Address: "backup.example.com:22", User: "backup", Path: "/srv/backups", HostKey: hostKey, PrivateKeyEnv: "SFTP_KEY"},
	}
	for name, d := range good {
		if err := d.validate(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	for name, mutate := range map[string]func(d *Destination){
		"s3 over http off loopback": func(d *Destination) { d.Endpoint = "http://s3.example.com" },
		"s3 endpoint with a path":   func(d *Destination) { d.Endpoint = "https://s3.example.com/bucket" },
		"s3 endpoint with userinfo": func(d *Destination) { d.Endpoint = "https://key:secret@s3.example.com" },
		"s3 without a bucket":       func(d *Destination) { d.Bucket = "" },
		"s3 prefix escaping":        func(d *Destination) { d.Prefix = "../" },
		"s3 prefix without slash":   func(d *Destination) { d.Prefix = "mandalore" },
		"s3 secret as a value":      func(d *Destination) { d.SecretKeyEnv = "not a variable name" },
	} {
		d := good["s3"]
		mutate(&d)
		if err := d.validate(); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	for name, mutate := range map[string]func(d *Destination){
		"sftp without a port":     func(d *Destination) { d.Address = "backup.example.com" },
		"sftp relative path":      func(d *Destination) { d.Path = "backups" },
		"sftp without a host key": func(d *Destination) { d.HostKey = "" },
		"sftp key as a value":     func(d *Destination) { d.PrivateKeyEnv = "a pasted key, not a name" },
	} {
		d := good["sftp"]
		mutate(&d)
		if err := d.validate(); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

// Measurements for the note's open questions (docs/design/3.0/03 and 01),
// skipped unless MANDALORE_MEASURE_BACKUP is set:
//   - granularity: how long a committed write takes to be sealed and
//     shipped once the loop polls, per destination kind (the server polls
//     every second, so a write is restorable within about a second plus
//     this);
//   - blob growth: how restore and compare time in the drill grow with the
//     signet's size, which decides when blobs should leave the database.
func TestMeasureBackupGranularityAndRestore(t *testing.T) {
	if os.Getenv("MANDALORE_MEASURE_BACKUP") == "" {
		t.Skip("set MANDALORE_MEASURE_BACKUP=1 to measure")
	}
	for _, kind := range []string{"directory", "s3", "sftp"} {
		t.Run(kind, func(t *testing.T) {
			saved := rigKind
			rigKind = kind
			t.Cleanup(func() { rigKind = saved })
			r := newRig(t, true)
			var total time.Duration
			const n = 50
			for range n {
				write(t, r.signet, "a write to ship")
				start := time.Now()
				r.poll()
				r.upload()
				total += time.Since(start)
			}
			t.Logf("%s: a write sealed and shipped in %s on average (%d writes)", kind, (total / n).Round(10*time.Microsecond), n)
		})
	}
	for _, mib := range []int{16, 64, 256} {
		t.Run(fmt.Sprintf("restore %d MiB", mib), func(t *testing.T) {
			r := newRig(t, true)
			actor := "Owner"
			p := signetdb.Provenance{DeviceID: "device-server", Actor: &actor, Harness: "test", Via: signetdb.ViaCLI}
			chunk := make([]byte, 4<<20)
			for range mib / 4 {
				if _, err := rand.Read(chunk); err != nil {
					t.Fatal(err)
				}
				if _, err := r.signet.Write(ctx, p, func(w *signetdb.Tx) error { _, err := w.PutBlob(append([]byte{}, chunk...)); return err }); err != nil {
					t.Fatal(err)
				}
			}
			if err := r.ship.Start(ctx); err != nil {
				t.Fatal(err)
			}
			r.upload()
			res := Drill(ctx, r.cfg, r.keys, r.state, r.cfg.Destinations[0], "primary", r.path, true, 0)
			if !res.OK {
				t.Fatalf("drill: %+v", res)
			}
			info, _ := os.Stat(r.path)
			t.Logf("%d MiB signet: drill restore %s, compare %s", info.Size()>>20, res.Restore.Round(time.Millisecond), res.Compare.Round(time.Millisecond))
		})
	}
}

// AWS's Signature Version 4 examples for S3 ("Signature Calculations for
// the Authorization Header", the example credentials): GET Object with a
// range, PUT Object with a date header and a storage class, and
// ListObjects. Each fixes the canonical URI, query and header rules.
func TestSignatureV4MatchesAWSS3Examples(t *testing.T) {
	const access, secret, empty = "AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	for name, c := range map[string]struct {
		method, rawURL, payload string
		headers                 map[string]string
		want                    string
	}{
		"get object": {http.MethodGet, "https://examplebucket.s3.amazonaws.com/test.txt", empty,
			map[string]string{"Range": "bytes=0-9"}, "f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"},
		"put object": {http.MethodPut, "https://examplebucket.s3.amazonaws.com/test%24file.text", "44ce7dd67c959e0d3524ffac1771dfbba87d2b6b4b4e99e42034a8b803f8b072",
			map[string]string{"Date": "Fri, 24 May 2013 00:00:00 GMT", "X-Amz-Storage-Class": "REDUCED_REDUNDANCY"}, "98ad721746da40c64f1a55b78f14c238d841ea1380cd77a1b5971af0ece108bd"},
		"list objects": {http.MethodGet, "https://examplebucket.s3.amazonaws.com/?max-keys=2&prefix=J", empty,
			nil, "34b48302e7b5fa45bde8084f4b7868a86f0a534bc59db6670ed5711ef69dc6f7"},
	} {
		t.Run(name, func(t *testing.T) {
			req, err := http.NewRequest(c.method, c.rawURL, nil)
			if err != nil {
				t.Fatal(err)
			}
			for k, v := range c.headers {
				req.Header.Set(k, v)
			}
			req.Header.Set("X-Amz-Date", "20130524T000000Z")
			req.Header.Set("X-Amz-Content-Sha256", c.payload)
			signV4(req, c.payload, access, secret, "us-east-1", "s3", "20130524T000000Z")
			if _, got, _ := strings.Cut(req.Header.Get("Authorization"), "Signature="); got != c.want {
				t.Fatalf("signature %s, want %s", got, c.want)
			}
		})
	}
}

// A session token is sent and signed; a wrong one is refused.
func TestS3SessionToken(t *testing.T) {
	d, _ := fakeS3Destination(t)
	t.Setenv("TEST_S3_TOKEN", "synthetic-session-token")
	d.SessionTokenEnv = "TEST_S3_TOKEN"
	s, err := d.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Put(ctx, "x/1", []byte("x")); err != nil {
		t.Fatalf("put with a session token: %v", err)
	}
	t.Setenv("TEST_S3_TOKEN_OTHER", "another-token")
	d.SessionTokenEnv = "TEST_S3_TOKEN_OTHER"
	s2, err := d.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if err := s2.Put(ctx, "x/2", []byte("x")); err == nil {
		t.Fatal("a wrong session token was accepted")
	}
}

// A server that holds several host keys presents the pinned one: the
// client asks for its type.
func TestSFTPPinnedKeyAmongSeveral(t *testing.T) {
	f := newFakeSFTP(t, sftpOptions{ecdsaToo: true})
	t.Setenv("TEST_SFTP_KEY", string(f.clientPEM))
	d := Destination{Name: "local", Kind: "sftp", Address: f.addr, User: "backup", Path: t.TempDir(),
		HostKey: string(ssh.MarshalAuthorizedKey(f.hostKey)), PrivateKeyEnv: "TEST_SFTP_KEY"}
	s, err := d.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Put(ctx, "x/1", []byte("x")); err != nil {
		t.Fatalf("put to a server with an ECDSA key too: %v", err)
	}
}

// A chrooted account's root is /: names list relative to it.
func TestSFTPRootSlash(t *testing.T) {
	f := newFakeSFTP(t, sftpOptions{inMemory: true})
	t.Setenv("TEST_SFTP_KEY", string(f.clientPEM))
	d := Destination{Name: "local", Kind: "sftp", Address: f.addr, User: "backup", Path: "/",
		HostKey: string(ssh.MarshalAuthorizedKey(f.hostKey)), PrivateKeyEnv: "TEST_SFTP_KEY"}
	s, err := d.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Put(ctx, "stream/g1/0", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if got, err := s.List(ctx, "stream/"); err != nil || strings.Join(got, ",") != "stream/g1/0" {
		t.Fatalf("list under /: %v %v", got, err)
	}
}

// stalledListener accepts connections and never speaks.
func stalledListener(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		l.Close()
		mu.Lock()
		for _, c := range conns {
			c.Close()
		}
		mu.Unlock()
	})
	return l.Addr().String()
}

// A stalled destination, and one whose credentials are missing, are
// failing on their own: the start snapshot, the other destination's
// upload and the upload's return all go on within the stalled one's
// deadline, and the healthy destination restores.
func TestStalledAndUnopenableDestinationsDontHoldBackOthers(t *testing.T) {
	saved, savedDial := remoteOpTimeout, remoteDialTimeout
	remoteOpTimeout, remoteDialTimeout = 300*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { remoteOpTimeout, remoteDialTimeout = saved, savedDial })
	r := newRig(t, true)
	f := newFakeSFTP(t)
	t.Setenv("TEST_SFTP_KEY", string(f.clientPEM))
	r.cfg.Destinations = append(r.cfg.Destinations,
		Destination{Name: "stalled", Kind: "sftp", Address: stalledListener(t), User: "backup", Path: "/srv",
			HostKey: string(ssh.MarshalAuthorizedKey(f.hostKey)), PrivateKeyEnv: "TEST_SFTP_KEY"},
		Destination{Name: "nocreds", Kind: "s3", Endpoint: "http://127.0.0.1:9", Bucket: "synthetic-backups", Region: "us-east-1",
			AccessKeyEnv: "TEST_ABSENT_ACCESS", SecretKeyEnv: "TEST_ABSENT_SECRET"})
	var err error
	if r.keys, err = r.cfg.LoadKeys(true); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	r.startShipper() // the start snapshot touches no destination
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("start took %s", took)
	}
	write(t, r.signet, "shipped beside a stalled destination")
	r.poll()
	start = time.Now()
	if err := r.ship.Upload(ctx); err == nil {
		t.Fatal("upload with a stalled destination reported success")
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("upload took %s behind a stalled destination", took)
	}
	states := map[string]string{}
	rows, err := r.state.DB.Reader.Query("SELECT destination, state FROM backup_state WHERE stream = 'primary'")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var d, st string
		rows.Scan(&d, &st)
		states[d] = st
	}
	rows.Close()
	if states["local"] != "shipped" || states["stalled"] != "failing" || states["nocreds"] != "failing" {
		t.Fatalf("states %v", states)
	}
	if _, _, err := restoreLatest(t, r); err != nil {
		t.Fatalf("restore from the healthy destination: %v", err)
	}
}

// refusingDelete is a destination whose deletes fail, as under an
// append-only bucket policy.
type refusingDelete struct{ Store }

func (refusingDelete) Delete(context.Context, string) error { return errors.New("AccessDenied") }

// A destination that refuses deletes keeps its old generations; the
// others still prune, and no snapshot fails for it.
func TestPruneSkipsADestinationThatRefusesDeletes(t *testing.T) {
	saved := openStore
	openStore = func(d Destination, k Keys) (Store, error) {
		s, err := saved(d, k)
		if d.Name == "appendonly" {
			return refusingDelete{s}, err
		}
		return s, err
	}
	t.Cleanup(func() { openStore = saved })
	r := newRig(t, true)
	other := filepath.Join(t.TempDir(), "appendonly")
	if err := os.Mkdir(other, 0700); err != nil {
		t.Fatal(err)
	}
	r.cfg.RetainGenerations = 1
	r.cfg.Destinations = append(r.cfg.Destinations, Destination{Name: "appendonly", Kind: "directory", Path: other})
	r.startShipper()
	for range 3 {
		r.upload()
		if err := r.ship.Start(ctx); err != nil {
			t.Fatalf("a snapshot failed for a destination's refused deletes: %v", err)
		}
	}
	r.upload()
	gens := func(root string) int {
		names, err := dirStore{root: root}.List(ctx, "primary/")
		if err != nil {
			t.Fatal(err)
		}
		seen := map[string]bool{}
		for _, n := range names {
			if _, g, _, ok := parseName(n); ok {
				seen[g] = true
			}
		}
		return len(seen)
	}
	if n := gens(r.destDir); n != 1 {
		t.Fatalf("the pruning destination keeps %d generations", n)
	}
	if n := gens(other); n < 3 {
		t.Fatalf("the append-only destination keeps %d generations", n)
	}
}

// slowS3 serves every GET as size bytes at rate bytes a second, declaring
// the length unless chunked; it checks no signature.
func slowS3(t *testing.T, size, rate int, chunked bool) Destination {
	t.Helper()
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !chunked {
			w.Header().Set("Content-Length", strconv.Itoa(size))
		}
		w.WriteHeader(http.StatusOK)
		chunk := make([]byte, rate/10)
		for sent := 0; sent < size; sent += len(chunk) {
			if _, err := w.Write(chunk[:min(len(chunk), size-sent)]); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
	}))
	t.Cleanup(h.Close)
	t.Setenv("TEST_S3_ACCESS", "synthetic-access")
	t.Setenv("TEST_S3_SECRET", "synthetic-secret")
	return Destination{Name: "slow", Kind: "s3", Endpoint: h.URL, Bucket: "synthetic-backups", Region: "us-east-1",
		AccessKeyEnv: "TEST_S3_ACCESS", SecretKeyEnv: "TEST_S3_SECRET"}
}

// An S3 download gets the deadline's second per MiB as an upload does: 3
// MiB at 1 MiB/s finishes under a 1 s base deadline (4 s in all).
func TestS3DownloadDeadlineScalesWithSize(t *testing.T) {
	saved := remoteOpTimeout
	remoteOpTimeout = time.Second
	t.Cleanup(func() { remoteOpTimeout = saved })
	s, err := slowS3(t, 3<<20, 1<<20, false).Open()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	data, err := s.Get(ctx, "primary/g/0", 8<<20)
	if err != nil || len(data) != 3<<20 {
		t.Fatalf("slow download: %d bytes, %v", len(data), err)
	}
}

// A declared length over the limit is refused before the body is read; an
// undeclared one is refused once it passes the limit.
func TestS3RefusesAnObjectOverTheLimit(t *testing.T) {
	for name, chunked := range map[string]bool{"declared": false, "chunked": true} {
		t.Run(name, func(t *testing.T) {
			s, err := slowS3(t, 3<<20, 1<<20, chunked).Open()
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			start := time.Now()
			if _, err := s.Get(ctx, "primary/g/0", 1<<20); !errors.Is(err, errTooLarge) {
				t.Fatalf("an object over the limit: %v", err)
			}
			if took := time.Since(start); !chunked && took > 500*time.Millisecond {
				t.Fatalf("refusing a declared length took %s", took)
			}
		})
	}
}

// The drill bounds objects by the live database; with no readable
// database the bound is the default.
func TestObjectLimit(t *testing.T) {
	p := filepath.Join(t.TempDir(), "live.db")
	if err := os.WriteFile(p, make([]byte, 1<<20), 0600); err != nil {
		t.Fatal(err)
	}
	if got := ObjectLimit(p); got != 2<<20+64<<20 {
		t.Fatalf("limit %d", got)
	}
	if got := ObjectLimit(filepath.Join(t.TempDir(), "absent.db")); got != DefaultMaxObject {
		t.Fatalf("limit without a database %d", got)
	}
}

// A bound at the largest int64 reads the object: the stores read one byte
// past the bound to catch an oversized body, and that byte must not wrap
// the bound negative and report a valid backup as undecryptable (#300).
func TestLargestObjectBoundRestores(t *testing.T) {
	for _, kind := range []string{"directory", "s3", "sftp"} {
		t.Run(kind, func(t *testing.T) {
			saved := rigKind
			rigKind = kind
			t.Cleanup(func() { rigKind = saved })
			r := newRig(t, true)
			write(t, r.signet, "a write to restore")
			r.poll()
			r.upload()
			if _, err := Restore(ctx, r.store(), "primary", r.keys, Target{MaxObject: math.MaxInt64}, filepath.Join(t.TempDir(), "x.db")); err != nil {
				t.Fatalf("restore: %v", err)
			}
			if res := Drill(ctx, r.cfg, r.keys, r.state, r.cfg.Destinations[0], "primary", r.path, true, math.MaxInt64); !res.OK {
				t.Fatalf("drill: %+v", res)
			}
		})
	}
}

// The deadline for the largest declared size is long, not negative (#300).
func TestOpTimeoutSaturates(t *testing.T) {
	if got := opTimeout(math.MaxInt64); got < remoteOpTimeout+time.Duration(1<<32)*time.Second {
		t.Fatalf("opTimeout(MaxInt64) = %s", got)
	}
	if got := opTimeout(3 << 20); got != remoteOpTimeout+3*time.Second {
		t.Fatalf("opTimeout(3 MiB) = %s", got)
	}
}
