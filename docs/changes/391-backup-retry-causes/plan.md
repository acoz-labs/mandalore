# Plan: backup retries say where and why, and a stuck stream warns (3.1.1)

## Issue

Refs #391. Each backup upload retry is logged with its stream, its
destination and the class of error, without secrets; a destination left
unshipped past a threshold shows as `warn` in `/healthz` and `server
status`, with that class; and the cause of the live server's retries
(about 15 an hour across both streams, with both destinations ending
up shipped) is measured on a test setup with an SFTP and an S3 destination
and either fixed or named as an operator action.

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
  show it. Requirement 2 therefore needs no new mechanism: this PR adds
  the error class to that check's message and proves it end to end with
  a failing SFTP and a failing S3 destination.

Decisions the lead asked to be told of: no schema step, no state-file or
configuration field, no new `/healthz` value, field or HTTP status
(`/healthz` keeps answering 200 with `ok`, `warn` or `fail`), no new public
HTTP path, no plugin change. The only new behaviour an operator can see is
log wording and a longer health message, so 3.1.1 is a patch. The warn
itself is not new: it has existed since 3.0.0 at the same threshold.

## Callers of the upload path

Every path that reaches a destination, traced from `backup.Store`'s
implementations (`internal/backup/remote.go`: `s3Store`, `sftpStore`;
`object.go`: the directory store):

| Caller | Stream | What it does with a destination | Changes here |
| --- | --- | --- | --- |
| Server backup loop, `deliver` (`internal/server/signet.go`), every second, on each write's nudge, and every minute with a checkpoint | each signet's slug and `server` | `Shipper.Upload` puts spooled objects; a destination waiting for a new generation gets a probe put and delete | Logs per destination with the class (step 2) |
| Server shutdown (`Serve`'s final upload, `internal/server/server.go`) | every stream | One last `Poll` and `Upload` within 10 s | Error still ignored, as now: the process is stopping |
| Server start and the daily `backup snapshot` task (`Shipper.Start`, `server.go` and `upkeep.go`) | every stream | Seals a snapshot into the spool; touches no destination. After a successful upload with a new generation pending, `upload` calls `prune`, which lists and deletes old generations | `prune` failures stay silent (retried next generation), as now |
| Weekly `restore drill` task (`backup.Drill`, `upkeep.go`) | every stream, every destination | Lists and gets objects | Unchanged; it records its own health row |
| `mandalore backup drill` (`cmd/mandalore/backup.go`) | one stream | Same as the drill task | Unchanged |
| `mandalore backup restore` (`cmd/mandalore/backup.go`) | one stream | Lists and gets | Unchanged |

Only the server's loop uploads; the CLI only reads. The CLI's drill and
restore print their own errors and are out of scope, except that the error
types this PR adds render safely wherever they surface (step 1).

## Files that change

- `internal/backup/failure.go` (new): the error class of a destination
  failure. `type Failure struct { Destination, Kind, Class, Detail string;
  err error }`. `Class` is one of `timeout`, `auth`, `network`, `remote
  status`, and `local` for Mandalore's own side (spool unreadable, a
  destination that can't open because its credential variable is empty is
  `auth`) and `backlog` for a destination whose backlog was dropped and
  waits for a new generation. `Detail` is chosen from a fixed vocabulary
  (an S3 status and its `Code`, which `s3Code` already limits to letters;
  an SFTP status name such as `permission denied`; `connection refused`,
  `connection reset`, `connection closed`, `host key mismatch`, `no
  answer within the deadline`), never copied from an error's text.
  `Error()` renders `destination <name> (<kind>): <class>: <detail>`;
  `Unwrap` keeps the cause for `errors.Is` but nothing prints it.
  `classify(err) (class, detail)` reads typed errors only: `net.Error`'s
  `Timeout`, `context.DeadlineExceeded`, `syscall` errnos, `io.EOF`,
  `sftp.StatusError`'s code, `sftp.ErrSSHFxConnectionLost`, the SSH
  handshake's errors, and a new typed S3 status error.
  `Failures(err) []*Failure` walks an upload's joined error.
- `internal/backup/remote.go`: `s3Failure` returns a typed
  `*s3StatusError{op, status, code}` (same text as now); 401 and 403, and
  the codes `AccessDenied`, `InvalidAccessKeyId`, `SignatureDoesNotMatch`,
  `ExpiredToken`, `InvalidToken` and `RequestTimeTooSkewed` are `auth`;
  any other status is `remote status`. SFTP's connect wraps the handshake
  error so a key refusal (`auth`) and a host key mismatch (`auth`, detail
  `host key mismatch`) are told apart from a dropped connection
  (`network`). The cause fix from step 0 lands here if it is in
  Mandalore (see Order of work).
- `internal/backup/shipper.go`: `uploadTo` returns `*Failure` for every
  destination failure it reports now (open, put, probe wait, backlog
  dropped). The shipper keeps each destination's latest failure and since
  when in memory (`Shipper.Failing(dest) (Failure, time.Time, bool)`),
  cleared when the destination ships. Nothing new is stored.
