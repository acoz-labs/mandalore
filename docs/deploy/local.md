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
MCP or page request on `listen` that carries proxy forwarding headers.

**If Tailscale runs on this machine,** `tailscale status --json` must show
`"TUN": true`. If it shows `false`, every device your tailnet policy lets reach
`listen`'s port can use memory with no token. Don't use `loopback-trust` there;
[use OAuth](#7-switching-to-oauth).

`public_url` is `http://localhost:8730` because the owner's pages need a
passkey, and a passkey needs a host name. With `http://127.0.0.1:8730` the
server still serves MCP, but no page opens. MCP works on both names.

To use OAuth instead, see [Switching to OAuth](#7-switching-to-oauth).

## 3. Run it as a service

On macOS, install a launchd agent:

```sh
mandalore server install-launchd --config ~/.config/mandalore/server.json
```

It prints the plist, then asks before writing it to
`~/Library/LaunchAgents/dev.acoz.mandalore.server.plist` and loading it with
`launchctl bootstrap`. The agent runs `mandalore serve --config FILE` from the
executable you ran, with `RunAtLoad` and `KeepAlive`, so launchd starts it at
login and restarts it if it exits, and `ExitTimeOut` 60, so a stop gets 60
seconds to finish cleanly before launchd kills it. Logs go to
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
`launchctl kickstart -k gui/$(id -u)/dev.acoz.mandalore.server`. If you run
`mandalore serve` without launchd, wait for the old process to exit before you
start the new one.

### A 60-second stop for an existing agent

An agent installed by an earlier version has no `ExitTimeOut`, so launchd gives
a stop 5 seconds before SIGKILL, and a clean stop can take about 20. launchd
reads the setting only when it loads the agent. After upgrading the binary,
with the agent's label in place of `dev.acoz.mandalore.server` if it was
installed with `--label`:

1. Check that the server is healthy: `/healthz` isn't `fail`, and
   `mandalore server status` shows each `database files` row as `ok`. If one
   says `fail`, follow [A deleted or replaced write-ahead
   log](../server.md#a-deleted-or-replaced-write-ahead-log) first. If one says
   `warn`, the files weren't checked for the answer. That is normal here when the
   running server is an older version, or when `state_dir`'s path is too long for
   a socket: go on if the row says "no server answered" or names the length, and
   that its last check, a few minutes ago at most, found no change.
2. Note the agent's options: `plutil -p
   ~/Library/LaunchAgents/dev.acoz.mandalore.server.plist` shows its
   `ProgramArguments` (`--config`, and `--secrets-wrapper` if it has one).
3. Replace the agent: `mandalore server uninstall-launchd [--label LABEL]`,
   then `mandalore server install-launchd` with those options (and `--label
   LABEL`). Or add the key in
   place and reload it:

   ```sh
   plist=~/Library/LaunchAgents/dev.acoz.mandalore.server.plist
   plutil -insert ExitTimeOut -integer 60 "$plist"
   launchctl bootout gui/$(id -u)/dev.acoz.mandalore.server
   while launchctl print gui/$(id -u)/dev.acoz.mandalore.server >/dev/null 2>&1; do sleep 1; done
   launchctl bootstrap gui/$(id -u) "$plist"
   ```

   `bootout` returns before the agent is gone, and a `bootstrap` before then
   fails with `5: Input/output error`; the loop waits for it.

4. Check: `launchctl print gui/$(id -u)/dev.acoz.mandalore.server | grep
   "exit timeout"` shows 60.

The stop in step 3 still has the old 5-second limit; sending SIGTERM first
doesn't help, since `KeepAlive` starts the server again at once. On a healthy
server a SIGKILL there loses no acknowledged save, only the last backup upload,
and the next start takes a fresh snapshot.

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

From 3.7, chain codes, files and the Creed page open in your browser
behind your passkey, while agents keep working without a token. With the
server running:

1. Run `mandalore server owner enroll --config ~/.config/mandalore/server.json`
   and open the link it prints within 10 minutes. It saves a passkey for
   `localhost` and signs you in for 12 hours.
2. Open the link an agent gives you (`http://localhost:8730/c/…`). Signed out,
   it shows the sign-in page first.

Until then, a tool result with a page link also carries a `link_note` saying
what is missing.

**Run only servers you trust on `localhost`.** Browsers send a `localhost`
cookie to every port, so any local server you open in the same browser
receives your owner session. With it, that server can open your chain
codes and files as you until the session ends. To end
every session, run `mandalore server owner enroll --replace --config FILE` and
open the link it prints: registering the new passkey ends them.

**Check that nothing else listens on the port.** A browser can resolve
`localhost` to `::1` before `127.0.0.1`. Mandalore listens only on
`127.0.0.1`, so another program on port 8730 of `::1` would receive your link,
your session and your enrollment link. This should list only Mandalore. Use
`sudo`: without it, macOS leaves out other accounts' programs, so the check
can pass while one of them holds the port.

```sh
sudo lsof -nP -iTCP:8730 -sTCP:LISTEN
```

## 6. Open the pages from another device

From 3.8, your pages can open at one private HTTPS address, such as a
Tailscale Serve name, behind your passkey. MCP stays on loopback without a
token and has no route at that address. Skip this section if you open pages only
on the server's machine.

**Check how Tailscale runs first:** `tailscale status --json` must show
`"TUN": true`. If it shows `false`, Tailscale is in userspace mode, as its
container image is by default. Every device your tailnet policy lets reach
`listen`'s port can then use memory with no token and no passkey, even without
Serve. Don't run `loopback-trust` beside it.

`pages_url` isn't for the container image. `pages_listen` is a loopback port
inside the container, so publishing it with `-p` reaches nothing. Run the
`mandalore` binary on the machine instead. Don't join a Tailscale container to
Mandalore's network: by default it gives the tailnet MCP with no token.

**Before you start:**

- **Serve nothing else at this name.** Browsers send your session cookie to
  every port of a host name, so any other HTTPS service at
  `HOST.TAILNET.ts.net` can use your session until it ends. A service on
  another path of the address is worse: its pages can act as you. Look at what
  the machine already serves first.
- **Never use Tailscale Funnel**, which puts the address on the public
  internet.
- **A push client or monitor that reaches this server through a proxy** stops
  working: with these settings on, relayed `/healthz` and `/ingest/` requests
  get 404. Point it at `http://127.0.0.1:8730` directly first.
- Tailscale's HTTPS certificates publish the machine's name in public
  certificate logs.

### Turn it on

1. Add both settings to `server.json`, keeping `public_url` as it is:

   ```json
   "pages_url": "https://HOST.TAILNET.ts.net",
   "pages_listen": "127.0.0.1:8731"
   ```

   Write your machine's real name, in lower case, with no slash at the end.
   `pages_listen` is a second loopback port that serves only the owner's
   pages and sign-in. Pick one nothing else uses.
2. Restart Mandalore.
3. Start Serve, in HTTPS mode, pointed at `pages_listen`:

   ```sh
   tailscale serve --bg --https=443 http://127.0.0.1:8731
   ```

   `--bg` keeps it running after you close the terminal. Tailscale says it also
   comes back after a reboot; we haven't tested that. Without `--bg`, Serve runs
   until you press Ctrl-C.

   **Never use `--tcp` or `--tls-terminated-tcp`, and never point Serve at
   `listen`.** A TCP forward to `listen` (`8730` here) lets every device that
   can reach the address read your memory, and write it if `local_scope`
   allows, with no token and no passkey. Mandalore can't tell such a request
   from a local one.
4. Check it, with `listen`'s port in the `Host` header:

   ```sh
   curl -s -o /dev/null -w '%{http_code}\n' -H 'Host: localhost:8730' \
     https://HOST.TAILNET.ts.net/healthz
   ```

   **It must print 404. If it prints anything else, stop Serve at once.** 200
   means your memory is open to the tailnet, and 000 can mean the same through
   `--tcp`. If it runs in a terminal, press Ctrl-C. Otherwise, run the command
   you started it with again, with `off` in place of the target; `--https=443 off`
   doesn't stop a `--tcp` forward. If you're not sure, `tailscale serve reset`
   clears everything this machine serves in the background. Then check that the
   address refuses connections, as in
   [turning it off](#stopping-restarting-and-turning-it-off).

   The check covers only the address it calls. Forward no other port to
   `listen`: each would need its own check.
5. Run `mandalore server owner enroll --config FILE` and open the link it
   prints within 10 minutes, on the device you want to use. A passkey works
   only at the address it was enrolled for, so the one for `localhost` doesn't
   work here. Without `--replace` it is kept, for when you turn this off.

The first page can take most of a minute while Tailscale gets the certificate.
Each device needs a passkey it can use: one that syncs to it, or its own from
another `owner enroll`.

**Pages then open only at `pages_url`.** On the server's machine,
`http://localhost:8730/c/…` goes there. A `localhost` link in an old chat
doesn't work on another device; ask the agent for the link again. If Serve is
down, no page opens anywhere, and agents are unaffected.

### What other devices can reach

Anyone your tailnet lets reach the address can see the sign-in and enrollment
pages and your passkeys' credential IDs, which aren't secret and don't sign
anyone in. They can't see chain codes, titles, files or whether a link is real. A
peer who keeps starting sign-ins can stop you signing in; sessions already
signed in keep working. A peer can also load the server with requests, which can
slow or interrupt your agents, since they use the same process. The remedies for
both are your tailnet's access rules and stopping Serve.

### Stopping, restarting and turning it off

- **Before removing the settings, or leaving Mandalore stopped,** stop Serve
  first. Otherwise another program on the machine can take the port, answer at
  your address and receive your session.
- **For a restart, an update or a reboot,** Serve can stay up. Afterwards,
  check that Mandalore is running and a page opens. Only a restart of Mandalore
  has been tested.
- **If Mandalore won't start and names `pages_listen`,** another program has
  the port and may be answering at your address. Stop Serve at once, and find
  that program before starting again. If you opened a page meanwhile, run
  `mandalore server owner enroll --replace --config FILE` once Mandalore and
  Serve are back, and open the link: registering the new passkey ends every
  session.

To turn it off:

1. Stop Serve: `tailscale serve --https=443 off`, or Ctrl-C if you started it
   without `--bg`.
2. Check that the address no longer answers. With Mandalore still running,
   `curl https://HOST.TAILNET.ts.net/owner/enroll` must fail to connect. An
   error page is still an answer: 502 means Serve is up and Mandalore isn't.
   Don't go by Tailscale's status commands. `serve status` says "No serve
   config" while Serve runs in a terminal, and `funnel status` also lists a
   Serve that only your tailnet can reach.
3. Remove both settings and restart. Pages are on `localhost` again, if
   `public_url` names it. Sign in with the passkey enrolled there; if you never
   enrolled one, or used `--replace` since, run `owner enroll` again.

## 7. Switching to OAuth

Drop `auth` and `local_scope`, and `pages_url` and `pages_listen` if you set
them (stop Serve first), keep `public_url` on `http://localhost:8730`,
and restart. Enroll the owner as above if you haven't. Every client then needs
the owner's approval, at `http://localhost:8730/mcp`.

Your passkey for `localhost` carries over, and so does a session signed in
there, which can now approve clients. One from `pages_url` doesn't. If another local server may have received your session,
enroll with `--replace` before you switch. Do the same right after moving the
server's state to an https address: a session taken on `http://localhost`
keeps working there until it expires.
[The session cookie](../server.md#the-session-cookie) covers the risk of OAuth
on `http://localhost`.
