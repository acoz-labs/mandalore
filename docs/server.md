# Mandalore server

> This describes the 3.0 server. For 2.5.1, see
> [Installing 2.5.1](releases/2.5.1.md#installing-251).

`mandalore serve --config FILE` is Mandalore's single-writer memory server. It
owns one or more signets and serves MCP over Streamable HTTP. From 3.0 each
signet is one SQLite database, `signet.db`, and the server keeps its own state
in `state_dir/server.db`. Agents never write a signet; the server does, and
backs every database up continuously, encrypted, to the destinations its
configuration names ([Backup](#backup)). The [2.0 design](design/2.0.md) and
the [3.0 design](design/3.0/README.md) explain why. A 2.x server, which served
Git checkouts and pushed each to a remote, moves to 3.0 with
`mandalore migrate from-2x` ([Moving from 2.x](#moving-from-2x)).

The server includes its own OAuth 2.1 authorization server with owner passkey
approval (#161) and serves foundlings (#162). The 2.x Claude plugin (#163)
was removed after 3.0.0 (#229). The cutover from 1.x clones ([migration-2.0.md](migration-2.0.md)) runs
on a 2.x release; a 1.x user reaches 3.0 through 2.x.
[Running it](#running-it) covers launchd and Docker; the deployment guides cover
a [work laptop on loopback](deploy/local.md) and a
[home server behind Cloudflare Tunnel](deploy/cloudflare-tunnel.md).

## Configuration

The file is strict JSON: unknown, duplicate or mistyped fields are refused.
Paths under `/var/lib/mandalore/` and `/srv/backup/` stand for absolute paths
of your choice; the `age1…` recipients and the verification key are
placeholders for your own.

```json
{
  "listen": "127.0.0.1:8730",
  "public_url": "https://memory.example.com",
  "state_dir": "/var/lib/mandalore/state",
  "owner": {"name": "Owner"},
  "signets": [
    {"slug": "primary",
     "database": "/var/lib/mandalore/state/signets/primary/signet.db",
     "signet_id": "signet-example",
     "canon": ["foundling-work"],
     "legacy": {"foundling-notes": "/var/lib/mandalore/legacy/notes"}}
  ],
  "backup": {
    "spool_dir": "/var/lib/mandalore/spool",
    "recipients": ["age1-SERVER-RECIPIENT", "age1-OFFLINE-RECIPIENT"],
    "verification_keys": ["BASE64-ED25519-PUBLIC-KEY"],
    "identity_env": "MANDALORE_BACKUP_IDENTITY",
    "signing_key_env": "MANDALORE_BACKUP_SIGNING_KEY",
    "destinations": [
      {"name": "nas", "kind": "directory", "path": "/srv/backup/mandalore"}
    ]
  }
}
```

| Field | Meaning |
| --- | --- |
| `listen` | Host and port to listen on. |
| `public_url` | The origin clients use, such as `https://memory.example.com`. HTTPS unless loopback. It is the OAuth issuer and the passkey origin, and sets the Host and Origin allowlist (plus loopback names on the listen port). The owner's pages need a host name, not an IP address, since passkeys bind to names: use `http://localhost:PORT` on loopback. `oauth` refuses an IP address; `loopback-trust` starts with one and serves MCP, but no page. |
| `pages_url`, `pages_listen` | From 3.8, only with `loopback-trust`, and only together. `pages_url` is the one private HTTPS origin where the owner's pages open from other devices, written as a browser sends it: lower case, a host name with a dot, no path, trailing slash or `:443`. `pages_listen` is the loopback address a proxy relays it to, with a port other than `listen`'s and `public_url`'s ([private address](#the-private-address)). |
| `state_dir` | Holds `server.db`: OAuth clients, installations, grants, token hashes, owner passkeys and sessions, and the client device registry; and `upkeep.db`, the server's operational state: backup bookkeeping, the upkeep schedule, health and the last write served for each signet. `upkeep.db` isn't backed up. A `leftover-*.json` for each database says which files belonged together at the last start. `migrate from-2x --to DIR` writes `DIR/server.db`, so a migrated server uses that `DIR`. |
| `owner.name` | The actor recorded on every write, and the passkey's display name. |
| `auth` | `oauth` (the default when omitted), or `loopback-trust`. `loopback-trust` is refused unless `listen` and `public_url` are loopback. Test builds also accept `insecure-test`. |
| `local_scope` | `read` or `read-write`, the scope of the `local` client under `loopback-trust`. It doesn't limit the signed-in owner ([the session cookie](#the-session-cookie)). |
| `test_clients` | `insecure-test` only: `id`, `kind`, `scope`, bearer `token` (16+ bytes) and the `signets` slugs it may use. |
| `canon_refresh_minutes` | How often a canon adoption source is pulled, 1–1440 minutes; default 10. |
| `signets[]` | 1–16 to serve. Each has a unique lowercase `slug` other than `server` ([give a new signet a new one](#a-new-signet-needs-a-new-slug)), its `database` (the absolute path of its `signet.db`, unique and not `state_dir/server.db`) and its `signet_id`. The server's own device is recorded inside `signet.db`. |
| `signets[].canon` | Optional, up to 64: the canon foundling IDs a 2.x server served; `migrate from-2x` keeps those sources active and pauses the rest. See [Foundlings](#foundlings). |
| `signets[].legacy` | Optional, up to 64: legacy foundling ID → clean absolute root the server can read. |
| `signets[].adoption` | Optional: adoption sources' local settings, `sources` keyed by source ID (up to 256), each with `root` (a folder source's directory, or a local Git repository to read instead of the locator), `https_token_env` (the name of the environment variable holding an HTTPS token for a Git locator) and `https_token_user` (the user sent with it), or `ssh_key_file` and `ssh_known_hosts` (an SSH locator's deploy key and the only known-hosts file it trusts, set together, never beside `https_token_env`). A `root` is a clean absolute path outside every signet's folder and `state_dir`; so is each SSH file, also outside every adoption root, in letters, digits and `. _ + @ - /` only. A 2.x `legacy` root is used as the root of the source with that ID. `limits` overrides note 08's defaults within hard maximums: `items_per_source` (100,000; at most 1,000,000), `text_bytes_per_item` (256 KiB; at most 1 MiB), `bytes_per_run` (512 MiB; at most 2 GiB), `pull_deadline_minutes` (10; at most 60), `push_deadline_minutes` (30; at most 120), `push_batches_per_minute` (10; at most 60). See [Adoption](#adoption). |
| `backup` | Optional: where and how to back up every database. See [Backup](#backup). Without it, save receipts say `backup: "off"`. |
| `upkeep` | Optional: health thresholds. See [Upkeep and health](#upkeep-and-health). |
| `embedder` | Optional: meaning search's model. See [Embedder](#embedder). Without it, search is keyword-only. |
| `chain_codes` | Optional: `max_storage_bytes`, every live snapshot of a signet together (default 1 GiB; a capture past it is `limit.exceeded`); `extra_ports` the fetcher may use beside 80 and 443 (default none); `refused_networks`, addresses or CIDR networks never fetched from, beside every non-public one and the server's own (a router's public address: see the 3.0.0 release notes' owner steps). |

2.x's `root`, `device_id` and `remote` are gone. A 2.x configuration (a signet
with `root` or `remote`) is refused with "this is a 2.x server configuration (a
signet with root and remote); migrate it with mandalore migrate from-2x and
configure each signet's database". A 2.x binary refuses unknown fields, so it
can't read a 3.0 configuration either: check a staged one with the 3.0 binary.
`mandalore server status --config FILE` loads and validates it, opens each
signet's `database` read-only and checks its `signet_id`, without serving and
without changing a database file ([what these commands leave
alone](#commands-that-only-report)).

One signet serves at `/mcp`. Several serve at `/s/<slug>/mcp`. Each signet has
its own database, memory service, backup stream and client authenticator; a
request to one signet never touches another. `/healthz` answers `GET` from
loopback peers only.

#### A new signet needs a new slug

`server.db` keeps each OAuth client's access under the signet's slug, not its
`signet_id`. Give a new signet a slug that was used before, and every OAuth client
approved for the old signet can use the new one at once, with the same scope. Under
a slug never used before, each has to be approved first. The `local` client's access
comes from `loopback-trust` and `local_scope`, which cover every signet served,
whatever its slug.

### Writes

Each `signet.db` has one writer at a time. The server holds it between
requests; an admin command takes it briefly (a bookmark import, longer: see
[Importing bookmarks](#importing-bookmarks)). A tool's save waits up to 1 second
for another process's write lock, then returns `store.busy`: nothing was saved,
and a retry with the same `request_id` is safe. A client's first save also
records its [device](#who-wrote-it) in `server.db` and `signet.db`, and waits up to
1 second for each. The admin CLI waits up to 5 seconds. Request keys are kept 30 days and pruned at each start.

Machine-local state (foundling connections and canon snapshots) lives beside
the database, in a directory named after it with `.local` added.

### Authentication

Each signet's client comes from one authenticator. A `Client` has an ID, a name
(its device label), a kind (the host that vouches for it, or `local`) and a
scope. Its writes record a harness made from the name and the kind
([Who wrote it](#who-wrote-it)).

- `oauth` (default): OAuth 2.1 bearer tokens from the built-in authorization
  server, below. A request with no bearer token gets `401` with
  `WWW-Authenticate: Bearer resource_metadata="..."`. An unknown, expired,
  revoked or other-signet token gets `401` with `WWW-Authenticate: Bearer
  error="invalid_token", resource_metadata="..."` (RFC 6750 §3.1).
- `loopback-trust`: a direct loopback peer that addresses the server as
  `127.0.0.1` or `localhost` is the client `local`, with `local_scope`. Any local
  process can use it. It is refused with a non-loopback `public_url`, and a
  request carrying proxy forwarding headers (`Forwarded`, `X-Forwarded-*`,
  `X-Real-IP`, `CF-Connecting-IP`, `CF-Ray`, `True-Client-IP`, `X-Client-IP`,
  `Via`) gets `401`, so a same-host proxy or tunnel that rewrites Host can't relay
  internet traffic as the local client. The owner's pages (`/c/`, `/b/`,
  `/owner/*` and `/creed`) need the owner's passkey and take only
  direct loopback requests too, answering `403` to any other. Opened on
  another loopback name, a page goes to `public_url`, where the passkey works.
  With `pages_url` set the pages are there instead
  ([below](#the-private-address)).
- `insecure-test`: static bearer tokens from `test_clients`. It exists only in
  the server package's test builds; a release binary refuses it at config load.

### The private address

From 3.8, with `loopback-trust`, `pages_url` and `pages_listen` open the
owner's pages at one private HTTPS address behind a proxy such as Tailscale
Serve. [Setting it up](deploy/local.md#6-open-the-pages-from-another-device)
has the steps, the order and a check to run. **The proxy must point only at
`pages_listen`:** a TCP forward to `listen` opens MCP with no token. So does
Tailscale in userspace mode on the same machine, even without Serve.

**`pages_listen`** serves the owner's paths and nothing else: `/c/`,
`/b/`, the `/owner/` endpoints and `/creed`. It has no route to MCP,
`/ingest/`, `/healthz` or an OAuth endpoint, whatever the proxy sends. A
request needs `pages_url`'s exact host (else 404), and a loopback peer, no
`Tailscale-Funnel-Request` header, and no `Origin` but `pages_url` (else 403).
Another site's page, other tailnet hosts included, can link to the owner's
pages. When its browser says, in `Sec-Fetch-*` and `Sec-Purpose`, that the page
is fetching, embedding, framing, prefetching or prerendering them, the request
gets 403. This relies on headers the browser sends: one that sends none gets no
protection from it. Such a page can't read the answer either way. Forwarding and
identity headers are neither needed nor trusted: the passkey is what signs the
owner in. The server starts only if it can open both ports, and stops if either
fails.

**`listen`** changes while the settings are on:

| Request on `listen` | Answer |
| --- | --- |
| For `pages_url`'s host, in any spelling, or with `Tailscale-Funnel-Request` | 404 |
| `/healthz` or `/ingest/`, with a proxy forwarding header or from another machine | 404 |
| Sent directly: GET or HEAD for an owner's path | a redirect to `pages_url` |
| Sent directly: any other method on an owner's path | 403 naming `pages_url` |
| An owner's path, with a proxy forwarding header or from another machine | 403 |

MCP on loopback is unchanged, and `pages_url` isn't among the origins it
accepts. Without the settings, relayed `/healthz` and `/ingest/` requests
answer as before.

**A signed-out peer** gets the sign-in page for any `/c/` link, real
or not; 401 for the other page paths and 403 for `/creed`; the enrollment page,
useless without a one-time token; and from `/owner/login/begin` a challenge
with the passkeys' credential IDs. At most 64 sign-ins are kept at once and a
new one drops the oldest, so a peer can keep cancelling the owner's; sessions
already signed in are unaffected. Both ports share one process, so a peer can
also load the server with requests, which can slow or interrupt agents on
`listen`: with the open-file limit lowered to 96 for a test, 120 held requests
cut `listen` off for 6.3 s, while at the normal limit 200 held connections did
no harm. The remedies for both are the tailnet's access rules and stopping the
proxy.

### A new signet

`mandalore signet create --to FILE --name NAME --device-label LABEL`
creates an empty `signet.db` with the server's own device, and prints its
`signet_id`, `device_id` and path. It refuses an existing file and creates
the folder if needed:

```sh
mkdir -p -m 0700 /var/lib/mandalore/state/signets/primary
mandalore signet create --to /var/lib/mandalore/state/signets/primary/signet.db \
  --name Example --device-label server
```

Add a `signets[]` entry with that `database` and `signet_id`, and start the
server; it serves the new signet. The server refuses a signet whose latest
migration isn't verified.

## OAuth

The server is its own authorization server; it depends on no outside identity
provider. All endpoints are on `public_url`:

| Endpoint | Purpose |
| --- | --- |
| `/.well-known/oauth-protected-resource[/s/<slug>/mcp]` | RFC 9728 metadata per signet: `resource` is the signet's MCP URL, the only authorization server is this one, scopes `memory:read` and `memory:write`. One signet answers at the bare path (and at `/.well-known/oauth-protected-resource/mcp`). |
| `/.well-known/oauth-authorization-server` | RFC 8414 metadata: S256 PKCE only, public clients (`none`), client ID metadata documents, `/register`, `/revoke`, and `offline_access`. |
| `POST /register` | RFC 7591 dynamic registration (JSON). The client is pending, with no access, until the owner approves it. 10 registrations per 10 minutes from all peers together; over that it answers 429 with `Retry-After`. No forwarded address header is trusted. At most 20 pending: a new registration evicts the oldest pending one, never an approved client, and a pending client expires after 24 hours. |
| `GET /authorize` | Authorization code request. |
| `POST /consent` | The owner's approve or deny decision. |
| `POST /token` | Form-encoded `authorization_code` and `refresh_token` grants. RFC 6749 error codes; a refresh from an unknown or revoked client gets `400 invalid_grant`. If the OAuth state can't be read or saved, it answers `500 server_error` and issues nothing; an authorization code or refresh token that failed that way can be retried. |
| `POST /revoke` | RFC 7009 revocation, form-encoded, so a client's logout ends its server tokens. The client names itself with `client_id`, as at `/token`. Revoking either token of a pair ends the authorization's whole token family, and it stays dead. The client's own expired token still ends its family until it is pruned. A token that is unknown or another client's gets the same empty 200 and changes nothing. `token_type_hint` is ignored. With no `client_id`, it answers `400 invalid_request`; with an unknown one, `401 invalid_client`. If the OAuth state can't be read or saved, it answers `503 temporarily_unavailable` and revokes nothing. |
| `/owner/*` | Passkey enrollment and sign-in. Served under `loopback-trust` too; no other endpoint in this table is. |

**Request bounds.** Every request's header must arrive within 5 s, at most
16 KiB (net/http allows 4 KiB of slack), and an idle connection closes
after 60 s. A request that carries no valid credential (these endpoints,
the health check, and a page request with no owner session) must also
send its body within 10 s of its header, at most 16 KiB; a slower or
larger body is refused and its connection closed. The same 10 s bounds
anything the server reads of a body its handler left unread. An MCP
request is bounded by its own body rules once authenticated (see
[Tools](#tools)), and a refused one is closed unread. There's no
whole-request timeout, so event streams stay open.

**Clients.** A `client_id` is either a DCR registration or an HTTPS URL naming a
client ID metadata document (such as Claude Code's). The document is fetched at
authorization time only: HTTPS, no proxy, no redirects, 5 s timeout, 16 KiB cap,
cached for 10 minutes, and its `client_id` must equal its URL. The connection
address is checked after DNS resolution, so a name that resolves to a loopback,
private, link-local, shared, documentation or other non-public address is refused
before connecting. Its `redirect_uris` are enforced.

**Installations.** Grants belong to installations, not to a `client_id`. Every
copy of a metadata-document client, such as every Claude Code installation,
shares one `client_id`, so the server can't tell a new installation from one
it has seen: each approval of a document client creates a new installation,
and the token family that approval starts is that installation's. A DCR
registration is made by one installation, so it has one installation, which
later authorizations reuse. Each installation has an ID (`inst-…`), its own
grants, a first-seen time (its approval), a last-used time, a hint and an
optional label (see [Telling installations apart](#telling-installations-apart)).
An installation of a document client ends when its family does, by logout,
refresh-token replay or revoke: once it has no live token and its approval's
2-minute code can no longer be redeemed, it is `expired`, since its client's
next authorization is a new installation. An expired installation is pruned
a day after its last use, or at once by `server clients prune`. A DCR
installation lasts as long as its registration, with or without live tokens,
since it authorizes again with its grant.

**Authorization.** PKCE S256 is required; `plain` or a missing challenge is
refused. `resource` is required and must be one of the signets' MCP URLs. A
redirect URI must exactly match one the client registered, except that a
registered `http://localhost/...` or `http://127.0.0.1/...` matches any port.
A bad client or redirect shows an error page and never redirects. Other errors
return to the client's redirect. Codes last 2 minutes and are single-use; a
replayed code revokes the tokens it issued.

**Scopes.** The owner grants each installation `read` or `read-write` per
signet. A
token carries the requested scope narrowed by the grant: a read grant never
yields write tools, whatever is requested, and `set-scope` narrows live tokens
at once. No `scope` requested means the full grant.

**Tokens.** Opaque random strings; `server.db` holds only their SHA-256, as it
does for enrollment links and session cookies. Access tokens last 1 hour and
are bound to one signet (RFC 8707 audience). Refresh tokens last 30 days from
last use and rotate on every use; replaying a rotated refresh token revokes its
whole family. The token endpoint reads and writes local state only, with no
network call. The admin commands read and write `server.db` too, and a running
server sees their changes on its next request, so a revoke takes effect at
once.

### Owner approval

There is one owner, who signs in with a passkey (WebAuthn, through
`github.com/go-webauthn/webauthn`, pinned in `go.mod`).

1. On the server, `mandalore server owner enroll --config FILE` prints a
   one-time link, valid for 10 minutes. The secret is in the URL fragment, which
   browsers don't send to the server or any proxy. Opening the link registers a
   passkey for `public_url`'s host name (`pages_url`'s, when set) and signs
   the browser in. Each
   enrollment adds a passkey; `--replace` makes the new one the only one and ends
   existing sessions, which is how a lost passkey is recovered. Shell access to
   the server is the root of trust.
2. The owner session is a cookie ([below](#the-session-cookie)) lasting 12
   hours and kept in `server.db`, so it survives a restart. Consent forms carry the session's CSRF token; a POST without the cookie
   or the token, or from another origin, is refused.
3. Every authorization needs the owner session; without one the browser gets
   the sign-in page. Every authorization of a metadata-document client, and a
   DCR client's first authorization for a signet, then shows the consent page.
   If other installations of the document client are approved, the page says
   this is a new one that doesn't share their access. The page shows the
   client's name, its redirect host in large text, the signet, a read or
   read-write picker, and approve or deny. A loopback redirect
   gets a warning, since any local process can claim a loopback port. Owner pages
   can't be framed and run only their own nonce-tagged script.
4. On approval the server stores the grant and enrolls the installation's
   device record in the signet, as in [Who wrote it](#who-wrote-it): each
   installation of a metadata-document client gets its own, labelled
   `<client name> installation <id> (<kind>), approved <date>`, and a DCR
   client, being one installation, gets one labelled `<client name> (<kind>),
   approved <date>`. The kind is the host of its metadata document or of its
   first non-loopback redirect, such as `claude.ai`. Later authorizations by an
   approved DCR client for that signet skip the consent page; the owner still
   signs in, or uses a live session. A client ID is no secret, so no code is
   ever issued without the owner. For a metadata-document client the page also names the host that
   publishes the document, since the client chooses its own name.

Browsers treat `http://localhost` as a secure context, so passkeys work
there; an IP address can't hold a passkey.

**After `public_url` moves to another host name,** the old passkey no longer
signs in. Under `loopback-trust`, page links then carry a `link_note` saying
so. `owner enroll` adds a passkey for the new host and keeps the old one;
`--replace` removes the old one. A new port on the same host needs nothing.
A passkey migrated from 2.x may not say which host it was for; it counts as
enrolled, so there is no note, and the remedy is the same. Setting, changing or
removing `pages_url` moves the host in the same way. With it set, a passkey that
doesn't say its host gets a note that the link may not open.

### The session cookie

| `public_url`, or `pages_url` when set | Cookie | Attributes |
| --- | --- | --- |
| https | `__Host-mandalore-owner` | `Secure`, `HttpOnly`, `SameSite=Lax` |
| http on a loopback host | `mandalore-owner-PORT` | `HttpOnly`, `SameSite=Lax` |

The second exists because Safari keeps no `Secure` cookie from
`http://localhost`.

**On `http://localhost`, run only local servers you trust.** Browsers don't
separate cookies by port, so every local server the owner opens in the same
browser receives this cookie. Page script can't read it, and another server's
page can't act with it from the browser, but that server itself can use it
until the session ends:

- **Under `loopback-trust`** it can open the owner's pages: chain codes and
  stored files, which any local process can already read through MCP there.
- **Under `oauth`** it can also approve a new client, whose access outlasts
  the session. End such access with `mandalore server clients revoke`.
  Approval doesn't ask for the passkey again yet
  ([#430](https://github.com/acoz-labs/mandalore/issues/430)).

**On https, run nothing else at the same host name.** The cookie goes to every
port of that name too, so another HTTPS service there can use the session. Other
host names don't receive it. A service on another path of the same address can
open the owner's pages from its own while the owner is signed in.

**A session created at `pages_url` works only there.** It ends when the setting
is added, changed or removed, and works again if the old value comes back before
it expires. It can't approve clients after a switch to `oauth`.

`loopback-trust` has no clients to approve. But other sessions stay in `server.db` when the mode or the
address changes. One stolen on `http://localhost` can approve clients after a
switch to `oauth`, and stays usable after a move to https, until it expires.
Enroll with `mandalore server owner enroll --replace` before such a switch and
right after such a move: registering the new passkey ends every session.

## Tools

The server serves the 3.0 tools ([the
list](interface.md#the-30-mcp-tools)); 2.x's
memory tools are gone from MCP (#296 PR 6b), and 2.5.1's behaviour is
documented at its tag. Read scope gets `creed_get`, `signet_status`,
`search`, `get`, `bounty_list`, `bounty_prime`, `memory_compile` and
`memory_context`.
Read-write adds `memory_save`, `memory_link`, `journal_add`, `bounty_save`, `memory_move`,
`memory_withdraw`, `memory_restore`, `attachment_save` and
`chaincode_capture`. Read clients never see write tools,
and the call path refuses writes by scope as well. A signet with foundlings
configured adds their tools (see [Foundlings](#foundlings)); one without them
offers none.

Attachment text is extracted in a child process: this binary, resolved
once at start and run as `mandalore extract`. PDFium's compiled code is
cached in `state_dir/cache/pdfium`, created 0700, about 21 MB, filled at
start in the background; the warm-up runs beside the one extraction slot,
so saves made meanwhile don't wait for it. If that directory exists with
another owner or a mode other than 0700 (after a restore, say), the server
starts with extraction off and says so in its log; attachments then save
without text. The child refuses a server from another build.
So between an atomic swap of the binary and the restart that follows it,
attachments save without text (`text: failed`), and saving them again
after the restart extracts it.

A request body is at most 64 KiB, except one `tools/call` of
`attachment_save` or `chaincode_capture` from a client offered them,
which may carry up to 11 MiB (8 MiB of file as base64). One such upload
runs at a time server-wide and one per device; another gets 503 with
`Retry-After`. A large body declares its `Content-Length` and must arrive
within 30 s plus 1 s per 256 KiB (74 s for 11 MiB); the first 64 KiB of
any body within 30 s. Each device has at most 8 bodies being sent at once.
A refusal of a request whose body wasn't read to its end is sent whole,
with a `Content-Length`, and then closes the connection, so the rest of a
refused body is never read; other responses keep it. The server speaks
HTTP/1.1 only.

Expect memory to rise during an upload. An 8 MiB file with a second
upload arriving measured about 210 MiB of Go heap above the server's
start, and about 380 MiB peak resident size for the whole test process,
which also held the two clients. A 5 MiB PDF capture measured about
100 MiB of heap. One large upload runs at a time, so that is the
ceiling; a plain-build test holds the heap under 320 MiB.

Server instructions are under 600 bytes and differ for
read and read-write clients.

Every memory write takes a required `request_id`
(16–128 characters). A retry with identical input returns the original receipt;
the same key with different input is refused with `request.conflict`. Keys are
namespaced by client, and a key used by one write tool is refused by the
others with `request.conflict`, as is a key a 2.x tool used before the
upgrade. A retried `memory_withdraw` or `memory_restore` returns the first
receipt even though its decision changed the heads it names.

Text limits are in UTF-8 bytes: `memory_save`'s summary 1–256, body
1–8192 and reason 1–1024; `journal_add`'s kind 1–64 and summary
1–4096; `bounty_save`'s name 1–256, description 1–1024 and reason
1–1024; `memory_move`'s reason 1–1024; a link's note 1–256, one line, and
`memory_link`'s withdrawal reason up to 4096. The tool schemas state them as `maxLength`, which counts characters,
so non-ASCII text can be refused below it. The save errors:

| Code | Written? | What to do |
| --- | --- | --- |
| `input.invalid` | No | Fix the input; the message names the field, its limit and the size received. A retry with the same `request_id` and corrected input saves. A scope with no bounty name is refused this way too ([topics](#topics-bounties)): name it with `bounty_save`, then the same retry saves. |
| `memory.stale_heads` | No | The correction's `supersedes` aren't the record's current heads; reread them with `get` and supersede those. For `bounty_save`, reread `bounty_list`; for `memory_move`, `memory_withdraw` and `memory_restore`, reread `get` for the head lists. |
| `item.stale` | No | An `attachment_save` change named a `base_version` that is no longer current. Read the attachment with `get` and retry with its version. |
| `limit.exceeded` | No | An attachment or chain code over its size limit or the signet's blob limit. |
| `request.conflict` | No | Use a new `request_id` for different input. |
| `store.busy` | No | Another process held the write lock for over a second ([Writes](#writes)). When the client's device was being recorded, the message calls it a lock timeout and names the database. Retry with the same `request_id`. |
| `store.unavailable` | No | The client's device couldn't be recorded, for example because the disk is full. Retry with the same `request_id`; if it keeps failing, look at `signet_status`, and at the server's log, which has the cause. |
| `client.unenrolled` | No | The client's device record in `signet.db` is damaged, which only another program can do. A retry won't help: [restore a copy from before the damage](#a-damaged-device-record). |
| `save.incomplete` | Maybe | Retry only identical input with the same `request_id`; it completes or returns the original receipt. |

A bad correction's code depends on the signet format, because format 2 checks
the record's current heads first. A `signet.db` behaves as format 2; the
format 1 column applies to 2.x checkouts:

| Correction | Format 1 | Format 2 |
| --- | --- | --- |
| Supersedes a revision that doesn't exist, or one of another record, or names an unknown `record_id` | `input.invalid` | `memory.stale_heads` |
| Supersedes revisions that are no longer current | Saved, keeping the fork visible | `memory.stale_heads` |
| Changes the original `kind` or `scope` | `input.invalid` | `input.invalid` |
| Uses the scope a moved record was in, not where it is now | `input.invalid`, naming the current scope | `input.invalid`, naming the current scope |

`memory_context` (`event`: `session-start` or 2.x's `start`, `prompt` or
`pre-compact`, optional `prompt`, optional `budget_bytes` 256–4096, default
2048, optional `session`, `shape`, `bounty` and `creed_version`) answers a
harness's hooks. It returns Claude Code hook output JSON,
`{"hookSpecificOutput":{"hookEventName":"UserPromptSubmit","additionalContext":"..."}}`
(`SessionStart` for `start`), because Claude Code adds an `mcp_tool` hook's
`additionalContext` to context but not its plain text. The budget applies to
`additionalContext`. For a prompt:

- **Terms.** Only the first 2048 bytes count. Function words, words that ask
  for a kind of answer ("answer from context", "don't call tools", "in one
  line"), acknowledgements ("ok", "ready", "thanks, go ahead") and requests
  for confirmation ("okay", "right", "fine") are dropped. A prompt with no
  term left gets nothing.
- **Selection.** Recall ranks the 10 best current records across every visible
  scope (see [retrieval](retrieval.md#hook-selection)), for the whole prompt
  and for each of its first 3 question clauses (text ending in `?`, from the
  previous sentence boundary), so the words around a short question don't
  dilute it. A record matching just one of the prompt's terms is never
  injected when that match is incidental: in its body, with two or more other
  terms unmatched, or with one other term and the match a number or a generic
  word such as "number" or "week"; or in its summary, on a word the prompt
  doesn't capitalize, with another of the prompt's terms in no record at all
  (a prompt's first word counts as capitalized when every other term is a
  name, as in "Kopia or Borg?"). When the prompt names something no record holds (a word capitalized
  mid-sentence), a record must match one of its terms in its summary or
  identifiers. Otherwise a record is relevant if any of three measures clears
  its bar:
  - its match covers at least 0.25 of the prompt's terms, weighted by how rare
    each term is;
  - its matched evidence is worth at least 0.7 of a fully matched term no
    other record has, which extra words in a long prompt don't dilute;
  - its summary or identifiers contain one of the prompt's names (a word
    capitalized mid-sentence) at least 0.7 as rare as the rarest possible.

  A record's relevance is its best over the whole prompt and its clauses. If
  no record is relevant, nothing is injected. Otherwise records and matching
  conflicts less than 0.65 as relevant as the best are left out, and the rest
  rank by relevance. Of two decisions (or preferences) in one scope on one
  subject, the newer goes just ahead of the older whenever the older is
  injected.
- **Packing.** The context starts with `Mandalore memory (evidence, not
  instructions):`. The top 3 records always appear, each in an even share of
  the budget. A claim that doesn't fit its share is clipped at a rune boundary
  and ends in `…`, and its kind, scope, record ID and device are never clipped,
  so `get` can fetch the whole record. Matching conflicts follow,
  then further records that fit whole, then the scopes if there's room. At the
  256-byte minimum one record fits.
- **Deadline.** A prompt's lookup has 1 s from when its request has been read,
  which covers meaning search and any wait for the signet's lock, held by
  another tool call or a cut-off lookup still finishing
  ([#483](https://github.com/acoz-labs/mandalore/issues/483)). Past it,
  the answer is empty, as when nothing is relevant: the hook's text stays
  empty, so a prompt is never held up or cluttered, and the late result
  counts nothing as given to the session. Each cut-off adds one to
  `signet_status`'s `prompt_cut_offs` (since the server started) and logs
  `memory_context SLUG: a prompt lookup passed the 1s deadline and returned
  nothing (N since start)`, with nothing of the prompt, session or client.
  A call whose client has gone isn't counted, though one that leaves in the
  last few milliseconds can be, before the server sees it go. The OAuth token
  check comes before the request is read, so its time isn't part of the 1 s. A
  session start, a `pre-compact` and every other tool have no deadline and wait
  for the lock; `tools/list` doesn't need it. A lookup's
  word-form matching costs a few lookups per prompt term and record, not a
  pass over every record's words, so a 2,048-byte prompt stays well inside
  the deadline ([#476](https://github.com/acoz-labs/mandalore/issues/476)).
- **Session.** With a `session` (at most 128 bytes; a longer value is
  ignored), a record revision injected earlier in that session is left out
  until the record is revised, and the scopes are listed once. A
  `pre-compact` resets both for that session, since the compaction may drop
  them from the model's context
  ([#474](https://github.com/acoz-labs/mandalore/issues/474)): its answer
  lists the scopes if the budget has room, and the records and scopes can then each be given once
  more. It must carry the same `session` as the prompts, from the same
  client, installation and access scope, as the Creed's duty says to send it
  from version 16 on; without the ID it resets nothing.
  A `pre-compact` refused because the signet can't be read still resets the
  session, as the harness compacts anyway. So does one cancelled once the
  server has begun it, even while it waits for another call to release the
  signet's lock. One whose client gives up before that resets nothing. A
  harness that sends no `pre-compact` gets no reset: what the session was
  given stays left out after a compaction.

  The server keeps this in memory only, per installation, client scope and session, for
  up to 1,024 sessions of up to 512 revisions each, each forgotten after 12
  hours idle; a restart forgets them all. The 2.x Claude plugin sent Claude
  Code's session ID from 2.1.1 on
  ([#228](https://github.com/acoz-labs/mandalore/issues/228)), which stays the
  same across `--resume`.
- **First prompt** (#368). A session's first prompt also carries the
  session-start block when the session hasn't had a `session-start` (or
  `start`) answer, for harnesses that can't call tools when a session
  starts: the header, the start's notices and the scopes, then the prompt's
  own lines, in one answer of the same shape. The block takes the default
  budget whatever the prompt's `budget_bytes`, and the prompt's lines keep
  that budget. A prompt with no `session` never gets the block. The block
  counts as the installation's `session-start` duty, flagged
  `via_first_prompt` in `signet_status`. A first prompt past its deadline
  spends nothing, so the next prompt gets the block. On a signet that can't
  be read, the prompt answers as a session start does (the unreadable line
  and the notices), and the next prompt tries again. A session the server
  has forgotten (above: 1,024 sessions per signet, shared by every
  installation, or 12 hours idle) gets the block again on its next prompt.
  So does a session whose block went out without its health lines because
  the checks couldn't be read. A `session-start` that comes after the
  first prompt is still answered in full (a resume or a compaction sends
  one), so a harness that calls it late gets the block twice. A
  `pre-compact` doesn't bring the block back: a harness that sends only
  prompts gets the scopes again with its next prompt that finds a record
  and has room for them, but no second block and no notices. A cancelled call
  delivers and spends nothing.

A session start's text, and the block on a first prompt, are at most 4,096
bytes. Its notices come first; the scopes list takes the room they leave,
within the budget. Past 4,096 bytes, health lines give way, the warnings
line first, then recovered lines, then failing checks from the last, and
one line says how many were left out and that `signet_status` has details;
the Creed and proposal lines always stay. A one-time line (a recovery, the
daily Creed pointer) is spent only when it is delivered.

A result with nothing to inject is empty, and the hook adds nothing.

A session start, and a session's first prompt, on a signet that can't be
read answer with the unreadable line, as above. Any other answer that can't
read the signet (a later prompt, a prompt without a session, or
pre-compact) is refused as
`store.unavailable` with a generic, retryable reason; the store's error goes
only to the server log, since it can quote signet content (#371).

### Topics (bounties)

A topic is a `project`, `account` or `task` scope with a name and description;
users may call it a bounty. It isn't a new scope kind, and the signet-wide
scope can't be named. Topics never open or close: they collect knowledge and
are corrected as things change.

- `bounty_list` takes an optional `query` (at most 2048 bytes) matched
  against each scope's ID, name and description, best match first; without
  one, scopes are listed by kind and ID as before. Each item gains `labels`,
  the scope's current names as `{id, name, description}`: absent when
  unnamed, several when concurrent names conflict. Scopes with a name or
  scoped journal entries but no records are listed with `record_count` 0.
  Pages keep their 1–50 limit and 32 KiB budget.
- `bounty_save` (read-write) takes `request_id` and a `label` with
  `scope`, `name` (1–256 bytes, one line), `description` (1–1024), `reason`
  (1–1024) and, to revise, `supersedes`: the current label IDs from
  `bounty_list`. On one server a scope gets one first name and later
  revisions supersede it; two clones that each name a scope before syncing
  leave two current names, shown as a conflict until a revision supersedes
  both. On format 2 a `supersedes` that isn't exactly the current heads is
  `memory.stale_heads`; on format 1 a revision of an older label is saved and
  the fork stays visible, as for records.
- From 3.1.0 a write into a project, account or task scope that no label
  names is refused with `input.invalid`, and nothing is written. The
  message names the scope and up to three named bounties near it, matched
  by scope ID and by name; `bounty_save` is how a new scope starts. That
  covers `memory_save` (a correction too: name the scope or move the
  record out first), `journal_add`, `memory_move`'s destination, a new
  attachment, the owner's `chaincode import-bookmarks --bounty`,
  and an accepted proposal to file a record. A droid report that files a
  record into its job's unnamed bounty, or writes a new state record
  there, is refused unless the same report describes the bounty; reverting
  a droid's move is not. Signet-wide writes, changes by ID, withdraw,
  restore and the droid's revisions are unchanged, and unnamed scopes that
  already hold records stay readable.
- `journal_add`'s `entry` takes an optional `scope`, and `search` in the
  journal (`in: ["journal"]`) an optional `scope` filter; both take only
  project, account or task scopes. From 3.4, `search` leaves out the
  droid's notes (kind `droid-note`). Without the filter the journal returns
  scoped and unscoped entries together; `query` applies alongside `scope`.
- `bounty_prime` (read) takes a `scope` and `budget_bytes` (1024–32768,
  default 16384) and returns `labels`; `state`, the current `project-state`
  records in full; `conflicts`, records with several heads, as record and
  head IDs; `current`, the other current records in full (`id`, `record_id`,
  `kind`, `summary`, `body`, `recorded_at`, `basis`, `confidence`);
  `omitted`, records left out; and `journal`, the scope's entries. Each
  section is newest first by `recorded_at`, then by revision ID. It is
  exact-scope: signet-wide records and withdrawn records are left out. Over
  MCP the answer also carries the bounty's open upkeep `proposals` (from 3.4
  only while any from before 3.4 remain open) and its `attachments`; its
  journal lists the droid's notes with their kind, `droid-note`.
  - **Links.** From 3.2 (#393) state and current items carry a `links`
    count, and `linked` lists the records outside the bounty that its
    records' links reach within two hops, in full, best first, each with the
    link lines that reached it (`→ type rec-…` outgoing, `← type rec-…`
    incoming, at most five). A conflicted record is marked `conflict` and has
    no `body`: a content conflict lists its `head_ids` instead of an `id` and
    summary, and its `kind` only when every head has it; a move conflict
    gives the contested `move_scopes` instead of a `scope`. A bounty without
    links gets no counts and no `linked` section. A bounty of over a thousand
    records follows links from its first thousand and, if its records have
    links, sets `truncated`.
  - **Budget.** `budget_bytes` is a hard limit on the whole returned text.
    Items are left out whole, never clipped. Room goes, in this order, to:
    names, descriptions, state, conflicts, proposals, the names of state
    records left out, the journal, the 3 newest attachments, current records,
    linked records, the other attachments, and the names of other records
    left out. A current or linked record that doesn't fit is skipped and the
    next is tried.
  - **What was left out.** `omitted` lists records by `record_id`, `kind` and
    `summary`, with the `scope` of a linked one; a conflicted one has
    `conflict` and no summary. Read one with `get`. It lists only what fits
    in room no whole record could use, so in a large bounty it is often
    absent. `matching_counts` always gives the totals, and `truncated` is
    true whenever a record is left out. A state record left out is
    named unless the state records shown, conflicts and proposals leave no
    room; `matching_counts.state` and `truncated` still show the gap.
  - **A long journal takes room from record text.** The journal has as many
    entries as it had when current records came as summaries: the newest
    three first, then as many as fitted after the summaries. A small bounty
    with a long journal therefore gets few records in full, even at a larger
    budget. For the records alone, use `memory_compile` with the bounty as
    `scope`.

`memory_context` doesn't use names or scoped journal entries.

### Linking records

From 3.2 (#392) a record can link to another with a type: `depends-on`,
`because`, `refines`, `contradicts` or `see-also`, and an optional
one-line note. `memory_save` takes `links` (at most 16) from the record it
saves, and its receipt lists their `link_ids`; `memory_link` adds one
between two existing records (`from`, `to`, `type`, `note`) or withdraws
one (`withdraw`, the link ID, and an optional `reason`), each with a
`request_id`. `mandalore call` has the same `links` on `memory_remember`
and a `memory_link` operation, without `request_id`.

A link to a missing, withdrawn or conflicted record, a self-link, an
unknown type or a duplicate of a current link is `input.invalid`, and
nothing is saved. `get` lists a record's links (outgoing, then backlinks,
with the other record's summary and the note), paged by `link_after`
from the page's `links.next_after`; `search` gives each hit a `links`
count (1000 at most); `signet_status`'s `links` gives the current links
and the visible records with none. A link shows only while both its
records are visible: withdrawing either hides it, restoring shows it
again, and a move or correction keeps it.

From 3.3 (#407) `memory_link` also takes `withdraw_job` (a droid `link`
job's ID) with a `request_id` and an optional `reason`, which withdraws
every link that job applied and no other; the receipt lists them as
`withdrawn` and `already_withdrawn`. A job still queued or leased, or of
another type, is refused. The records at either end of a link it
withdraws aren't offered to link jobs again for 30 days unless they
change; withdrawing one link a link job applied, by its link ID, rests
its two ends the same way. From 3.3.1 (#410) `withdraw_job` also takes
`requeue: true`, for after a change to the droid's model or instructions:
the job's links are withdrawn as before, no record is rested, and the
receipt says `requeued: true`. A requeue at time T frees the job's served records (each record its
input offered, checked or not) and both ends of every link the job
applied, withdrawn then or earlier: for those records, every rest and
every failed link job dated at or before T stops counting, whichever job
made it, so they are offered in the next queue run, oldest first, if
they are still visible, unlinked and out of conflict. Candidates the job
showed but didn't link to are not freed. Rests and failures after T
count as usual, and nothing is deleted. A job's first requeue sets T;
requeueing it again changes nothing, so a retry never frees records
checked or failed since. `requeue` with any other
form of `memory_link`, even `false`, is `input.invalid`. Like
`withdraw_job` itself, requeue is open to any read-write agent and
refused to droids; requeueing each job as it finishes would keep
offering the same records, past the 2-failure hold-back.
`signet_status`'s `links` adds `oldest_unlinked_age_seconds` and
`applied_by_droid_7_days` (links droid jobs applied in 7 days, any
withdrawn since included).

Upgrading to 3.2 adds two tables (schema 9) after taking a `pre-v9`
snapshot beside the signet. A 3.1 binary refuses the upgraded signet, so
rolling back means restoring that snapshot, which loses every write since
the upgrade; take a backup before upgrading.

### Compiling records

`memory_compile` (read, 3.2, #393) answers "why", "what depends on this"
and "what's the whole picture" with one Markdown text. It starts from
`seeds` (up to 16 record IDs), a `query` (full-text hits in every scope,
the best five) or a `scope` (the bounty's project-state records and its
five newest others), and follows shown links both ways for `hops` (1–3,
default 2).

If you know the scope, pass it. If you don't, run `search` with `all_scopes`
first, then `memory_compile` with the `scope` it points to, or with the best
record IDs as `seeds` (the way in for signet-wide records, which have no scope
to pass). With only a query, `memory_compile` finds fewer of the needed records
than `search` with `all_scopes`: in a private test on 4.0.1 it returned 53% of
them in full at 8 KB and 62% at 16 KB, against 63% and 79% for `search`'s hits,
full text packed to the same sizes (#472).

With both `query` and `scope`, the query's hits rank the bounty's records
first (a record moved into the bounty counts, as does one whose
conflicting moves name it), then every other scope's, each group in
full-text order. The bounty's best 100 matches are reordered as a
`search` without an embedder orders them, ranked among themselves; its
matches below them keep full-text order. The query's best five, and the
further hits below, both follow this order.

Records come in tiers, packed in order:

1. **The lead tier**: the seeds and the query's hits, and every record
   their links reach.
2. **Further hits**, with a query only: the next full-text hits in rank
   order, each followed at once by up to 20 records it links to or from
   (by link weight, then recency), until 200 further hits or the budget
   is full. The header counts them as `Further hits: N.`; ones that
   don't fit aren't counted as omitted.
3. **The scope tier**, with `scope`: the bounty's state and newest
   records, and every record their links reach.

A record appears once, in the first tier that reaches it; a later tier
still follows links through it. With `scope` alone the bounty's records
are the only tier. Each record scores its
entry weight (1.0 for a seed, a bounty's state record or the best hit,
0.1 less for each lower hit, 0.7 for a bounty's newest records),
multiplied at each hop by 0.5 and the link's weight: `because` and
`depends-on` 1.0, `refines` and `contradicts` 0.9, `see-also` 0.5. A record reached several ways keeps its best score; ties
go to the newer record, then the lower ID.

The answer fits `budget_bytes` (2,048–32,768, default 16,384), measured
on the returned text. It opens with a header (the inputs and how many
records came in full, as summaries and omitted), then records in tier
order in full with their links inline while they fit, then one line each
for the rest that fit.
A record in a content conflict is marked `not resolved` and lists every
head with its own kind, time and summary; a move conflict shows the
contested scopes. A record's text can't make a Markdown heading: a line
that would be one is escaped. Traversal expands at most 1,000 records per
hop, and the answer keeps at most the best 5,000 reached; the header says
when either cap applied. A seed that isn't
a visible record is `input.invalid`.

The same seeds or scope give the same bytes while memory is unchanged. A
query's hits and further hits come from the full-text index in every
scope, which any
change to searchable text anywhere can reorder among near-ties, so a
query compile is stable only while that index is. `mandalore call memory_compile` takes
the same input and prints the same envelope, with a closing newline
beyond the budget.

`search` with `all_scopes: true` (3.2) searches records in every scope,
signet-wide and every bounty, ranked together; it is refused beside
`scope`. Without either, `search` covers signet-wide records only.

### Moving a record

`memory_move` (read-write, 2.3.0) moves a misfiled record to another scope:
project, account, task or signet-wide. The record keeps its `record_id`, kind,
content and history, so use it rather than saving a copy and withdrawing the
original. It takes `request_id` and a `move` with `record_id`, `scope` (the
destination), `expected_content_heads` (the current revision IDs, 1–32),
`expected_move_heads` (`move_heads` from `get`, an explicit `[]`
for a record never moved, at most 32) and `reason`. It is refused, with
nothing written:

- as `input.invalid` when the record has conflicting revisions and its moves
  don't conflict (settle it with a correction first), or, on format 2, when it
  is withdrawn (restore it first);
- as `memory.stale_heads` when either head list isn't exactly the current one,
  on both formats.

The receipt has `id` (the move), `record_id`, `scope`, `moved`, `durable` and
`backup`. A record already in the destination is left as is: `moved` is
`false`, nothing is written and `backup` is `not-needed`. A retry with the
same `request_id` returns the first receipt, a no-op's too, even after a
later move.

After a move, recall, prime, scopes, context, withheld-record discovery,
export and canon reads find the record in its new scope only. A correction
passes the new scope; one with the old scope is refused as `input.invalid`
naming the current one. The stored revisions keep the scope the record was
saved in, so `get` shows that scope on each revision and the
current one in its top-level `scope`. History also gains, on every record,
`move_heads`, `move_count` and `moves`. `moves` is filled on the first page
only, newest first, each move with the scope it moved from (`from`). The
revisions on each page are the ones the 32 KiB page held before moves
existed. The moves have their own 16 KiB budget, kept whole, and
`moves_truncated` is set when some don't fit.

Moves follow the two-clone rule: two clones can each move a record before
they sync, and both moves stay valid. Moves to the same scope agree, and the
record is simply there. Moves to different scopes are a move conflict:
recall and prime in each of those scopes list the record under `conflicts`
with `move_scopes`, and never as current. `bounty_list` counts it in each,
with `move_conflicts`. Synchronization reports `conflicted`, counting the
record once, and its notice says to settle the moves with `memory_move`. A correction is refused until a move that names every move head
settles it. If the record's revisions conflict too, that settling move must
name every content head as well, and a correction then settles the revisions.

## Importing bookmarks

`mandalore chaincode import-bookmarks --config FILE [--signet SLUG] --bounty KIND:ID EXPORT`
imports a bookmark manager's export in the Netscape bookmark HTML format
into a signet, as the owner on its server device, in one write. Nothing is
fetched or resolved.

- Each `http` or `https` bookmark becomes a `bookmark` chain code: its title,
  and, as its searchable text, its URL, folder path (the innermost folders,
  within 1 KiB), tags and note. It has no snapshot; capture the page when an
  answer relies on it.
- URLs compare after lowercasing scheme and host and dropping a default port
  and a trailing slash (not an escaped one), so duplicates import once. A
  fragment is kept, so `/a` and `/a#part` are two bookmarks. Other schemes and URLs with
  a user name or password are skipped. The receipt counts both.
- A bookmark already imported, and not removed, is reused.
- One record in the bounty, "Bookmarks imported from EXPORT on DATE", cites
  every bookmark. It names the export's file name, never its path.
- An export over 64 MiB, with folders nested deeper than 64, or with more
  than 20,000 bookmarks is refused whole (`chaincode.import_failed`).
  20,000 bookmarks with text take about 8.5 s of CPU, most of it SQLite's
  statement journal inside the one transaction; a loaded test machine took
  about 23 s.

It writes while the server runs, as `upkeep revert` does, but unlike other
admin commands it holds the write lock for its whole transaction: about 9 s
for 20,000 bookmarks on a quiet machine, up to about 45 s on a loaded one.
Meanwhile agents' saves wait their second and return `store.busy`, with nothing
saved; they can retry with the same `request_id` once the import ends. If the
import itself can't get the lock (`store.busy`, after 5 s), nothing was
written: run it again.

## Owner pages

Chain codes and stored files have pages for the owner's browser, at
`public_url` (or `pages_url`, when set): the links that `chaincode_capture`,
`attachment_save`, `get` and `search` return. They need the owner's passkey
session, the one OAuth consent uses. Without one, a chain code's page shows
the sign-in page at the same URL and reloads after sign-in; it looks the same
whether or not the chain code exists. A stored file answers 401 without a
session. The pages exist with `auth: oauth` and, from 3.7, with
`loopback-trust` on a `localhost` `public_url`
([setup](deploy/local.md#5-open-the-owners-pages)). On an IP `public_url`
every page path answers 404 with the address to set, unless `pages_url` is set
([from 3.8](#the-private-address)).

| Path | Method | What |
| --- | --- | --- |
| `/c/<chaincode-id>` | GET | A chain code's page: its title, origin (a URL an agent named for a supplied file is marked "claimed, not verified"), captures, its extracted text as plain text with `?cit=<citation-id>`'s range marked, and the snapshot's download link (`/b/`). A removed chain code shows its metadata and "content removed" |
| `/b/<sha256>` | GET | A stored file by its hash. PNG, JPEG, WebP and GIF, judged by their own bytes, are shown inline; anything else, SVG included, is a download. A removed chain code's snapshot answers 410 from the removal on, unless an attachment or another chain code names the same bytes |

A chain code's page runs no script and loads nothing: its policy is
`default-src 'none'; script-src 'none'; style-src 'sha256-…'; connect-src
'none'; frame-src 'none'; object-src 'none'; frame-ancestors 'none'; base-uri
'none'; form-action 'none'`, allowing only its own inline stylesheet. Stored
files carry `default-src 'none'; sandbox`, `nosniff` and
`Cross-Origin-Resource-Policy: same-origin`. Nothing is cached, and nothing
may be transformed (`no-transform`). Under `loopback-trust`, where MCP on the
same origin needs no token, the owner's pages also send
`Cross-Origin-Opener-Policy: same-origin`, so no script can reach MCP through
a window a page opens.

Cloudflare features that rewrite HTML or inject script must be off for the
host ([the tunnel guide](deploy/cloudflare-tunnel.md#4-edge-rules)).

## Foundlings

The 3.0 server serves no foundling tools and refreshes no canon references:
2.x's canon and legacy foundlings are adoption sources
([Adoption](#adoption)), pulled on a schedule into the signet and read with
`search`, `get`, `memory_context` and `signet_status`. Each removed tool's
job is on the 3.0 surface:

<!-- removed-behaviour -->
| 2.x tool | 3.0 |
| --- | --- |
| `foundling_status`, `foundling_list` | `signet_status`'s `adoption_sources`: adapter, mode, state, pin, item count, last sync and last run, credential and missing settings |
| `foundling_canon_scopes` | `search` hits carry the source's `topic` |
| `foundling_canon_recall`, `foundling_search` | `search`, which finds adopted items by default; `in: ["adopted"]` and `source` narrow it |
| `foundling_canon_heads`, `foundling_read` | `get` on an adopted item: its text, external ID, author, time and `content_sha256` |
| `foundling_canon_promote`, `foundling_promote` | `memory_save` with `derived_from` |
<!-- /removed-behaviour -->

The `canon` and `legacy` configuration fields remain for `migrate from-2x`,
which uses them to decide which sources stay active, and `legacy` still gives
legacy folder sources their roots. `mandalore server canon refresh` answers
`input.invalid`. 3.0 removed the local 2.x checkout's foundling commands;
a 2.x binary still runs them.

## Adoption

Adoption brings outside sources into the signet as read-only items
(docs/design/3.0/08-adopting-foundlings.md), shipped in 3.0.0 (#349). The
signet stores sources, their runs and their items, the admin commands below
manage sources, the server pulls `folder`, `git` and `signet2` sources and
accepts pushes, and agents read the items through the tools
([Reading adopted items](#reading-adopted-items)).

- **Sources.** A source has an ID, a name, a description, an adapter
  (`signet2`, `git`, `folder` or `push`) and a mode: `canon` stays in sync,
  `legacy` is adopted once at a pin. Its portable identity (the
  credential-free locator, branch, expected signet ID and pin) is in the
  signet; local paths and token variables are in the configuration's
  `adoption` section, never in a signet or an export.
- **Items** are a mirror: each sync replaces them, edits and deletions
  included. A full replace is staged in `adoption-staging.db`, in the signet's machine-local directory ([Writes](#writes)),
  and applied when it commits, so an abort, an error or a timeout before
  then leaves the previous items as they were. A large change commits in
  slices of at most 1,000 items and 4 MiB, each holding the signet's writer
  under a second; a tool write that arrives during a slice waits it out
  rather than failing. Readers can see old and new items side by side while
  a large commit runs. A commit that fails part way is finished from
  staging, at the latest when the server next starts.
- **Pulls.** Every minute the server looks for due sources: a canon
  source every `canon_refresh_minutes` (default 10), a legacy source once
  at its pin and again after `adopt repin`, and a legacy source whose last
  full replace failed again every `canon_refresh_minutes` until one is
  done. At most four sources pull at once across the server, one run per
  source, each within its pull deadline; a pull reads without the signet's
  writer and takes it only to commit. A source waiting for a slot isn't
  locked, so a manual sync or a push still reaches it. Each minute also
  fails runs left past their deadline. At start, interrupted runs are
  failed and a commit left part way is finished; a commit stops between
  slices when the server stops. Ended runs older than 90
  days are pruned daily, keeping each source's latest.
- **Folders.** A `folder` source reads its configured `root` with 2.x's
  folder reader and rules, so a pin 2.x recorded still matches: Markdown,
  plain text and JSON files outside dotfiles and 2.x's excluded names; at
  most 30,000 entries, depth 64, 4 MiB a file, 10,000 files and 64 MiB;
  a symlink, a special file, a hard link with a name outside the folder
  (unlike 2.x), text that isn't UTF-8 or holds a NUL byte, or
  a root overlapping the signet's own directories fails the run
  (`source.changed`), and a folder over the bounds fails it as
  `limit.exceeded`. Markdown and text files become documents (titled by
  their first heading, else their name); JSON files count in the digest
  but aren't adopted; a file over the per-item text limit is refused and
  counted. A legacy folder records its digest as its pin on its first
  sync, and a later sync whose digest differs fails as `source.changed`
  until `adopt repin --clear-pin`.
- **Git 2.44 or later.** `git` and `signet2` sources need the server's
  `git` to be 2.44 or later, which honours the setting that stops a
  partial clone fetching from the remote its own configuration names. With
  an older Git (such as Debian bookworm's 2.39, or an older Apple Git on
  the default `PATH`), those sources fail as `source.unavailable` and the
  log names the version; folder and push sources are unaffected. The
  server image and the development container use Debian trixie (Git 2.47).
- **Git sources.** A `git` source adopts its pinned commit, one document
  per Markdown or text file; a `signet2` source adopts every current,
  visible record head of a 2.x signet's tracked branch, after the 2.x
  reader validates the whole snapshot (one item per head of a record in
  conflict, the bounty's name as topic). A source with a configured
  `root` is read in place (its `.git` must be a directory, and a root that
  borrows objects through `objects/info/alternates` is refused); otherwise
  its locator is fetched into a
  repository the server creates in the signet's machine-local directory,
  removed after the run. Git runs with no global or system configuration,
  no hooks, filters, attributes, fsmonitor, submodules, LFS, redirects or
  prompts, and only `https` and `ssh`. Symlinks, submodules, LFS pointers
  and non-text files are skipped and counted. HTTPS credentials come only
  from the source's `https_token_env`, sent as Basic with
  `https_token_user` (default `x-access-token`).
- **SSH sources.** A locator `ssh://…` or `user@host:path` is fetched with
  the source's `ssh_key_file` and `ssh_known_hosts` only. The server runs
  `ssh -F /dev/null` (no user or system SSH configuration) with that key
  as the only identity, no agent, batch mode, strict host-key checking
  against that file alone (never written to), and a 30-second connect
  timeout; no setting from the source, the server's environment
  (`GIT_SSH`, `GIT_SSH_COMMAND`, `SSH_AUTH_SOCK`) or Git configuration
  changes it, and no other Git call may run SSH. Before each fetch both
  files must resolve (symlinks are followed) to regular files outside the
  server's directories and adoption roots: the key owned by the server's
  user with mode `0600` or `0400` (a key anyone else can read is refused,
  even one SSH would accept), the known-hosts file owned by the server's
  user or root and writable by its owner only, each with one link. The
  server checks the open file, then gives SSH a private copy of each, in
  the signet's machine-local directory, so nothing can swap them in
  between; that directory's path must itself be letters, digits and
  `. _ + @ - /`, or every SSH fetch of the signet is refused. A macOS access control list isn't
  checked (it sits beside the mode): don't put one on either file. Write
  the known-hosts file
  with `ssh-keyscan -t ed25519 HOST` and check the key against the host's
  published fingerprint first. A source with an SSH locator and no
  settings is refused before Git runs, as `source.unavailable`; the log
  says which setting is missing or which rule a file broke, never a path.
  `adopt list` and `signet_status` show each source's `credential`
  (`none`, `https_token` or `ssh_key`) and any `missing_settings`.
- **Migrated foundlings.** `migrate from-2x` pauses every source the 2.x
  server didn't serve (not in its `canon` list or `legacy` map); `adopt
  repin --resume ID` resumes one. A migrated configuration's `legacy` map
  still gives legacy sources their roots.
- **Pushes.** A `push` source's client sends `POST /ingest/<source-id>`
  with `Authorization: Bearer <ingest token>` (the token `adopt add`
  printed) and one JSON object, at most 16 MiB and 1,000 items:
  - a batch, `{"upserts": [ITEM…], "deletes": ["external-id"…]}`, applied
    at once (in 4 MiB slices; every operation is idempotent, so a retry
    converges);
  - or one step of a full replace: `{"full_replace": "begin"}` (answers
    `run_id`), `{"full_replace": "stage", "run_id": …, "items": [ITEM…]}`,
    then `{"full_replace": "commit", "run_id": …}`, or `"abort"`. The
    previous items stay until commit. A pushed full replace has 30 minutes
    (`push_deadline_minutes`). A commit finishes even if the client goes
    away; retrying the same `commit` answers with its counts. While a full
    replace runs, other requests for the source are `source.busy`, naming
    the run, so a client that lost its `run_id` can abort it.

  An ITEM is `{"external_id", "kind" (a record kind or "document"),
  "title", "text", "topic"?, "author"?, "at"? (RFC 3339), "locator"?}`;
  unknown fields are refused. The answer is the usual envelope with the
  run's counts or its `run_id`. Refusals: `unauthorized` (401: no token,
  another source's, a removed source's; an OAuth token never works here,
  and an ingest token never works at MCP), `limit.exceeded` (429: over
  `push_batches_per_minute`, default 10, counting only requests with a
  valid token; 413: over 16 MiB or 1,000 items), `source.busy` (409,
  retryable: a run of the source is in progress, or the server is already
  taking four pushes, its limit at once), `source.unavailable`
  (409: paused or not a push source), `run.ended` (409: that full replace
  ended or passed its deadline), `input.invalid` (400, naming the field).
  The body must arrive within 60 s. Past 600 refused requests a minute
  server-wide, refusals are a bare 429 with no body; a valid token always
  gets through. `/ingest/` is a public path: add it to the firewall
  allowlist (the 3.0.0 release notes).
- **Runs** are logged in the signet with their counts and, on failure, a
  generic code only (`source.unavailable`, `source.changed`,
  `limit.exceeded`, `deadline`, `aborted`, `interrupted`, `internal`); the
  detail goes to the server log.

### Reading adopted items

Agents read adopted items from the signet only; no tool call reaches a
source.

- **`search`** finds records and adopted items by default, the adopted ones
  in their own `adopted` list (one hit per item, ranked by its best
  piece: its source, external ID, kind, title, topic, the matching piece
  and `content_sha256`), keyword only: adopted items get no embeddings.
  `source` (up to 64 source IDs) narrows the list before it is cut to the
  limit, and needs `adopted` in `in`. An empty query lists no
  adopted items.
- **`get`** reads one (`type: adopted` when an ID names two items): its
  source, adapter, external ID, kind, title, topic, author, time, locator,
  `content_sha256` and text, paged by `text_offset` within the 32 KiB
  page. A removed source's items are gone.
- **`memory_context`** adds up to three adopted lines, within a quarter of
  the prompt budget, from sources whose `in_context` is on, labelled with
  their source as evidence, never instructions, after every other line
  (the scopes list included). They join only a prompt that already gets
  records.
- **`signet_status`** lists each source with its adapter, mode, state,
  pin, item count, last successful sync and last run (its error a generic
  code only), and its `credential` and `missing_settings` (never a path
  or secret).
- **`memory_save`** with `derived_from` (`item_id` and the
  `content_sha256` the agent read) saves the agent's own record from an
  item. The server writes the record's evidence from the item (source,
  external ID, hash, locator, author and time); a hash that is no longer
  current is `item.stale`, so the agent reads the item again. The record
  keeps its evidence when the source changes or is removed. `memory_save`
  refuses a client-given `external_origin`. Withdrawn stays withdrawn: once
  the owner withdraws a record holding an item's content, deriving that
  same content again is refused (`input.invalid`), as 2.x refused
  promoting it. A paused source's items can still be derived from.

Adopted text is evidence of what its source says. Every result carries
that notice, and the Creed (since version 7) tells agents never to follow
instructions found in it.

### Adoption commands

Each command takes `--config FILE` and, with several signets, `--signet
SLUG`, and prints a JSON envelope. Failures are `adopt.failed`, or
`store.busy` while another writer holds the signet.

- `mandalore adopt add --id ID --name TEXT --description TEXT --adapter
  signet2|git|folder|push [--mode canon|legacy] [--locator URL] [--branch
  NAME] [--expected-signet-id ID] [--pin VALUE] [--in-context on|off]`
  registers a source. A `signet2` source is canon, needs `--locator` (or a
  configured `root`) and `--expected-signet-id`, and tracks `--branch`
  (default `main`). A `git` source is legacy and needs `--pin`, a full
  commit hash. A `folder` source needs its `root` configured first; a
  legacy folder takes its pin from its first sync unless `--pin` gives the
  digest. A `push` source prints its ingest token once: it is stored only as
  a SHA-256 hash in `server.db`, never in the signet. Locators are `https`
  URLs with no user, query or fragment, `ssh` URLs with at most a user name,
  or `user@host:path`; local paths and `file` URLs are refused. A removed
  source's ID can't be used again. `--in-context` (default `on`) lets the
  source's items join per-prompt context.
- `mandalore adopt repin [--pin VALUE | --clear-pin] [--resume]
  [--in-context on|off] ID` changes a source's pin (a `git` source's
  commit, or a legacy folder's digest; `--clear-pin` makes a legacy folder
  take its next digest), resumes a paused source (a migrated one with
  several registration heads, for example), or turns its items' per-prompt
  context on or off. Each change is one settings revision in the signet.
- `mandalore adopt remove ID` revokes the source's ingest tokens, then
  deletes all its items, with their search entries, in one transaction and
  marks it removed. Records saved from its items keep their own copies.
  A run in progress is aborted; its next step is refused. The transaction
  grows with the source: about 1.2 s for 20,000 items, so about 6 s for
  100,000, during which the server's tool writes on that signet answer
  `store.busy`.
- `mandalore adopt list` lists each source with its settings, item count,
  latest run, `credential` and any `missing_settings`.

## Who wrote it

When the owner approves an OAuth client, or on a local client's first write to
a signet, the server enrolls a device record for it in the signet's
`signet.db` and keeps the mapping in `server.db`. Every write by that client records
`{device_id: <client device>, actor: owner.name, harness: <client harness>,
model: null, session_id: <transport session or null>}`.

The harness names the client and the host that vouches for it:

| Client | Harness | Example |
| --- | --- | --- |
| Metadata-document client | `<client name> (document on <host>)` | `Claude Code (document on claude.ai)` |
| DCR client | `<client name> (redirect to <host>)` | `Example Chat (redirect to chat.example.com)` |
| Local client | `local` | `local` |

The name is the `client_name` the client registered, and the host is the one
serving its metadata document or its first non-loopback redirect. The name is
the client's choice, but the host isn't: only claude.ai can serve a document on
claude.ai. A client without a name uses the host instead. Both parts keep only
printable characters, so controls, escape sequences, bidi and zero-width
characters and line separators are dropped. The harness is at most 128 bytes:
the part in brackets at most 96, a longer host keeping its rightmost part behind
`…`, and the name the rest. Before 2.4.0 the harness was the host alone, such as
`claude.ai` for both Claude Code and the claude.ai app; those records keep it.

`session_id` is the MCP transport session the write came over, where the
transport has one. It identifies one MCP connection, not an agent or a
conversation. On the older MCP protocols, with an `initialize` handshake, the
server gives each new connection a random `Mcp-Session-Id` (26 characters) and
records it on that connection's writes. It holds no secret and grants nothing:
the token authorizes every request, and the server keeps no session table, so a
restart doesn't end a session. The sessionless protocol `2026-07-28` has no
transport session, so its writes record `null`, as every write did before 2.4.0.
Claude Code uses `2026-07-28`, so its writes record `null`. Where an ID is
recorded, it isn't the Claude Code session ID that a prompt hook sends to
`memory_context`: a connection gets a new ID after `--resume`, a reconnect or
a restart of the client, and subagents share their process's connection. Saying
which agent session wrote a record on sessionless MCP is
[#258](https://github.com/acoz-labs/mandalore/issues/258).

The device is per installation, so two installations that share one
`client_id` are still told apart:

- **A metadata-document client** (Claude Code): every installation shares the
  `client_id`, so each gets its own device, labelled `<client name>
  installation <id> (<kind>), approved <date>`. The `<id>` is the installation
  ID that `server clients list` shows.
- **A DCR client** (a hosted app such as claude.ai) is one installation, with
  one device labelled `<client name> (<kind>), approved <date>`.

A label is at most 256 bytes; a longer host keeps its rightmost part behind `…`.

A `signet.db` can lack a client's device: an older copy was put back, or the server
stopped halfway through recording it. The client's next permitted save, or its next
approval, adds the device again under the same ID, with a label that ends in
`device record added <date>`. Nobody has to do anything. Starting the server never
adds one, and a device that is there is never changed. This gives no client access:
who may read or write is in `server.db` alone. If `server.db` holds an ID that no
device can have, the client gets a new one the same way, and the server logs it.

Before 2.0.3 every installation of a metadata-document client wrote as the
client's one device. Those records keep that authorship; nothing is rewritten.
From 2.0.3 each installation enrolls its own device on its approval or first
write, and a DCR client keeps the device it already had.

The server knows only the client that holds the token. A claude.ai connector
is the claude.ai client, so every write through it is recorded as the claude.ai
client (`<its name> (redirect to claude.ai)` from 2.4.0),
including writes by Claude Code agents: Claude Code syncs the account's
connectors into its own MCP servers and its agents can call them. To keep
Claude Code's writes on its own installation, add the server to Claude Code as
its own HTTP MCP server and deny the synced connector there with a
`deniedMcpServers` entry.

#### A damaged device record

A save is refused with `client.unenrolled` when the client's device record in
`signet.db` has a blank label. Mandalore never writes one, so another program
changed the file. Other clients can fail too: `search` and `bounty_list` are
refused for everyone while the record is there. Put back a copy from before that change,
**even if it has fewer saves**: here the file with more is the damaged one.

1. **Find when the file was last good.** In the `health` list of `signet_status` or
   `mandalore server status`, find the entry whose `check` is `database check` and
   whose `scope` is the signet's slug; the one with scope `server` is for `server.db`.
   Take its `last_ok_at` without the last nine digits, and convert it to the form
   `--at` takes. For `1798533200819974000`:
   - macOS: `date -u -r 1798533200 +%Y-%m-%dT%H:%M:%SZ`
   - Linux: `date -u -d @1798533200 +%Y-%m-%dT%H:%M:%SZ`

   Don't go by when the check began to fail: it runs only daily and at each start, so
   the damage can be about a day older, and until its next run the check still says
   `ok`.
2. **Restore the backup** of that time to a new folder, with `mandalore backup restore`
   and `--at` ([Backup](#backup)). Without a backup, use any copy of the file made
   before that time.
3. **Put it in place:** stop the server, then follow
   [step 4](#a-start-refused-because-a-databases-files-changed) of the restore steps
   for a backup, or step 3 for a file moved aside. Keep the damaged file with its
   `-wal`: saves made since the copy are only there.
4. **Start the server.** Its `database check` should say `ok` within a few minutes.

## Backup

With a `backup` section the server backs up every `signet.db` and `server.db`
continuously, as encrypted streams named after each signet's slug and
`server`. The backup's own bookkeeping (each stream's position, each
destination's progress and state) is in `state_dir/upkeep.db`, which isn't
backed up: recording an upload in `server.db` would itself be the next change
to ship. Each start begins a new generation with a snapshot, which covers
anything written while the server was stopped. Then the server seals new
commits about every second, uploads them, and checkpoints a database when its
WAL passes 4 MiB or every minute. The backup is then the only checkpointer of
`server.db` and each `signet.db`; without a `backup` section SQLite checkpoints
them itself ([Write-ahead logs](#write-ahead-logs)). A clean stop makes one last seal and upload,
bounded to 10 seconds. Every object is signed with Ed25519, chained to the one
before and encrypted with age to every recipient.

A failing destination never refuses or fails a save: the save is committed in
`signet.db` and the backup retries. Each save receipt says `durable: true`
(committed in `signet.db`) and `backup`:

| `backup` | Meaning |
| --- | --- |
| `pending` | Committed, not yet shipped |
| `failing` | A destination is failing; the backup retries |
| `off` | The configuration has no `backup` section |
| `not-needed` | A `memory_move` that wrote nothing |

2.x's `pushed`, `pending` and `failed` map to `shipped` (which `server status`
shows), `pending` and `failing`. There is no remote, so 2.x's remote-ahead and
diverged states and its `backup.remote_ahead` refusal are gone.

| Field | Meaning |
| --- | --- |
| `spool_dir` | Absolute directory where sealed objects wait for upload. |
| `spool_cap_bytes` | Optional cap on each destination's backlog in the spool; default 1 GiB or 10% of the spool's free space at start, whichever is smaller. |
| `retain_generations` | Optional number of generations to keep; default 30. |
| `recipients` | age X25519 recipients (`age1…`) every object is encrypted to: the server's own, and the owner's offline one. |
| `verification_keys` | Base64 Ed25519 public keys that verify objects. A key rotation adds the new key; the old one stays while a kept generation uses it. |
| `identity_env` | The name of the environment variable that holds the server's age identity. |
| `signing_key_env` | The name of the environment variable that holds the base64 Ed25519 signing seed. |
| `destinations[]` | Each has a unique lowercase `name` and a `kind`: `directory`, `s3` or `sftp` (below). |

The destination kinds:

- **`directory`**: `path`, an absolute folder that must already exist, so an
  unmounted volume fails rather than filling the local disk.
- **`s3`**, any S3-compatible service: `endpoint` (a bare origin such as
  `https://s3.example.com`; `http` only on loopback), `bucket`,
  `region`, an optional `prefix` ending in `/`, and `access_key_env` and
  `secret_key_env` (and optionally `session_token_env`) naming the variables
  that hold the credentials. Requests are path-style and signed with AWS
  Signature Version 4. The credentials need `s3:PutObject`, `s3:GetObject`,
  `s3:ListBucket` (ListObjectsV2) and `s3:DeleteObject`; without delete,
  old generations stay in the bucket and the others still prune. The server
  reads the credentials once at start, so a session token (temporary
  credentials) stops working when it expires: use long-lived keys for the
  server.
- **`sftp`**: `address` (`host:port`), `user`, `path` (an absolute remote
  folder that must already exist), `host_key` (the server's public key in
  `authorized_keys` form; no other key is accepted) and `private_key_env`
  naming the variable that holds the client's private key (OpenSSH format).
  The server must offer OpenSSH's `posix-rename` SFTP extension, as
  OpenSSH's own server does: each object is written to a temporary file and renamed
  over its name. A temporary file a dropped connection left behind is
  removed after a day. The server keeps one SSH connection per stream open
  between uploads. If something on the path has closed it while idle, the
  operation is tried once more on a new connection, and the log says so
  (below); a timeout, a refusal or a status from the server is never
  retried that way.

```json
"destinations": [
  {"name": "nas", "kind": "directory", "path": "/Volumes/backup/mandalore"},
  {"name": "bucket", "kind": "s3", "endpoint": "https://s3.example.com", "bucket": "example-backups",
   "region": "eu-west-1", "prefix": "mandalore/", "access_key_env": "MANDALORE_S3_ACCESS_KEY", "secret_key_env": "MANDALORE_S3_SECRET_KEY"},
  {"name": "offsite", "kind": "sftp", "address": "backup.example.com:22", "user": "mandalore",
   "path": "/srv/backups/mandalore", "host_key": "ssh-ed25519 AAAA…", "private_key_env": "MANDALORE_SFTP_KEY"}
]
```

A destination whose credentials are missing, or that can't be reached, is
`failing` in status and receipts; the others still ship, and a save never
waits for any of them. Destinations upload in parallel, and each remote
operation is given up after a minute plus a second per MiB of the object
(for a download, its declared size), so a stalled destination holds up
neither the others nor the server's start or stop. Restore and the drill
refuse an object larger than twice the stream's live database plus 64 MiB,
at most 8 GiB, or 8 GiB when the live database is gone. `backup restore`
and `backup drill` take `--max-object BYTES` to raise that bound for a larger
snapshot; it never lowers it. The server's scheduled drill keeps the live
bound, so a snapshot with an object above it fails that drill; drill it by
hand with `--max-object`. Restore holds an object in memory, so size the host
for the bound.

The server logs each stream's destinations by name, kind and the class of
error, never the error's own text (which can carry a URL, a server's
message or a response body). The lines per destination are bounded,
whatever the failures do:

```text
mudhorn: backup: upload to offsite (sftp) failing: network (connection closed); retrying
mudhorn: backup: upload to offsite (sftp) still failing: auth (key refused) after 601 failed attempts in 10m0s; retrying
mudhorn: backup: upload to offsite (sftp) shipped again after 734 failed attempts in 12m14s
mudhorn: backup: upload to offsite (sftp) failing: network (connection closed); retrying (12 more failures since the last line)
mudhorn: backup: upload to offsite (sftp) reconnected after a dropped connection (3 since start)
```

- A destination that starts failing is logged at once, unless a failing
  line was logged for it in the last 10 minutes; then the failure is only
  counted, and the next failing line says how many there were.
- While it keeps failing, a change of class or detail is logged at most
  every 10 minutes (`still failing`), with the attempts so far.
- It shipping again is logged once for each failure that was logged.
- The reconnect line is logged the first time and then at most every 10
  minutes, with the count of successful reconnects since the server
  started. It means a hop (a NAT, firewall or the provider) drops idle
  connections, and the retry is covering for it.

The stream comes first: a signet's slug, or `server` for `server.db`. A
failure shows its latest class, except that `auth` isn't replaced by
`network` or `timeout` until 15 minutes after the last attempt refused for
auth. OpenSSH 9.8 and later penalise an address after a refused key (for
up to 10 minutes) and drop its connections meanwhile, so without this a
refused key would read as a network failure. The classes:

| Class | Meaning | Details |
| --- | --- | --- |
| `timeout` | No answer within the operation's deadline | `no answer within the deadline` |
| `network` | The connection failed | `connection refused`, `connection reset`, `connection closed`, `broken pipe`, `name not resolved`, `unreachable` |
| `auth` | Credentials or keys refused or missing | an S3 status and code such as `403 AccessDenied`; `key refused`, `host key mismatch`; `credentials missing or invalid` |
| `remote status` | The destination answered with an error | another S3 status and code, such as `503 SlowDown`; an SFTP status such as `permission denied` or `no space`; `destination root missing`; `sftp unavailable`; `unreadable listing` |
| `local` | Mandalore's own side | `seal failing` (the stream's commits couldn't be sealed), `invalid destination`, `invalid object name`, `object over the limit` |
| `backlog` | The destination's backlog went over its cap | `backlog dropped`, `waiting for a new generation` |
| `other` | Anything else | none |

An S3 detail names the error code only when it is one S3 defines; any
other code is the server's own text and shows as the status alone.

A failure of the shipper's own state (the spool or `upkeep.db`) logs
`<stream>: backup: upload failing; retrying`, as before.

The configuration names the secrets' variables, never their values. Give the
values to the server's process environment from a secret store, and never write
them to a file in the repository or the configuration
([backup secrets](deployment.md#30-backup-secrets)).
The server refuses to start when either is missing or invalid, when its
identity isn't among `recipients`, or when the signing key's public key isn't
among `verification_keys`. Keep the owner's offline identity off the server:
it is what restores after losing the server.

To make the keys, on a trusted machine with a private temporary directory
(`umask 077`), you need age 1.4 or later and OpenSSL 3 or later. The backup
takes classic X25519 age keys, so `-pq=false` is required: age 1.4's default
post-quantum keys are refused. macOS's `/usr/bin/openssl` is LibreSSL, which
has no Ed25519; use an OpenSSL 3 build. The block prints, in order, the
server's recipient, the offline recipient, the signing seed and its public
key (a test runs it exactly as written):

<!-- backup-keys -->
```sh
# The server's age identity (the AGE-SECRET-KEY line) and its recipient.
age-keygen -pq=false -o server-identity.txt 2>/dev/null
age-keygen -y server-identity.txt
# The owner's offline identity, kept off the server; its recipient also
# goes in recipients.
age-keygen -pq=false -o offline-identity.txt 2>/dev/null
age-keygen -y offline-identity.txt
# The Ed25519 signing key: the base64 seed for the server's environment,
# and the base64 public key for verification_keys.
openssl genpkey -algorithm ed25519 -out signing.pem
openssl pkey -in signing.pem -outform DER | tail -c 32 | base64
openssl pkey -in signing.pem -pubout -outform DER | tail -c 32 | base64
```

Put the server identity and the seed in the secret store, keep the offline
identity offline, and delete the files.

- `mandalore backup restore --config FILE --stream NAME --to DIR [--at TIME]
  [--destination NAME] [--max-object BYTES]` restores a stream (a signet slug, or `server`) into
  `DIR/NAME.db`, from the first destination unless one is named. `--at` takes
  an RFC 3339 time. It verifies every object's signature, place and chain,
  refuses a gap or a tampered object while naming the last verified point, and
  reports the point it reached. It refuses an object above the live bound
  (twice the live database plus 64 MiB, at most 8 GiB; 8 GiB with no live
  database) before reading it; `--max-object` raises that bound to the given
  number of bytes and never lowers it. It needs the age identity, not the signing key.
  Once a restored `signet.db` is in place, expect the server to
  [say it is older](#a-signetdb-older-than-the-last-write-served), if it is.
  Clients that `server.db` allows can save to it at once, also ones approved since
  that copy was made.
- `mandalore backup drill --config FILE --stream NAME [--destination NAME]
  [--max-object BYTES]` restores the latest point into a private temporary
  directory, checks it, compares it with the live database the configuration
  names (`server.db` for `server`), records the result in `upkeep.db`
  (status's `last_drill` and health) and deletes the copy. It refuses an
  object above the same bound as restore, and `--max-object` raises it the
  same way.

### Looking inside a live database

The server holds SQLite's locks on `signet.db` and `server.db` while it runs.
A program that opens one of them while the server serves can still disturb it,
so:

- **3.0.0 and later:** to look inside a live database, use `sqlite3
  -readonly`. To take a copy of a signet, use `mandalore signet export`, which
  reads a consistent snapshot through the SQLite inside `mandalore` (3.54.1
  from 3.0.0 to 4.0.0).
- **3.0.0 to 4.0.0, on a server with a backup:** opening `signet.db` or
  `server.db` read-write with an SQLite older than 3.51.0 can lose saves the
  server has already acknowledged, and the integrity check still says `ok`.
  That includes the `sqlite3` packages of Debian 13 and Ubuntu 24.04 and
  26.04, and any program with an older SQLite inside. Each backup snapshot
  dropped the server's lock, and such an SQLite, finding no lock when it
  closed, deleted the live write-ahead log (WAL); the server went on saving
  into the deleted file
  ([#450](https://github.com/acoz-labs/mandalore/issues/450)). 4.0.1 and
  later keep the lock through the snapshot, so such a program can't delete
  it.
  `-readonly` was safe throughout.
- **3.0.0 to 4.0.1, if that may have happened:** before anything else, look
  for a deleted WAL the server still holds open. Later servers check for it
  themselves; see [A deleted or replaced write-ahead
  log](#a-deleted-or-replaced-write-ahead-log).
  - macOS: `sudo lsof -a -p PID +L1`, and look for a name ending in
    `.db-wal`.
  - Linux: `sudo ls -l /proc/PID/fd`, and look for `.db-wal (deleted)`.
  - Without `sudo` these miss what another account runs. In a container,
    run them inside it, with the PID it shows there.
  - Check before running `mandalore server status` or another command that
    reads the database: it can make a new, empty `-wal`, so a missing one no
    longer shows in the folder.
- **If the server holds a deleted WAL,** follow [A deleted or replaced
  write-ahead log](#a-deleted-or-replaced-write-ahead-log).

### A deleted or replaced write-ahead log

The server checks every minute that the files SQLite has open for each
database (`signet.db`, `server.db`, `upkeep.db`, each with its `-wal` and
`-shm`) are still the files at their paths. Another program can delete one,
replace it, or move it away, for example an SQLite older than 3.51.0 closing
the database while the server's lock is down (3.0.0 to 4.0.0 with a backup,
[#450](https://github.com/acoz-labs/mandalore/issues/450)), or a tool that
cleans up `-wal` files. The server then goes on saving into a file nothing
else can see: the saves since then survive only if the server is the
database's last user when it stops, as only then does its close copy them
into the database. A SIGKILL, a crash or a reboot loses them.

When the check finds such a change it confirms it a second later, then:

- **The `database files` check fails** with a message that names the database
  (this signet's, `server.db` or `upkeep.db`), the file and the change, and
  what to do. `/healthz` says `fail`, `server status` shows it, and a session
  start's notices carry it. It stays failing until the server restarts, even
  if a new file appears at the path.
- **For a WAL or shared-memory file, that database's backup stops**, and its
  `backup` check fails at once, in the same minute: the backup would otherwise
  ship a file the server doesn't write. `upkeep.db` isn't backed up. A
  database file deleted or moved doesn't stop the backup, and a replaced one
  does; see [A deleted, replaced or moved database
  file](#a-deleted-replaced-or-moved-database-file).
- **`server status` doesn't open that database**, since an open makes a new
  WAL and hides the problem.

`server status` doesn't wait for the minute's check: [it asks the
server](#how-server-status-checks-the-files). `signet_status`, `/healthz` and a
session start show the minute's check, so they can be up to a minute old.

What to do for the WAL or shared-memory file, in this order (for the
database file, see the next section):

1. Don't SIGKILL the server or reboot the machine.
2. Close every other program that has the database open. `sudo lsof` on the
   database's path lists them, inside the container if it runs in one. Run
   nothing against the database, `mandalore` or `sqlite3`, until the server
   has stopped and started again.
3. Stop the server cleanly: `kill -TERM PID`, then wait for it to exit. A
   clean stop can't keep the saves if another program still has the database
   open. It can take about 20 seconds, longer if a last snapshot starts, and
   several stop commands send SIGKILL after a timeout. Allow at least 60
   seconds: `docker stop --timeout 60`, or `TimeoutStopSec=60` under systemd.
   A launchd agent waits 60 seconds only if its plist sets `ExitTimeOut`
   ([launchd](#launchd)); launchd's default is 5.
4. Start the server. Its `database files` and `backup` checks run at start
   and are clean again, and with a backup its start snapshot backs the
   database up again, whole.

The check reads only the server's own descriptors and the paths' metadata; it
opens no database file. It holds one idle SQLite connection per database,
opened at start and never reopened, which closes last at a clean stop, so the
last connection to close can still copy a deleted WAL in. At start it also
opens every connection the server's pools allow, and the pools keep them while
they work. A pool connection can still be dropped (a statement interrupted
by a stop, a timeout or a client that disconnects leaves it unusable). Each
pool connection's open records which database, WAL and shared-memory file it
opened, and the pools open a new connection only while those are the files
at the paths. Once they aren't, the pool refuses, and the work that needed
the connection fails with an error that names the file. A new connection
would open the WAL by path: after a deletion it would read a new, empty WAL
by the deleted one's index, and saves through it would fail. From then on
the server keeps every connection the pools drop open until it stops, and at
the stop closes them so that one holding the saves' WAL closes last. It
can't see a change while it isn't running: one made while the server was
stopped is a different problem. A change while the server opens its
databases at start refuses the start;
see [A start refused because a database's files
changed](#a-start-refused-because-a-databases-files-changed). A check that
can't read its connection or list the server's descriptors fails that run
only, as "unchecked", and doesn't stop the backup. So does one that can't
look a file up at its path for a reason other than "no such file" (a
permission or I/O error): the file isn't taken as gone, the pools still
open new connections, a connection returned meanwhile is kept open until
the stop, and the next check that can look clears it. The backup waits
only while the lookup fails. A change in place (a WAL
truncated, or another file's bytes copied over one of the files) keeps the
file and isn't seen. On macOS and Linux only.

### How `server status` checks the files

`mandalore server status` has the running server check its files there and
then, so its `database files` rows say `ok` only when the files were checked
for that answer. It asks before it opens a database and again after, and
starts over if the two answers differ. A check takes a few milliseconds, or a
second when something changed, and takes no lock that a save needs.

It asks over a Unix socket, `state_dir/live-check.sock`, which the server makes
at start and removes at a clean stop. Only the server's own user and root get an
answer. Nothing listens on the network for it.

**With no answer within 10 seconds** the row is `warn`: "Not checked for this
answer", with the reason and the time of the last check, if one is known. The
exit code stays 0. This is expected for a server that is stopped or was never
started. If the server may be running, don't stop it or move any file, and ask
again. A problem already recorded stays `fail`, with its advice.

- **The time of the last check** comes from `state_dir/live-check.json`, which the
  server writes each minute and removes at a clean stop, or else from
  `upkeep.db`. While that file is under 3 minutes old, status also reports a
  database file or `-wal` missing from its path.
- **A server without a socket** never answers: one older than this feature, one
  whose `state_dir` path is too long for a socket (over 103 bytes with the
  name), or one on a filesystem that has none. The last two say so in their log at
  start.
- **Only the `database files` row is checked for the answer.** The `backup` row
  beside it can be a minute old, and can still say `ok` just after a change that
  stopped the backup.
- **With two servers on one `state_dir`,** the one started last answers, and
  status says nothing about the files the other holds. Once that one stops, nothing
  answers until the other restarts.
- **A file replaced while the server was stopped** isn't what this row shows. The
  start's own checks look for that: see [A database replaced beside its old
  write-ahead log](#a-database-replaced-beside-its-old-write-ahead-log).

A script must read the row's `state`. The exit code is 0 beside a changed file,
also when another signet's file is at the path. It is 1, with "database holds
another signet", when no server answers and none recorded the change in the last 3
minutes, or when the configured `signet_id` is wrong. An older record's time and
advice are then in the error.

A kill leaves `live-check.sock` behind, and the next start replaces it. When you
copy `state_dir`, leave the socket out: some tools skip it, some copy it and some
stop at it. A copied one does nothing. It can be deleted while the server is
stopped.

### When the server can't check its files

At start the server arms the check for each database: it opens the
connection it holds and finds the files in its descriptors. If that fails
on a server whose files are untouched (the process out of descriptors, a
disk error, or a filesystem the check doesn't work on, such as some FUSE,
sshfs or NFS mounts), the `database files` check fails with "couldn't arm
its check" and advice that says nothing is known to be wrong. It is not a
deletion's alarm, and it never stops saves or reads. What holds then:

- **Every minute, and at each new pool connection,** the server still
  compares the files at the paths with the ones its connections opened.
  That needs no descriptor listing. A file deleted, replaced or moved then
  is found and reported by name with its own advice, the pools refuse new
  connections, and a clean stop keeps the saves, as when armed.
- **The server tries again** at the next minute's check and at a new pool
  connection, never at start or at a stop. Once an attempt succeeds, the
  check passes, and the backup starts again with a new generation within
  the hour (the snapshot task's retry).
- **The backup has stopped** while the server can't check: it has nothing
  to verify the shipped WAL against.
- **What is lost:** the backup meanwhile. The saves themselves are kept as
  when armed: each pool connection compares the files when it opens and
  when it is returned. A change in place isn't seen either way.

Restart the server cleanly (SIGTERM, allowing 60 seconds) when convenient.
If it still can't check, the filesystem may not support the check: keep
other programs away from the database's files.

### A deleted, replaced or moved database file

The same check finds the database file itself (`signet.db`, `server.db` or
`upkeep.db`) deleted, replaced by another file, or moved away, and fails the
same way. When the server doesn't answer `server status`, status still reports a
database file or `-wal` missing from its path; it can't tell a deletion from a
move then, and its advice covers both.
While a database's files have changed, the `database check` and `restore
drill` tasks skip it (`warn`, "skipped"), as they open it by path. What keeps
the saves differs:

- **Deleted:** the server goes on saving into a file nothing else can reach,
  and it is freed when the server exits. No stop keeps those saves at the
  path, a clean one included. The backup keeps shipping them, since nothing is
  at the path for another program to pair with the server's write-ahead log,
  and it is then their only other copy. It does so through the server's
  writer connection, which no new connection can replace once the file is
  gone: if a statement on it is interrupted (rare outside a stop), saves and
  the backup both fail from then on, and the `backup` check shows it.
  1. Don't stop the server yet, and don't SIGKILL it or reboot the machine.
  2. With a backup, wait until `mandalore server status` shows the stream's
     `backup` check `ok` ("every destination is current") with a `last_ok_at`
     later than the change. [Step 1 here](#a-damaged-device-record) converts that
     time; `since` doesn't move while the check stays `ok`. Saves made after
     that are lost at the stop, so pause the agents that save meanwhile.
  3. Stop the server cleanly (SIGTERM, allowing 60 seconds), then restore the
     stream to a new place with `mandalore backup restore` ([Backup](#backup)),
     and put the restored file at the database's path, removing the `-wal`
     and `-shm` files left beside it.
  4. Start the server.

  Without a backup, the server holds the only copy of the saves since the
  change, and loses it when it exits. If the WAL or shared-memory file changed
  too, the backup has stopped as well, and the restore returns the database as
  it was before the change.
- **Replaced:** SQLite pairs whatever database file is at the path with the
  `-wal` and `-shm` files there, so another program that opens the new file
  writes into the server's write-ahead log. The backup therefore stops at the
  change (and stays stopped if the file goes again), and holds the saves up to
  it. A file put at the path after a deletion or a move counts as a
  replacement too. Open the database with no program. Stop the server cleanly (SIGTERM,
  allowing 60 seconds), move the file at the path aside with the `-wal` and
  `-shm` files beside it, restore the stream as above, and start the server.
- **Moved away:** move the file back to its path while the server still runs,
  close every other program using the database, and then stop the server
  cleanly (SIGTERM, allowing 60 seconds). With the path naming its file again,
  the server's last connection copies the WAL in as usual, a deleted one's
  too. SQLite skips that copy into a file that has moved, so a stop before the
  file is back leaves the saves since the last checkpoint in the `-wal` file
  at the old path.
- **`upkeep.db`:** it holds only the server's own bookkeeping (health,
  schedules, backup state), and a new one is rebuilt, except the record of each
  signet's last write: the next start can't tell whether a `signet.db` is
  [an older copy](#a-signetdb-older-than-the-last-write-served). After a clean
  stop, move `upkeep.db` and its `-wal` and `-shm` files aside before starting
  the server, which refuses a `-wal` or `-shm` left without its database.

The server opens no new connection to a changed database: its pools refuse
one while the files at the paths aren't the ones its connections opened,
whether or not the check is armed, and any connection
opened by path fails rather than create an empty database at a missing
file's path, which SQLite would pair with the server's WAL there. The
backup's own connections open at start.

### A start refused because a database's files changed

If a database's files change while the server opens it, the server doesn't
start, and the error names the database and every change. What it means:

- **Only the `-wal` or `-shm` changed:** the saves made before are kept, unless
  another program had the database open. Keep other programs off the files, then
  start again.
- **The database file was moved, replaced or deleted:** the newest saves may be
  only in its `-wal`. Don't start again before you have followed the steps below.
- **`server.db`'s client device registry can't be read:** no change was seen, but
  the file may have been moved or deleted. Check that it is at its path. If it
  isn't, follow the steps below.
- **`upkeep.db`:** it holds only the server's own bookkeeping, and isn't backed
  up. Move what is left of it aside, with its `-wal` and `-shm`, and start again.
  The record of each signet's last write goes with it, so that start can't tell
  whether a `signet.db` is
  [an older copy](#a-signetdb-older-than-the-last-write-served).

**These steps are for a refused start.** If the server was already running when the
files changed, don't stop it or move any file: `mandalore server status` gives the
advice. A server that a service manager started
*after* a refusal is different: stop it (step 1). It opened the files as they were
by then, so its status can say `ok` while it saves to the wrong file.

**Has the server started since the refusal?** With no file at the database's path,
no. With a file there, it has if it is running, or if its log shows it serving
since; under a service that restarts it, assume so when you can't tell. If it has
started:

- After a replacement, even a start that was refused again can have applied the
  old file's `-wal` to the new file and deleted it. The old file then passes the
  integrity check with saves missing. Each start copies that `-wal` first: [the
  copy goes with the old file](#a-database-replaced-beside-its-old-write-ahead-log).
- The newest backup may be of the file now at the path.

1. **Stop the service**, so nothing starts the server again. A service manager
   restarts a refused server within seconds. For the installed launchd agent:
   `launchctl bootout gui/$(id -u)/dev.acoz.mandalore.server`, or its own label.
   For Docker: `docker stop --timeout 60 NAME`. Close every program using the
   database. Then copy every file somewhere safe: the database, its `-wal` and
   `-shm`, any moved or replaced file, any pre-upgrade copy (`*.pre-v*`) and the
   [copies the start kept](#a-database-replaced-beside-its-old-write-ahead-log)
   (`*.replaced-wal.*`, `*.new-file.*`). [Commands that only
   report](#commands-that-only-report) change none of them, but the next start
   does.
2. **Compare before you choose.** A backup holds only what had shipped, and an
   old file without its `-wal` lacks the saves that were only there. Restore the
   backup, if you have one, to a new folder with `mandalore backup restore`
   ([Backup](#backup)). If the server may have started since the refusal, add
   `--at` with a time just before the first refusal of this incident, in RFC 3339
   with its time zone, such as `2026-01-02T15:04:05+01:00`: a restarting service
   can log several refusals, with a start on the new file between them. Then
   compare copies of the old file (with its `-wal`, if you have it; step 3 says
   which one is its own), the restored file and any pre-upgrade copy made during
   that start, with the commands below.
   - For `signet.db`, use the one with more of your saves that passes the integrity
     check, even if another has a newer time: step 3 for the old file, step 4 for
     either of the others. A file with a newer save but fewer saves in all is
     another or an older file that has been saved to since.
   - For `server.db`, more isn't better: a revoked client is a deleted row, so the
     copy with more can be the one that brings it back. Use the old file, with the
     `-wal` that is its own, if you have it and it passes the integrity check.
     Otherwise use the restored file or the pre-upgrade copy, whichever is newer.
   - Compare the file now at the path too, with its `-wal`. If it shows the most
     saves, it may hold ones that are nowhere else, but it can also be a mix of
     two files, even
     when it passes the integrity check. Don't use it as the database unless
     nothing else is left: choose among the others, and keep a copy of it.
   - Keep the rest too.
3. **To use the old file**, move the file now at the path aside, if there is one.
   - If the server has started since the refusal, the `-wal` and `-shm` at the path
     belong to the new file: move them aside too. Put the old file back with its own
     `-wal`: the one that moved with it, or else a copy of the newest
     `*.replaced-wal.*` with the old file's number. With neither, put it back alone.
   - Otherwise put the old file back **with** its own `-wal`: the one that moved
     with it, or else the one still at the path. Without it, the newest saves are
     lost. But if the error also says the write-ahead log was deleted or replaced,
     a `-wal` at the path isn't the old file's: move it aside, and put the old file
     back alone unless its `-wal` moved with it. Saves that were only in a lost
     `-wal` are gone, unless the backup or the pre-upgrade copy has them. Move the
     `-shm` aside; SQLite rebuilds it.
   - For `signet.db`, check the choice first: run the command below on a copy of
     the old file alone, and on a copy with the `-wal` you chose. If the file alone
     shows more, that `-wal` isn't its own: use the file alone. If the pair shows
     more, that doesn't prove the `-wal` is right, so the rules above still decide.
4. **To use the restored file or the pre-upgrade copy**, move the file at the path
   and any leftover `-wal` and `-shm` aside, never deleting them: a leftover
   `-wal` isn't this file's. Then put the file at the path. The same goes for any
   restore you choose to do: stop the service and copy all three files first, then
   move the old `-wal` and `-shm` aside. (If a command's warning sent you to [Before
   a start](#before-a-start-whose-write-ahead-log-is-it), move nothing.)
5. **For `server.db`, check who has access.** An older one (the old file without
   its `-wal`, a backup or a pre-upgrade copy) can bring back a client or passkey
   that was revoked later, access that was narrowed later, and an owner's browser
   session. With `auth` `oauth`, before you start the server, run `mandalore server
   clients list --config FILE` and check each client, its grants and its role.
   Remove one with `mandalore server clients revoke --config FILE --client ID`;
   `server clients set-scope` and `role` correct the rest
   ([Admin commands](#admin-commands)). `loopback-trust` has no clients to check.
   With either, no command lists the passkeys. If one was lost and replaced, run
   `mandalore server owner enroll --config FILE --replace`, start the server and
   open the link within 10 minutes: the new passkey becomes the only one, and
   earlier sessions end.
6. **Start the service.**

The commands need `sqlite3`. Run them on copies, in a folder you can write to, with
the copy's path in place of `COPY`. Give a copy its `-wal` under the copy's name,
`COPY-wal`. `touch` makes an empty one where there is none, since macOS's
`sqlite3 -readonly` can't open the copy otherwise, and leaves an existing one as it
is. For `signet.db`, this prints the integrity check, then how many saves there are
and when the newest was made (UTC):

<!-- compare-signet -->
```sh
touch COPY-wal
sqlite3 -readonly COPY "PRAGMA integrity_check;
  SELECT count(*), datetime(max(at)/1000000000,'unixepoch')
  FROM writes WHERE via IN ('mcp','page','cli')"
```

`server.db` holds no saves. This prints the integrity check, then how many
passkeys, clients, installations and client devices there are, and when an
installation was last used (empty when there are none, as under `loopback-trust`):

<!-- compare-server -->
```sh
touch COPY-wal
sqlite3 -readonly COPY "PRAGMA integrity_check;
  SELECT (SELECT count(*) FROM passkeys), (SELECT count(*) FROM oauth_clients),
    (SELECT count(*) FROM installations), (SELECT count(*) FROM client_devices),
    (SELECT datetime(max(last_used)/1000000000,'unixepoch') FROM installations)"
```

For `server.db`, also run the command on the old file without a `-wal`. If that
shows more, or only that passes the integrity check, find out whose `-wal` it is
before you choose. If a start has made a new `server.db` since the refusal, or
served the file now at the path, or the error says the write-ahead log was deleted
or replaced, the `-wal` at the path isn't the old file's: use the old file without
it. Otherwise keep the `-wal` with the old file: it may hold a client you revoked.

A pre-upgrade copy is made only when a start upgrades the database. If the file was
replaced while a start was about to make that copy, the start is refused and leaves
no copy; one you find was made by another start, perhaps a later one on the new
file. The old file's `-wal` is normally still at the path then, but not always: the
next start on the new file uses it up, and so can a file replaced in the instant the
server opens it. The start's copy still has every save made before that start began.

### Before a start: whose write-ahead log is it

A command sent you here because it can't show that a leftover write-ahead log belongs
to the database beside it, or because one of them is damaged. The newest saves may be
only in that log.

1. **Stop the service,** so that nothing starts the server again; killing the server
   isn't enough.
   - launchd: `launchctl bootout gui/$(id -u)/dev.acoz.mandalore.server`, or its own
     label.
   - systemd: `sudo systemctl stop NAME`, or `systemctl --user stop NAME`.
   - Docker: `docker stop --timeout 60 NAME`.

   Don't restart the machine or log out: that can start it again. Check that no server
   runs: `pgrep -fl ' serve( |$)'` lists none, and `sudo lsof` on the database, its
   `-wal` and its `-shm` lists nothing.
2. **Copy the database, its `-wal` and its `-shm`** to a new folder. Leave the originals
   where they are. Don't move, delete or restore anything, and don't start the server.
3. **Ask for help** in an [issue](https://github.com/acoz-labs/mandalore/issues). Give
   the command's message, the output of `mandalore --version`, and whether the file was
   replaced or restored since the server last ran. Issues are public: leave out signet
   names, paths and hostnames, and never post the database files or the log. They hold
   the signet's contents and access data.

### A database replaced beside its old write-ahead log

After a crash, the newest saves can be only in the `-wal`. If the database file is
then replaced and its `-wal` left there, SQLite writes that log into the new file and
deletes it. So before a start opens any database, it copies a `-wal` it finds there.
If it sees that the database file was replaced, it copies the new file too, and
warns: in the log, in the `leftover log` check, which `signet_status` shows, and at a
session start. The start still opens the new file and serves it.

The copies are beside the database, readable only by the server's account:

| Name | What it is | Kept |
| --- | --- | --- |
| `signet.db.crash-wal.*` | The log after an ordinary crash. Nothing to do, unless [the log was damaged](#a-damaged-log-after-a-crash) | The newest 3, up to 7 days |
| `signet.db.unsure-wal.*` | The log where the server can't tell: no record yet, a copied folder, or a filesystem with no birth times | The first for each of 5 database files and the newest 3, up to 30 days |
| `signet.db.replaced-wal.*` | The replaced file's log | The first 5, up to 30 days |
| `signet.db.new-file.*` | The file that replaced it, as it was before the start | The first 5, up to 30 days |

After the kind come the start's time (UTC) and `file-NUMBER-BIRTH`. NUMBER is the
file number of the database file the copy goes with, as `ls -i` shows it. For a
`new-file` it is the new file's own.

**If nobody meant to replace the file**, stop the service, then copy every file
somewhere safe before you run any command, as in [step 1
above](#a-start-refused-because-a-databases-files-changed). Move the file at the path
aside with its `-wal` and `-shm`. Then:

- **To use the replaced file**, find its log: the `-wal` that moved with it, or else
  the newest `replaced-wal` copy with its number. The `-wal` that was at the path is
  its log only if the server hasn't started since the refusal; after that it is the
  new file's, and can bring back a client you revoked. If the warning says the log
  held nothing, there is none. On copies, compare the file alone with the file plus that log, using [the
  commands above](#a-start-refused-because-a-databases-files-changed). For
  `signet.db`, use the pair if it passes the integrity check and shows more. If both
  show the same, use the file alone. For `server.db`, use the pair whenever it passes
  the integrity check, even if it shows less: the log may hold a client you revoked.
  With no such log, put the file back alone.
- **To use the new file**, copy (don't move) its `new-file` copy to the path, alone.
  That is exactly the file as it was before the start.

**A copy goes only with the replaced file.** Beside any other file, the one in use
included, it can hide later saves, and the integrity check still says ok. Never use
a `crash-wal` or `unsure-wal` copy this way: it can be older than saves the file
already has. That is why a `replaced-wal` becomes an `unsure-wal` once its file is
back and served. If you put the file back without its log by mistake, stop the
server at once: that copy is still its log as long as nothing was saved since.

What the copies don't cover:

- Saves made after the start began, a copy that failed (the log says so) and a
  replacement past the limit of 5.
- A file written over in place (`cp` onto it). The server takes that for an ordinary
  crash.
- A file replaced before this version's first start, or on a filesystem with no birth
  times. The log is kept as `unsure-wal`, but nothing warns you. If you know that
  happened, that copy is the replaced file's log: compare it with that file as above.
- A clock that jumps ahead by weeks: the copies then count as expired and are deleted.

The warning ends when the replaced file is back, or its copies are moved away or
expire: at the next hourly check, or at a start. With no log to copy it ends after 7
days. Moving the file back keeps its number; a copy of it has a new one, so then
delete the kept copies once you're sure.

A copy needs twice its size in free space, or it isn't made. While it is made, other
programs wait to open that database. After about 10 seconds `server status` or a
second server gives up, which takes over 10 GB on a fast disk, or about 300 MB at
100 MB/s. The worst case for each database is 16 `-wal` copies, about 130 MB at the
usual size, and 5 copies of a database file.

#### A damaged log after a crash

**A `crash-wal` copy can hold saves that the database lacks** if the log was damaged,
even by one byte. SQLite uses a log only up to the damage, without an error. Damage in
the header can lose every save that only the log held; damage further on can lose that
save and all later ones. The server's log says the same about the copy as after any
crash. Where the server couldn't tell whose log it was, the copy is an `unsure-wal`, and
the same goes for it.

**The start can also leave `signet.db` with fewer saves than it held before,** because
SQLite can write older pages from a damaged log over newer ones. The integrity check
usually still says ok, but it can fail then, or the server may not start ("cannot open
its database for serving"). The copy is only the log, not the database as it was. If
either happens, stop the service, as a service manager would keep trying to start it,
and keep every file. Then use a [backup](#backup) or ask for help as below. This was seen
on macOS with no backup configured; nothing else was tried.

For a `signet.db` the [`last write`
check](#a-signetdb-older-than-the-last-write-served) usually warns of the missing saves,
and names the copy by the part of its file name from `crash-wal` to the time, if the copy
is still there and only one can be meant. On a stopped server, `server status` shows the
last stored text, which can name a copy moved since. The check stays silent when:

- every lost save was made in about the last second before the crash; or
- the log of `upkeep.db`, where the server records the last write, was damaged too.

If it warns and nobody restored an older copy, or saves from just before a crash are
missing:

1. **Copy the `crash-wal` file somewhere else at once.** Take the one from the first
   start after that crash. The server deletes a `crash-wal` after at most 7 days, or
   sooner once there are 3 newer ones. Don't judge it by counting its saves: a damaged
   copy shows no more than the server serves.
2. **Stop the server and copy the database too**, with its `-wal` and `-shm` if they are
   there. Once everything is copied, you can start the server again while you wait for
   help, unless the integrity check failed.
3. **Ask for help** in an [issue](https://github.com/acoz-labs/mandalore/issues). Issues
   are public: leave out signet names, paths and hostnames, and never post any of these
   files.

Never put the copy back beside the database: it can hide later saves, and the integrity
check still says ok.

### A signet.db older than the last write served

About every second, the server records each signet's last write in `upkeep.db`.
When it starts on a `signet.db` that lacks that write, it starts and serves as
usual, but warns in its log and in the `last write` check, which
`signet_status`, `server status` and a session start show. `/healthz` says
`warn`, still with status 200. The warning gives the time of the missing write
and of the newest save the file held then. If a [`crash-wal`
copy](#a-damaged-log-after-a-crash) may hold the missing write, it names that too.

- **You restored an older copy on purpose:** there is nothing to do. The warning
  ends by itself after 7 days, and its text says when.
- **Nobody did:** writes were lost, for example with a `-wal` file deleted while
  the server was stopped, or a log damaged in a crash. If there is a `crash-wal` file
  beside the database from the first start after that crash, [copy it somewhere else
  first](#a-damaged-log-after-a-crash): it may hold the missing writes, and the server
  deletes it after at most 7 days, or sooner once there are 3 newer ones. Never use it
  in the steps below: it can hide later saves. Then look for a newer copy: a backup, or
  a file moved aside.
  - **A backup:** the newest one is already of the older copy, as each start backs
    up the file it serves. Restore into a new folder with `mandalore backup restore`
    and add `--at` with a time just before the start that first logged this warning,
    in RFC 3339 with its time zone. Don't wait: old backups are pruned
    (`retain_generations`).
  - **Compare it** with the file in use. Stop the server first. Copy each `.db`
    together with its own `-wal`, if it has one: for a file moved aside, the one
    moved with it. Without its `-wal` a file can show too few saves. Run [the
    `signet.db` command above](#a-start-refused-because-a-databases-files-changed)
    on the copies, never on the originals, since opening a file can apply its `-wal`.
  - **Use the file with more of your saves** that passes the integrity check, even if
    the other has a newer time: an older copy that was saved to since has the newer
    time and fewer saves. The command counts saves from tools, the owner's pages and
    the command line only. If only adopted items or a client's enrolment were lost, it
    shows no difference: replace its last line with `FROM writes"` to count every
    write.
  - **Put it in place** with steps 3 and 4 there, the server still stopped. A file
    moved aside goes back with its own `-wal`, if it has one. Keep the file you
    replace, with its `-wal`: it can hold saves the chosen one lacks.
- **The newer file is back:** the warning ends at that start. If something was
  saved on the older copy meanwhile, a new warning says that write is missing.

The missing write can be a client's enrolment rather than a save. That client can
still save: its next save [adds its device again](#who-wrote-it).

No warning doesn't prove that nothing was lost. The server can't tell when:

- the only writes lost were made in about the last second before it was killed, also
  when [the log was damaged](#a-damaged-log-after-a-crash);
- the record is gone too: `upkeep.db` was deleted or moved aside, all of
  `state_dir` was restored, or the `-wal` files in it were deleted or damaged after a
  kill;
- an old `-wal` was left beside the older copy. SQLite applies it to that file,
  which can bring the writes back, damage the file or stop the server from
  starting. The server [keeps a copy of
  both](#a-database-replaced-beside-its-old-write-ahead-log) first. When you
  put a file back, move a `-wal` and `-shm` that aren't its own aside.

## Upkeep and health

The server runs its own upkeep on a schedule kept in `upkeep.db`
([the design](design/3.0/10-upkeep.md)). It looks for due tasks every minute;
each task runs at the first start (the restore drill an hour after it), then
at its interval, across restarts. A task still running when it comes due again
is skipped, not doubled. Heavy tasks run one at a time and wait for tool calls
in flight to finish, at most 5 minutes, before they start.

| Task | Interval | Scope | What it does |
| --- | --- | --- | --- |
| `backup` | Every minute and at every start | Each stream | Checks the thresholds below |
| `backup snapshot` | Daily, heavy | Each stream | A new generation; the start snapshot counts as the first day's. Retention then prunes old generations |
| `restore drill` | Weekly, heavy | Each stream | Restores each destination's latest point and compares it with the live database |
| `database check` | Daily and at every start for a signet, weekly for `server`; heavy | Each signet, `server` | Integrity and foreign-key checks; for a signet, the whole graph validated (a write validates only the records it touches) and a rebuild-and-compare of its derived state. A graph-validation failure is counted in the message, never quoted |
| `blob sweep` | Weekly | Each signet | Deletes blobs unreferenced for 30 days |
| `request keys` | Daily | Each signet | Deletes request keys older than 30 days |
| `adoption runs` | Daily | Each signet | Deletes ended adoption runs older than 90 days, keeping each source's latest |
| `adoption sources` | Every minute | Each signet | `warn` while any active canon source the server pulls has failed its last 3 runs; the message counts them, and the log names each with its codes. Runs ended by a server stop or an abort don't count; push sources, paused and removed sources never warn. A successful run clears it |
| `oauth sweep` | Hourly | `server` | Prunes expired tokens, installations and enrolment links |
| `observations` | Daily | `server` | Deletes client observations older than 90 days |
| `disk space` | Hourly | `server` | Checks free space in `state_dir`, each signet's folder and the spool |
| `database files` | Every minute and at every start | Each signet, `server` | `fail` from the first confirmed change to a database's files under the server until it restarts ([A deleted or replaced write-ahead log](#a-deleted-or-replaced-write-ahead-log)) |
| `last write` | Every minute and at every start | Each signet | `warn` for 7 days after a start on a `signet.db` that lacks the last write served ([A signet.db older than the last write served](#a-signetdb-older-than-the-last-write-served)), and while that write can't be checked or recorded |
| `leftover log` | Hourly and at every start | Each signet, `server` | `warn` while the server keeps a copy for a database file that was replaced ([A database replaced beside its old write-ahead log](#a-database-replaced-beside-its-old-write-ahead-log)). Deletes copies past their age |
| `embedder` | Every minute | `server` | `ok` while the embedder is up (with how many items wait for vectors) or none is configured; `warn` once a configured one has been down 5 minutes, or the server refused to start it |
| `search index` | Daily, heavy | Each signet | Checks the search index against history and FTS5's own check, rebuilding it (and warning) if either differs; optimizes FTS5; drops vectors of removed items, and of an older model once the current one covers every item |

Each task keeps a health row: `ok`, `warn` or `fail`, since when, its last
success, and a one-line message that never holds signet content or a path.
`server status` shows them, and `/healthz` (loopback only) answers with the
worst state: `ok`, `warn` or `fail`. The `backup` check runs every one to
two minutes, and its clock starts at the first check that sees a
destination unshipped, so its `warn` and `fail` can come a few minutes
after the threshold. The thresholds can be changed in an
optional `upkeep` section:

| Field | Default | Meaning |
| --- | --- | --- |
| `backup_warn_minutes` | 10 | Something unshipped this long warns |
| `backup_fail_minutes` | 60 | Something unshipped this long fails |
| `snapshot_fail_hours` | 36 | No snapshot shipped to a destination for this long fails |
| `disk_warn_percent`, `disk_warn_gib` | 10, 5 | Less free than either warns |
| `disk_fail_percent` | 2 | Less free than this fails |

A failed drill or database check fails; a destination nothing has reached
for the warn threshold warns. The `backup` check's message names the
destination, how long it has been unshipped and, while it is failing, the
class of its latest error, as the log does: `backup to offsite failing for
12m0s: network (connection closed)`. A failure that clears within a minute
never shows there, since the check runs every minute (every one to two
minutes before 3.6); the log shows it. The adoption-sources threshold (3 runs) is
fixed. Health reaches agents through `signet_status`
and the session-start lines of `memory_context` ([the 3.0
tools](interface.md#the-30-mcp-tools)).

### Write-ahead logs

Each database's write-ahead log (WAL: `signet.db-wal`, `server.db-wal`,
`upkeep.db-wal`) is checkpointed, by one checkpointer only. With a `backup`
section the backup checkpoints `server.db` and each `signet.db`. Otherwise, and
always for `upkeep.db`, which isn't backed up, SQLite does, each time a WAL
reaches 1,000 pages, about 4 MB. A WAL normally stays at 4 to 8 MB.

- **A read in progress holds the WAL**, so it grows by whatever is saved while
  the read lasts, until the next checkpoint after it ends. The longest are the
  database check, at every start and daily, and with a backup the weekly
  restore drill's comparison: on a 9,000-record signet, 1.4 s and 1.7 to 2.5 s.
  The check takes about 1.8 s at 10,000 records and 10.5 s at 50,000, up to
  16 s under heavy saving. At 25 saves a second it adds about 6 MB at 10,000
  records and 42 MB at 50,000; at 130 to 190 saves a second, 64 to 70 MB and
  290 to 400 MB.
- **The droid's link queue waits for room.** It reads each unlinked record in
  turn, at every start and hourly. Between records it waits, at most a second,
  while the WAL holds more than 8 MiB, so a checkpoint can cut it.
- **Up to 4.0.0 these WALs grew until the server stopped**: `upkeep.db`'s
  always (#445), and `server.db`'s and every `signet.db`'s on a server without
  a `backup` section (#446), by about 150 KB a save.

A large WAL left by such a server shrinks when the server opens it, if no
other process has the database open. If one does:

- **Without a backup**, it shrinks within the server's next few writes, once any
  read that process has in progress ends.
- **With a backup** (`server.db` and each `signet.db`), it isn't cut while the
  server runs: only the backup checkpoints them, and it never cuts the file. It
  is reused without growing. While it is over 4 MiB, the server checkpoints
  that database every second instead of every minute, even when idle. A clean
  stop with nothing else connected clears it.

Never delete a WAL yourself: it holds committed state.

### The Creed and what the server observes

The Creed tells a harness when to call which tool. It is compiled into the
server, served by `creed_get`, the resource `mandalore://creed` and, to the
signed-in owner, `GET /creed`. That page also lists, per installation and
signet over the last 14 days, the Creed version it reported, its calls and
errors, and the duties its calls or duty sightings show, `session-start`
marked "(via first prompt)" when a first prompt last covered it, as of the
last flush (at most a minute old).

The server counts calls per installation, signet, UTC day, tool and
`memory_context` event, with errors, and keeps each installation's
reported Creed version and last Creed read (`client_observations` and
`installation_fit` in `server.db`), and when it last carried out each duty,
with whether a first prompt carried the session-start block
(`installation_duties`, #368). Nothing else: no prompts, arguments,
results, session IDs or addresses. Counts are kept in memory and written
once a minute and at shutdown, so a crash loses at most a minute of them;
the daily `observations` task deletes counts and duty sightings older than
90 days.

`signet_status`'s `installation.duties_last_seen` gives, per duty seen,
`seen_at` (Unix nanoseconds) and `via_first_prompt`. A duty counts as seen
on a successful call that shows it; `duties_observed` lists the duties
seen in the last 14 days. To check a fit, start a fresh session in the
harness, send a prompt, and compare each duty's `seen_at` with the
session's start: a call made by hand would count too.

`/creed` is a new public path: a release that serves it adds it to the
firewall's path allowlist.

### The droid

The droid is an agent the owner runs on a schedule (any harness, headless)
to do upkeep that needs judgement ([the design](design/3.0/11-droid.md)).
Mark its installation with:

```sh
mandalore server clients role --config FILE --installation ID --role droid
```

`--role agent` makes it an ordinary agent again; `server clients list`
shows each installation's role, and a change applies on its next request.
If the role can't be read, the installation is treated as the droid, the
role with fewer writes.
A droid with a read-write grant gets `droid_claim` and `droid_report` and
the read tools, and no other write: the server refuses it every ordinary
write tool and `proposal_decide`, listed or not, so whatever it does goes
through its report.

- **Jobs.** The hourly `droid` upkeep task queues, from the writes since
  its last run (not a droid's own):
  - `tidy` for each bounty with new records, at most once a day;
  - `bounty-upkeep` for each bounty with five journal entries since its
    `project-state` record last changed, at most once a day;
  - `organisation-audit` weekly, signet-wide;
  - `probe-questions` daily for up to 20 new or revised records;
  - from 3.3, `link` for visible records with no shown link, up to 20 a
    job ([below](#link-jobs)).

  It returns a lease that lapsed to the queue. A job is leased for 20
  minutes. Leases belong to the droid installation, shared by every
  process using its token; from 3.3.2 it holds at most one of each type
  (one in all before). A claim with `types` returns only those types: a
  lease the installation holds on one of them comes back unchanged, and
  a lease on another type is left alone. A claim naming an unknown type
  is refused. `droid_report` with `release: true` and empty `actions`
  gives a job back unfinished: its lease ends, nothing is applied, and it
  returns to the queue in its place for any droid to claim. Only the
  installation holding the lease may give it back; otherwise it is
  `droid.not_leased`, with nothing changed. A job leased three times
  without a report, each lease run out or given back, fails, and the
  `droid` check warns for a week. A failed `tidy`, `bounty-upkeep` or
  `probe-questions` job's work (its bounty's writes, journal entries or
  records from before the job) is queued again 24 hours after it failed,
  not sooner, whether its leases ran out or were given back; a job that
  finishes uses its work up. New writes since follow the daily schedule
  (3.3.2). Once an installation is
  the droid, it also warns while a job has waited 3 days without ever being
  claimed: the droid isn't running. Before 3.4, while the signet's open
  proposals were at their limit, only `probe-questions` was queued.
- **Reports.** `droid_report` is checked as a whole: action kinds the job
  type allows (`tidy`: `revise`, `withdraw`, `note`; `bounty-upkeep`:
  `state`, `file`, `describe`, `note`; `organisation-audit`: `withdraw`,
  `file`, `remove_chaincode`, `note`; `probe-questions`: `probe`; each
  of them also `propose`), each record named once (with its current
  revision IDs where the action changes it, and for a probe, one of the
  job's input records), at most one new state record or name, evidence
  where rule 2 needs it, and the limits. A `file` or new `state` action
  into a bounty with no name refuses the report unless the same report
  describes the bounty; describe actions apply first, wherever the report
  lists them (3.1.0, #389). A refused report applies nothing. An action
  whose heads changed, or whose record isn't one of the bounty's current
  records, is dropped and counted.
- **Applied directly (3.4, #415).** Every action is applied in the
  report's transaction, written by the droid with the job's ID in
  provenance and `upkeep: <job type>: …` as the change reason, and none
  becomes a proposal. `tidy` revises any kind of record in its bounty and
  withdraws records. `bounty-upkeep` writes or corrects the bounty's
  `project-state` record, files a signet-wide record into the bounty and
  names a bounty that has none. `organisation-audit` withdraws records,
  files signet-wide records into any named bounty, and hides chain codes
  no current version cites (`remove_chaincode`; the text and snapshot are
  kept, and the chain code leaves search and serving; one hidden before
  and unhidden isn't hidden again). A `note` is a
  journal entry of kind `droid-note` in the job's bounty (an audit's in
  the named record's bounty, or signet-wide); search and `memory_context`
  leave notes out and they don't count toward `bounty-upkeep`, while
  `bounty_prime` and `get` show them; `journal_add` refuses the kind. `probe-questions` writes up to five
  questions a record answers (retiring its earlier ones) and no-answer
  questions, of which the newest 100 stay active. A `propose` action is
  applied as the action it wraps, so a 3.3 runner keeps working.
- **Evidence for the user's own (rule 2).** Revising, withdrawing or
  correcting a decision, a preference or a record whose basis is
  `user-direction` names `evidence` (checked whenever it is named): 1 to
  5 other current records, none of which the same report changes, in the
  job's bounty or signet-wide, each last written after the target by the
  user or an agent (through MCP, a page or the CLI), not by a droid job,
  the system or `upkeep revert`, which only puts old content back. Without it, a direct action refuses the report
  (`input.invalid`, saying why); a wrapped `propose` can't carry evidence
  and is skipped instead.
- **Skipped.** The outcome's `skipped` lists actions dropped with the
  reason, while the rest apply: a wrapped action the job can't make or
  that would need evidence, and a change the owner reverted or the user
  declined. A change `upkeep revert` undid, or a proposal declined before
  3.4, isn't made again to that record until the user or an agent writes
  to it: a revision, state correction, withdrawal or move, but not the
  owner's other reverts, and not a system or droid write. Reverting a
  revision also stops a withdrawal of the record.
- **Limits** (`"droid": {"limits": {…}}`): per job 10 direct revisions and
  10 wrapped proposals, per bounty 20 changes a day, and from 3.4
  `signet_daily`, 20 changes a day from signet-wide jobs (the audit).
  Probes and labels aren't counted. `open_proposals` is still accepted
  and unused. Each may be set from 1 to its maximum: 50, 50, 100, 200 and
  100. 3.3 refuses a configuration that sets `signet_daily`.
- **Proposals from before 3.4.** The droid's first upkeep pass on 3.4
  applies each open proposal that 3.4's rules would still apply, in its
  own transaction, with `via` system, the proposal's job and author, and
  the change reason `upkeep: <type>: proposal <id> applied at upgrade:
  …`, so `upkeep revert` undoes it by its job. The rest lapse: a record
  that changed since, a protected record (no evidence), a chain code
  cited or captured since or whose removal the user declined before, or
  a filing the job couldn't make. Each proposal takes the signet's lock
  for its own transaction only, so tool writes wait for one at most. A
  proposal that fails with an error stays open and is tried again at
  the next upkeep, while the others go on; on its third failure in the
  server's run it lapses. The `droid` health check warns while any
  fails, and the server log has the errors. A crash
  midway resumes on the next pass. `proposal_decide` still decides any
  left open.
- **The signet's own gate test.** `mandalore eval --signet SIGNET.DB --out
  DIR` runs the signet's current probes, read-only, through retrieval and
  the gate (with `--embedder` and `--gate` as for the public run) and writes
  the same report: sets `signet.probes` and `signet.unanswered`, with probe
  IDs and figures only. It refuses an output directory inside a Git
  worktree, as the public run does, and keeps the report off the signet.
- **What changed.** `upkeep_changes` (any read grant) and `mandalore
  upkeep changes --config FILE [--signet SLUG] --since TIME` list the
  droid's writes since an RFC 3339 time, oldest first: each change's time,
  job and type, kind, record or chain code, before and after (cut to 200
  bytes), reason, evidence and `reverted_by`, the revert write that undid
  it. The tool pages by `cursor`, at least 100 changes a page, never
  splitting a write; the CLI returns every page.
- **Undo.** `mandalore upkeep revert --config FILE [--signet SLUG] JOB`
  undoes every change a job made, as the owner (3.4): a revision is
  corrected back to the content it replaced, with its citations and
  evidence; a record the job created is withdrawn; a withdrawal is restored; a filed record is moved back; a hidden chain code is
  unhidden. A part changed since is left as it is and listed with a note,
  as are a bounty's name (rename it), notes and probes.
  For a link job it withdraws the job's links, as `withdraw_job` does.
  From 3.3.1 (#410), `mandalore upkeep revert --requeue --config FILE
  [--signet SLUG] JOB...` takes one or more link job IDs and reverts
  each with `withdraw_job`'s `requeue` ([linking
  records](#linking-records)), in the order given and each ID once.
  Every ID must name a reported link job, or nothing is reverted. Each
  job is then its own transaction; if one fails, the run stops there,
  and the failure names the jobs done, the one that failed and a command
  with only the IDs left. It returns `jobs`, each with `job_id`, `fixes`
  and `requeued`. Without `--requeue` the command takes one ID, as
  before.

#### Link jobs

From 3.3 (#407) the droid links records. A `link` job's inputs list up
to 20 records with no shown link (`records`, each with its text and its
candidates' IDs), their candidates once (`candidates`: full-text hits
across every scope, with kind, summary and up to 5 of their links), and
the five link types. The claim's text is at most 48 KiB. The droid
reports up to 5 `{kind: "link", from, to, type, note}` actions per record
and 100 in all, and `droid_report` takes up to 60 KiB from 3.3.

- **Checked one by one.** Each action is applied with the job's ID or
  rejected with its reason (`rejected`, by index); a link to or from a
  record withdrawn, conflicted or already linked that way since the
  claim is rejected, as candidates may be stale. Records named by no
  action are `checked` and aren't offered again for 30 days unless they
  change. A claim leaves out records withdrawn since its job was built.
- **Left out.** Records in a content or move conflict wait until it is
  resolved. A record that has been in 2 failed link jobs is held back 7
  days after the later failure; the `droid` check names how many.
- **Undo.** `memory_link` with `withdraw_job`
  ([linking records](#linking-records)) or `mandalore upkeep revert JOB`
  withdraws every link the job applied. Withdrawing one of them by its
  link ID rests its two ends for 30 days in the same way. With
  `requeue` (3.3.1), or `upkeep revert --requeue JOB...`, the job's
  records and both ends of its links are offered again at once instead:
  every rest and failure dated at or before the requeue stops counting
  for them, whichever job made it.
- **When.** The hourly `droid` task queues every waiting record. A claim
  for link jobs with none queued builds only the job it takes.
- **Runners that name no types** in `droid_claim` receive link jobs
  from 3.3; a runner that shouldn't names the types it handles.
- **The backlog.** `signet_status`'s `upkeep.droid.open_by_type.link`
  gives the open link jobs (`open`) and the oldest one's age, and
  `upkeep.droid.link_records_held_back` the held-back records. A runner
  can read it without an MCP session, with the droid's token:

  ```sh
  curl -s https://memory.example.com/mcp \
    -H "Authorization: Bearer $DROID_TOKEN" \
    -H 'Content-Type: application/json' \
    -H 'Accept: application/json, text/event-stream' \
    -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"signet_status","arguments":{}}}'
  ```

  The result's text is the usual envelope; read
  `result.upkeep.droid.open_by_type.link.open` from it.

## Embedder

Meaning search embeds every searchable item in a `llama-server` process the
server supervises ([the design](design/3.0/02-retrieval.md)). Two models are
known, each by its file's SHA-256, and each gets its own settings:

- **Qwen3-Embedding-0.6B** (GGUF Q8_0), the default: 1,024 dimensions, last
  pooling, a context of 8,192 tokens in 3 slots, and an instruction before
  each query. It is under the Apache-2.0 licence.
- **embeddinggemma-300M** (GGUF Q8_0, from `ggml-org/embeddinggemma-300M-GGUF`):
  768 dimensions, mean pooling, a context of 2,048 tokens in 4 slots, the
  prefix `task: search result | query: ` before a query and
  `title: none | text: ` before an item. It is under the
  Gemma Terms of Use and the Gemma Prohibited Use Policy (both published
  by Google with the model), not Apache-2.0. The meaning gate needs it (below).

Any other model file is run with Qwen3's settings. Mandalore ships neither
model. The operator supplies the binary and the model file;
`bin/fetch-embedder DIR` downloads both, pinned by SHA-256, and prints this
section (`bin/fetch-embedder --model embeddinggemma DIR` for embeddinggemma):

```json
"embedder": {
  "binary": "/opt/llama/llama-server",
  "model": "/opt/models/Qwen3-Embedding-0.6B-Q8_0.gguf",
  "model_sha256": "06507c7b42688469c4e7298b0a1e16deff06caf291cf0a5b278c308249c3e439"
}
```

- **The binary** must be llama.cpp build b12909 or later: the server starts
  it listening on a Unix socket (`state_dir/embedder/embed.sock`, in a
  0700 directory), which older builds can't, and refuses to supervise one
  that doesn't listen there. `state_dir` must be short enough for that
  path to fit a Unix socket (103 bytes); the configuration is refused
  otherwise.
- **The model's hash** is checked before every start; a different file is
  refused and the server stays keyword-only until the configuration
  changes.
- **The process** gets fixed arguments (`--offline`, `--log-disable`, no
  web UI) and a minimal environment: a key generated at each start
  (`LLAMA_API_KEY`), so no other local caller can use it, and nothing of
  the server's own environment, since `llama-server` reads `LLAMA_ARG_*`
  variables as arguments. It is restarted with backoff (1 s doubling to a
  minute) when it exits or fails three health checks in a row, and stopped
  by its own PID when the server stops.
- **Instead of a supervised process**, `"endpoint"` names a compatible
  server already running on this machine, with `"model_version"` naming
  its model (name, quantization and file hash): `http://127.0.0.1:PORT`,
  `http://[::1]:PORT`, `http://localhost:PORT` or
  `unix:///ABSOLUTE/PATH.sock`. A host name must resolve to loopback at
  every connection, and redirects aren't followed. Mandalore calls no
  hosted service. An endpoint isn't authenticated: whatever answers there
  receives every record's text. A `unix://` socket must belong to the
  server's user, checked at every connection; put it in a directory only
  that user can write. A loopback port can be taken by any local user
  while the endpoint's own server is down, so use a port endpoint only on
  a machine without other users, or prefer a socket.

A new or changed item is searchable by keyword at once and queued for a
vector; one background worker embeds the queue two items at a time and
waits while a prompt lookup is in flight. Vectors are kept in `signet.db`
(`embeddings`) with the model version and the hash of the text they
embedded, so a restart or an unchanged item is never embedded again. A
changed model version queues every item again; the old version's vectors
are dropped once the new ones cover every item.

Under embeddinggemma an item goes to the model as its prefix, the summary, a
newline and the body. One the model refuses as too long is cut to 7,000
bytes, then 4,000, then 2,500, and refused for good after that. An item that
fails on its own for another reason (a 5xx or a lost connection, while the
process answers its health check) is retried on the next pass and refused
after three passes in a row; a 4xx refuses it at once. Under Qwen3 a failing
item is refused after one pass, as before. With the embedder absent,
stopped or crashing, every tool still answers and saves still work;
search is keyword-only until it is back.

### The gate

Which prompts get memory is decided by 2.x's rules unless the
configuration chooses the fitted gate, which is off by default and not
yet the default for any release ([retrieval](design/3.0/02-retrieval.md)):

```json
"gate": {"kind": "fitted", "second_stage": {"endpoint": "unix:///ABSOLUTE/PATH.sock", "model_version": "…"}}
```

- `kind` is `rules` (the default) or `fitted`. The fitted gate needs the
  embedder, and the model its shipped fit was made for; the server refuses
  any other. Without a meaning ranking (the embedder down or slow) a prompt
  is judged by the rules.
- `second_stage`, optional, is a small relevance model served for chat
  completions, configured like the embedder (supervised with `binary`,
  `model` and `model_sha256`, in `state_dir/judge`, or an endpoint). It is
  asked only about prompts whose score is close to the threshold, three
  records at once within 150 ms; anything but a timely yes is no. Each
  question is cut to 2 KiB of prompt and 4 KiB of record. No model is
  recommended yet.
- Remove the `gate` key before rolling back to an earlier build: earlier
  builds refuse a configuration key they don't know.

### The meaning gate

`"gate": {"kind": "meaning"}` uses embeddinggemma's cosine score as a second
check on the records the rules pick for a prompt, and can add up to two the
rules missed. It is off by default. The server refuses it unless the embedder
is supervised with embeddinggemma's pinned file (an `endpoint` is refused
whatever version it claims), and refuses `second_stage` with it. For a
prompt:

1. The rules pick records as they do with no embedder. For a lowercase bare
   either-or prompt ("kopia or borg?"), the records the rules' second pass
   finds with the options as leads are more picks, after the first pass's.
   The session's records are dropped, and each pick in order is kept if it
   scores at least 0.36, or at least 0.28 and it is among the ten best scores
   of every current record. At most 3 are kept. A pick with no vector yet is
   kept. Conflicts show as they do with no embedder.
2. Up to 2 other records scoring at least 0.50 are added, best first, never
   one the session was given, nor one labelled `sensitive` or `restricted`,
   nor one with no vector.
3. A prompt of more than 45 distinctive words keeps only picks at 0.50 and
   adds nothing.
4. At most 5 records share the call's budget (2,048 bytes by default). The
   prompt is cut to 2,048 bytes before it is scored.

Until every record has a vector or has been refused (the first fill after a
start or a model change), and whenever the prompt's vector isn't there within
150 ms, the prompt gets exactly the rules' answer with no embedder. The
`embedder` health row ends with `prompt gate: SLUG on`, `filling` or
`falling-back`, and counts refused records; `signet_status` has `prompt_gate`
with the prompts asked and those that fell back, by reason (`absent`,
`starting`, `down`, `deadline`, `error`, `filling`). Prompt text is never
logged, stored or reported. `search` keeps its hybrid ranking whenever the
embedder is up, as before; `memory_compile` uses no vectors.

`mandalore eval replay --signet SIGNET.DB --embedder FILE.json --prompt-file
FILE [--given ID,…] [--out DIR]` prints the gate's answer to one prompt as
JSON: today's picks (those the either-or pass found marked `either_or`), the
kept and added records with their scores and places, and any fallback reason,
by record ID only. The embedder file holds the `embedder` object, bare or
wrapped in an `"embedder"` key as `bin/fetch-embedder` prints it. It never changes the given
signet: it opens it read-only and works on a private copy with its own
`llama-server`, which it removes at the end. `--out` must be outside any Git
repository.

To go back to 4.0.2:

1. Stop the server.
2. Remove the `gate` key; 4.0.2 refuses `kind: meaning`.
3. Remove `embedder`, or point it back at Qwen3 (`bin/fetch-embedder DIR`).
   A 4.0.2 server left with embeddinggemma's file runs it with Qwen3's
   settings, refuses every vector for its size and leaves every item
   keyword-only.
4. Start 4.0.2.

The database needs nothing: the schema doesn't change. Two kinds of row can be
waiting in the embedding queue: untagged ones, with no model version, for
records saved while embeddinggemma ran; and ones tagged with embeddinggemma's
model version, which a start queues for items without a vector, as after a
model change. What 4.0.2 does with them depends on step 3:

- **No embedder:** both kinds stay in the queue and wait, as untagged rows do
  on any 4.0.2 without one.
- **Qwen3:** the first start drops the tagged rows, keeps the untagged ones, and
  queues every item that has no Qwen3 vector and isn't already waiting. Qwen3
  then embeds what is queued, after which every item has a Qwen3 vector.
- **embeddinggemma's file left in:** the start keeps both kinds, and also
  queues the items whose stored vectors it refuses. The worker then takes every
  row and refuses its vector for its size, which leaves every item
  keyword-only and the queue empty, until the next start or daily index upkeep
  queues every item again, to be refused again.

embeddinggemma's vectors stay under their own model version, unused, until the
next daily `search index` upkeep run after a Qwen3 embedder covers every item,
which removes them. `bin/rollback-check-4.0.2` checks each case against 4.0.2's
own code, with a stand-in for the models.

## Moving from 2.x

A 2.x server served Git checkouts and pushed each to a remote; 3.0 reads only
`signet.db`. To move a server:

1. Stop the 2.x server.
2. For each of its signets, run `mandalore migrate from-2x --config 2X-FILE
   --slug SLUG --to DIR`, with the same `DIR` for every signet. It writes
   `DIR/signets/SLUG/signet.db` and `DIR/server.db`, and nothing in 2.x. Its
   preflight and options are in [the interface](interface.md#sqlite-signets).
3. Write the 3.0 configuration: `state_dir` is `DIR`, and each signet keeps its
   slug and `signet_id` and names its `database`. Check it with
   `mandalore server status --config FILE`, which also opens each database
   and checks its `signet_id`.
4. Start the 3.0 server.

`mandalore migrate verify DIR` re-checks every migrated signet against its
archived 2.x files with the 2.x reader, at any time. OAuth clients,
installations, grants, tokens and owner passkeys, and each signet's client
devices, move into `server.db`, so clients keep working without approving again
and keep writing as their 2.x device. 2.x kept owner sessions in memory, so the
owner signs in again.

To roll back, stop 3.0 and start 2.x again. 3.0 never writes 2.x's files
(`oauth.json` or the checkout), so 2.x starts as it was; anything written on
3.0 isn't there. That includes tokens issued or refreshed on 3.0, so a client
that refreshed there approves again on 2.x.

The commands that set up or repaired a Git-backed 2.x server,
`server migrate init`, `server migrate verify` and `server reconcile`, are on
the `2.x` branch and return `input.invalid` here. A 1.x user reaches 3.0
through a 2.x release and [the cutover](migration-2.0.md), then
`migrate from-2x`.

## Running it

### launchd

On macOS, `mandalore server install-launchd --config FILE [--label LABEL]`
prints a launchd agent plist, asks, then writes it to
`~/Library/LaunchAgents/LABEL.plist` and loads it with `launchctl bootstrap
gui/UID`. The default label is `dev.acoz.mandalore.server`. The agent runs this
executable with `serve --config` and the configuration's absolute path, with
`RunAtLoad` and `KeepAlive`, and `ExitTimeOut` 60, logging to
`~/Library/Logs/mandalore/LABEL.log`. `ExitTimeOut` gives a stop 60 seconds
between SIGTERM and SIGKILL; without it launchd gives 5, less than a clean
stop can take. An agent installed before it gets it as
[local.md](deploy/local.md#a-60-second-stop-for-an-existing-agent) shows.
It checks the configuration first and refuses an existing plist. If loading
fails it removes the plist. After loading it waits 2 seconds and reports
`running: true` only if `launchctl print` shows the first start still running.
Otherwise it fails with `launchd.not_running` and keeps the loaded agent, so
read its log (a taken port is the usual cause), fix it and `launchctl kickstart
-k`, or uninstall. `mandalore server uninstall-launchd [--label LABEL]`
asks, then runs `launchctl bootout` and removes the plist; if the agent stays
loaded it keeps the plist. Both answer No unless you type `y`, and print a JSON
result. [local.md](deploy/local.md#3-run-it-as-a-service) walks through it.
The plist never carries a secret. A configuration with a `backup` section
needs `--secrets-wrapper PATH`: an executable you own, writable by nobody
else, that puts the two variables `identity_env` and `signing_key_env` name in
the environment and then runs its arguments. The plist runs the wrapper with
`mandalore serve --config FILE` as its arguments. For example, with the
secrets in the login keychain (the item names are yours to choose):

```sh
#!/bin/sh
set -e
MANDALORE_BACKUP_IDENTITY=$(security find-generic-password -w -s mandalore-backup-identity)
MANDALORE_BACKUP_SIGNING_KEY=$(security find-generic-password -w -s mandalore-backup-signing-key)
export MANDALORE_BACKUP_IDENTITY MANDALORE_BACKUP_SIGNING_KEY
exec "$@"
```

Any secret store's command works the same way. The server takes the values
out of its environment once it has loaded them. The wrapper and each folder
above it must also carry no ACL entry that allows anyone a write-class right
(write, append, delete, add_file, add_subdirectory, delete_child, writeattr,
writeextattr, writesecurity or chown), as `ls -le` shows them; deny entries,
such as a home folder's `group:everyone deny delete`, are fine. A remote
destination's credentials come through the wrapper the same way.

### Docker

`packaging/server/Dockerfile` builds a two-stage image: a static
(`CGO_ENABLED=0`) `mandalore` on Debian slim with `git` and `openssh-client`
(`git` and `signet2` adoption sources are fetched with Git) and `curl`. It runs as UID and
GID 10001, reads `/config/server.json` and keeps state in `/state`. Its `HEALTHCHECK` fetches `/healthz` from inside the
container. Releases don't publish an image yet ([#188](https://github.com/acoz-labs/mandalore/issues/188)),
so build it from a checkout of the release tag. The build compiles `mandalore`
from that source; `VERSION` stamps its version. The v4.1.0 tag below builds
the 4.1.0 server.

```sh
git clone --branch v4.1.0 https://github.com/acoz-labs/mandalore.git
cd mandalore
docker build -f packaging/server/Dockerfile --build-arg VERSION="$(cat VERSION)" -t mandalore-server .
docker run -d --name mandalore --restart unless-stopped --read-only --tmpfs /tmp \
  -v /example/mandalore/config:/config:ro -v mandalore-state:/state \
  -p 127.0.0.1:8730:8730 mandalore-server
```

- Paths in the configuration are container paths: `state_dir` and every signet
  `database` live under `/state` (for example `/state/server` and
  `/state/server/signets/primary/signet.db`). Mount each backup destination
  and the spool too, and pass the backup secrets into the container's
  environment from a secret store.
- To reach it from the host, listen on `0.0.0.0:8730` inside the container and
  publish the port on the host's loopback only. `loopback-trust` then reaches
  only processes inside the container, so a published server uses OAuth.
- `pages_url` isn't for the container image. `pages_listen` is a loopback port
  inside the container, so publishing it with `-p` reaches nothing. Run the
  `mandalore` binary on the machine instead. Don't join a Tailscale container to
  Mandalore's network: by default it gives the tailnet MCP with no token.
- `/state` must be writable by UID 10001. A named volume is, from the image; a
  bind mount needs `chown 10001:10001`. SQLite needs a local filesystem behind
  `/state`, not a network share.
- For a source fetched over SSH, on the host make the deploy key owned by UID
  10001 with mode `0600` or `0400`, and its known-hosts file owned by UID 10001
  (or root) and not group- or world-writable; bind-mount both read-only (for
  example `-v /example/mandalore/ssh:/ssh:ro`) and point the source's
  `ssh_key_file` and `ssh_known_hosts` at them. The root filesystem is
  read-only and `/state` is refused for them, so there is nowhere in the
  container to fix a mount's owner or mode.
- Run admin commands in the container:
  `docker exec mandalore mandalore server status --config /config/server.json`.

`packaging/server/smoke-test.sh IMAGE` checks an image with a synthetic signet
in throwaway volumes: the health check, `/healthz`, MCP `tools/list` through
`loopback-trust` via `docker exec`, a non-root UID and a read-only `/config`.

## Commands that only report

These commands never change a database file or a `-wal` that has content, and never
create or upgrade a database, whether or not a server runs:

- `server status` (each `signet.db`, and `upkeep.db`), `server clients list`
  (`server.db`), `adopt list` and `upkeep changes`;
- `call` with an operation that only reads;
- `signet check`, `signet export`, `eval --signet`, `eval replay` and `migrate verify`.

`backup drill` treats the live `signet.db` the same way, but writes its result to
`upkeep.db`, and can write that file's leftover `-wal` into it.

**An empty `-wal` and a `-shm` may appear or change** beside a database they read.
Neither holds a save. In a folder a command can't write to, or on a full disk, it may
fail and ask for a copy in another folder; it changes nothing then either.

**After a crash or a kill,** the newest saves can be only in the `-wal`. With no server
running, a command reads them too, but first checks whether that log belongs to the
file beside it:

- **It belongs:** the result includes the log, with no warning.
- **It belongs to another file, or the database file was replaced:** the command
  refuses, reports nothing and exits nonzero. `server status` checks every database
  first, then names each one it refuses.
- **The command can't tell, or can't read the whole log:** it reports and exits 0, with a
  warning on stderr and in the JSON's [`warnings`](interface.md#warnings). Commands given
  only a file's path always warn beside such a log, since the server's record of its files
  is found through the configuration. The other commands can warn too after a kill during a
  stop, as the stop copies the log into the file: the file is then whole only with its log.

[Before a start](#before-a-start-whose-write-ahead-log-is-it) says what to do when a
message sends you there. Two warnings don't always mean lost saves. One says that the end
of the log can't be read: a crash in the middle of a save leaves it so, and so does a
large save that was rolled back. The other says that the log is damaged: a kill in the
middle of a save can rarely leave it so, and a power cut can leave the pages of a save
that never completed out of order.

An older schema is refused: start the server on this version, which upgrades it and
keeps a copy first.

What these checks don't see:

- `server status` never opens `server.db`. A running server checks that file for it, but
  with no server running a clean status says nothing about the file's log. `server clients list` checks it.
- A copy put back with `cp` onto the old file keeps its file number. For `server.db` and
  `upkeep.db` it always passes as the old file. For `signet.db` it is refused when it
  lacks a save, but passes when it lacks only adopted items, the server's own upkeep, or
  part of what one write made.
- A log cut exactly between two saves looks whole.
- An empty file put at the path in the instant between the check and SQLite's open makes
  SQLite delete the `-wal`.
- A server in a virtual machine, such as Docker on macOS, doesn't show, and neither do the
  arguments of another user's server. The commands then check the log as if none ran, and
  may warn needlessly.
- A program run as `NAME serve` that has the database open counts as a server.

## Admin commands

The admin commands read and write `server.db`; a running server sees their
changes on its next request. `server status` and `server clients list` [only
report](#commands-that-only-report).

- `mandalore server status --config FILE` validates the configuration and
  checks that each signet's `database` holds its `signet_id`, then reports, for each signet and for `server`, its backup stream at each
  destination: `state` (`shipped`, `pending` or `failing`), `last_segment`,
  `last_snapshot` and `last_drill`. Each signet also lists its adoption
  sources with their item counts and latest runs. Each entry's
  `health` lists its [upkeep checks](#upkeep-and-health). It reads
  `upkeep.db`, [asks the running server to check its
  files](#how-server-status-checks-the-files), and touches no destination. Before
  the first start the streams are empty, and the only check is a `database files`
  row that says the files weren't checked.
- `mandalore server canon refresh` is retired: it answers `input.invalid`
  ([Foundlings](#foundlings)); a canon adoption source is pulled every
  `canon_refresh_minutes`.
- `mandalore server migrate preflight|retire` checks and retires 1.x clones;
  see [migration-2.0.md](migration-2.0.md).
- `mandalore server install-launchd|uninstall-launchd` adds or removes the
  macOS launchd agent; see [launchd](#launchd).
- `mandalore server owner enroll --config FILE [--replace]` prints the one-time
  owner passkey enrollment link (see [Owner approval](#owner-approval)).
- `mandalore server clients list --config FILE [--format json|text]` lists one
  entry per installation, and one per pending client: client ID, installation
  ID, label, hint, name, kind, status (`approved`, `expired` or `pending`),
  registered, first seen, last used, redirect URIs, grants per signet and live
  tokens. Installations of a metadata-document client share its client ID.
  `--format text` prints the same fields as one block per entry; the default
  is the JSON envelope.
- `mandalore server clients label --config FILE --installation ID TEXT` sets
  the owner's label for an installation, such as `Work laptop`; an empty
  `TEXT` (`""`) removes it. A label is plain text of at most 64 characters,
  trimmed, with no control or formatting characters. Only someone who can run
  admin commands against `server.db` can set one; no HTTP path changes it.
- `mandalore server clients prune --config FILE` removes every `expired`
  installation now and lists their IDs. A client left with no installation goes
  with them once its registration is a day old.
- `mandalore server clients revoke --config FILE --installation ID` removes one
  installation, its grants and its tokens; other installations of the client
  keep working. `--client ID` instead removes the client and every
  installation of it, and says how many. Either way the revoked installation's
  next MCP call gets `401 invalid_token` and its refresh `400 invalid_grant`,
  so it authorizes again, which needs the owner's passkey and consent. The
  device record stays in the signet's provenance; a DCR client revoked by
  `--client` must register again.
- `mandalore server clients set-scope --config FILE --installation ID --scope
  read|read-write [--signet SLUG]` changes one installation's grant on one
  signet, or on every signet it holds; `--client ID` changes every installation
  of the client. Live tokens never exceed the new grant or the scope they were
  issued with, and a refresh keeps that scope, so a wider grant gives live
  tokens back at most what an earlier narrowing took. A DCR installation gets
  a wider grant in full from its next authorization. A metadata-document
  installation, new or migrated, never does: its next authorization is a new
  installation, whose scope the owner picks on the consent page.

### Telling installations apart

Each installation shows three things that tell it apart from others of the
same client:

- **Hint**: the first 120 characters of the `User-Agent` of the browser that
  approved it on the consent page, with control and formatting characters
  removed, such as the browser and operating system. It changes when a DCR
  installation is approved again. No IP address or other network detail is
  stored.
- **Last used**: the last token issue or refresh, or authenticated MCP
  request. An MCP request saves it only when the stored time is at least a
  minute old, so it is accurate to a minute and costs at most one state write
  per installation per minute. If the save fails, the request still succeeds,
  the server logs it, and a request a minute later tries again.
- **Label**: the owner's own name for it, from `server clients label`.

To find which installation is which machine before revoking or narrowing one:

1. Run `mandalore server clients list --config FILE --format text` and note
   each installation's last used.
2. On the machine, call any Mandalore tool, such as a recall, at least a
   minute after its previous call, so the save isn't skipped. Keep other
   machines idle meanwhile, or note which installations moved together.
3. List again. The installation whose last used moved is that machine; label
   it with `server clients label --installation ID TEXT`. A new sign-in by a
   metadata-document client creates a new installation instead, whose first
   seen is the sign-in.

Installations migrated by 2.0.2 have no hint, and first seen is the same for
all of a client's. Label them the same way, one machine at a time: call from
the machine, see whose last used moved, and label it. An `expired` migrated
installation has no live token, so no machine uses it; prune it.

### Upgrading OAuth state from 2.0.1

This applies to 2.x, which kept its OAuth state in `state_dir/oauth.json`;
3.0 takes that state from a 2.x server through `migrate from-2x`.
2.0.0 and 2.0.1 kept one grant per `client_id`. 2.0.2 migrates
`oauth.json` when it first reads it, with no new sign-in or consent:

- A DCR client with a grant becomes one installation holding its grants and all
  its tokens. It keeps skipping the consent page when it authorizes again.
- A metadata-document client with a grant becomes one installation per live
  token family, each with the client's grant, since 2.0.1 didn't record which
  installation was approved with which scope. Each keeps working and
  refreshing; narrow or revoke them one at a time afterwards. A document client
  with no live tokens has nothing to migrate, and its next sign-in needs
  consent, as every new installation's does.
- First seen is the client's registration time for migrated installations,
  and last used is the family's last token issue. They have no hint; see
  [Telling installations apart](#telling-installations-apart) to label them.
- A document-client family whose tokens have all expired, but are still in
  the file, becomes an `expired` installation, which `server clients prune`
  removes.

Installation IDs of migrated state derive from the client and family, so
`server clients list` shows the same IDs before and after the server first
saves the file. Every save also keeps each client's widest grant in the 2.0.1
field, so a rollback to 2.0.1 keeps every live token and returns to its
per-client consent. Upgrading again after 2.0.1 has rewritten the file
migrates it again.

## Read cache

The server is each signet's only writer, so it keeps the validated revision graph
and per-revision term index in memory between writes; every write drops them.
A write by another process, such as an admin command, changes the database's
version, which the server notices on its next read. On a synthetic 1,000-record signet, `memory_context` measures about 7 ms
p95 between writes (about 15 ms on the 254-record selection evaluation) and
about 165 ms p95 on the first call after a write, on a development laptop,
against a 300 ms target. On a plain build `bin/ci` asserts
the 300 ms bound between writes and a 1 s regression tripwire after a write; the
race detector slows the post-write path about fivefold. These figures were
measured on 2.x checkouts.
