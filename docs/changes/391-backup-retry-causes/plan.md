# Plan: backup retries say where and why, and a stuck stream warns (3.1.1)

## Issue

Refs #391. Each backup upload retry is logged with its stream, its
destination and the class of error, without secrets; a destination left
unshipped past a threshold shows as `warn` in `/healthz` and `server
status`, with that class; and the cause of the live server's retries
(about 15 an hour across both streams, with both destinations ending
up shipped) is measured on a test setup with an SFTP and an S3 destination
and fixed.

**The cause (step 0, corrected in plan review):** Mandalore's own SFTP
operation deadline. The SFTP store keeps one SSH connection between
uploads and sets a deadline on it before each operation (a minute plus a
second per MiB) but never clears it after a success. About a minute after
a stream's last upload the deadline passes, the SSH client closes its own
connection, and the next upload fails at once ("connection lost", which
the store misreports as "destination root missing"). The loop's retry a
second later reconnects and ships. So every write after more than a
minute idle cost one failure and one log line, on both streams. No
operator action is needed. Whether a hop on the live path also drops idle
connections is unknown; the bounded retry below covers that, and the live
log after the swap shows whether one does.

What exists now, and what this changes:

- The backup loop (`deliver`, `internal/server/signet.go`) logs
  `<stream>: backup: upload failing; retrying` when a stream's upload
  starts failing, and nothing when it recovers. The upload's error, which
  names the failing destination, is thrown away. 15 lines an hour
  therefore means about 15 fail-then-recover cycles an hour, not 15
  retries of one failure.
- The per-stream `backup` health check (`backupHealth`,
  `internal/server/upkeep.go`) already warns after `backup_warn_minutes`
  (default 10) and fails after `backup_fail_minutes` (default 60) while a
  destination isn't `shipped`, and `server status` and `/healthz` already
  show it. It never showed these cycles: each recovered within about a
  second, and the check samples once a minute. Requirement 2 therefore
  needs no new mechanism: this PR adds the error class to that check's
  message and proves it end to end with a failing SFTP and a failing S3
  destination.

Decisions the lead asked to be told of: no schema step, no state-file or
configuration field, no new `/healthz` value, field or HTTP status
(`/healthz` keeps answering 200 with `ok`, `warn` or `fail`), no new public
HTTP path, no plugin change. The only new behaviour an operator can see is
log wording, a longer health message, and SFTP uploads that no longer
fail after an idle minute, so 3.1.1 is a patch. The warn itself is not
new: it has existed since 3.0.0 at the same threshold.

## Callers of the upload path

Every path that reaches a destination, traced from `backup.Store`'s
implementations (`internal/backup/remote.go`: `s3Store`, `sftpStore`;
`internal/backup/config.go`: the directory store, `dirStore`):

