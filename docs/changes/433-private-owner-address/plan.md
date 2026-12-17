# Plan: owner pages at one private HTTPS address

## Issue

Refs #433. In `loopback-trust` mode the owner can open the owner pages from
another device at one configured private HTTPS address, behind the passkey. MCP
stays token-free on loopback and can't be reached through that address. Release
target 3.8.0. It starts from released 3.7.0.

## Decisions

"Shown" below means the reviewer ran it before planning, on prototypes. "Shown
on Serve" means through real Tailscale Serve 1.104.1, with the build machine as
its own peer. Other statements about 3.7.0 come from reading its code. The Proof
section repeats all of it on the candidate.

### 1. The setting

`pages_url`, optional, for example `https://HOST.TAILNET.ts.net`. It must
already be in the form a browser sends as `Origin`, so every later comparison is
an exact string match and nothing is normalised:

| Refused | Why |
| --- | --- |
| any scheme but `https` | `__Host-` cookies and passkeys need it |
| a path (a lone `/` too), query, `#`, user info | it is an origin |
| an IP address in any form (`127.1`, `0x7f.1`, `[::1]`) | a passkey needs a name |
| `localhost`, `*.localhost`, any name without a dot | a loopback name is `public_url`'s job |
| upper case, a trailing dot, a wildcard, non-ASCII | a browser sends another form; `xn--` names are accepted |
| `:443` written out, port 0, over 65535 or with a leading zero | a browser drops or rewrites it |
| any `auth` but `loopback-trust` | criterion a |

The last label must start with a letter, which rules out numeric IPv4 forms. Any
other port is allowed. `pages_url` can't equal `public_url`'s host:
`loopback-trust` requires that one to be loopback, and the table refuses
loopback names. A public name that resolves to `127.0.0.1` can't be detected
without a lookup. It does no harm, since the routing below never adds it to the
MCP hosts. `listen` and `public_url` keep their 3.7.0 rules.

### 2. One decision by Host, before any route

`Handler` decides first, before `/healthz`:

1. **The request's host name is `pages_url`'s**, in any spelling (any case, a
   trailing dot, any port). A separate function answers it and always returns,
   so no later route can see it.
2. **Any other host, relayed** (a forwarding header, or a peer that isn't
   loopback), while `pages_url` is set. Only MCP and owner paths continue, to
   the same 401 and 403 refusals as in 3.7.0. Everything else gets 404.
3. **Anything else** continues exactly as in 3.7.0.

The function for the new host is an allowlist. In order, it requires:

| Check | Otherwise |
| --- | --- |
| `Host`, lower-cased, equals `pages_url`'s host and port | 404 |
| an owner path: `/p/`, `/c/`, `/b/`, `/h/`, `/owner/`, `/creed` | 404 |
| a loopback peer | 403 |
| a forwarding header (section 3) | 403 |
| no `Tailscale-Funnel-Request` header (section 3) | 403 |
| no `Origin`, or exactly one that equals `pages_url` | 403 |

Then it calls the pages, or the endpoint that `ownerServer` has for that exact
path, else 404. `ownerServer` knows no signet and no OAuth client, so a path
that gets this far still can't reach MCP. A `Host` with `:443` or a trailing dot
gets 404. Serve passes `:443` on when a client writes it (shown on Serve), but a
browser drops it, and criterion c asks for the exact `Host`. A trailing dot is
another origin, where neither passkey nor cookie would work. When the request
target is a full URL, `net/http` takes the host from it, not from the header, so
the decision uses the one value everything else uses.

**Step 2 closes a gap that checking only the new host would leave.** Serve picks
its site by the TLS server name, not by `Host`. A peer can therefore connect to
the new address and send `Host: localhost:PORT`, which arrives as sent (shown on
Serve). MCP and the pages refuse that because of the forwarding headers. 3.7.0's
`/healthz` checks only the peer, and ingest checks only `Host` and its own
token. Relayed with `Host: localhost:PORT`, `/healthz` answered 200 and ingest
reached its token check, while MCP refused with 401 (shown on Serve). With
`pages_url` set, both refuse every relayed request, on every host.

