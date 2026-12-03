# Plan: per-source SSH identity for adopted Git sources

## Issue

Refs #364. A `git` or `signet2` source with an `ssh://` or `user@host:path`
locator fetches with a deploy key and a known-hosts file named in its
server configuration, through an SSH command the server builds and no
source content can change; without them it is refused before Git runs.

Today the runner gives SSH `core.sshCommand=ssh -oBatchMode=yes`, so
SSH reads the server user's `~/.ssh/config`, `known_hosts` and agent. A
2.x deployment that reached a private source through a host alias in that
configuration loses the source after migration.

**Design notes.** Notes 08 and 09 name no other work for this build. Both
describe the behaviour this issue replaces ("SSH in BatchMode", "a canon
source over SSH uses the server user's SSH keys, as 2.x did"), so both
change here. Note 08's open questions (more formats, topic mapping, 3.0
canon) and the build plan (note 13) name nothing about credentials.

**No schema step.** The credential kind is derived from the server
configuration and the source's locator when a status is built; nothing
new is stored in the signet.

## Files that change

**Configuration** (`internal/server/adoption_config.go`, tests in
`adopt_test.go`). `adoption.sources.<id>` gains `ssh_key_file` (a private
key) and `ssh_known_hosts` (a known-hosts file). Load refuses:

- one without the other;
- either with `https_token_env`, so a source has one credential kind;
- a path that isn't clean and absolute, or holds anything outside
  `A–Z a–z 0–9 . _ - + @ /`. That rules out spaces (a `UserKnownHostsFile`
  value is a space-separated list), `%` and a leading `~` (SSH expands
  both in these options), quotes, `$` and backslashes (the command passes
  through `sh`), and a leading `-`;
- a path inside any signet's folder, the state directory or any adoption
  root: those hold content a source or the server writes.

`local()` passes both to the adapters.

**Status and listing** (`internal/server/adopt.go`, `creed.go`). `adopt
list` items and `signet_status`'s `adoption_sources` gain:

- `credential`: `none`, `https_token` or `ssh_key`, from the locator's
  scheme and the configured settings. A source read from its configured
  `root` is `none`. A folder or push source is `none`.
- `missing_settings`: the setting names the locator needs and the
  configuration lacks, for example `["ssh_key_file", "ssh_known_hosts"]`
  for an SSH locator with neither. Omitted when empty.

Neither ever carries a path, a variable's value or key material. This is
how the refusal names the missing setting to callers: the run itself still
records the generic `source.unavailable`, and the log has the detail.

**The SSH command** (new `internal/adoption/ssh.go`, and `pull.go`'s
`Local`). Built only from the two configured paths, in this order,
each argument single-quoted for the `sh` Git runs it through:

```
ssh -F /dev/null -i KEY
    -o IdentitiesOnly=yes -o IdentityAgent=none -o PubkeyAuthentication=yes
    -o PasswordAuthentication=no -o KbdInteractiveAuthentication=no
    -o BatchMode=yes -o StrictHostKeyChecking=yes
    -o UserKnownHostsFile=KNOWN_HOSTS -o GlobalKnownHostsFile=/dev/null
    -o UpdateHostKeys=no -o CheckHostIP=no -o VerifyHostKeyDNS=no
    -o ProxyCommand=none -o ProxyJump=none -o PermitLocalCommand=no
    -o ControlMaster=no -o ControlPath=none -o ForwardAgent=no
    -o ForwardX11=no -o ClearAllForwardings=yes -o ConnectTimeout=30
    -o LogLevel=ERROR
```

`-F /dev/null` means SSH reads neither the user's nor the system's
configuration, so no `Include`, `Match exec`, `ProxyCommand` or
`LocalCommand` from either applies. The explicit options repeat the safe
defaults so that no future config file could matter. SSH refuses an
option it doesn't know, so an OpenSSH too old for one fails closed, as
`source.unavailable`.

Before every SSH fetch the adapter checks, and refuses with the setting's
name in the log:

- the key and known-hosts paths resolve (following symlinks, so a mounted
  secret's link works) to regular files outside the server's directories
  and adoption roots, checked again on the resolved path;
- the key is readable by its owner only (`mode & 077 == 0`): SSH itself
  ignores such a key and fails with an authentication error, which is what
  the issue wants replaced by a clear refusal;
- the known-hosts file isn't group- or world-writable (`mode & 022 == 0`),
  since anyone who can write it can add a host key;
- both are at most 1 MiB.

**The Git runner** (`gitrun.go`, `git.go`).

- `protocol.ssh.allow` becomes `never` on every call except an SSH
  locator's fetch, and `ssh` leaves `GIT_ALLOW_PROTOCOL` likewise. An HTTPS
  fetch or a local read can't start SSH at all.
- The SSH fetch gets the built command as `GIT_SSH_COMMAND` in its
  environment, not in arguments, plus `-c ssh.variant=ssh`. The fixed
  `-c core.sshCommand=…` flag becomes a command that refuses
  (`core.sshCommand=false`), so if the environment entry were ever lost,
  Git still runs no SSH that uses the user's identity.
- The environment drops every inherited `SSH_*` variable
  (`SSH_AUTH_SOCK`, `SSH_ASKPASS`, `SSH_ASKPASS_REQUIRE`), not just
  `SSH_ASKPASS`. Inherited `GIT_*` variables (`GIT_SSH`,
  `GIT_SSH_COMMAND`, `GIT_SSH_VARIANT`) are already dropped.
- The adapter checks the locator with `CheckLocator` again before any
  fetch. Only `adopt add` checks it today, and a signet can also arrive by
  import or migration. A host or user beginning with `-` is refused there,
  and Git refuses one too.
- An SSH locator with no SSH settings is refused before the stage is made:
  log `adoption source <id>: an ssh locator needs ssh_key_file and
  ssh_known_hosts`, run error `source.unavailable`.
- Git's stderr (which carries SSH's) has the two configured paths replaced
  by the setting names before it reaches the log.