| Caller | Stream | Opener | What it does with a destination | Changes here |
| --- | --- | --- | --- | --- |
| Server backup loop, `deliver` (`internal/server/signet.go`), every second, on each write's nudge, and every minute with a checkpoint | each signet's slug and `server` | the shipper's `openStore`, kept open across uploads | `Shipper.Upload` puts spooled objects; a destination waiting for a new generation gets a probe put and delete | Logs per destination with the class (step 3); the deadline fix and retry (step 1) |
| Server shutdown (`Serve`'s final upload, `internal/server/server.go`) | every stream | the same kept stores | One last `Poll` and `Upload` within 10 s | Error still ignored, as now: the process is stopping |
| Server start and the daily `backup snapshot` task (`Shipper.Start`, `server.go` and `upkeep.go`) | every stream | the same kept stores | Seals a snapshot into the spool; touches no destination. After a successful upload with a new generation pending, `upload` calls `prune`, which lists and deletes old generations | `prune` failures stay silent (retried next generation), as now |
| Weekly `restore drill` task (`backup.Drill`, `upkeep.go`) | every stream, every destination | `openStore`, fresh per run (`drill.go`), so it never met the stale deadline | Lists and gets objects | Unchanged; it records its own health row |
| `mandalore backup drill` (`cmd/mandalore/backup.go`) | one stream | as the drill task | Same as the drill task | Unchanged |
| `mandalore backup restore` (`cmd/mandalore/backup.go`) | one stream | `Destination.OpenWith`, fresh per run | Lists and gets | Unchanged |

Only the server's long-lived shipper keeps a connection across idle time,
so only it hit the cause. The CLI's drill and restore print their own
errors and are out of scope, except that the error types this PR adds
render safely wherever they surface.

## Files that change

- `internal/backup/remote.go`, the cause and its defence:
  - **The fix.** `sftpStore.with` clears the connection's deadline
    (`SetDeadline(time.Time{})`) once an operation succeeds, and so does
    `Get` after its second, size-based `SetDeadline`. A kept connection
    then has no deadline while idle.
  - **One retry, for hops that drop idle connections** (the proxy probes
    show such a hop breaks SFTP the same way). Bounds, each tested:
    - exactly once, structurally: no loop;
    - only when the connection existed before this call, decided before
      `connect`;
    - only on the `network` class (`sftp.ErrSSHFxConnectionLost`,
      `io.EOF`, connection reset, broken pipe); never on an
      `sftp.StatusError`, `errNotFound`, `errTooLarge`, a `ctx` error or
      a timeout, so a stalled destination fails as fast as now (one
      deadline, not two) and the 10 s shutdown upload isn't doubled;
    - the retry's `connect` is fresh, so an auth or host key error there
      is returned as is and never retried; a missing root on a live
      connection is not network-class and isn't retried.
    The store counts its retries (`sftpStore.Retries()`, read through an
    optional interface), so a lossy hop stays visible (see the logging).
  - **`rootExists`** reports the root missing only for a real not-exist
    or not-a-directory, and passes every other error through to be
    classified.
  - `s3Failure` returns a typed `*s3StatusError{op, status, code}` (same
    text as now). SFTP's `connect` keeps the handshake error typed so a
    key refusal and a host key mismatch are told apart from a dropped
    connection.
- `internal/backup/failure.go` (new): the error class of a destination
  failure. `type Failure struct { Destination, Kind, Class, Detail string;
  err error }`. `Error()` renders `destination <name> (<kind>): <class>`
  plus `: <detail>` when there is one; `Unwrap` keeps the cause for
  `errors.Is`, but nothing prints its text. `classify(err) (class,
  detail)` reads typed errors and sentinels only, and `Detail` comes from
  a fixed vocabulary, never from an error's text. Classes:
  - `timeout`: `net.Error` with `Timeout()`, `context.DeadlineExceeded`,
    the S3 operation deadline (`no answer within the deadline`).
  - `network`: `sftp.ErrSSHFxConnectionLost` and `io.EOF` (`connection
    closed`), `ECONNREFUSED` (`connection refused`), `ECONNRESET`
    (`connection reset`), `EPIPE` (`broken pipe`), DNS failure (`name
    not resolved`), other dial errors (`unreachable`).
  - `auth`: S3 401 and 403 and the codes `AccessDenied`,
    `InvalidAccessKeyId`, `SignatureDoesNotMatch`, `ExpiredToken`,
    `InvalidToken`, `RequestTimeTooSkewed` (detail: status and code); the
    SSH handshake's key refusal (`key refused`) and host key mismatch
    (`host key mismatch`); missing credentials (`credentials missing`).
  - `remote status`: any other S3 status (detail: status and code, which
    `s3Code` limits to letters); an `sftp.StatusError` by code name
    (`permission denied`, `no such file`, `failure`, `unsupported`); the
    root missing (`destination root missing`); an unreadable S3 listing
    (`unreadable listing`).
  - `local`: Mandalore's own side: the spool or the backup state
    unreadable, an invalid object name, an object over its limit, a seal
    that failed (see `MarkFailing` below).
  - `backlog`: a destination whose backlog went over its cap and was
    dropped (`backlog dropped`), or that waits for a new generation
    (`waiting for a new generation`).
  - `other`: anything else, with no detail. A test feeds it an error
    whose text holds a planted secret and checks the rendering has none.
  The sweep: every `errors.New` and `fmt.Errorf` in `remote.go`,
  `config.go` (the directory store and the openers), `object.go` and
  `shipper.go` that can reach a `Failure` gets a typed error or sentinel
  mapped above; the list goes in the PR with each one's class.
  `Failures(err) []*Failure` walks an upload's joined error.
- `internal/backup/shipper.go`: `uploadTo` returns `*Failure` for every
  destination failure it reports now (open, put, probe wait, backlog
  dropped). The shipper keeps each destination's latest failure, since
  when, and its failed attempts in memory (`Shipper.Failing(dest)`),
  cleared when the destination ships. `MarkFailing` (a seal that failed)
  records `local` (`seal failing`) for every destination. Nothing new is
  stored.
- `internal/server/signet.go` (`deliver`): logs per destination instead
  of per stream, when a destination starts failing, when its class
  changes, and when it ships again (bounded; see below):
  - `mudhorn: backup: upload to offsite (sftp) failing: network
    (connection closed); retrying`
  - `mudhorn: backup: upload to offsite (sftp) shipped again after 2
    failed attempts in 3s`
  - and, when a store's retry count rose during an upload that shipped:
    `mudhorn: backup: upload to offsite (sftp) reconnected after a
    dropped connection (3 since start)`, so a lossy hop stays visible.
  **Code review round 1** found a refused SFTP key logging about a line a
  second: OpenSSH 9.8 and later penalise the address after a refused key
  and drop its connections, so the class alternated between `auth` and
  `network`. Two changes since:
  - The lines are bounded per destination: a failing line at most every
    10 minutes (the first at once; failures within that window are
    counted into the next line), a `still failing` line for a class or
    detail change at most every 10 minutes, a shipped-again line only for
    a logged failure, and the reconnect line at most every 10 minutes.
  - An `auth` failure isn't replaced by `network` or `timeout` until 15
    minutes after the last attempt refused for auth (longer than
    OpenSSH's largest default penalty, 10 minutes); every other class
    shows as the latest, so a seal failure or a fixed key can't hide a
    later network failure (the attacker pass on round 2). Backing off
    after `auth` was not chosen: it would change retry timing, which
    stays as in 3.1.0.
  The seal, checkpoint and failing-state lines are unchanged. An error of
  the shipper's own state (not a destination's) logs `upload failing:
  local; retrying`.
- `internal/server/upkeep.go` (`backupHealth`): the warn and fail
  messages gain the class, for example `backup to offsite failing for
  12m0s: network (connection closed)`, or `local (seal failing)` after a
  seal failure. `backupHealth(stream)` reaches the stream's shipper through
  `shipperOf`: each signet's `g.ship` by slug, and `s.serverShip` for
  `server` (both set once, at construction). Same thresholds, states and row.
- Tests: `internal/backup/failure_test.go` (new), `remote_test.go`,
  `internal/server/backup_failure_test.go` (new); see Proof.
- Docs: `docs/server.md` (the log lines and the health message, beside
  the thresholds table); `docs/runbook.md` (what each class means and
  what to check); `docs/repository.md` (the lesson: a deadline set on a
  kept connection must be cleared after the operation);
  `VERSION` 3.1.0 → 3.1.1; the version pointers in `README.md` and
  `docs/deployment.md`; `docs/releases/3.1.1.md` (new), which gives the
  cause (Mandalore's own deadline; no operator action), why `server
  status` and `/healthz` never showed it, the new log line format, the
  health message and its unchanged thresholds (`backup_warn_minutes`,
  default 10; `backup_fail_minutes`, default 60), and says plainly that
  `/healthz` keeps its HTTP status and values (monitors that already alert
  on `warn` see nothing new), that there is no new config or state-file
  field (so no rollback note is needed), no new public HTTP path (no
  Cloudflare allowlist step) and no plugin change.

## Order of work

0. **Measure the cause, before product code** (done). A server built
   from this branch with a local, uncommitted diagnostic, and both
   destination types in containers on a dedicated Colima profile (the
   global Docker context untouched): OpenSSH
   (`linuxserver/openssh-server`) and SeaweedFS's S3 gateway (MinIO's
   images are no longer pullable). Scripts, logs and results are kept on
   the build machine, outside the repository.

   **Result.**
   - A real server with production timing, shipping to both containers,
     logs exactly the live lines for both streams (`a: backup: upload
     failing; retrying`, `server: …`) each time a stream uploads after
     more than a minute idle. The error every time is `destination sftp:
     destination root missing`.
   - Store by store: an SFTP put after 30 s idle succeeds; after 65 s or
     100 s the first put fails within a millisecond and the retry
     succeeds. With `remoteOpTimeout` shortened to 10 s, the put fails
     after 15 s idle and succeeds after 5 s or 8 s: the failure follows
     the deadline, not the network (`probeD-optimeout10s.log`; the plan
     reviewer measured the same on a native loopback sshd, and that a
     cleared deadline keeps the same connection working past 75 s).
     sshd logs the client closing the connection. My first reading, the
     port forwarder's idle limit, was wrong: 60 s is `remoteOpTimeout`.
   - Through a proxy that ends idle connections after 20 s with a FIN, a
     reset, or by forgetting the flow, SFTP fails the same way; S3 never
     failed at any gap, because Go's HTTP client discards keep-alive
     connections the peer closed.
1. The deadline fix, `rootExists`, and the bounded retry, with their
   tests (the no-new-connection test first, failing before the fix).
2. Error classes, the typed S3 and SSH errors and the sweep, with unit
   tests per class and the secret tests below.
3. Per-destination logging in `deliver`, with tests.
4. The class in the health message; the end-to-end health tests.
5. Docs, release notes, version and pointers; the `docs/repository.md`
   lesson. Simplify pass, self-review against `REVIEW.md` including its
   security pass, then a fresh-context attacker subagent on secrets in
   logs, errors, health and status (wrapped `url.Error`, SSH and SFTP
   errors, remote response bodies, the retry path), before code review.

## Risks

- **Secrets in logs (the `risky: secrets` flag).** The new lines and
  messages print only the destination's configured name and kind, a
  class and a fixed-vocabulary detail. No error's own text is printed:
  Go's `*url.Error` carries the request URL (today's S3 requests carry
  no credentials in it, as signing is by header and the endpoint refuses
  userinfo, but a presigned query would), an S3 error body can echo
  request details, an SFTP status message is server-chosen text, and a
  dial error carries `host:port`. The tests plant every credential where
  an error could carry it, and assert none reaches the log, the health
  row, `server status` or `Failure.Error()`.
- **The retry.** Safe to repeat: a put writes a random `.put-<hex>`
  temporary file with `O_EXCL` and renames it over the name, so a retry
  after a landed rename renames identical bytes over it, and one after a
  partial write leaves a temporary file a listing removes after 24 hours;
  delete treats a missing file as done; stat, list and get are reads;
  `MkdirAll` is idempotent. It can't hide a fault: it never runs on a
  timeout, a status error or a fresh connection, and the retry's own
  failure is reported as is.
- **Log volume.** A recovery line doubles the lines per cycle, and a
  reconnect line appears per dropped connection. With the deadline fixed,
  neither should appear on a healthy path; if they do, they name the
  hop's effect.
- **The release (the `risky: release` flag).** Patch version, notes and
  pointers are in this PR so they are reviewed with the change. No plugin
  file changes, so installs don't move.
- **`internal/server`'s race-run budget.** The new server tests use short
  thresholds and the existing clock hook, not sleeps, and fail fast on a
  refused port or a stalled listener with shortened deadlines.

## Proof

Tests (all under `bin/ci`):

- The cause: against the in-process SFTP fake, which counts handshakes,
  a put, an idle past a shortened `remoteOpTimeout`, and a second put
  that succeeds with **no new handshake**. It fails on today's code (the
  retry alone would make the put succeed, but with a second handshake).
- The retry: a hop that closes the kept connection (a proxy in the test)
  makes the next put succeed with exactly one new handshake and the
  retry count at 1. Bounds: a fresh connection that fails isn't retried
  (one handshake attempt); a timeout on a kept connection isn't retried
  (one deadline's wait); a status error (read-only root) and a ctx
  cancellation aren't retried; a retry whose reconnect is refused for
  auth returns `auth` and makes no third attempt.
- `rootExists`: a missing root on a live connection is `remote status:
  destination root missing`; a dead connection is `network`.
- Classification: each class from a real failure, not a constructed
  error: S3 against an `httptest` server answering 403 `AccessDenied`,
  403 `SignatureDoesNotMatch`, 503 `SlowDown` and 500 with no code;
  against a closed port (`network`, `connection refused`); a listener
  that accepts and never answers (`timeout`); a server that closes the
  connection mid-response (`network`). SFTP with the wrong client key
  (`auth`), the wrong pinned host key (`auth`, `host key mismatch`), a
  closed port, a stalled listener, and a read-only root (`remote status`,
  `permission denied`). An unrecognised error renders as `other` with no
  error text.
- Secrets: the same failing servers, with the access key, secret, session
  token and private key planted as distinctive strings, the S3 fake
  echoing the request's `Authorization` and URL into its error body, the
  SFTP fake putting a secret in its status message, and the retry path
  (a kept connection dropped, then the reconnect's auth refused); the
  log, the health message, `Status` output and every `Failure.Error()`
  contain none of them.
- Logging: a server with a failing SFTP and a failing S3 destination
  beside a working directory one logs one line per failing destination
  naming the stream, the destination, its kind and the class; no repeat
  while the class holds; one recovery line after the destination returns.
- Health: the same server with each failing destination turns the
  stream's `backup` check to `warn` past `backup_warn_minutes` (clock
  hook), and `/healthz` answers `warn` and `server status` shows the
  message with the class; it returns to `ok` when the destination ships.

Commands: `bin/container bin/ci` (or `bin/ci`), `bin/sdlc check`,
`go run golang.org/x/vuln/cmd/govulncheck@v1.9.0 ./...`, receipt test
runs with `GOFLAGS=-count=1`. Step 0 is rerun on the fixed build: the
end-to-end server against both containers with idle gaps over a minute
logs no retry.

For the independent verifier: build the candidate, run it against an
OpenSSH and an S3 server with writes more than a minute apart (no retry
lines), then with one destination broken at a time (wrong SFTP key, the
S3 server stopped, an S3 key without write permission), and read the log
lines, `server status` and `/healthz`.

## Rollback

Swap back to the 3.1.0 binary. Nothing is stored that 3.1.0 can't read:
no schema step, no state-file or configuration field, and the health row
is the same row with a different message, which 3.1.0 overwrites at its
next check. Monitors reading `/healthz` see the same values and status.
3.1.0's SFTP retries return with it.
