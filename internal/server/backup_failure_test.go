package server

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/backup"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/testfixture"
	"golang.org/x/crypto/ssh"
)

const plantedSecret = "planted-secret-391"

// failingSFTP is an SFTP destination nothing answers at, with a real
// private key planted in the environment.
func failingSFTP(t *testing.T) (backup.Destination, string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	hostPub, _, _ := ed25519.GenerateKey(rand.Reader)
	hostKey, _ := ssh.NewPublicKey(hostPub)
	_, clientPriv, _ := ed25519.GenerateKey(rand.Reader)
	block, err := ssh.MarshalPrivateKey(clientPriv, plantedSecret)
	if err != nil {
		t.Fatal(err)
	}
	key := string(pem.EncodeToMemory(block))
	t.Setenv("TEST_OFFSITE_KEY", key)
	return backup.Destination{Name: "offsite", Kind: "sftp", Address: addr, User: "backup", Path: "/srv/backup",
		HostKey: string(ssh.MarshalAuthorizedKey(hostKey)), PrivateKeyEnv: "TEST_OFFSITE_KEY"}, strings.Split(key, "\n")[1]
}

// refusingS3 answers every request 403 AccessDenied, echoing the request's
// signature, URL and a planted secret in its body, until accept is set.
func refusingS3(t *testing.T, accept *atomic.Bool) backup.Destination {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		if accept.Load() {
			if r.Method == http.MethodGet {
				io.WriteString(w, "<ListBucketResult></ListBucketResult>")
			}
			return
		}
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprintf(w, "<Error><Code>AccessDenied</Code><Message>%s %s %s</Message></Error>", r.Header.Get("Authorization"), r.URL, plantedSecret)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("TEST_BUCKET_ACCESS", plantedSecret+"-access")
	t.Setenv("TEST_BUCKET_SECRET", plantedSecret+"-secret")
	return backup.Destination{Name: "bucket", Kind: "s3", Endpoint: srv.URL, Bucket: "synthetic-backups", Region: "us-east-1",
		AccessKeyEnv: "TEST_BUCKET_ACCESS", SecretKeyEnv: "TEST_BUCKET_SECRET"}
}