**The Git version** this relies on: `GIT_SSH_COMMAND` overrides
`core.sshCommand` even when the latter is given with `-c`;
`ssh.variant=ssh` makes Git pass `-p PORT` and `-o SendEnv=GIT_PROTOCOL`
the OpenSSH way; `protocol.ssh.allow=never` and `GIT_ALLOW_PROTOCOL`
without `ssh` each stop an SSH fetch ("transport 'ssh' not allowed").
Checked by hand on Git 2.47.3 (trixie, the image and the development
container) and 2.56.0; all of these predate the 2.44 floor (`ssh.variant`
2.16, `GIT_SSH_COMMAND` 2.3). The SSH test rows below exercise each again
on whatever Git `bin/ci` runs.

**Development container** (`Dockerfile.dev`). Installs `openssh-client`
explicitly (the base image has it today, unasked) and sets
`MANDALORE_DISPOSABLE_HOME=1`, which the rows that write into the real
home directory require (see Proof).

**Docs.**

- `docs/server.md`: the two settings in the configuration table and the
  Adoption section; `credential` and `missing_settings` in the
  `signet_status` table.
- Note 08: a build-decision bullet, "SSH credentials", replacing "SSH in
  BatchMode" in "One Git runner".
- Note 09: "Local paths and credentials" says a canon source over SSH
  needs `ssh_key_file` and `ssh_known_hosts`.
- `docs/releases/3.0.0.md`: the image bullet mounts the key and
  known-hosts files instead of `~/.ssh`; a new owner step, "SSH sources",
  says a migrated SSH source needs both settings before it syncs (the key
  owner-readable only, the host's key in the known-hosts file, written
  with `ssh-keyscan` and checked against the host's published
  fingerprint), shows `missing_settings` until then, and no longer uses
  `~/.ssh/config`, the agent, `GIT_SSH_COMMAND` or `core.sshCommand`.
- `docs/repository.md`: OpenSSH reads `~/.ssh/config` and `known_hosts`
  from the password database's home, not `$HOME`, so tests can't plant
  them in a temporary home; the rows that need them run only where
  `MANDALORE_DISPOSABLE_HOME=1`.

No `VERSION` or plugin change: this is part of the unreleased 3.0.0.

## Order of work

1. This plan, alone, as a draft PR.
2. The test SSH server (`internal/adoption/sshserver_test.go`), with no
   production change: `golang.org/x/crypto/ssh` (already a direct
   dependency) on `127.0.0.1` at a free port, an ed25519 host key, one
   authorized client key, `exec` of `git-upload-pack '<path>'` mapped to a
   test repository, `env` accepted for `GIT_PROTOCOL`, and a record of
   every connection and the key each authenticated with. Failing rows for
   acceptance 1–3 that show the current behaviour.
3. Configuration, `Local`, and the status and list fields.
4. The SSH command, the file checks, the runner changes; the rows pass.
5. The hostile table, the positive controls and the guard mutations.
6. Docs, then the self-review and the fresh-context attacker pass; fixes.
   The PR leaves draft.

## Risks

- **A deployment that reached SSH sources through `~/.ssh` stops reaching
  them** until both settings are set. That is the change. The release
  notes carry the step, and `missing_settings` names it in
  `signet_status`.
