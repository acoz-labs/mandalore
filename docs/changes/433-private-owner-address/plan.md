# Plan: owner pages at one private HTTPS address

## Issue

Refs #433. In `loopback-trust` mode the owner can open the owner pages from
another device at one configured private HTTPS address, behind the passkey. MCP
stays token-free on loopback and can't be reached through that address. Release
target 3.8.0. It starts from released 3.7.0.

## Decisions

"Shown" below means the reviewer ran it on throwaway prototypes. "Shown on
Serve" means through real Tailscale Serve 1.104.1, with the build machine as its
own peer and the pages still on the main port. Other statements about 3.7.0 come
from reading its code. The Proof section repeats all of it on the candidate.

### 1. The settings

`pages_url` holds the address and `pages_listen` the port that serves it. Both
are optional, and each is refused without the other. `pages_url` is, for
example, `https://HOST.TAILNET.ts.net`. It must already be in the form a browser
sends as `Origin`, so every later comparison is an exact string match and
nothing is normalised:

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

`pages_listen` is an explicit loopback host and port, for example
`127.0.0.1:8731`. There is no default, so nothing opens a port the owner didn't
name. The port must be a number from 1 to 65535, and differ from `listen`'s port
and from `public_url`'s, where a URL with no port has its scheme's default. Ports
are compared as numbers, so `:08731` is 8731. Comparing ports alone also refuses the same
port on another loopback address, where a wrong `::1` or `127.0.0.1` would be
hard to see. Criterion a asks for one setting that holds the origin; `pages_url`
still does, and `pages_listen` holds only where to listen.

### 2. The pages get their own loopback port

Serve points at `pages_listen`, never at `listen`. The handler there is built
from the pages and `ownerServer`'s endpoints only. It has no route to MCP,
ingest, `/healthz` or OAuth, so no `Host`, header or proxy mode can reach them
through it. In order, it requires:

| Check | Otherwise |
| --- | --- |
| `Host`, lower-cased, equals `pages_url`'s host and port | 404 |
| a loopback peer | 403 |
| no `Tailscale-Funnel-Request` header (section 3) | 403 |
| no `Origin`, or exactly one that equals `pages_url` | 403 |
| not sent by another site's page, unless it opens a link, and not a prefetch or prerender, as far as the browser's headers say (section 7) | 403 |
| the path is a page's (`/p/`, `/c/`, `/b/`, `/h/`), or exactly one of `ownerServer`'s endpoints (`/owner/…`, `/creed`) | 404 |

The last row isn't a list to maintain: the handler calls one of those two or
answers 404.

**Why a port of its own.** A TCP forward (`tailscale serve --tcp` or
`--tls-terminated-tcp`) adds no header and lets the remote peer choose `Host`.
On one shared port, `Host: localhost:PORT` through either kind of forward
returned an MCP result with no token (shown, simulated forwards). The server
can't tell that request from a local one. With a second port, the same forwards
got 404 for `/mcp` and `/healthz`, and the enrollment page still answered
(shown).

`Host` with `:443` or a trailing dot gets 404. Serve passes `:443` on when a
client writes it (shown on Serve), but a browser drops it, and criterion c asks
for the exact `Host`. A trailing dot is another origin, where neither passkey
nor cookie would work. When the request target is a full URL, `net/http` takes
the host from it, not from the header, so each check uses that one value.

**Starting and stopping.**

- `Run` opens both ports before it starts backups, upkeep or anything else. If
  either is taken, it closes the other and fails. For the pages port the message
  names `pages_listen`; for `listen` it stays 3.7.0's. The server never runs with
  MCP up and the pages silently missing.
- If either listener fails while serving, the server stops as it does today for
  its one listener, and both ports are closed before `Run` returns. A test
  starts one server late to force that order.
- A stop ends open event streams, then shuts both down within the same 10 s.
- Both use one constructor for the header, idle and size limits, and the same
  wrapper that bounds bodies and closes refused connections. Limits that are
  server-wide, such as edit places and event streams, stay shared.
- With the settings unset there is no second listener.

### 3. The main port when the settings are on

`Handler` on `listen` decides first, before `/healthz`:

1. **The request's host name is `pages_url`'s**, in any spelling (any case, a
   trailing dot, any port): 404 for every path. A Serve pointed at the wrong
   port then shows no pages, so the mistake is visible.
2. **It carries `Tailscale-Funnel-Request`:** 404 for every path, before MCP,
   whose own check doesn't know that header.