// #391: a failing destination of each kind logs one line per stream naming
// the stream, the destination, its kind and the error class, without
// secrets; once unshipped past backup_warn_minutes it turns the stream's
// backup check, /healthz and server status to warn with the class; and a
// destination that ships again logs that.
func TestFailingDestinationsLogTheirClassAndWarn(t *testing.T) {
	var accept atomic.Bool
	sftpDest, keyLine := failingSFTP(t)
	for _, c := range []struct {
		dest    backup.Destination
		summary string
	}{
		{sftpDest, "network (connection refused)"},
		{refusingS3(t, &accept), "auth (403 AccessDenied)"},
	} {
		t.Run(c.dest.Kind, func(t *testing.T) {
			cfg := testConfig(t, testfixture.NewServerSignet(t, "alpha"))
			cfg.Backup = backupConfig(t, filepath.Join(t.TempDir(), "backup"))
			if err := os.Mkdir(cfg.Backup.Destinations[0].Path, 0700); err != nil {
				t.Fatal(err)
			}
			cfg.Backup.Destinations = append(cfg.Backup.Destinations, c.dest)
			logs := &syncBuffer{}
			s, err := newServer(cfg, logs, fastTiming)
			if err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			now := time.Now()
			s.clock = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
			startUntilCleanup(t, context.Background(), s)
			h := httptest.NewServer(s.Handler())
			t.Cleanup(h.Close)
			receipt(t, mustText(t, connect(t, h, "/mcp", writeToken), rememberArgs("failing-request-0001", "Unshipped offsite")))

			line := func(stream string) string {
				return fmt.Sprintf("%s: backup: upload to %s (%s) failing: %s; retrying", stream, c.dest.Name, c.dest.Kind, c.summary)
			}
			eventually(t, 5*time.Second, "both streams log the failure", func() bool {
				return strings.Contains(logs.String(), line("a")) && strings.Contains(logs.String(), line("server"))
			})
			// Many more attempts fail, and the line isn't repeated.
			eventually(t, 5*time.Second, "more failed attempts", func() bool {
				f, ok := s.serverShip.Failing(c.dest.Name)
				return ok && f.Attempts >= 5
			})
			for _, stream := range []string{"a", "server"} {
				if n := strings.Count(logs.String(), line(stream)); n != 1 {
					t.Fatalf("%s's line logged %d times:\n%s", stream, n, logs.String())
				}
			}
			if strings.Contains(logs.String(), "upload failing") {
				t.Fatalf("a destination's failure was logged as the shipper's own:\n%s", logs.String())
			}

			// The check sees the destination unshipped before the clock moves.
			for _, stream := range []string{"a", "server"} {
				if r := s.backupHealth(context.Background(), stream); r.State != serverdb.HealthOK {
					t.Fatalf("%s just failing: %+v", stream, r)
				}
			}
			mu.Lock()
			now = now.Add(11 * time.Minute)
			mu.Unlock()
			if _, err := s.upkeep.DB.Writer.Exec("UPDATE jobs_schedule SET next_run_at = 0 WHERE task = 'backup'"); err != nil {
				t.Fatal(err)
			}
			want := fmt.Sprintf("backup to %s failing for 11m0s: %s", c.dest.Name, c.summary)
			eventually(t, 5*time.Second, "server status warns with the class", func() bool {
				health := healthOf(t, cfg)
				return health["a/backup"].State == serverdb.HealthWarn && health["a/backup"].Message == want &&
					health["server/backup"].State == serverdb.HealthWarn && health["server/backup"].Message == want
			})
			resp, err := http.Get(h.URL + "/healthz")
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK || string(body) != "warn\n" {
				t.Fatalf("/healthz %d %q", resp.StatusCode, body)
			}

			status, err := Status(context.Background(), cfg, nil)
			if err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(status)
			for _, text := range []string{logs.String(), string(raw)} {
				for _, secret := range []string{plantedSecret, keyLine, "AWS4-HMAC-SHA256", "Signature=", "127.0.0.1"} {
					if strings.Contains(text, secret) {
						t.Fatalf("%q reached the log or status:\n%s", secret, text)
					}
				}
			}

			if c.dest.Kind == "s3" {
				accept.Store(true)
				eventually(t, 5*time.Second, "the destination ships again", func() bool {
					return strings.Contains(logs.String(), "a: backup: upload to bucket (s3) shipped again after ")
				})
			}
		})
	}
}

// fakeDestinations stands in for a shipper in the destination log's tests.
type fakeDestinations struct {
	failing map[string]backup.Failing
	retries map[string]uint64
}

func (f *fakeDestinations) Destinations() []backup.Destination {
	return []backup.Destination{{Name: "offsite", Kind: "sftp"}}
}

func (f *fakeDestinations) Failing(dest string) (backup.Failing, bool) {
	x, ok := f.failing[dest]
	return x, ok
}

func (f *fakeDestinations) Retries(dest string) uint64 { return f.retries[dest] }

// destinationLogRig drives a destinationLog over simulated time.
type destinationLogRig struct {
	f     *fakeDestinations
	l     *destinationLog
	now   time.Time
	lines []string
}

func newDestinationLogRig() *destinationLogRig {
	r := &destinationLogRig{f: &fakeDestinations{failing: map[string]backup.Failing{}, retries: map[string]uint64{}}, now: time.Now()}
	r.l = newDestinationLog(r.f, func(format string, a ...any) { r.lines = append(r.lines, fmt.Sprintf(format, a...)) }, func() time.Time { return r.now })
	return r
}

