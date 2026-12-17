# Local server on a work laptop

> This describes the 3.0 server. For 2.5.1, see
> [Installing 2.5.1](../releases/2.5.1.md#installing-251).

A work laptop runs its own [Mandalore server](../server.md) on loopback. It owns
the work signet as its only writer, and Claude Code on the same laptop connects
to `http://127.0.0.1:8730/mcp`. Nothing listens beyond the laptop and no tunnel
is involved. On 3.0 a home server can't yet read the work signet as a canon
reference: canon sources are 2.x Git signets, and canon of a 3.0 signet is an
[open question](../design/3.0/08-adopting-foundlings.md#open-questions). It
never writes it.

## 1. Prepare the signet

The server serves each signet from its own `signet.db`. For a new signet,
create one with `mandalore signet create` ([A new signet](../server.md#a-new-signet));
from a 2.x server, migrate it with `mandalore migrate from-2x`
([Moving from 2.x](../server.md#moving-from-2x)). Paths under `/example/` stand
for absolute paths of your choice.

## 2. Configure the server

`~/.config/mandalore/server.json`:

```json
{
  "listen": "127.0.0.1:8730",
  "public_url": "http://localhost:8730",
  "state_dir": "/example/mandalore/state",
  "owner": {"name": "Owner"},
  "auth": "loopback-trust",
  "local_scope": "read-write",
  "signets": [
    {"slug": "work",
     "database": "/example/mandalore/state/signets/work/signet.db",
     "signet_id": "signet-example"}
  ]
}
```

Add a `backup` section to back the signet up ([Backup](../server.md#backup)).
Without one, the signet lives only on the laptop and save receipts say
`backup: "off"`.

`loopback-trust` makes every loopback request that addresses the server as
`127.0.0.1` or `localhost` the client `local`, with `local_scope`. Any process on
the laptop can use it; that is the trade-off for skipping OAuth. The server
refuses it unless both `listen` and `public_url` are loopback, and refuses any
request that carries proxy forwarding headers.

`public_url` is `http://localhost:8730` because the owner's pages need a
passkey, and a passkey needs a host name. With `http://127.0.0.1:8730` the
server still serves MCP, but no page opens. MCP works on both names.

To use OAuth instead, see [Switching to OAuth](#6-switching-to-oauth).

## 3. Run it as a service

On macOS, install a launchd agent:

```sh
mandalore server install-launchd --config ~/.config/mandalore/server.json
```

It prints the plist, then asks before writing it to
`~/Library/LaunchAgents/dev.acoz.mandalore.server.plist` and loading it with
`launchctl bootstrap`. The agent runs `mandalore serve --config FILE` from the
executable you ran, with `RunAtLoad` and `KeepAlive`, so launchd starts it at
login and restarts it if it exits. Logs go to
`~/Library/Logs/mandalore/dev.acoz.mandalore.server.log`. `--label LABEL` picks
another label, for a second server or a test. If `serve` exits on its first
start, for example because another process holds the port, install reports
`launchd.not_running` instead of success; the log says why.
With a `backup` section, add `--secrets-wrapper PATH`: your own script that
puts the backup secrets in the environment from your secret store, then runs
its arguments. The plist names only the script, never a secret
([launchd](../server.md#launchd) has an example).

```sh
launchctl print gui/$(id -u)/dev.acoz.mandalore.server   # state, pid, last exit
curl http://127.0.0.1:8730/healthz                       # ok, warn or fail
mandalore server status --config ~/.config/mandalore/server.json
```

`mandalore server uninstall-launchd [--label LABEL]` asks, then unloads the agent
and removes its plist. Logs stay. To move the executable or change the
configuration path, uninstall and install again. A new version at the same path
takes effect on the next restart:
`launchctl kickstart -k gui/$(id -u)/dev.acoz.mandalore.server`.

On Linux, run `mandalore serve` under your service manager, or use the
[Docker image](../server.md#docker). In a container, `loopback-trust` only
reaches processes inside the container, so a container on a laptop uses OAuth:
`"listen": "0.0.0.0:8730"`, `"public_url": "http://localhost:8730"`, and
`docker run -p 127.0.0.1:8730:8730`.

## 4. Connect Claude Code

Add the server to Claude Code as an HTTP MCP server, then fit it from the
Creed ([connect](../../README.md#connect)):

```sh
claude mcp add --transport http mandalore http://127.0.0.1:8730/mcp
```

With OAuth, use `http://localhost:8730/mcp`; Claude Code opens the owner sign-in
and consent page in the browser on first use.

## 5. Open the owner's pages

From 3.7, boards, chain codes, files and the Creed page open in your browser
behind your passkey, while agents keep working without a token. With the
server running:

1. Run `mandalore server owner enroll --config ~/.config/mandalore/server.json`
   and open the link it prints within 10 minutes. It saves a passkey for
   `localhost` and signs you in for 12 hours.
2. Open the link an agent gives you (`http://localhost:8730/p/…`). Signed out,
   it shows the sign-in page first.

Until then, a tool result with a page link also carries a `link_note` saying
what is missing.

**Run only servers you trust on `localhost`.** Browsers send a `localhost`
cookie to every port, so any local server you open in the same browser
receives your owner session. With it, that server can read and edit your
boards as you until the session ends, even with `local_scope: read`. To end
every session, run `mandalore server owner enroll --replace` and open the link
it prints: registering the new passkey ends them.

**Check that nothing else listens on the port.** A browser can resolve
`localhost` to `::1` before `127.0.0.1`. Mandalore listens only on
`127.0.0.1`, so another program on port 8730 of `::1` would receive your link,
your session and your enrollment link. This should list only Mandalore. Use
`sudo`: without it, macOS leaves out other accounts' programs, so the check
can pass while one of them holds the port.

```sh
sudo lsof -nP -iTCP:8730 -sTCP:LISTEN
```

## 6. Switching to OAuth

Drop `auth` and `local_scope`, keep `public_url` on `http://localhost:8730`,
and restart. Enroll the owner as above if you haven't. Every client then needs
the owner's approval, at `http://localhost:8730/mcp`.

Your passkey carries over, and so does a signed-in session, which can now
approve clients. If another local server may have received your session,
enroll with `--replace` before you switch. Do the same right after moving the
server's state to an https address: a session taken on `http://localhost`
keeps working there until it expires.
[The session cookie](../server.md#the-session-cookie) covers the risk of OAuth
on `http://localhost`.