3. **It is relayed** (a forwarding header, or a peer that isn't loopback): MCP
   and owner paths continue, to the same 401 and 403 refusals as in 3.7.0.
   Everything else gets 404.
4. **Anything else** continues as in 3.7.0, except that owner pages redirect
   (section 4).

**Step 3 closes a gap for a Serve aimed here.** Serve picks its site by the TLS
server name, not by `Host`, so a peer can send `Host: localhost:PORT`, which
arrives as sent (shown on Serve). MCP and the pages refuse that because of the
forwarding headers. 3.7.0's `/healthz` checks only the peer, and ingest checks
only `Host` and its own token: `/healthz` answered 200 and ingest reached its
token check, while MCP refused with 401 (shown on Serve). With the settings on,
both refuse every relayed request.

**This can break an existing proxied client, and only when the settings are
on.** A push client or a monitor that reaches a `loopback-trust` server through
a proxy today gets 404, and must call loopback directly. Unset, relayed ingest
and `/healthz` answer as in 3.7.0. No client that depends on this is known, but
the owner's machine hasn't been checked. The docs, the 3.8.0 release notes and
the owner's steps will name the change, with the check to make first.

**Two hazards remain, both as in 3.7.0, and the server can't prevent either.**

**Tailscale in userspace mode** passes every tailnet connection to the same port
on `127.0.0.1`, with or without Serve. Any device the tailnet policy lets reach
`listen`'s port then gets MCP without a token, and the check below can't show it,
since it tests only Serve's address. This comes from Tailscale's source (1.104.1)
and a simulation of that forwarding, not a real userspace node. Tailscale's
container image runs this way by default. The docs say to check first that
`tailscale status --json` shows `"TUN": true`, and not to run `loopback-trust`
beside a Tailscale that shows `false`.

**A TCP forward aimed at `listen`** reaches MCP without a token. The docs say to point
Serve only at `pages_listen`, and give a check that shows the mistake:

> HTTPS mode only, pointed at `pages_listen`. With the reason first: `--tcp` or
> `--tls-terminated-tcp` pointed at `listen` lets every device that can reach
> the address read memory, and write it if `local_scope` allows, with no token
> and no passkey. After starting Serve, check it: `curl -s -o /dev/null -w
> '%{http_code}\n' -H 'Host: localhost:PORT'
> https://HOST.TAILNET.ts.net/healthz`, with `listen`'s port, must print 404. If
> it prints anything else, stop Serve at once: 200 means memory is open to the
> tailnet, and 000 can mean the same through `--tcp`. The check covers only the
> address it calls. Forward no other port to `listen`: each would need its own
> check.

On one shared port, that request got 200 through the simulated TLS-terminated
forward and was refused through real HTTPS Serve (shown). An HTTPS Serve aimed
at `listen` also prints 404, but there the pages answer 404 too. A `--tcp`
forward to `listen` has no TLS at its end, so this request prints 000, while
plain HTTP still gets 200 from `/healthz` and an MCP answer without a token. That
is why anything but 404 means stop. Aimed at `pages_listen`, the TLS-terminated
forward prints 404 and the raw one 000, where plain HTTP gets 404 (all shown,
simulated forwards).

At `pages_listen` no mode exposes anything else. With `--tls-terminated-tcp` the
pages work, with `--tcp` a browser shows a connection error, and with `--http`
the sign-in page loads but the passkey fails, since a browser needs https for it
(from reading, not run).

**Order matters.** Turning it on: set both settings, restart, then start Serve
and run the check. Turning it off: stop Serve, check that the address no longer
answers, then remove both settings and restart. If the settings go first,
nothing of ours holds the pages port while Serve still relays to it. Any local
program that takes the port would then answer at the owner's address and receive
the session cookie. The same is true while Mandalore is stopped and Serve runs.
The docs will say:

- **Before removing the settings, or leaving Mandalore stopped,** stop Serve
  first.
- **For a restart, an update or a reboot,** Serve can stay up. Afterwards, check
  that Mandalore is running and a page opens.
- **If Mandalore won't start and names `pages_listen`,** another program has the
  port and may be answering at your address. Stop Serve at once, and find that
  program before starting again. If you opened a page meanwhile, run `owner
  enroll --replace` once Mandalore and Serve are back: registering the new
  passkey ends every session.

**Forwarding headers grant nothing.** `directLoopback` stays as it is, and stays
the only thing MCP's authenticator and the 3.7.0 page gate call. The pages port
doesn't call it and reads no forwarding header, except to refuse Funnel's. It
shares one extracted helper for "is the peer loopback". `Tailscale-User-*` never
grants identity on either port, and `loopbackTrust.Authenticate` still accepts
only the hosts `127.0.0.1` and `localhost`.

Serve replaces a peer's `X-Forwarded-For`, `-Host` and `-Proto`, and naming them
in `Connection` doesn't strip them (shown on Serve), so through HTTPS Serve a
peer can't make a relayed request look direct on the main port. `X-Real-Ip` and
`Via` arrive as the peer wrote them, so nothing may ever read an address from
those two.

**Funnel's header** is an extra guard. Tailscale's software contains the name
`Tailscale-Funnel-Request`, but it was only tested as a forged header, never
against real Funnel. The docs won't rely on it: their rule stays "never Funnel".
It isn't added to the shared header list, because that would change behaviour
with the settings unset.

`net/http` still answers some malformed requests itself (400, 431, and `OPTIONS
*`) before any handler, on both ports, with no content.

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
direction, the pages port refuses a localhost `Origin`, since no page of ours is
served from localhost while the settings are on.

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
are unaffected. To get them back without the proxy, the owner stops it, removes
both settings, restarts, and uses a passkey enrolled for localhost, or enrolls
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
| `/owner/login/begin` | a challenge and every passkey's credential ID, as at an https server today; 403 while no passkey is enrolled |
| `/owner/login/finish`, `/owner/register/…` | 403 without a valid ceremony or one-time token |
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
say so. Both ports share one process, so that load can slow or interrupt agents.
With the open-file limit lowered to 96, 120 held requests cut `listen` off for
6.3 s; at the normal limit, 200 held connections did no harm (the security
review's runs).

**Other machines on the tailnet are the same site** to a browser, so
`SameSite=Lax` doesn't separate them. The `__Host-` prefix stops them setting
the cookie. The exact `Origin` check, the CSRF token, `X-Frame-Options` and
`Cross-Origin-Resource-Policy` on files and renders stop their pages acting or
reading through the owner's browser.

Those don't stop a request from starting. A page on another tailnet host that
knew a board's ID could send the owner's cookie on a GET with no `Origin`, and
so close the owner's live streams and hold the render place agents share. The
pages port therefore answers 403 when `Sec-Fetch-Site` is present and neither
`same-origin` nor `none`, unless `Sec-Fetch-Mode` is `navigate` and
`Sec-Fetch-Dest` is `document` or absent. Checking the mode alone isn't enough: a
frame's load is a navigation too, and in Chrome it still started both. Links from
other sites keep working.

It also answers 403 when `Sec-Purpose` contains `prefetch`, which covers
`prefetch;prerender`. A page's speculation rules make Chrome load an address
early with the owner's cookie and `Sec-Fetch-Site: none`, as if it were typed.
When the owner then opens the link, Chrome loads the page afresh.

Both checks rely on headers the browser sends. A browser that sends none gets no
protection from them, and its requests are answered as before.

One case remains, accepted as low: another site's page can open `/events` or a
render as a visible tab or window, and the request is answered. The owner would
see it, and the page could read nothing.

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

**A separate Tailscale name for Mandalore is left out of the docs.** A
[Tailscale Service](https://tailscale.com/kb/1552/tailscale-services) has its
own name, but its host needs a tag, and [a tag must already be in the policy
file](https://tailscale.com/docs/features/tags). A second node on the same
machine in userspace mode must not be used: it opens the first hazard in section
3. Tailscale's pages don't show a second node beside the Mac app, and none was
run.

**The container image doesn't support `pages_url`.** `pages_listen` is a loopback
port inside the container, so publishing it reaches nothing (shown). A Tailscale
container that shares Mandalore's network opens the same hazard. The docs say to
run the binary instead.

### 8. Live events, edits and files through the proxy

No change to events, edits or files is expected. Events already flush each
update, send a comment every 25 s and set `X-Accel-Buffering: no`. Edits and
files have deadlines sized to their length. HTTP/2 from the browser ends at the
proxy, and a body without a length is already handled. Edits streamed back
within 1.5 s, a 4 MiB image came back byte for byte, and one stream stayed open
108 s with 4 keep-alives and then delivered an agent's edit (shown on Serve).
The second port uses the same code, and hasn't yet been run with passkeys,
events or real Serve.

## Files that change

- `internal/server/config.go`: both fields, their validation and
  `pagesOrigin()`.
- `internal/server/pages_url.go`, new: the pages port's handler and the main
  port's first decision.
- `internal/server/server.go`, `unauthenticated.go`, `auth.go`, `pages.go`: the
  second listener's life, the peer helper, the redirect, the edit's `Origin` and
  `link_note`.
- `internal/server/owner.go`, `oauth.go`: the owner origin, the session binding
  and passkey state.
- `internal/server/signet.go`, `internal/holotable/board/link.go`: link
  addresses, and a link rule that takes more than one own host.
- `cmd/mandalore/serve.go`: it replaces every error from `Run` with one fixed
  message. When `pages_listen` can't be opened, the message names that setting
  and its address. Every other message stays as it is, so with the settings unset
  nothing changes.
- New tests in `internal/server/pages_url_test.go`, rows in `config_test.go`,
  `link_test.go` and `cmd/mandalore/serve_test.go`. No existing test of product
  behaviour is edited.
- `web/holotable/loopback-test.mjs`: a run behind a TLS proxy, and one against
  an address given on the command line for real Serve.
- `docs/deploy/local.md`: setting up Serve at `pages_listen`, in the right
  order, with section 3's warning and check; never Funnel; nothing else at the
  same name; what peers reach, the credential ID included; how a peer can block
  sign-in; turning it off, with a check that the address stopped answering, as a
  step of its own because a background Serve resumes after a reboot; the proxy
  being down; that the first load may be slow (37 s on one run, 0.3 s on the
  next); and that issuing the certificate publishes the machine's name in public
  certificate logs.
- `docs/server.md` (both fields, authentication, sessions, passkeys, pages, the
  https cookie statement, and relayed `/healthz` and ingest refused only with
  the settings on), `docs/architecture.md`, `docs/interface.md` (`link_note`),
  `docs/development.md`, and design notes 04 and 07.
- `bin/ci`: its check for real host names in deployment docs refuses any `.net`
  name. It gains one exact exception, the placeholder `HOST.TAILNET.ts.net`.
  It also runs `internal/memory`'s race tests in two halves, as
  `internal/server`'s already are, because the one step took 583 s of its 600 s
  limit on a busy machine. The limit stays.
- `internal/memory/race_step_test.go`, new: both halves must use one pattern, so
  each test runs in exactly one. `TestRaceStepSplitsThisPackage` in
  `internal/server/plainbuild_test.go` is the one existing check edited. It
  describes `bin/ci`'s layout and allowed only `internal/server` outside the
  shared step; it now requires exactly that package and `internal/memory`.
- `docs/repository.md`: this job's lessons, and the accepted GO-2026-5932 entry
  removed, since `govulncheck` no longer reports it.
- `VERSION`, `docs/releases/3.8.0.md` with the owner's steps (both settings, the
  order, the TCP warning and its check, the whole name for Mandalore, a proxied
  push client or monitor), the last three in the notes themselves as well, and
  the current-release pointers in `README.md`, `docs/setup.md`,
  `docs/deployment.md` and `docs/server.md`.

There is no schema step, new secret, new dependency or new public path. There is
one new loopback port, opened only when configured.

## Order of work

1. Add both settings and their validation, with no effect yet.
2. Add the pages port, its handler and its life, then the main port's first
   decision.
3. Move the owner side to `pagesOrigin()`: passkey, cookie, policies, links,
   redirect and enrollment.
4. Bind sessions and correct the note.
5. Run Chrome behind the simulated proxy, then real Serve, after telling the
   lead. Correct this plan if Serve differs from it.
6. Write the docs, `VERSION` and the 3.8.0 notes from what was exercised. The
   background command goes in only after its run passes, during code review.
7. Simplify, then self-review against `REVIEW.md` with the security pass.

## Risks

- **MCP becomes reachable through the new address.** The pages port has no route
  to it, whatever the proxy sends. On the main port the new host gets 404, MCP's
  own check is untouched, and the origin isn't in MCP's lists.
- **A route added later answers at the new address.** The pages handler calls
  only the pages and `ownerServer`'s endpoints.
- **The owner aims Serve at the main port.** In HTTPS mode the pages answer 404
  and nothing else is exposed. In a TCP mode MCP is exposed, which the server
  can't prevent; the docs warn and give the check.
- **The second listener changes how the server starts or stops.** It opens
  before any background work, and the tests cover a taken port and a stop with a
  page open.
- **Behaviour changes with the setting unset.** Every new branch tests the
  settings first. The Proof section compares the two binaries.
- **The owner is locked out of the pages** by a wrong name or a stopped proxy.
  MCP keeps working, and removing the two settings restores 3.7.0's behaviour.
- **Another service at the same name takes the owner's session.** Only the owner
  can prevent it, so the setup steps and the release notes say it first.
- **The race steps' time.** `internal/memory` took 525 s, then 583 s, of its
  600 s limit on a busy machine, so its step is split in two (253.6 s and
  239.9 s). I'll read every step's time.

## Proof

| Criterion | Automated |
| --- | --- |
| a | Every row of section 1's table, in each `auth` mode; each setting without the other; `pages_listen` not loopback, without a port, port 0, a named port, and on `listen`'s or `public_url`'s port; a valid pair with a `localhost` and with an IP `public_url` |
| b, pages port | Every owner path answers; MCP (one signet and several), ingest with a valid token, `/healthz`, every OAuth endpoint and an unknown path get 404, by GET and POST, with no forwarding header, with each one, and with `Host: localhost` naming either port |
| b, main port | The new host in every spelling gets 404 for every path, `/healthz` and an owner page sent directly among them |
| c, pages port | `Host` with `:443`, another port, upper case, a trailing dot and a full-URL target; a peer that isn't loopback, by a forged `RemoteAddr`; a forged `Tailscale-Funnel-Request`; a `Tailscale-User-Login` with no session shows the sign-in page |
| c, main port | On every other host, with each forwarding header: MCP (one signet and several), ingest with a valid token, `/healthz`, an owner page and an unknown path are refused, and each answers as in 3.7.0 when sent directly. The same with only `Tailscale-Funnel-Request`, and from a peer that isn't loopback |
| d | The new origin on MCP is refused and on an edit accepted; a localhost origin on the pages port, a foreign one and two at once are refused. A page on another host of the site can't start a stream or a render by fetch, image or frame, and its links open the board (in Chrome too) |
| e | Cookie attributes, RP ID, links, the enrollment link, every row of section 6, a session value replayed in both directions and between two values of the setting, and the old value put back |
| e, localhost | With the settings on, GET and HEAD for an owner path at `localhost`, `127.0.0.1` and `[::1]` redirect to the same path and query at `pages_url`. Every other method gets 403, and `login/begin` returns no challenge |
| f | Through a TLS and HTTP/2 reverse proxy: an agent's save reaches an open stream, an idle stream outlives two heartbeats, a 12 MiB edit saves, and a stored file and an asset load |
| g | Documentation checks, and each documented claim matched to a result |
| h | The rows above; existing tests of product behaviour unedited |
| Second listener | Either port taken: the start fails and leaves the other port free; `mandalore serve` names `pages_listen` for the pages port and prints 3.7.0's message for `listen`. A stop with an event stream open on the pages port returns in time and frees both. A slow header, a slow body and an oversized body are refused on the pages port as on the main one. Unset: only `listen` is open |

**Each refusal has a control:** the same request with one thing changed that
succeeds, on the same server. The MCP control reads a tool result. The ingest
control saves an item directly and is refused when relayed under each host. The
replay control shows the same session value working at the address that issued
it. The OAuth paths' control is a second server in `oauth` mode, since
`loopback-trust` has none of them.

**Each guard is proved on its own.** In a scratch copy, each one is removed in
turn, and at least one named test must fail each time. The PR lists the guard
and the test:

- on the pages port: the `Host`, peer, Funnel, `Origin`, other-site and prefetch
  checks, and the 404 for a path that isn't the owner's, replaced by a call to
  the main handler;
- on the main port: the 404 for the new host, the Funnel 404, the
  relayed-request rule, the redirect and the 403 on localhost;
- the origin in the session hash, and the second host in the link rule;
- the different-port rule in validation, and opening both ports before other
  work.

**Unset is 3.7.0.** The existing loopback, OAuth and page tests pass unedited. A
script also sends one list of requests to 3.7.0 and to the candidate, each with
its own copy of the same state. The full list is sent in `loopback-trust` and
again in `oauth` mode, and covers each route, host form, method, origin and
forwarding header. Status, headers and body must match after masking nonces,
ceremony values and dates.

The independent reviewer runs it, in both modes, with the published binary
checked against that release's `SHA256SUMS`, on the exact head and again on the
candidate. The same list first compares 3.7.0 with itself, to show the masking
hides nothing unstable. While coding, the author may run it against 3.7.0 built
from the `v3.7.0` tag, labelled "built from the tag"; that run isn't the
evidence.

**Chrome** is the installed Google Chrome with a virtual authenticator, named as
such. Behind a local TLS proxy, labelled simulated, it enrolls, signs in,
follows a localhost link, draws, sees an agent's live edit, loads images and
fonts and exports. It also checks that page script can't reach MCP at either
address, that a second server on another port of the same name receives the
session cookie, and that a page on another path of the origin can read a board.

**Real Tailscale Serve,** on the build machine with a synthetic signet, in the
foreground with a time limit, pointed at `pages_listen`, after telling the lead:

- the same Chrome run at the real address;
- MCP, ingest, `/healthz` and the OAuth paths refused there, and the documented
  `curl` check printing 404;
- `Host: localhost:PORT` and `127.0.0.1:PORT` sent to the real address;
- `Connection: X-Forwarded-For`, recording which headers still reach the server;
- an event stream left idle for at least 95 s and three keep-alives, read by a
  client with no idle timeout of its own, then an agent's edit arriving on that
  same stream;
- afterwards, the Serve process has exited and a request to the address fails.
  `serve status` isn't the proof: it says "No serve config" even while a
  foreground Serve runs.

**The check is also run where it must fail:** through a plain local
TLS-terminated forward aimed at `listen`, where it must print 200, and through a
raw one, where it must print 000 while plain HTTP reaches MCP. The same
TLS-terminated forward aimed at `pages_listen` must print 404. All are labelled
simulated.

**`tailscale serve --bg`,** which an owner will use daily, gets one run on the
built binary during code review, at a time agreed with the lead:

1. start it, then check the pages and the refusals above;
2. close the terminal that started it and check both again;
3. record what `serve status` shows for it;
4. turn it off with the exact command the docs will give, and prove it is off:
   with Mandalore still running and answering on loopback, a connection to the
   address is refused. An error page from Serve is still an answer.

The docs give the background command and the command that turns it off only if
this run passes. Otherwise they give the foreground command, which the run above
exercises, and link Tailscale's own page.

The real address, tailnet and machine names are replaced with
`HOST.TAILNET.ts.net` in everything posted. Screenshots don't show them.

**Not covered.** The Serve run uses the build machine as its own client, so a
second physical device isn't exercised. Passkeys in real Safari, and on a phone,
need a person. Funnel is never run. Serve's TCP and HTTP modes aren't run
either; plain local forwards show the hazard, labelled simulated. The release
notes will list these as unconfirmed.

**The independent verifier** should run the built binary behind a proxy of their
own, try every path on both ports with each `Host` form, repeat the session
replay in both directions, and compare the unset binary with 3.7.0.

A fresh reviewer then does the separate security review of the exposure.

## Rollback

Stop Serve first and check that the address no longer answers. Otherwise it
keeps relaying to a port that Mandalore no longer holds (section 3).

**Then remove `pages_url` and `pages_listen` before starting 3.7.0,** which
refuses a configuration with an unknown field. Nothing else needs restoring, and
there is no schema change. On 3.7.0, or on 3.8.0 with both removed, pages are on
localhost again. The owner signs in again with a passkey enrolled for localhost,
or enrolls one. A passkey for the private address stays in `server.db`, unused.

## Release record

3.8.0 is published, tagged `v3.8.0` at `26fa39f`, the merge of
[#437](https://github.com/acoz-labs/mandalore/pull/437). Criteria a to h passed
on the candidate's own files.

- The plan passed review in two rounds. The code was approved within its four
  budgeted rounds, and the separate security review ended clear.
- The black-box checks passed natively on darwin/arm64, linux/arm64 and
  linux/amd64, and the server image passed on both Linux platforms.
- Real Tailscale Serve passed in HTTPS mode, in the foreground and with `--bg`,
  with the build machine as its own client.
- The upgrade from 3.7.0 and the rollback to it ran on macOS and arm64 Linux.
- The published files match the accepted ones, and the public install passed on
  macOS arm64, fresh and over 3.7.0. It wasn't run on Linux.

**Two lows are accepted:**

- Another site can open the event stream or a render as a visible tab or window.
- A browser that sends no `Sec-Fetch-*` or `Sec-Purpose` headers gets no
  protection from the checks that read them.

**Not covered:** a second physical device, Safari and phone passkeys, Serve's
real TCP modes, userspace Tailscale on a real tailnet, Funnel, a reboot with
`--bg`, and darwin/amd64 beyond its hash.

The [3.8.0 release notes](../../releases/3.8.0.md#evidence-and-scope) link each
review, receipt and comment.
