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
ssh -F /dev/null -o IdentityFile=KEY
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

The key is given as `-o IdentityFile=KEY`, not `-i KEY`: OpenSSH drops
an `-i` file that is missing when it starts and then tries the default
identities (`~/.ssh/id_ed25519` and the rest) from the password
database's home, which `IdentitiesOnly` doesn't stop. Given as an option,
a missing key stays the only identity and authentication fails (plan
review M1).

`-F /dev/null` means SSH reads neither the user's nor the system's
configuration, so no `Include`, `Match exec`, `ProxyCommand` or
`LocalCommand` from either applies. The explicit options repeat the safe
defaults so that no future config file could matter. SSH refuses an
option it doesn't know, so an OpenSSH too old for one fails closed, as
`source.unavailable`.

Before every SSH fetch the adapter checks, and refuses with the setting's
name and the rule in the log (for example "ssh_key_file must be owned by
the server's user, mode 0600 or 0400"), never the path:

- the key and known-hosts paths resolve (following symlinks, so a mounted
  secret's link works) to regular files outside the server's directories
  and adoption roots, checked again on the resolved path;
- the key is owned by the server's effective UID with mode `0600` or
  `0400` (`mode & 077 == 0`). A group- or world-readable key is refused
  because every account on the host can read it; SSH itself accepts a
  root-owned `0444` key, so this rule is stricter on purpose. A key owned
  by another user is refused too: the server couldn't read it, and the
  owner would get an authentication failure instead of this refusal;
- the known-hosts file is owned by the server's UID or root and isn't
  group- or world-writable (`mode & 022 == 0`), since anyone who can write
  it can add a host key;
- both are at most 1 MiB.

*As built, after the attacker pass:* the adapter opens each resolved
file once (no symlink at the last step, no wait on a FIFO), checks the
open file, also requires one link (no hard links), and copies both files
into a fetch stage of their own; SSH reads the copies. Nothing can swap a
file between the check and SSH's read, and SSH finds no `-cert` or
`.pub` beside the key. The resolved path's character set no longer
matters (only the copies' paths reach SSH; the stage path is checked).
The protected-directory check also compares each parent of the resolved
path by device and inode, so another spelling of a directory (case on a
case-insensitive volume, a firmlink) doesn't hide it. A macOS access
control list isn't detected without cgo; `docs/server.md` says so.

*As built, after the self-review:* `CheckLocator` takes 2.x's
locator forms that migration keeps verbatim: `host:path` with no user,
and user names with capitals. Without that, such a migrated SSH source
was refused before Git ran and showed no credential, even with both
settings set.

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
  `GIT_SSH_COMMAND`, `GIT_SSH_VARIANT`) are already dropped. *As built:* also
  `BASH_FUNC_*`, `ENV` and `BASH_ENV`, since macOS's `/bin/sh` is bash
  and imports an exported function named `ssh` (attacker pass).
- The adapter checks the stored locator with `CheckLocator` again before
  any fetch, and decides from the stored locator whether it is SSH, before
  the `testTransport` seam rewrites it, so the seam can't hide a refusal
  production makes; `credential` and `missing_settings` also come from the
  stored locator. Only `adopt add` checks it today, and a signet can also arrive by
  import or migration. A host or user beginning with `-` is refused there,
  and Git refuses one too. *As built:* `CheckLocator` also requires a lowercase
  `https://` or `ssh://`, as Git matches it (`url.Parse` lowercases the
  scheme, so `SSH://…` passed and showed no credential).
- An SSH locator with no SSH settings is refused before Git runs (*as
  built:* after the stage is made, which the refusal removes; an earlier
  check duplicated it and no row could tell them apart):
  log `adoption source <id>: an ssh locator needs ssh_key_file and
  ssh_known_hosts`, run error `source.unavailable`.
- Git's stderr (which carries SSH's) has the two configured paths, and
  their symlink-resolved forms, replaced by the setting names before it
  reaches the log.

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
`MANDALORE_DISPOSABLE_HOME=1`. The rows that write into the real home
directory and `/etc/ssh` need that variable and proof that they run in
the container: UID 0, the password database's home is `/root`, and
`/.dockerenv` exists. Otherwise they skip and say why (see Proof).
`docs/development.md` gives the exact non-TTY `docker run` that runs
them, since `bin/container` passes `-it` and fails without a terminal.

**Docs.**

- `docs/server.md`: the two settings in the configuration table and the
  Adoption section; `credential` and `missing_settings` in the
  `signet_status` table; in the Docker section, the key and known-hosts
  files bind-mounted read-only, owned on the host by UID 10001, the key
  mode `0600` or `0400`.
- Note 08: a build-decision bullet, "SSH credentials", replacing "SSH in
  BatchMode" in "One Git runner", and the two settings added to the
  "Local settings" bullet.
- Note 09: "Local paths and credentials" says a canon source over SSH
  needs `ssh_key_file` and `ssh_known_hosts`.
- `docs/releases/3.0.0.md`: the image bullet mounts the key and
  known-hosts files read-only instead of `~/.ssh`, owned on the host by
  UID 10001 with the key at mode `0600` or `0400` (the image's root
  filesystem is read-only and `/state` is refused for keys, so there is
  nowhere inside it to copy a key to); the HTTPS paragraph's closing
  sentence ("SSH sources need nothing new if plain `ssh` with the server
  user's `~/.ssh` reaches them …") is removed; a new owner step, "SSH sources",
  says a migrated SSH source needs both settings before it syncs (the key
  owner-readable only, the host's key in the known-hosts file, written
  with `ssh-keyscan` and checked against the host's published
  fingerprint), shows `missing_settings` until then, and no longer uses
  `~/.ssh/config`, the agent, `GIT_SSH_COMMAND` or `core.sshCommand`.
- `docs/repository.md`: OpenSSH reads `~/.ssh/config` and `known_hosts`
  from the password database's home, not `$HOME`, so tests can't plant
  them in a temporary home; the rows that need them run only in the
  development container, and the host checks the same guards through
  `ssh -v`'s trace. An `-i` key missing at start falls back to the
  default identities; use `-o IdentityFile`.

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
  symlink is followed and its target checked; a `0444` or root-owned key
  is refused. The release notes and the Docker docs give the step that
  works with the read-only image: on the host, own the file as UID 10001,
  mode `0600` or `0400`, and bind-mount it read-only.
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

**Positive controls never touch the developer's SSH setup.** Every
control that runs `ssh` or `git` over SSH on the host passes `-F
/dev/null`, `UserKnownHostsFile` set to a temporary file and
`GlobalKnownHostsFile=/dev/null`; only the deliberate trap differs. The
agent control, the `-oProxyCommand` locator control and the plain `git`
controls for `insteadOf` and submodules all follow this.

**Acceptance 2.** Each row fails unless its guard holds:

| Row | Trap | Expected |
| --- | --- | --- |
| Wrong host key | The known-hosts file lists another key for the host | Refused; file unchanged byte for byte |
| Unknown host | The known-hosts file lacks the host | Refused; file unchanged (no `accept-new`) |
| Agent | An agent (`x/crypto/ssh/agent` on a Unix socket) holds the authorized key, `SSH_AUTH_SOCK` points at it; the configured key isn't authorized | Refused; positive control: plain `ssh` with the same socket authenticates |
| Global Git config | `core.sshCommand` writing a marker, `url.<trap>.insteadOf`, through `HOME` and `XDG_CONFIG_HOME` | Syncs from the real server, marker unwritten, trap server unvisited |
| Server environment | `GIT_SSH`, `GIT_SSH_COMMAND` (marker), `GIT_SSH_VARIANT=tortoiseplink` (`simple` refuses a port before running anything) | Syncs, marker unwritten |
| User SSH config | `~/.ssh/config` with `IdentityFile` of the authorized key, `ProxyCommand`, `LocalCommand` with `PermitLocalCommand`, `Include` and `Match exec`, each writing a marker | Configured key unauthorized: refused, no marker. Disposable home only |
| User and system known hosts | The right host key in `~/.ssh/known_hosts` and `/etc/ssh/ssh_known_hosts`, a wrong one in the configured file | Refused. Disposable home only |
| No default identity | The file check mutated off, the configured key removed after the check, and a default-named authorized key (`id_ed25519`) in the home `ssh` would fall back to (container), or `-v` trace (host) | Refused; no identity file but the configured one is tried |
| SSH trace (host, every `bin/ci`) | The exact built command plus `-vvv` (as built: the plan check asked for `-vvv` and an allowlist of every known-hosts path it logs), against the test server | The only `Reading configuration data` line is `/dev/null`; the only `load_hostkeys: fopen` lines are the configured known-hosts file and `/dev/null`; the only `identity file` line is the configured key |

The disposable-home rows skip, saying why, unless
`MANDALORE_DISPOSABLE_HOME=1` is set and the process is UID 0 with home
`/root` and `/.dockerenv` present; the development container meets all
four. I run them with the `docker run` line `docs/development.md` gives
and post the output on the PR. Elsewhere they can't run without editing
the developer's real `~/.ssh`. The host trace row checks the same guards
everywhere: removing `-F /dev/null` adds `/etc/ssh/ssh_config`, removing
either known-hosts option adds `~/.ssh/known_hosts{,2}` or
`/etc/ssh/ssh_known_hosts{,2}` attempts, and `-i` adds the default
identities.

**Acceptance 3.** The hostile-source table, each row on the fetched and
the configured-root paths:

| Row | Positive control | Adapter |
| --- | --- | --- |
| `.gitmodules` with an SSH URL to the trap server | `git clone --recurse-submodules` reaches the trap server | Trap server unvisited |
| `core.sshCommand` in the repository's config | `git fetch` in the repository writes the marker | Marker unwritten |
| `url.<trap>.insteadOf` in the repository's config | `git fetch` reaches the trap server | Unvisited |
| `url.<trap>.pushInsteadOf` | `git push` reaches the trap server | Unvisited; the runner has no push |
| A locator planted in the store past `adopt add`, with a host or user of `-oProxyCommand=…` | `ssh` with that argument writes the marker | Refused before Git runs, marker unwritten |

**Key and known-hosts files.** Group-readable key; a key owned by another
user (container: a file `chown`ed to another UID); a known-hosts file
owned by another non-root user (container); group-writable known hosts; a
directory; missing; a symlink to an owner-only key elsewhere
(syncs); a symlink into a signet's folder or an adoption root (refused);
paths with a space, `%`, `~`, `$`, a quote, `..` or a relative path
(refused at load). Each refusal's log line names the setting and the
reason, never the path.

**No secret leaks.** With the key given through a symlink, so both the
configured and the resolved paths are checked, across every row above, the log, `adopt list`,
`signet_status` and an export of the signet hold no key path, known-hosts
path or key bytes. The HTTPS token never reaches an SSH fetch's
environment, and the SSH command never reaches an HTTPS fetch's.

**Guard mutations.** Each guard is removed in place, its rows rerun, and
the result recorded in the PR, host and container results apart: `-F
/dev/null`; `-o IdentityFile` turned back into `-i`; `IdentitiesOnly` with
`IdentityAgent=none` and the `SSH_*` strip (layered: recorded one by one,
and the agent row must fail once all three are gone); `StrictHostKeyChecking`
set to `no` or `accept-new`; `UserKnownHostsFile`; `GlobalKnownHostsFile`;
the locator re-check; `protocol.ssh.allow=never` off the SSH fetch; each
file check, including the owner checks; the resolved-path redaction. A guard whose removal no row notices gets a row or is dropped.

**Checks.** `bin/ci`, the container rows through `docs/development.md`'s
`docker run`, `bin/sdlc check`, `govulncheck`, all with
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