- **Mounted secrets are often symlinks or root-owned `0444` files.** A
  symlink is followed and its target checked; a `0444` key is refused (SSH
  accepts one it doesn't own, so ours is stricter). The release notes say
  to copy it to an owner-only file.
- **The path character set refuses some real paths** (spaces). The
  refusal says which characters are allowed; a symlink with a plain name
  is the workaround.
- **Shell quoting.** Git runs `GIT_SSH_COMMAND` through `sh -c`. The
  character set leaves nothing to quote, and each argument is
  single-quoted anyway; a test runs the built command with paths at each
  edge of the set.
- **Tests that start servers.** The SSH server stops in the test's cleanup;
  every `ssh` and `git` it serves runs under the pull's context, killed by
  process group. Rows that would need wall-clock bounds have none.
  `internal/adoption` is outside `internal/server`'s timeout pressure.

## Proof

Every row runs the real `git` and `ssh` against the test SSH server; no
internet, no `sshd`. A hostile row first fires its trap under plain Git or
plain SSH (the positive control), then runs the adapter and requires the
trap unfired. A trap writes a marker file, or connects to a second test SSH
server that records any connection.

**Acceptance 1.** A `signet2` canon source and a `git` legacy source, both
with an `ssh://git@127.0.0.1:<port>/…` locator, sync with the configured
key, and the server records that key. With no SSH settings, each fails as
`source.unavailable`, the log names both settings, `adopt list` and
`signet_status` show `credential: ssh_key` with both in
`missing_settings`, and the server records no connection. The
`user@host:path` form, which can't name a port, gets the same refusal and
`missing_settings` rows; its successful fetch goes through the existing
`testTransport` seam to the test port.

**Acceptance 2.** Each row fails unless its guard holds:

| Row | Trap | Expected |
| --- | --- | --- |
| Wrong host key | The known-hosts file lists another key for the host | Refused; file unchanged byte for byte |
| Unknown host | The known-hosts file lacks the host | Refused; file unchanged (no `accept-new`) |
| Agent | An agent (`x/crypto/ssh/agent` on a Unix socket) holds the authorized key, `SSH_AUTH_SOCK` points at it; the configured key isn't authorized | Refused; positive control: plain `ssh` with the same socket authenticates |
| Global Git config | `core.sshCommand` writing a marker, `url.<trap>.insteadOf`, through `HOME` and `XDG_CONFIG_HOME` | Syncs from the real server, marker unwritten, trap server unvisited |
| Server environment | `GIT_SSH`, `GIT_SSH_COMMAND` (marker), `GIT_SSH_VARIANT=simple` | Syncs, marker unwritten |
| User SSH config | `~/.ssh/config` with `IdentityFile` of the authorized key, `ProxyCommand`, `LocalCommand` with `PermitLocalCommand`, `Include` and `Match exec`, each writing a marker | Configured key unauthorized: refused, no marker. Disposable home only |
| User and system known hosts | The right host key in `~/.ssh/known_hosts` and `/etc/ssh/ssh_known_hosts`, a wrong one in the configured file | Refused. Disposable home only |

The disposable-home rows skip, saying why, unless
`MANDALORE_DISPOSABLE_HOME=1`; the development container sets it. I run
them in that container (`docker run` without a TTY) and post the output on
the PR. Elsewhere they can't run without editing the developer's real
`~/.ssh`.

**Acceptance 3.** The hostile-source table, each row on the fetched and
the configured-root paths:

| Row | Positive control | Adapter |
| --- | --- | --- |
| `.gitmodules` with an SSH URL to the trap server | `git clone --recurse-submodules` reaches the trap server | Trap server unvisited |
| `core.sshCommand` in the repository's config | `git fetch` in the repository writes the marker | Marker unwritten |
| `url.<trap>.insteadOf` in the repository's config | `git fetch` reaches the trap server | Unvisited |
| `url.<trap>.pushInsteadOf` | `git push` reaches the trap server | Unvisited; the runner has no push |
| A locator planted in the store past `adopt add`, with a host or user of `-oProxyCommand=…` | `ssh` with that argument writes the marker | Refused before Git runs, marker unwritten |

**Key and known-hosts files.** Group-readable key; group-writable known
hosts; a directory; missing; a symlink to an owner-only key elsewhere
(syncs); a symlink into a signet's folder or an adoption root (refused);
paths with a space, `%`, `~`, `$`, a quote, `..` or a relative path
(refused at load). Each refusal's log line names the setting and the
reason, never the path.

**No secret leaks.** Across every row above, the log, `adopt list`,
`signet_status` and an export of the signet hold no key path, known-hosts
path or key bytes. The HTTPS token never reaches an SSH fetch's
environment, and the SSH command never reaches an HTTPS fetch's.

**Guard mutations.** Each guard is removed in place, its rows rerun, and
the result recorded in the PR: `-F /dev/null`; `IdentitiesOnly` with
`IdentityAgent=none` and the `SSH_*` strip (layered: recorded one by one,
and the agent row must fail once all three are gone); `StrictHostKeyChecking`
set to `no` or `accept-new`; `UserKnownHostsFile`; `GlobalKnownHostsFile`;
the locator re-check; `protocol.ssh.allow=never` off the SSH fetch; each
file check. A guard whose removal no row notices gets a row or is dropped.

**Checks.** `bin/ci` and `bin/container bin/ci`'s equivalent (the
container rows), `bin/sdlc check`, `govulncheck`, all with
`GOFLAGS=-count=1`.

**What the verifier exercises.** The built binary against the test SSH
server's setup, or a throwaway local `sshd`: an SSH source with both
settings syncs; with none, `signet_status` names the missing settings;
a wrong host key is refused.

## Rollback

Revert the PR. No schema step, no signet data and no release. A
configuration that sets `ssh_key_file` or `ssh_known_hosts` is refused by
a build without them (unknown fields), so remove the two settings when
rolling back; SSH sources then fall back to `~/.ssh`.