**This can break an existing proxied client, and only when `pages_url` is set.**
A push client or a monitor that reaches a `loopback-trust` server through a
proxy today gets 404 once the setting is on, and must call loopback directly.
Unset, relayed ingest and `/healthz` answer as in 3.7.0. No client that depends
on this is known, but the owner's machine hasn't been checked. The docs, the
3.8.0 release notes and the owner's steps will name the change, with the check
to make before turning the setting on.

**Order matters.** Turning it on: set `pages_url`, restart the server, then
start Serve. Turning it off: stop Serve and check that the address no longer
answers, then remove `pages_url` and restart. In any other order there is a time
when Serve runs without the relayed-request rule. The setup steps and the
owner's steps will give both orders.

`net/http` still answers some malformed requests itself (400, 431, and `OPTIONS
*`) before any handler, at every host, with no content.

### 3. Forwarding headers

`directLoopback` stays as it is, and stays the only thing MCP's authenticator
and the 3.7.0 page gate call. The new host gets its own check beside it. Both
use one extracted helper for "is the peer loopback". No parameter or flag on
`directLoopback` can loosen it for MCP, and `loopbackTrust.Authenticate` still
accepts only the hosts `127.0.0.1` and `localhost`.

**The new host requires a forwarding header.** The criteria don't ask for this.
A TCP forward adds no header and lets the remote peer choose `Host`, so `Host:
localhost:PORT` would reach MCP without a token. The server can't tell such a
request from a local one, and 3.7.0 has the same hazard. But if the pages worked
in that mode, the owner would see nothing wrong:

- **`--tls-terminated-tcp`:** with this rule the pages answer 403. The text
  names the hazard: the proxy must be an HTTPS one that adds `X-Forwarded-For`;
  stop this one now, since it can let other devices reach memory without a
  token.
- **`--tcp`:** a browser's TLS reaches a server that speaks plain HTTP, which
  answers 400. A peer that sends plain HTTP still reaches MCP.

The rule is a warning, not a defence: a process can add the header itself. The
docs carry the rule "HTTPS mode only", and name `--http` too. There the sign-in
page loads but the passkey fails, since a browser needs https for it. These
statements about the TCP and HTTP modes come from reading, not from a run.

**A request marked as Funnel's is refused.** Tailscale's software contains the
header name `Tailscale-Funnel-Request`. The new host refuses a request that
carries it. This is an extra guard that was never tested against real Funnel,
only with a forged header. The docs won't rely on it: their rule stays "never
Funnel". The check sits only in the new host's function, because adding the name
to the shared header list would change behaviour with the setting unset.

Nothing reads a forwarding header's value. Only whether one is present counts,
`Tailscale-User-*` included, and it never grants identity.

Serve replaces a peer's `X-Forwarded-For`, `-Host` and `-Proto`, and naming them
in `Connection` doesn't strip them (shown on Serve), so a peer can't make a
relayed request look direct. `X-Real-Ip` and `Via` arrive as the peer wrote
them, so nothing may ever read an address from those two.

### 4. One owner origin

When `pages_url` is set it is the only owner origin. One method,
`Config.pagesOrigin()`, returns it, or `public_url`'s origin when unset:

| Use | With `pages_url` set |
| --- | --- |
| Passkey RP ID and allowed origin (`newOwnerServer`) | its host name; only its origin |
| Session cookie (`ownerCookie`) | `__Host-mandalore-owner`, `Secure` |
| Page policies (`connectTo`) | its origin plus the same paths |
| `owner enroll`'s link and IP check | its address; an IP `public_url` is no obstacle |
| Passkey state and `link_note` | its host (section 6) |
| `/p/` and `/b/` links in tool results (`signet.origin`) | its address |
| Redirect from localhost (`admitOwner`) | to its address |
| `Origin` on a page edit (`puckEdits`) | must equal it |
| Link rule on boards (`board.NewLinks`) | refuses absolute links to it and to `public_url`'s host |

