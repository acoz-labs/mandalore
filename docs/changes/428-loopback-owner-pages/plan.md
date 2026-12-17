# Plan: owner pages in loopback-trust mode

## Issue

Refs #428, as amended by its triage comment (A1 to A4). With `auth:
loopback-trust` and `public_url: http://localhost:PORT`, the owner can
enroll a passkey, sign in and use every page, while MCP keeps token-free
loopback access. Release target 3.7.0, Creed version 14.

## Decisions

"Shown" below means the reviewer ran it before planning, on 3.6.0 or on a
throwaway prototype. Everything else is from reading the code, and the Proof
section tests it.

### 1. The owner side is its own type

`newAuthServer` (`internal/server/oauth.go`) builds passkeys, sessions, the
OAuth endpoints and bearer protection in one constructor. It splits in two:

- **`ownerServer`** (`owner.go`) holds the store, sessions, passkey
  ceremonies, the cookie rule and page rendering. Its endpoints are
  `/owner/enroll`, `/owner/register/*`, `/owner/login/*` and `/creed`. It
  never receives the signets, so it can't set `g.protected`, and it has no
  method for a client endpoint.
- **`authServer`** (`oauth.go`) embeds `*ownerServer` and adds `/register`,
  `/authorize`, `/consent`, `/token`, `/revoke`, both kinds of well-known
  metadata, and `g.protected`. Its constructor takes a built `ownerServer`.

Embedding keeps `s.oauth.now`, `s.oauth.store` and `s.oauth.startSession`
working, so the existing tests compile unedited. The shared `prune` splits:
the owner side prunes ceremonies, the OAuth side codes and requests.

`Server` gets `owner *ownerServer` beside `oauth *authServer`:

| Mode | `owner` | `oauth` |
| --- | --- | --- |
| `oauth` | built | built on it |
| `loopback-trust`, host name | built | nil |
| `loopback-trust`, IP address | nil | nil |
| `insecure-test` | nil | nil |

With `oauth` nil, every client endpoint and all protected-resource metadata
answer 404, and MCP stays on `loopbackTrust`. That includes its refusal of
`http://[::1]:PORT/mcp`, which answers 401 today (shown) and still will.

### 2. What each `s.oauth` check becomes

| Place | Becomes |
| --- | --- |
| Construction (`server.go`) | The table above |
| Endpoint lookup (`server.go`) | The owner's endpoints, then the OAuth ones if `oauth` is set |
| `servePages` guard, session reads, sign-in pages, event-stream rechecks (`pages.go`) | `s.owner` |
| The hourly OAuth sweep (`upkeep.go`) | Unchanged, `oauth` only |
| `server clients …` (`oauth_admin.go`) | Unchanged, `oauth` only |

The sweep doesn't touch owner sessions in any mode. Expired ones are
refused on read and deleted at the next sign-in, with at most 64 kept, so
loopback mode needs no new task. An unused enrollment link is also refused
once expired, and the next save removes it.

### 3. Existing loopback configurations

- **An IP `public_url` starts as today.** No passkey code is built for it.
  Building it stops the server at start (shown). MCP is unchanged.
- **Pages there still answer 404**, now with a plain-text reason: pages need
  `public_url` to be `http://localhost:PORT`. `/p/`, `/c/`, `/b/`, `/h/`,
  `/owner/*` and `/creed` all give the same text, whatever the ID.
- **`owner enroll` refuses** there, naming `http://localhost:PORT` with the
  configured port. It still refuses `insecure-test`.
- **A missing `owner.name` isn't an existing case:** validation already
  requires 1 to 256 bytes in every mode.
- **A `localhost` `public_url`** gets pages on upgrade with no configuration
  change. The server now also reads the OAuth tables at start, so damaged
  ones stop it, as they do in `oauth` mode.

### 4. The session cookie (A1)

| `public_url` | Name | `Secure` |
| --- | --- | --- |
| `http` on a loopback host | `mandalore-owner-PORT` (`mandalore-owner` with no port) | no |
| anything else | `__Host-mandalore-owner`, unchanged | yes |

Both keep `HttpOnly`, `SameSite=Lax`, `Path=/`, 12 hours and no `Domain`.
The port in the name stops two Mandalore servers on one machine from
signing each other out.

- **Set and read:** one `cookie` value on `ownerServer`, chosen at
  construction, is used for both. Each server accepts only its own name. The
  constant `sessionCookie` keeps its name and value for https, since existing
  tests use it.
- **Several cookies with the name:** another localhost server can plant one
  with a longer path, which the browser sends first. Today a junk value sent
  first signs the owner out (shown). `session` will try each value of the
  right length and take the first valid one. The existing 16 KiB header
  limit bounds the work.
- **Cleared:** there is no sign-out today and none is added. A session ends
  by expiry or by `owner enroll --replace`, which deletes it on the server.