// fail records a failed attempt as the shipper does, starting a new
// failure when the destination isn't failing.
func (r *destinationLogRig) fail(class, detail string) {
	x, ok := r.f.failing["offsite"]
	if !ok {
		x = backup.Failing{Since: r.now}
	}
	x.Failure = backup.Failure{Destination: "offsite", Kind: "sftp", Class: class, Detail: detail}
	x.Attempts++
	r.f.failing["offsite"] = x
}

func (r *destinationLogRig) ship() { delete(r.f.failing, "offsite") }

// tick observes, then moves the clock on a second, as the loop does.
func (r *destinationLogRig) tick() {
	r.l.observe()
	r.now = r.now.Add(time.Second)
}

func (r *destinationLogRig) want(t *testing.T, want ...string) {
	t.Helper()
	if strings.Join(r.lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("lines:\n%s\nwant:\n%s", strings.Join(r.lines, "\n"), strings.Join(want, "\n"))
	}
}

// The destination log's lines are bounded per destination whatever the
// failures do (#391 code review: a penalised sshd alternated a refused
// key's class on every attempt and logged about a line a second).
func TestDestinationLogIsBounded(t *testing.T) {
	t.Run("classes that change on every attempt", func(t *testing.T) {
		r := newDestinationLogRig()
		details := []string{"connection reset", "connection closed", "connection refused"}
		for i := 0; i < 30*60; i++ {
			r.fail(backup.ClassNetwork, details[i%3])
			r.tick()
		}
		r.ship()
		r.tick()
		r.want(t,
			"backup: upload to offsite (sftp) failing: network (connection reset); retrying",
			"backup: upload to offsite (sftp) still failing: network (connection closed) after 602 failed attempts in 10m1s; retrying",
			"backup: upload to offsite (sftp) still failing: network (connection refused) after 1203 failed attempts in 20m2s; retrying",
			"backup: upload to offsite (sftp) shipped again after 1800 failed attempts in 30m0s",
		)
	})
	t.Run("a destination that fails and ships every other second", func(t *testing.T) {
		r := newDestinationLogRig()
		for i := 0; i < 25*60; i++ {
			if i%2 == 0 {
				r.fail(backup.ClassNetwork, "connection closed")
			} else {
				r.ship()
			}
			r.tick()
		}
		r.want(t,
			"backup: upload to offsite (sftp) failing: network (connection closed); retrying",
			"backup: upload to offsite (sftp) shipped again after 1 failed attempt in 1s",
			"backup: upload to offsite (sftp) failing: network (connection closed); retrying (299 more failures since the last line)",
			"backup: upload to offsite (sftp) shipped again after 1 failed attempt in 1s",
			"backup: upload to offsite (sftp) failing: network (connection closed); retrying (299 more failures since the last line)",
			"backup: upload to offsite (sftp) shipped again after 1 failed attempt in 1s",
		)
	})
	t.Run("a failure counted while quiet, then logged", func(t *testing.T) {
		r := newDestinationLogRig()
		r.fail(backup.ClassNetwork, "connection closed")
		r.tick()
		r.ship()
		r.tick()
		for i := 0; i < 11*60; i++ { // one failure, lasting past the quiet window
			r.fail(backup.ClassNetwork, "connection closed")
			r.tick()
		}
		r.want(t,
			"backup: upload to offsite (sftp) failing: network (connection closed); retrying",
			"backup: upload to offsite (sftp) shipped again after 1 failed attempt in 1s",
			"backup: upload to offsite (sftp) failing: network (connection closed); retrying",
		)
	})
	t.Run("reconnects", func(t *testing.T) {
		r := newDestinationLogRig()
		for i := 0; i < 25*60; i++ {
			r.f.retries["offsite"] = uint64(i + 1)
			r.tick()
		}
		r.want(t,
			"backup: upload to offsite (sftp) reconnected after a dropped connection (1 since start)",
			"backup: upload to offsite (sftp) reconnected after a dropped connection (601 since start)",
			"backup: upload to offsite (sftp) reconnected after a dropped connection (1201 since start)",
		)
	})
}