- `internal/server/signet.go` (`deliver`): logs per destination instead
  of per stream, once when a destination starts failing and again only
  when its class changes, then one line when it ships again:
  - `mudhorn: backup: upload to offsite (sftp) failing: network
    (connection closed); retrying`
  - `mudhorn: backup: upload to offsite (sftp) shipped again after 2
    attempts in 3s`
  The seal, checkpoint and failing-state lines are unchanged. An error of
  the shipper's own state (not a destination's) logs `upload failing:
  local; retrying`.
- `internal/server/upkeep.go` (`backupHealth`): the warn and fail
  messages gain the class, for example `backup to offsite failing for 12m
  (network: connection closed)`. Same thresholds, states and row.
- Tests: `internal/backup/failure_test.go` (new), `remote_test.go`,
  `internal/server/backup_server_test.go`; see Proof.
- Docs: `docs/server.md` (the log lines and the health message, beside
  the thresholds table); `docs/runbook.md` (what each class means and
  what to check); `docs/repository.md` (lessons from step 0);
  `VERSION` 3.1.0 → 3.1.1; the version pointers in `README.md` and
  `docs/deployment.md`; `docs/releases/3.1.1.md` (new), which gives the
  new log line format, the health message and its unchanged thresholds
  (`backup_warn_minutes`, default 10; `backup_fail_minutes`, default 60),
  the measured cause and any operator action, and says plainly that
  `/healthz` keeps its HTTP status and values (monitors that already alert
  on `warn` see nothing new), that there is no new config or state-file
  field (so no rollback note is needed), no new public HTTP path (no
  Cloudflare allowlist step) and no plugin change.

## Order of work