- **On upgrade:** an owner using OAuth on http loopback signs in once more.

**Exposure.** Browsers don't isolate cookies by port, and `localhost` on
every port is one site, so `SameSite` doesn't help. Any server the owner
visits on `localhost` receives this cookie, and can set or overwrite it.
`HttpOnly` hides it from page script, not from those servers. `__Host-`
doesn't isolate ports either: Chrome already sends today's cookie to other
localhost ports and lets them overwrite it (shown). So the exposure is new
only in Safari, which keeps no session on http loopback today.

- **Planting gives no access.** Every sign-in creates a new random value and
  the server stores only hashes, so an unknown value is refused. The worst
  case is signing the owner out.
- **Another localhost page can't act through the browser.** Its requests
  carry the cookie, but its `Origin` is refused, edits need the CSRF token,
  pages can't be framed, and files carry `Cross-Origin-Resource-Policy:
  same-origin`.
- **A stolen cookie in `loopback-trust`:** a process that can reach the
  server can already use `/mcp` without it. The cookie adds owner-attributed
  board edits (shown). With `local_scope: read` that is a real step up, from
  reading to writing boards. The owner decided on 2026-12-16 that the
  signed-in owner can edit boards whatever `local_scope` says, and that the
  3.7.0 docs state this tradeoff. `local_scope` limits the `local` client.
- **A stolen cookie in `oauth` on http loopback is worse.** With only the
  cookie, the reviewer registered and approved a client, got read-write and
  refresh tokens, and wrote over MCP (shown). `--replace` ends sessions but
  not that grant; `server clients revoke` does. The docs will say to run
  only trusted servers on `localhost`, or to use https.

**Provisional: no fresh passkey check for approving a client** in `oauth` on
http loopback in 3.7.0. The risk is documented and a follow-up offered. This
awaits the owner's decision, and the PR doesn't merge without it. A "yes"
would change:

- **Code:** `oauth.go` and the consent page in `owner.go`. On http loopback
  only, each approval needs a passkey check tied to that request. So does
  `/authorize` where it issues a code to an already approved client without
  the consent page.
- **Tests:** new ones for both paths, with a stolen session refused. The
  existing OAuth tests all use an https `public_url`, so none should change.

### 5. One gate for owner paths (A3)

`loopbackTrust.Authenticate` splits out `directLoopback(r)`: a loopback peer
and no forwarding header. In `loopback-trust` mode, `Handler` applies it
right after `/healthz` to `/p/`, `/c/`, `/b/`, `/h/`, `/owner/` and
`/creed`, and answers 403 before any session read or body read. Edits,
renders, record previews and the event stream all sit under `/p/`. The Host
and Origin checks still follow. `oauth` mode doesn't run the gate, since it
serves through tunnels.

**Other allowed hosts redirect.** A board opened at `http://127.0.0.1:PORT`
shows the sign-in page, then "This is an invalid domain" (shown). In
`loopback-trust` mode, after the gate, Host and Origin checks, a GET or HEAD
to an owner path on an allowed host other than `public_url`'s gets a 302 to
the same path and query on `public_url`. The target's origin comes from the
configuration, never the request. MCP paths aren't touched.

**Another program on `::1`.** Chrome can resolve `localhost` to `::1` first.
Mandalore listens on `127.0.0.1`, so a program on the same port of `::1`
would receive the owner's link, cookie and enrollment link instead. The docs
will say so and how to check the port. There is no second listener.

### 6. Page script and token-free MCP

Pages now share an origin with an MCP endpoint that needs no token. The page
policy has `connect-src 'self'`, so script on a board page can call `/mcp`
(shown: 200). One script injection would then have all of `local_scope`.

In `loopback-trust` mode the policies narrow. They use `public_url`'s full
origin, because `'self'` can't carry a path:

