package adoption

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// sshServer is a test SSH server for Git (#364): on 127.0.0.1 at a free
// port, with its own host key, it accepts only its authorized client keys
// and runs `git-upload-pack '<path>'` for the repositories it serves. It
// records every connection and the key each authenticated with. No sshd
// and no network beyond the loopback.
type sshServer struct {
	t        *testing.T
	listener net.Listener
	hostKey  ssh.Signer
	port     int

	mu          sync.Mutex
	authorized  map[string]bool   // by key fingerprint
	repos       map[string]string // exec path → repository directory
	connections int
	authed      []string // fingerprints that authenticated
	offered     []string // fingerprints offered at all
	wg          sync.WaitGroup
}

// newSSHServer starts a server; it stops, and waits for every session it
// served, in the test's cleanup.
func newSSHServer(t *testing.T) *sshServer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	host, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &sshServer{t: t, listener: l, hostKey: host, port: l.Addr().(*net.TCPAddr).Port,
		authorized: map[string]bool{}, repos: map[string]string{}}
	config := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			fp := ssh.FingerprintSHA256(key)
			s.mu.Lock()
			defer s.mu.Unlock()
			s.offered = append(s.offered, fp)
			if s.authorized[fp] {
				return &ssh.Permissions{Extensions: map[string]string{"fp": fp}}, nil
			}
			return nil, errors.New("unauthorized key")
		},
	}
	config.AddHostKey(host)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.connections++
			s.mu.Unlock()
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				s.serve(conn, config)
			}()
		}
	}()
	t.Cleanup(func() {
		l.Close()
		s.wg.Wait()
	})
	return s
}

func (s *sshServer) serve(conn net.Conn, config *ssh.ServerConfig) {
	defer conn.Close()
	sc, chans, reqs, err := ssh.NewServerConn(conn, config)
	if err != nil {
		return
	}
	defer sc.Close()
	s.mu.Lock()
	s.authed = append(s.authed, sc.Permissions.Extensions["fp"])
	s.mu.Unlock()
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		if nc.ChannelType() != "session" {
			nc.Reject(ssh.UnknownChannelType, "session only")
			continue
		}
		ch, requests, err := nc.Accept()
		if err != nil {
			return
		}
		s.session(ch, requests)
	}
}

// session handles one session: env requests (GIT_PROTOCOL) and one exec
// of git-upload-pack for a served path.
func (s *sshServer) session(ch ssh.Channel, requests <-chan *ssh.Request) {
	defer ch.Close()
	var env []string
	for req := range requests {
		switch req.Type {
		case "env":
			var kv struct{ Name, Value string }
			if ssh.Unmarshal(req.Payload, &kv) == nil && kv.Name == "GIT_PROTOCOL" {
				env = append(env, "GIT_PROTOCOL="+kv.Value)
			}
			req.Reply(true, nil)
		case "exec":
			var cmd struct{ Command string }
			if ssh.Unmarshal(req.Payload, &cmd) != nil {
				req.Reply(false, nil)
				return
			}
			path, ok := strings.CutPrefix(cmd.Command, "git-upload-pack '")
			path, ok2 := strings.CutSuffix(path, "'")
			s.mu.Lock()
			dir := s.repos[path]
			s.mu.Unlock()
			if !ok || !ok2 || dir == "" {
				req.Reply(false, nil)
				return
			}
			req.Reply(true, nil)
			c := exec.Command("git", "upload-pack", "--strict", dir)
			c.Env = append(os.Environ(), env...)
			c.Stdin, c.Stdout, c.Stderr = ch, ch, ch.Stderr()
			status := uint32(0)
			if err := c.Run(); err != nil {
				status = 1
			}
			ch.CloseWrite()
			b := make([]byte, 4)
			binary.BigEndian.PutUint32(b, status)
			ch.SendRequest("exit-status", false, b)
			return
		default:
			req.Reply(false, nil)
		}
	}
}

// publish publishes a work tree's main branch as a bare repository at path
// ("/docs.git" for ssh://host:port/docs.git, "docs.git" for the scp-like
// host:docs.git) that allows fetching any commit by hash.
func (s *sshServer) publish(t *testing.T, dir, path string) {
	t.Helper()
	remote := filepath.Join(t.TempDir(), "served.git")
	runGit(t, dir, "init", "--quiet", "--bare", "--initial-branch=main", remote)
	runGit(t, dir, "push", "--quiet", "file://"+remote, "main")
	runGit(t, remote, "config", "uploadpack.allowAnySHA1InWant", "true")
	s.mu.Lock()
	s.repos[path] = remote
	s.mu.Unlock()
}

// runGit runs Git isolated from the user's configuration (gitOut).
func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	gitOut(t, dir, "", args...)
}

// clientKey is a key pair: its private key written to a file (mode 0600),
// its fingerprint, and its public key.
type clientKey struct {
	path, fingerprint string
	public            ssh.PublicKey
	private           ed25519.PrivateKey
}

// newClientKey writes a new ed25519 key in OpenSSH form to dir/name.
func newClientKey(t *testing.T, dir, name string) clientKey {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	pub, err := ssh.NewPublicKey(priv.Public())
	if err != nil {
		t.Fatal(err)
	}
	return clientKey{path: path, fingerprint: ssh.FingerprintSHA256(pub), public: pub, private: priv}
}

func (s *sshServer) authorize(k clientKey) {
	s.mu.Lock()
	s.authorized[k.fingerprint] = true
	s.mu.Unlock()
}

// knownHostsLine is the server's known-hosts entry, [127.0.0.1]:port.
func (s *sshServer) knownHostsLine() string {
	return knownhosts.Line([]string{knownhosts.Normalize("127.0.0.1:" + strconv.Itoa(s.port))}, s.hostKey.PublicKey()) + "\n"
}

// writeKnownHosts writes a known-hosts file (mode 0600) with text.
func writeKnownHosts(t *testing.T, path, text string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// otherHostKeyLine is a known-hosts entry for the server's address with
// a different key.
func (s *sshServer) otherHostKeyLine(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	k, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return knownhosts.Line([]string{knownhosts.Normalize("127.0.0.1:" + strconv.Itoa(s.port))}, k) + "\n"
}

func (s *sshServer) locator(path string) string {
	return fmt.Sprintf("ssh://git@127.0.0.1:%d%s", s.port, path)
}

// stats are the server's records so far.
func (s *sshServer) stats() (connections int, authed, offered []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.connections, append([]string(nil), s.authed...), append([]string(nil), s.offered...)
}

// fileBytes reads a file whole, for before-and-after comparisons.
func fileBytes(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