0. **Measure the cause, before product code.** Run a server built from
   this branch with a local, uncommitted diagnostic (the same
   classification, printed with the raw error, only on this machine) and
   both destination types, each in a container on the factory Colima
   profile (`DOCKER_HOST=unix:///Users/alfred/.colima/factory/docker.sock`;
   the global context is untouched): OpenSSH
   (`linuxserver/openssh-server`) and MinIO. Scripts, logs and results
   go under `/Users/alfred/factory/retained/mandalore-391/`, stdin
   closed, every container and server stopped by name or PID at the end.
   Probes, each for long enough to see a cycle:
   1. Defaults, a write every few minutes (the live server's rhythm):
      count fail-then-recover cycles per stream and destination.
   2. Idle gaps between writes of 1, 5, 15 and 30 minutes, because the
      SFTP store keeps one SSH connection open between uploads and the
      S3 client reuses keep-alive connections: a peer, NAT or proxy that
      drops an idle connection makes the next put fail at once and the
      retry a second later reconnect and succeed, which is exactly the
      observed pattern.
   3. SSH server settings providers use to close idle sessions
      (`ClientAliveInterval`/`ClientAliveCountMax`, OpenSSH 9.2's
      `UnusedConnectionTimeout` and `ChannelTimeout`), and a TCP drop
      without a FIN (container network paused) for the NAT case.
   4. S3 with a server-side idle close shorter than Go's 90 s client idle
      timeout, and a load balancer that resets.
   5. Mandalore-side candidates read from the code: two streams sharing a
      destination, the daily snapshot racing the loop, the probe put.
   The result goes to the lead as soon as it's measured: which probe
   reproduces the cycle, its class and raw error, and whether it's
   Mandalore's (a reused connection that's known dead) or the
   environment's.
   - **If the cause is in Mandalore** (expected shape: a put on a cached
     connection the peer already closed fails instead of reconnecting):
     the store retries that one operation once on a fresh connection when
     the failure is `network` on a reused connection, so a stale
     connection no longer counts as a failure, and the test of step 4
     proves it. A put is safe to repeat (SFTP writes a temporary file
     then renames; S3's put is idempotent). This is the only behaviour
     change beyond logging; if the measured fix differs from this shape,
     I stop and ask the lead before writing it.
   - **If it's environmental**, the PR and the release notes name the
     operator action (for example a provider's idle timeout, or a
     firewall's), and the new log line lets the requester confirm it on
     the live server.
   Either way the PR states whether the live cause is confirmed or only
   reproduced: I can't read the live server, so its first hour of 3.1.1
   logs confirms it.

   **Result (measured 2026-12-06).** The cause is in Mandalore, with an
   environmental trigger, and the fix is the shape above, for SFTP only:
   - A real server with production timing, shipping to both containers,
     logs exactly the live lines for both streams (`a: backup: upload
     failing; retrying`, `server: …`) each time a stream uploads after
     more than a minute idle. The error every time is `destination sftp:
     destination root missing`.
   - Store by store: an SFTP put after 30 s idle succeeds; after 65 s or
     100 s the first put fails within a millisecond and the retry
     succeeds. sshd's own log shows the test path's port forwarder
     closing each connection 60 s after its last traffic. Through a proxy
     that ends idle connections with a FIN, a reset, or by forgetting the
     flow, SFTP fails the same way; S3 never failed, because Go's HTTP
     client discards keep-alive connections the peer has closed.
   - So: the SFTP store keeps one SSH connection across idle periods and
     fails the operation when a hop has closed it, instead of
     reconnecting once; and `rootExists` reports any `Stat` error,
     "connection lost" included, as "destination root missing", which
     would have made even a classified log line wrong. On the live server
     some hop (a NAT, firewall or the provider) drops idle connections the
     same way; about 15 cycles an hour over two streams fits the idle
     gaps between writes.
   - The fix: `sftpStore.with` retries the operation once on a fresh
     connection when it failed with a `network`-class error on a
     connection that was already open (one it didn't just make), and
     `rootExists` calls the root missing only for a real not-exist or
     not-a-directory, passing every other error through. No operator
     action is needed; the release notes say what triggered it.
1. Error classes and the typed S3 and SSH errors, with unit tests per
   class and the secret tests below.
2. Per-destination logging in `deliver`, with tests.
3. The class in the health message; the end-to-end health tests.
4. The cause fix (or the operator action in docs), with its test.
5. Docs, release notes, version and pointers; `docs/repository.md`
   lessons. Simplify pass, self-review against `REVIEW.md` including its
   security pass, then a fresh-context attacker subagent on secrets in
   logs, errors, health and status (wrapped `url.Error`, SSH and SFTP
   errors, remote response bodies), before code review.

## Risks

- **Secrets in logs (the `risky: secrets` flag).** The new lines and
  messages print only the destination's configured name and kind, a
  class and a fixed-vocabulary detail. No error's own text is printed:
  Go's `*url.Error` carries the request URL (today's S3 requests carry
  no credentials in it, as signing is by header and the endpoint refuses
  userinfo, but a presigned query would), an S3 error body can echo
  request details, and an SFTP status message is server-chosen text.
  The tests plant every credential and a URL with secrets where an error
  could carry it, and assert none of it reaches the log, the health row,
  `server status` or `Failure.Error()`.
- **Log volume.** A recovery line doubles the lines per cycle. If step 0
  finds the cause and fixes it, cycles stop; if not, the second line is
  what tells an operator a cycle is harmless.
- **Retrying a put once (only if step 0 lands there).** A retry on a
  half-written SFTP connection leaves a `.put-` temporary file, which a
  listing already removes after 24 hours; S3 has no partial objects. The
  retry happens only for a reused connection, so a destination that is
  down fails as fast as now.
- **The release (the `risky: release` flag).** Patch version, notes and
  pointers are in this PR so they are reviewed with the change. No plugin
  file changes, so installs don't move.
- **`internal/server`'s race-run budget.** The new server tests use short
  thresholds and the existing clock hook, not sleeps, and fail fast on a
  refused port or a stalled listener with shortened deadlines.

## Proof

Tests (all under `bin/ci`):

- Classification: each class from a real failure, not a constructed error:
  S3 against an `httptest` server answering 403 `AccessDenied`, 403
  `SignatureDoesNotMatch`, 503 `SlowDown` and 500 with no code; against a
  closed port (`network`, `connection refused`); a listener that accepts
  and never answers (`timeout`); a server that closes the connection
  mid-response (`network`). SFTP against the existing fake with the wrong
  client key (`auth`), the wrong pinned host key (`auth`, `host key
  mismatch`), a closed port, a stalled listener, a server that closes the
  session after the handshake (`network`), and a read-only root (`remote
  status`, `permission denied`).
- Secrets: the same failing servers, with the access key, secret, session
  token and private key planted as distinctive strings, the S3 fake
  echoing the request's `Authorization` and URL into its error body and
  the SFTP fake putting a secret in its status message; the log, the
  health message, `Status` output and every `Failure.Error()` contain none
  of them.
- Logging: a server with a failing SFTP and a failing S3 destination
  beside a working directory one logs one line per failing destination
  naming the stream, the destination, its kind and the class; no repeat
  while the class holds; one recovery line after the destination returns.
- Health: the same server with each failing destination turns the
  stream's `backup` check to `warn` past `backup_warn_minutes` (clock
  hook), and `/healthz` answers `warn` and `server status` shows the
  message with the class; it returns to `ok` when the destination ships.
- The cause: a test that reproduces step 0's cause in-process fails
  before the fix and passes after (or, if environmental, the docs name
  the action and the class it shows as).

Commands: `bin/container bin/ci` (or `bin/ci`), `bin/sdlc check`,
`go run golang.org/x/vuln/cmd/govulncheck@v1.9.0 ./...`, receipt test
runs with `GOFLAGS=-count=1`. Step 0's scripts and logs stay under the
retained folder and are summarized in the PR.

For the independent verifier: build the candidate, run it against the
same two containers with one destination broken at a time (wrong SFTP key,
MinIO stopped, an S3 key without write permission), and read the log
lines, `server status` and `/healthz`.

## Rollback

Swap back to the 3.1.0 binary. Nothing is stored that 3.1.0 can't read:
no schema step, no state-file or configuration field, and the health row
is the same row with a different message, which 3.1.0 overwrites at its
next check. Monitors reading `/healthz` see the same values and status.
