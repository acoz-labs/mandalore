# Plan: complete refused replies (3.0.1)

## Issue

Refs #387. A refused POST whose body the server doesn't read gets a whole
reply before its connection closes, so proxies pass the 401 on and OAuth
clients with an expired token refresh or sign in again; released as 3.0.1.

## Files that change

- `internal/server/bodies.go`: the refusal wrapper (`closeOnRefusal`)
  holds a refusal's reply while the handler runs and sends it after,
  framed by Content-Length, then half-closes the connection and closes it
  shortly after, never reading the body. It applies to any refusal of a
  body not read to its end, so a body refused part-read (over 64 KiB, too
  slow, over the credential-less cap) isn't drained either.
  The write deadline is set before the held reply's first byte, and a
  4xx sent after the reply has started isn't held (attacker pass).
- `internal/server/ingest.go`, `unauthenticated.go`: comments only, where
  they said net/http drains a refused body.
- `internal/server/refusal_reply_test.go` (new), `bodies_test.go`: wire
  tests for each refused POST, a reverse-proxy test, and the existing
  close-path test updated to the "read to its end" rule.
- `VERSION`, `docs/releases/3.0.1.md`, `README.md`, and whatever
  `bin/check-current-docs` needs for 3.0.1.

## Order of work

1. Reproduce on v3.0.0: curl's exit 18 on a refused POST with a body.
2. The wrapper change and its tests; the tests fail on the old wrapper.
3. An attacker pass on the new reply path; fix what it finds.
4. Version bump, release notes, README; `bin/ci`.

## Risks

- A refusal now waits for its handler to return before anything is
  sent. Every refusal handler is short and writes a line or a small JSON
  envelope; the held body is capped at 64 KiB.
- The connection stays half-closed for 500 ms after the reply, with no
  goroutine and no read, so a flood of refusals holds sockets briefly,
  as net/http's own close does.
- Behind HTTP/2 (not used: cloudflared speaks HTTP/1.1 to the origin),
  the take-over fails and net/http ends the stream itself.

## Proof

Strict HTTP/1.1 parsing of every refused reply (no token, forged token,
expired token with its `WWW-Authenticate` challenge, wrong content type,
over 64 KiB, the credential-less cap, and the ingest refusals), with
Content-Length framing, the close after the reply, and a count of the
bytes the server read; an `httputil.ReverseProxy` in front gets the 401,
not a 502. Each fails on the old wrapper. `bin/ci`.

## Rollback

Reinstall 3.0.0's binary. No data, schema or state-file change.