| Page | `connect-src` |
| --- | --- |
| Board | `ORIGIN/p/` (events, edits, record previews), `ORIGIN/b/` (board images), `ORIGIN/h/` (assets, in case Excalidraw's export fetches fonts) |
| Sign-in, enrollment, `/creed` | `ORIGIN/owner/` |
| Chain code | `'none'`, unchanged |

`oauth` mode keeps `'self'`. The Chrome run must show live edits, images,
fonts and export still working, and a script's call to `/mcp` blocked. If
they can't all hold, the policy stays as it is and this plan and the docs
say why.

This blocks the direct call, not every route. Injected script might still
open a same-origin response that has no policy, such as a 404, in a new tab
and call from there. I'll test that and state the result. MCP doesn't start
refusing requests by browser headers: criterion 4 keeps it as it is.

### 7. Links that can't open yet (A2)

`link` stays exactly as it is, and a new optional `link_note` explains it.
Existing clients see no removed or retyped field. One helper,
`Server.linkNote()`, returns:

- **nothing** in `oauth` and `insecure-test` modes, or once a passkey is
  enrolled on a host name;
- **no passkey yet:** the page needs owner enrollment; run `mandalore server
  owner enroll --config FILE` and open the link it prints;
- **an IP `public_url`:** set it to `http://localhost:PORT` and restart
  first, then enroll, then ask for the link again, since its host changes.

| Result | Where `link_note` goes |
| --- | --- |
| `puck_save`, `puck_render`, `get` on a puck or block | Beside `link` |
| `search` with puck hits, `bounty_prime` with pucks | Once, at the top of the result |
| `chaincode_capture` (first save and replay), `get` on a chain code | Beside `link` |
| `attachment_save`, `get` on an attachment | Beside `link`, when there is one |

The requester settled that the note goes with every owner-page link a tool
returns. A sweep of the tool results found:

- **`/p/…`:** the puck results above.
- **`/b/…`:** the chain-code and attachment results above, and the `files`
  map of a board block, which the block's own note covers.
- **`/c/…`:** none. Only the record preview returns these, as JSON for the
  signed-in page.
- **`/creed`:** none.

A board element's own `link` can hold `/p/…` or `/creed`. That is stored
content, returned as saved, and the block's note covers it.

Each tool call reads the enrollment state once, not once per link. The note
is counted inside `bounty_prime`'s size function (`droid.go`), in `search`'s
fit check, and before `get` sizes a page, so every budget still holds.

**Detecting enrollment:** `owner enroll` only writes the one-time link. The
running server registers the passkey itself when that link is used. The
helper reads the store, which checks `server.db`'s version and reloads on
change, so no restart is needed and changes by another process are seen. If
the state can't be read, the result carries no note.

**A passkey enrolled for another host isn't detected.** Stored passkeys
don't record their host, so a server moved from `https://memory.example.com`
to `http://localhost:PORT` returns a plain link that nobody can sign in to.
The docs will give the fix: enroll again. Plain `owner enroll` adds a
passkey for the new host, and `--replace` also removes the old one and ends
its sessions. A test moves a server this way and covers both. There is no
schema change.

### 8. The same passkey after switching to oauth

Both modes use the same `server.db` rows and the same passkey host,
`localhost`, so the passkey carries over with an unchanged `public_url`
(shown). A test enrolls in `loopback-trust`, restarts the same state in
`oauth`, signs in with that passkey, and confirms `/mcp` now answers 401.

**The session carries over too** (shown), and in `oauth` mode it can approve
clients. The docs' mode-switch section will say so. Sessions end after 12
hours, or at once when a passkey is enrolled with `owner enroll --replace`,
which the docs will recommend before switching if another localhost server
may have received the cookie.

### 9. Creed version 14

The `show` duty gains one rule: when a result has `link_note`, tell the user
what it says along with the link. A changed rule raises `Version`, as in
versions 12 and 13, so each harness is told to refit once. The plugin was
removed in #229, so nothing moves there.

## Files that change

- `internal/server/owner.go`, `oauth.go`, `server.go`, `pages.go`,
  `auth.go`: the split, cookie, gate, redirect, page policies and wiring.
- `internal/server/pucks.go`, `render.go`, `tools3.go`, `droid.go`,
  `chaincodes.go`, `items4.go`: `link_note`; tool descriptions mention it.
- `internal/creed/creed.go`, `creed.md`, `creed_test.go`, and the version
  pins in `internal/server/creed_test.go`.
- New tests in `internal/server/loopback_pages_test.go`, and the
  `owner enroll` cases in `cmd/mandalore/serve_test.go`.
- `web/holotable/loopback-test.mjs`, run by `bin/holotable-browser-test
  loopback`: the new mode in Chrome against a built binary.
- `docs/deploy/local.md`: `public_url` becomes `http://localhost:8730`, with
  an enrollment step, the cookie exposure, the `::1` case and a mode-switch
  section. MCP stays on `127.0.0.1`.
- `docs/server.md`: the `public_url`, `auth`, `local_scope` and `/owner/*`
  rows, the session cookie (line 228), the wrong sentence about `Secure` on
  `http://localhost` (lines 252-253), "The pages exist only with `auth:
  oauth`", the page policy, and a passkey from another host.
- `docs/interface.md` (`link_note`), `docs/architecture.md` (the modes),
  `docs/development.md` (the browser run), design notes 04 (the cookie,
  line 209) and 07 (page sign-in and policy). `docs/decisions/` doesn't
  describe the modes.
- `VERSION`, `docs/releases/3.7.0.md` and the current-release pointers in
  `README.md`, `docs/setup.md`, `docs/deployment.md` and `docs/server.md`.

There is no schema step, configuration field, secret or new public path.

## Order of work

1. Split `ownerServer` from `authServer` with no behaviour change. The
   existing tests pass unedited.
2. Add the cookie rule and multi-value read.
3. Build the owner side in `loopback-trust`, with the gate, the redirect,
   the page policies, the IP answers and `owner enroll`.
4. Add `link_note` to every result in section 7.
5. Raise the Creed to version 14.
6. Add the Chrome run and gather browser evidence.
7. Update the docs, `VERSION` and 3.7.0 notes, then simplify and self-review,
   including the security pass.

## Risks

- **MCP gains bearer protection, or client endpoints appear, in loopback
  mode.** The type split prevents it and the criteria 4 and 5 tests hold it.
- **The split changes OAuth.** Step 1 is a separate commit, checked by the
  unedited OAuth and page tests.
- **A page path misses the gate.** One test sends every forwarding header
  and a non-loopback peer to every kind of owner path and expects 403. The
  listener is always loopback, so the test forges `RemoteAddr`.
- **The narrower policy breaks the page.** Only the Chrome run can show it,
  so it runs before the docs are written.
- **The weaker cookie reaches an https server.** It needs both `http` and a
  loopback host; everything else gets `Secure`.
- **The race step's time.** `internal/server` runs in two halves, last
  recorded at 265 to 267 s each against a 600 s limit. The new tests use
  small signets and no sleeps; I'll read both times in the `bin/ci` log.

## Proof

| Criterion | Automated | Browser |
| --- | --- | --- |
| 1. Enroll | CLI prints the link; a software passkey registers over plain http | Chrome; Safari by hand |
| 2. Sign in, edit | Signed-out sign-in page, then the board | Chrome; Safari by hand |
| 3. Live both ways | Agent save reaches the event stream; page edit read by `get` and `puck_render` | Chrome, with a screenshot; Safari by hand |
| 4. MCP without a token | `tools/call` on both hosts, one signet and several, before and after enrollment; metadata 404 | |
| 5. Client endpoints | 404 for each, GET and POST | |
| 6. Refusals | Foreign Origin, unknown Host, every forwarding header, non-loopback peer, no session, wrong CSRF; board unchanged | |
| 7. IP `public_url` | Starts for `127.0.0.1` and `[::1]`; MCP works on `127.0.0.1`; enroll refuses; pages give the reason | |
| 8. `link_note` | Every result in section 7, in three states: IP, no passkey, enrolled; budgets hold | |
| 9. OAuth unchanged | Existing OAuth and page tests, no edits | Full existing browser test |

Also tested:

- **Cookie:** exact attributes for http loopback in both modes and for
  https; a planted cookie sent first doesn't hide the real session; the
  `__Host-` name is refused on http loopback.
- **Gate:** the same proxied page request is still accepted in `oauth` mode.
- **Redirect:** each owner path on `127.0.0.1` and `[::1]` goes to
  `public_url`; a POST, an MCP call and `oauth` mode don't redirect.
- **Page policies:** exact text in both modes.
- **Moves:** the mode switch in section 8, and the host change in section 7.

A4 allows editing a test that asserts the old cookie on http loopback. I
found none, so I expect to edit no existing OAuth or page test. The Creed
version pins do change.

**Browsers.** Chrome is the installed Google Chrome with a virtual
authenticator, named as such in the evidence. It drives the built binary
with a throwaway database, configuration and port. Beyond criteria 1 to 3 it
checks the redirect from `127.0.0.1`, the narrowed policies (edits, images,
fonts, export, and a blocked call to `/mcp`), and that a second localhost
server receives the cookie, as the docs will say.

**What can't be covered here.** I know of no way to drive a passkey in
Safari unattended. It is agreed that a person runs the passkey steps
(enroll, sign in, edit) in real Safari on another Mac after merge, on the
kept candidate, from a handoff the reviewer prepares. Until that run is
reported, criteria 1 to 3 stay open for Safari. Before merge I can check in
real Safari here, with its settings unchanged, that the cookie is kept and a
signed-in board opens, using a test server that starts the session through
the product's own code. A1's finding was on Safari 26.6.2 and this machine
has 27.0.1, so the evidence records the version tested.

Every test instance uses a throwaway port, never 8730.

**The independent verifier** should run the built binary with the issue's
configuration on another port, call MCP without a token on both hosts, try
every path in section 5 with a forwarding header, and repeat the Chrome run.

After merge the candidate is built and kept. Nomination waits for the
owner's go, and there is no deploy step.

## Rollback

Start 3.6.0 on the same state; nothing needs restoring. In `loopback-trust`
the pages answer 404 again and MCP is unaffected. `public_url:
http://localhost:PORT` is valid on 3.6.0, and an enrolled passkey stays in
`server.db` for a later upgrade. An owner using OAuth on http loopback signs
in again, because the cookie name differs, and Safari again can't keep a
session there. Refit harnesses to Creed version 13.