These stay on `public_url`: the MCP host and origin lists, ingest and the OAuth
issuer. **The new origin never enters `s.hosts` or `s.origins`.** In the other
direction, a localhost `Origin` is refused at the new host, since no page of
ours is served from localhost while the setting is on.

`public_url` may be an IP address with the setting on. MCP works as before and
the pages work at `pages_url`.

**Owner pages on localhost redirect.** A GET or HEAD for an owner path on an
allowed loopback host gets a 302 to the same path and query at `pages_url`,
through the code 3.7.0 uses for `127.0.0.1`. Any other method gets 403 naming
`pages_url`; without that, `POST /owner/login/begin` on localhost still returned
a challenge (shown). I compared this with two alternatives:

- **Refusing every request** breaks links already in chats and notes, and gains
  nothing: the redirect carries no data and its target is fixed.
- **Serving both addresses** needs two passkey hosts, two cookies and two link
  forms, and keeps the `localhost` cookie that any local server can receive.

**When the proxy is down,** pages don't open anywhere, and agents on loopback
are unaffected. To get them back without the proxy, the owner removes
`pages_url`, restarts, and uses a passkey enrolled for localhost, or enrolls
one. The docs will recommend plain `owner enroll` over `--replace` when adding
the new address, so that passkey survives.

**Links already stored.** A `http://localhost:PORT/p/…` link redirects on the
server's own machine. On another device it points at that device, so the owner
asks for the link again. Board elements store page links as paths (`/p/…`),
which work at either address. An absolute link to `pages_url`'s host, saved on a
board before the setting, stays until that element is next saved, and is then
dropped like any absolute link to the server itself.

### 5. The session belongs to its host

A row in `owner_sessions` doesn't say where it was created. After the setting is
turned on, a value taken from the `localhost` cookie could be sent as the
`__Host-` cookie at the new address, and the reverse after it is removed. Both
worked, as did a replay between two https names, and at the new address the
value opened a board and saved an edit (shown).

With `pages_url` set, the stored session hash covers that origin as well as the
cookie value, so a row created at one origin isn't found at another, even by a
later query that uses that hash alone. `csrfFor` doesn't change. There is no
schema change and no cleanup.

- **Unset,** the hash is 3.7.0's, so current sessions continue, and sessions
  made while unset work after a rollback.
- **Turning the setting on, changing it or removing it** means signing in again.
  Sessions made under the old value aren't deleted: putting that value back
  within 12 hours makes them work again. `owner enroll --replace` ends them all
  once the new passkey is registered.
- **A later move to `oauth`** at the same name keeps the passkey and needs a new
  sign-in, so a session taken here can't approve a client there.

### 6. Passkeys enrolled for another host

A passkey works only on the host it was enrolled for, and the browser and the
WebAuthn library both enforce that.

| Change | Passkeys | `link_note` |
| --- | --- | --- |
| Setting turned on | the localhost one is kept but unused | enrolled for another host; enroll for this one |
| `owner enroll` | adds one for the new host | none |
| `owner enroll --replace` | removes all, the localhost one too, and ends every session | none |
| Setting changed to another name | both kept, neither works | as in the first row |
| Setting removed | the localhost one works again, if kept | none if kept, else as in the first row |

