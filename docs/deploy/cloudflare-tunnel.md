# Cloudflare Tunnel in front of a home server

> This describes the unreleased 3.0 server on `main`. For 2.5.1, see the
> [2.x branch's Cloudflare Tunnel guide](https://github.com/acoz-labs/mandalore/blob/2.x/docs/deploy/cloudflare-tunnel.md).

A home [Mandalore server](../server.md) listens on loopback, and `cloudflared` on
the same host carries `https://memory.example.com` to it. Nothing is exposed
through the router, and the server's own OAuth and owner passkeys protect it
([2.0 design](../design/2.0.md), sections 2 and 7). Cloudflare is a deployment
choice, not a code dependency. Replace `memory.example.com` with your own host
name throughout.

## 1. Configure the server

```json
{
  "listen": "127.0.0.1:8730",
  "public_url": "https://memory.example.com",
  "state_dir": "/example/mandalore/state",
  "owner": {"name": "Owner"},
  "signets": [
    {"slug": "primary",
     "database": "/example/mandalore/state/signets/primary/signet.db",
     "signet_id": "signet-example"}
  ],
  "backup": {
    "spool_dir": "/example/mandalore/spool",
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

- Each signet is a `signet.db` ([A new signet](../server.md#a-new-signet), or
  [Moving from 2.x](../server.md#moving-from-2x)). `backup` ships every
  database, encrypted, to its destinations; the secrets come from the
  environment variables it names ([Backup](../server.md#backup)). The
  recipients and the key are placeholders for your own.
- `public_url` is the origin clients use. It is the OAuth issuer and the
  passkey origin, and the server answers only requests whose `Host` is its host
  name (or a loopback name on the listen port), so `cloudflared` must pass the
  original `Host` through. It does by default; don't set `httpHostHeader`.
- `auth` stays at its default, `oauth`. `loopback-trust` is refused with a public
  URL, because every tunnelled request arrives from loopback.
- Run the server as a service: `mandalore server install-launchd` on macOS (see
  [local.md](local.md#3-run-it-as-a-service); the backup secrets come through
  `--secrets-wrapper`), or the
  [Docker image](../server.md#docker) with `"listen": "0.0.0.0:8730"` and
  `-p 127.0.0.1:8730:8730`.

## 2. Create the tunnel

With a locally managed tunnel:

```sh
cloudflared tunnel login
cloudflared tunnel create mandalore
cloudflared tunnel route dns mandalore memory.example.com
```

`~/.cloudflared/config.yml`:

```yaml
tunnel: TUNNEL-UUID
credentials-file: /example/cloudflared/TUNNEL-UUID.json
ingress:
  - hostname: memory.example.com
    service: http://127.0.0.1:8730
  - service: http_status:404
```

Run it with `cloudflared tunnel run mandalore`, or install it as a service with
`cloudflared service install`. A dashboard-managed tunnel works the same way:
create a tunnel under Zero Trust, Networks, Tunnels, then add a public hostname
`memory.example.com` with service type `HTTP` and URL `127.0.0.1:8730`.

## 3. Enroll the owner and check it

```sh
mandalore server owner enroll --config /example/mandalore/server.json
curl https://memory.example.com/.well-known/oauth-authorization-server
```

Open the enrollment link on the device that will hold the owner passkey (it
works once, for 10 minutes). The metadata request should return JSON whose
`issuer` is `https://memory.example.com`. Then add `https://memory.example.com/mcp`
as a connector in Claude, or as the Claude plugin's server URL; with several
signets each is at `/s/<slug>/mcp`. With both, deny the connector in Claude Code
([plugin and connector together](../../plugins/claude/README.md#plugin-and-connector-together)).

## 4. Edge rules

The server's paths fall into these groups:

| Paths | Who calls them | Protection |
| --- | --- | --- |
| `/authorize`, `/consent`, `/owner/*`, `/.well-known/*` | The owner's browser, and clients reading metadata | Owner passkey and session |
| `/creed`, `/p/*`, `/b/*`, `/h/*`, `/c/*` (3.0) | The owner's browser: the Creed page, puck pages, stored files, the pages' assets and chain-code pages | Owner passkey and session |
| `/ingest/*` (3.0) | Clients pushing to adoption sources | The source's ingest token |
| `/mcp`, `/s/<slug>/mcp`, `/token`, `/revoke` | Claude's servers and Claude Code | OAuth bearer tokens and codes |
| `/register` | Clients using dynamic registration, such as claude.ai | Nothing grants access before the owner approves, but anyone can use up the server's shared registration budget: allow it only from the clients that need it (rule 2) |
| Anything else, including `/healthz` | Nobody from outside | None needed: block it |

`/healthz` answers loopback peers, and through the tunnel every request comes
from loopback, so block it at the edge.

Set up these rules:

1. **Block unknown paths.** A WAF custom rule (Security, WAF, Custom rules)
   with action Block:

   ```
   http.host eq "memory.example.com" and not (
     http.request.uri.path in {"/authorize" "/consent" "/token" "/revoke" "/register" "/mcp" "/creed"}
     or starts_with(http.request.uri.path, "/owner/")
     or starts_with(http.request.uri.path, "/p/")
     or starts_with(http.request.uri.path, "/b/")
     or starts_with(http.request.uri.path, "/h/")
     or starts_with(http.request.uri.path, "/c/")
     or starts_with(http.request.uri.path, "/ingest/")
     or starts_with(http.request.uri.path, "/.well-known/")
     or (starts_with(http.request.uri.path, "/s/") and ends_with(http.request.uri.path, "/mcp"))
   )
   ```

2. **Allow `/register` only from Anthropic.** For a Claude-only deployment,
   which is what 2.0 supports, add a second WAF custom rule with action Block:

   ```
   http.host eq "memory.example.com" and http.request.uri.path eq "/register"
   and not ip.src in {160.79.104.0/21}
   ```

   Of 2.0's clients, only the Claude app may register dynamically, and it calls
   `/register` from Anthropic's servers. Claude Code identifies itself with a
   client ID metadata document and never calls `/register`, so the rule doesn't
   affect it ([2.0 design](../design/2.0.md), section 4, "Claude Code versus
   chat"). `160.79.104.0/21` is the outbound IPv4 range Anthropic publishes for
   requests such as MCP connector calls to external servers
   ([Anthropic IP addresses](https://platform.claude.com/docs/en/api/ip-addresses);
   the design's section 7 cites the same range).
   Anthropic says it won't change without notice, but it can change: check
   that page when you set this up and when Anthropic announces a change.

   If another client needs dynamic registration, add its published egress
   range to the rule's `ip.src` set. If it has no fixed range, the only edge
   protection left is the optional rate limit below, and a flood can delay
   its registrations until it stops.

   The server protects itself without the rule, but the rule keeps random
   internet sources from using up its registration budget. The server allows
   10 registrations per 10 minutes from everyone together, not per address:
   behind the tunnel every request comes from `cloudflared` on loopback, and
   the server trusts no forwarded address header such as `X-Forwarded-For` or
   `CF-Connecting-IP`. Over the limit, `/register` answers 429 with
   `Retry-After`, so while a flood lasts, new registrations wait, yours
   included; within 10 minutes of it stopping they succeed again. At most 20
   registrations wait for approval at once. A new one evicts the oldest
   waiting registration, and any left expire after 24 hours, so abandoned or
   hostile registrations can't fill the server for good. A registration
   survives at least 10 minutes of a flood, longer than its consent page
   stays valid; one evicted before you approve it just registers again.
   Eviction never touches approved clients, and nothing an anonymous
   registrant does approves a client: every code still needs your passkey.

   The rule narrows who can reach `/register` to traffic from Anthropic, so
   the limit is shared with Claude accounts only. Anyone with a Claude account
   can still add your URL as a connector and register through it, but random
   internet sources can't. To clear abandoned pending registrations, list
   them with `mandalore server clients list` and remove them with
   `mandalore server clients revoke`.

   A Cloudflare rate limiting rule on `/register` counted by `ip.src` can be
   added as an extra layer. It slows a single source, but it doesn't stop
   many sources from using up the server's budget. Free counts in 10-second
   periods and Pro in periods of at most 1 minute.

3. **Leave the rest open.** Allow everyone on `/authorize`, `/consent`,
   `/owner/*` and `/.well-known/*`, and with 3.0 on `/creed`, `/p/*`,
   `/b/*`, `/h/*` and `/c/*`; the passkey protects them. Put no IP rule on `/mcp`,
   `/token` and `/revoke`; OAuth protects them. `/ingest/*` (3.0) needs a
   source's ingest token: leave it open, or limit it to your push clients'
   addresses with an `ip.src` rule.
4. **Leave HTML alone (3.0).** Turn off Rocket Loader, email address
   obfuscation and automatic analytics injection for the host. Puck pages
   run only their own script, by nonce, under a strict content security
   policy, so a feature that rewrites HTML or injects script breaks them.
   Puck pages and their event streams are sent `Cache-Control: no-store,
   no-transform`.

Don't put a managed challenge, JavaScript challenge or Bot Fight Mode in front
of `/mcp`, `/token`, `/revoke`, `/register` or `/ingest/*`: those callers are programs and can't solve
one. Caching doesn't apply, since every response is `Cache-Control: no-store`.

### Restricting by IP, and roaming devices

It's possible to allow only Anthropic's egress range (`160.79.104.0/21`) plus
your own devices. Three paths need more than that:

- **The consent page.** You approve clients from your browser, often a phone on
  cellular, which has no fixed IP. Keep `/authorize`, `/consent`, `/owner/*` and
  `/.well-known/*` open to everyone.
- **Claude Code on a Mac that moves.** It calls `/mcp`, `/token` and `/revoke` from the
  Mac's own address, which changes with the network. Leave
  those paths without an IP rule, or run Cloudflare WARP on the Macs and allow
  your WARP egress.
- **The client metadata fetch.** The server fetches Claude Code's client ID
  metadata document itself, outbound. Edge rules don't affect it.

If you still want an allowlist on `/mcp`, `/token` and `/revoke`, add it as another WAF
custom rule with action Block, after rules 1 and 2 (rule 2 already covers
`/register`):

```
http.host eq "memory.example.com"
and (http.request.uri.path in {"/mcp" "/token" "/revoke"}
     or (starts_with(http.request.uri.path, "/s/") and ends_with(http.request.uri.path, "/mcp")))
and not ip.src in {160.79.104.0/21 192.0.2.10}
```

Replace `192.0.2.10` with your devices' fixed or WARP egress addresses.

Cloudflare's dashboard labels change over time; check the menu paths above
against the current dashboard when you set this up.