A passkey without its registration data (possible for one migrated from 2.x)
counts as enrolled in 3.7.0, so no note appears. With `pages_url` set, that
silence would claim something the server can't know. If it is the only passkey,
the note will say the server can't tell which host it is for and name `owner
enroll`. Unset, 3.7.0's behaviour stays. The Creed doesn't change, so harnesses
need no refit.

### 7. What a signed-out peer can do

| Request at the new address | Answer |
| --- | --- |
| `/p/ID`, `/c/ID`, real or made up | the sign-in page, before any lookup |
| `/p/ID/…`, `/b/…`, `/h/…` (the embedded assets) | 401, before any lookup |
| `/creed` | 403, "Sign in as the owner" |
| `/owner/enroll` | the enrollment page, useless without the one-time token |
| `/owner/login/begin` | a challenge and every passkey's credential ID, as at an https server today |
| anything else | 404 |

The issue says "the sign-in page only". The docs will use this fuller list. No
row shows memory, a title, or whether an ID exists. A credential ID is not a
secret and doesn't sign anyone in, but a peer can read it, so the docs will say
so.

**Pushing out the owner's sign-in.** At most 64 sign-ins are kept at once, and a
new one drops the oldest. A signed-out peer who starts 64 can cancel one the
owner has in progress, and can repeat it. The owner can try again at once, MCP
isn't affected, and `oauth` mode has the same bound. A peer who keeps repeating
it can keep blocking sign-in until the tailnet's access rules or stopping Serve
end it; sessions already signed in are unaffected. This is documented, not
changed.

**Other limits** are 3.7.0's and apply before sign-in: 16 KiB of body within 10
s, 5 s for a header, 60 s idle. Event streams and edits need a session, so a
peer can't hold one. A peer can still load the server with plain requests. The
remedy is the tailnet's own access rules, or stopping Serve, and the docs will
say so.

**Other machines on the tailnet are the same site** to a browser, so
`SameSite=Lax` doesn't separate them. The `__Host-` prefix stops them setting
the cookie. The exact `Origin` check, the CSRF token, `X-Frame-Options` and
`Cross-Origin-Resource-Policy` on files and renders stop their pages acting or
reading through the owner's browser.

**Serve nothing else at this name.** Browsers send the session cookie to every
port of a host name, so any other HTTPS service at `HOST.TAILNET.ts.net`
receives it and can use it until the session ends. A service mounted on another
path of the same address is worse: it is the same origin, so its script can act
as the signed-in owner. The server can't prevent either. The docs say to give
Mandalore the whole name, and `docs/server.md`'s sentence that an https session
"isn't exposed this way" is corrected.

In Chrome, another HTTPS port at the same name received the cookie, and its
value opened the board (shown on Serve). The other-path case comes from the
browser's rules and wasn't run; the Chrome run below checks both.

Nobody has checked what else is served at the owner's machine name, so the docs,
the release notes and the owner's steps assume something might be. They state
both exposures plainly and say to look first.

**A separate Tailscale name for Mandalore is left out of the docs.** Tailscale's
documentation shows no way that clearly avoids a tailnet policy change. A
[Tailscale Service](https://tailscale.com/kb/1552/tailscale-services) has its own
name, but its host must use a tag, and [a tag must first exist in the policy
file](https://tailscale.com/docs/features/tags). A second Tailscale node also has
its own name, but the pages read don't show one running Serve for a program on
the same Mac beside the Tailscale app.

### 8. Live events, edits and files through the proxy

No code change is expected. Events already flush each update, send a comment
every 25 s and set `X-Accel-Buffering: no`. Edits and files have deadlines sized
to their length. HTTP/2 from the browser ends at the proxy, and a body without a
length is already handled. Edits streamed back within 1.5 s, a 4 MiB image came
back byte for byte, and one stream stayed open 108 s with 4 keep-alives and then
delivered an agent's edit (shown on Serve).

## Files that change

- `internal/server/config.go`: the field, its validation and `pagesOrigin()`.
- `internal/server/server.go`, `auth.go`, `pages.go`: the Host decision, the new
  host's allowlist, the peer helper, the redirect, the edit's `Origin` and
  `link_note`.
- `internal/server/owner.go`, `oauth.go`: the owner origin, the session binding
  and passkey state.
- `internal/server/signet.go`, `internal/holotable/board/link.go`: link
  addresses, and a link rule that takes more than one own host.
- New tests in `internal/server/pages_url_test.go`, rows in `config_test.go`,
  `link_test.go` and `cmd/mandalore/serve_test.go`. No existing case is edited.
- `web/holotable/loopback-test.mjs`: a run behind a TLS proxy, and one against
  an address given on the command line for real Serve.
- `docs/deploy/local.md`: setting up Serve, in the right order; HTTPS mode only,
  never Funnel; nothing else at the same name; what peers reach, the credential
  ID included; how a peer can block sign-in; turning it off, with a check that
  the address stopped answering; the proxy being down; that the first load may
  be slow (37 s on one run, 0.3 s on the next); and that issuing the certificate
  publishes the machine's name in public certificate logs.
- `docs/server.md` (the field, authentication, sessions, passkeys, pages, the
  https cookie statement, and relayed `/healthz` and ingest refused only with
  `pages_url` set), `docs/architecture.md`, `docs/interface.md` (`link_note`),
  `docs/development.md`, and design notes 04 and 07.
- `bin/ci`: its check for real host names in deployment docs refuses any `.net`
  name. It gains one exact exception, the placeholder `HOST.TAILNET.ts.net`.
- `docs/repository.md`: this job's lessons, and the accepted GO-2026-5932 entry
  removed, since `govulncheck` no longer reports it.
- `VERSION`, `docs/releases/3.8.0.md` with the owner's steps (the order, the
  whole name for Mandalore, a proxied push client or monitor), the last two in
  the notes themselves as well, and the current-release pointers in `README.md`, `docs/setup.md`, `docs/deployment.md`
  and `docs/server.md`.

There is no schema step, new secret, new dependency or new public path.

## Order of work

1. Add the setting and its validation, with no effect yet.
2. Add the Host decision, the allowlist and the relayed-request refusals.
3. Move the owner side to `pagesOrigin()`: passkey, cookie, policies, links,
   redirect and enrollment.
4. Bind sessions and correct the note.
5. Run Chrome behind the simulated proxy, then real Serve, after telling the
   lead. Correct this plan if Serve differs from it.
6. Write the docs, `VERSION` and the 3.8.0 notes from what was exercised. The
   background command goes in only after its run passes, during code review.
7. Simplify, then self-review against `REVIEW.md` with the security pass.

## Risks

- **MCP becomes reachable through the new address.** The new host's function
  never reaches the MCP code, MCP's own check is untouched, and the origin isn't
  in MCP's lists. The tests try each of the three alone.
- **A route added later answers at the new host.** The allowlist refuses it by
  default, and so does step 2 for relayed requests on other hosts.
- **The owner sets up a TCP forward.** The server can't prevent it. The pages
  fail visibly, and the docs warn.
- **Behaviour changes with the setting unset.** Every new branch tests the
  setting first. The Proof section compares the two binaries.
- **The owner is locked out of the pages** by a wrong name or a stopped proxy.
  MCP keeps working, and removing one line restores 3.7.0's behaviour.
- **Another service at the same name takes the owner's session.** Only the owner
  can prevent it, so the setup steps and the release notes say it first.
- **The race steps' time.** `internal/memory` took 525 s of its 600 s limit on a
  busy machine. This change adds no test there; I'll read every step's time.

## Proof

| Criterion | Automated |
| --- | --- |
| a | Every row of section 1's table, in each `auth` mode; a valid address with a `localhost` and with an IP `public_url` |
| b | At the new host, every owner path answers; MCP (one signet and several), ingest with a valid token, `/healthz` and every OAuth endpoint get 404, by GET and POST, with no forwarding header and with each one |
| c | `Host` with `:443`, another port, upper case, a trailing dot and a full-URL target; a peer that isn't loopback, by a forged `RemoteAddr`; each forwarding header on every other host; a forged `Tailscale-Funnel-Request` at the new host; a `Tailscale-User-Login` with no session shows the sign-in page |
| d | The new origin on MCP is refused and on an edit accepted; a localhost origin at the new host, a foreign one and two at once are refused |
| e | Cookie attributes, RP ID, links, the enrollment link, every row of section 6, a session value replayed in both directions and between two values of the setting, and the old value put back |
| f | Through a TLS and HTTP/2 reverse proxy: an agent's save reaches an open stream, an idle stream outlives two heartbeats, a 12 MiB edit saves, and a stored file and an asset load |
| g | Documentation checks, and each documented claim matched to a result |
| h | The rows above; existing tests unedited |

**Each refusal has a control:** the same request with one thing changed that
succeeds, on the same server. The MCP control reads a tool result. The ingest
control saves an item directly and is refused when relayed under each host. The
replay control shows the same session value working at the address that issued
it.

**Unset is 3.7.0.** The existing loopback, OAuth and page tests pass unedited. A
script also sends one list of requests to the released 3.7.0 binary and to the
candidate, each with its own copy of the same state. The 3.7.0 binary is
downloaded from the published `v3.7.0` and checked against that release's
`SHA256SUMS` before it runs; a local build of the tag doesn't count. The full
list is sent in `loopback-trust` and again in `oauth` mode, and covers each
route, host form, method, origin and forwarding header. Status, headers and body
must match after masking nonces, ceremony values and dates.

**Chrome** is the installed Google Chrome with a virtual authenticator, named as
such. Behind a local TLS proxy, labelled simulated, it enrolls, signs in,
follows a localhost link, draws, sees an agent's live edit, loads images and
fonts and exports. It also checks that page script can't reach MCP at either
address, that a second server on another port of the same name receives the
session cookie, and that a page on another path of the origin can read a board.

**Real Tailscale Serve,** on the build machine with a synthetic signet, in the
foreground with a time limit, after telling the lead:

- the same Chrome run at the real address;
- MCP, ingest, `/healthz` and the OAuth paths refused there;
- `Host: localhost:PORT` and `127.0.0.1:PORT` sent to the real address;
- `Connection: X-Forwarded-For`, recording which headers still reach the server;
- an event stream left idle for at least 95 s and three keep-alives, read by a
  client with no idle timeout of its own, then an agent's edit arriving on that
  same stream;
- afterwards, the Serve process has exited and a request to the address fails.
  `serve status` isn't the proof: it says "No serve config" even while a
  foreground Serve runs.

**`tailscale serve --bg`,** which an owner will use daily, gets one run on the
built binary during code review, at a time agreed with the lead:

1. start it, then check the pages and the refusals above;
2. close the terminal that started it and check both again;
3. record what `serve status` shows for it;
4. turn it off with the exact command the docs will give, and prove it is off
   because the address stops answering.

The docs give the background command and the command that turns it off only if
this run passes. Otherwise they give the foreground command, which the run above
exercises, and link Tailscale's own page.

The real address, tailnet and machine names are replaced with
`HOST.TAILNET.ts.net` in everything posted. Screenshots don't show them.

**Not covered.** The Serve run uses the build machine as its own client, so a
second physical device isn't exercised. Passkeys in real Safari, and on a phone,
need a person. Funnel is never run. Serve's TCP and HTTP modes aren't run
either; a plain local TCP forward shows the hazard and the 403, labelled
simulated. The release notes will list these as unconfirmed.

**The independent verifier** should run the built binary behind a proxy of their
own, try every path in section 2 with each `Host` form, repeat the session
replay in both directions, and compare the unset binary with 3.7.0.

A fresh reviewer then does the separate security review of the exposure.

## Rollback

Stop Serve first and check that the address no longer answers: until then 3.7.0
answers `/healthz`, and ingest with a valid token, through it. MCP and the pages
refuse such requests.

**Then remove `pages_url` before starting 3.7.0,** which refuses a configuration
with an unknown field. Nothing else needs restoring, and there is no schema
change. On 3.7.0, or on 3.8.0 with the setting removed, pages are on localhost
again. The owner signs in again with a passkey enrolled for localhost, or
enrolls one. A passkey for the private address stays in `server.db`, unused.
