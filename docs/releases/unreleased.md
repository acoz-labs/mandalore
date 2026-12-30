# Unreleased

Changes merged since 4.1.0, for the next release's notes. That release's PR
moves this text into its own notes and deletes this file.

Not complete: #473, #474 and #483 are also merged since 4.1.0 and still need
their notes here.

## Refit each harness to Creed version 16

An already fitted harness changes its `pre-compact` call to send the same
session ID as on `prompt`, as `session`, and reports `creed_version` 16.
Without a session ID it sends the call as before
([#489](https://github.com/acoz-labs/mandalore/issues/489)).

Version 16 also changes the rule on `memory_compile`
([#472](https://github.com/acoz-labs/mandalore/issues/472)): pass the scope
when you know it. When you don't, run `search` with `all_scopes` first, then
`memory_compile` with the `scope` it points to, or with the best record IDs as
`seeds`. With only a query, `memory_compile` finds fewer of the needed records
than that `search`. The tool's description now says the same; what the tool
returns doesn't change.

## `bounty_prime` returns full records

`bounty_prime`, and `mandalore call`'s `memory_prime`, now give a bounty's
current records with their text, newest first, instead of summaries
([#471](https://github.com/acoz-labs/mandalore/issues/471)). No refit is
needed for this change, and nothing stored changes.

- `current` and `linked` items gain `body`. A conflicted record still has
  none.
- A record that doesn't fit is skipped and the next is tried. Records left
  out are listed in a new `omitted` section, by ID and summary, where there
  is room; `matching_counts` gives the totals.
- A state record left out is named unless the state records shown, conflicts
  and proposals leave no room; `matching_counts.state` and `truncated` still
  show the gap.
- The default `budget_bytes` is 16384, up from 8192. Pass 8192 for the old
  size.
- In a large bounty the answer has fewer records than before, each in full.
  For breadth, use `search` or `memory_compile` with the bounty as `scope`.
- A small bounty with a long journal gets few records in full, even at a
  larger budget, because the journal keeps the entries it had.
- `memory_prime`'s budget now covers its whole answer, 42 bytes more than
  before.

## A refused start names the right database and says where the saves are

When a database's files change while the server starts, the refusal now names
that database and every change
([#501](https://github.com/acoz-labs/mandalore/issues/501)). A change to
`server.db` was reported as "signet …: client device registry unreadable" or
"server state unavailable".

- "The saves made before are kept" is said only when the database file itself is
  untouched, and with its exception: another program that had the database open.
- For a database file moved, replaced or deleted, the message says what to do
  before the next start. `docs/server.md` has
  [the steps](../server.md#a-start-refused-because-a-databases-files-changed),
  with commands that compare the files you have.
- `mandalore adopt` has its own words, which first send you to a running server's
  `mandalore server status`.
- The running server's advice for a changed `-wal` or `-shm` now says that a clean
  stop can't keep the saves if another program still has the database open.

A start refused before is still refused, and one that worked still works, except
for the `upkeep.db` changes in the next section. No schema or stored data changes.

## A database replaced before its pre-upgrade copy no longer uses up the old WAL

When a start upgrades a database, it first makes a copy. If the file was replaced
while that start waited for another program's write lock, the copy wrote the old
file's `-wal` into the new file and deleted it. Saves that were only in that `-wal`
were lost, and the new file could be damaged. The start is now refused, the old
file with its `-wal` keeps those saves, and the new file is unchanged
([#505](https://github.com/acoz-labs/mandalore/issues/505)). This covers
`signet.db`, `server.db` and `upkeep.db`.

- **Stop the server after such a refusal.** The next start on the new file still uses
  up the old `-wal`, though it keeps a copy first (next section).
- **`upkeep.db`:** a start is now refused when its file is replaced, or its `-wal` or
  `-shm` is deleted or replaced, just before its copy. Most of these were served
  before. If only the `-wal` or `-shm` changed, the next start works with nothing to
  do. If the file was replaced, follow the error.

No schema or stored data changes.

## A start keeps a copy of the write-ahead log a crash left

If a database file was replaced after a crash and its `-wal` left beside it, the next
start wrote the old saves into the new file and deleted the only copy of them. A
service manager could do that within seconds. Now each start first copies a leftover
`-wal`, for `signet.db`, `server.db` and `upkeep.db`
([#506](https://github.com/acoz-labs/mandalore/issues/506)).

- **After an ordinary crash** there is nothing to do. The log has one line, and the
  copy goes within 7 days. If the `-wal` was damaged, that copy can hold saves the
  database lacks: [copy it somewhere else and ask for
  help](../server.md#a-damaged-log-after-a-crash)
  ([#518](https://github.com/acoz-labs/mandalore/issues/518)).
- **When the file was replaced**, the server also copies the new file, and warns in
  its log, in `signet_status` (the new `leftover log` check) and at session start.
  [The steps](../server.md#a-database-replaced-beside-its-old-write-ahead-log) get
  back either file: the old one with its saves, or the new one as it was.
- **The server still opens the new file** and applies the old log to it, as before.
- **With a backup**, a start is now refused when a database's files change after the
  server opened them and before its backup did. Before, the backup's own connections
  could write the old log into the new file.
- **An empty database file** is refused before SQLite opens it, which used to delete
  the `-wal` beside it.
- **Disk space:** about 24 MB for each database on a server that only crashes. The
  worst case is about 130 MB and 5 copies of the database file. A copy that needs more
  than half the free space isn't made. A failed copy doesn't stop a start.
- **Privacy:** the copies can hold text deleted or withdrawn since.
  [How to find them](../privacy.md#copies-a-server-start-keeps).
- **Not covered:** saves made after the start began, and a file written over in place.

After a rollback, older versions ignore the copies and the `leftover-*.json` files in
`state_dir`, and delete neither. Remove them by hand. No schema or stored data changes.

## A warning when a signet.db is older than the last write served

When the server starts on a `signet.db` that lacks the last write it recorded for
that signet, it now says so in its log, in `signet_status` health (the new
`last write` check) and at session start
([#502](https://github.com/acoz-labs/mandalore/issues/502)). It starts, serves and
backs up as before.

- After restoring an older copy on purpose, expect the warning. It ends by itself
  after 7 days, or at a start with the missing write back.
- If nobody restored one, writes were lost:
  [what to do](../server.md#a-signetdb-older-than-the-last-write-served). That
  section also lists the losses the server can't see.
- If a kept copy of an older write-ahead log may hold the missing write, the warning
  names it, says when it is deleted, and says to keep a copy of it elsewhere first
  ([#518](https://github.com/acoz-labs/mandalore/issues/518)).
- `/healthz` says `warn` meanwhile, still with status 200.
- The record is a new table in `upkeep.db`. The schema doesn't change, and 4.1.0 and
  4.0.2 ignore the table after a rollback.

## Clients can save after an older signet.db is put back

After an older `signet.db` was put back, a client enrolled since that copy had every
save refused with `client.unenrolled`, and nothing repaired it. Now its next save
works, with nothing to do
([#511](https://github.com/acoz-labs/mandalore/issues/511)). The save is recorded
under the same device as before, whose label says "device record added" and the date.
Access doesn't change: a client that was revoked, expired or limited to reading
stays so, whichever `signet.db` is in place.

- **A lock timeout while a client's device is recorded** is now `store.busy` with
  `retryable: true`, and names the database. It was `client.unenrolled`
  ([#404](https://github.com/acoz-labs/mandalore/issues/404)). `memory_withdraw` and
  `memory_restore` now also say `retryable: true` when they find the database locked,
  in `mandalore call` too.
- **`client.unenrolled` now means one thing:** the client's device record in
  `signet.db` is damaged
  ([what to do](../server.md#a-damaged-device-record)). Other failures to record a
  device are `store.unavailable`, which can be retried.
- **A client on a very long host name** could never save, as its device label was too
  long. The label now shortens the host.
- **A slug used again for a new signet:** clients of the old signet could already read
  the new one, but their saves were refused. Those saves now work. This covers OAuth
  clients, whose access `server.db` keeps by slug, and the `local` client, whose access
  comes from `loopback-trust` and `local_scope`. To keep the OAuth clients out until you
  approve them, [give a new signet a new slug](../server.md#a-new-signet-needs-a-new-slug).
- **Choosing between two copies of `signet.db`:** `docs/server.md` now says plainly to
  use the file with more of your saves, not the one with the newer time, and to compare
  copies made with each file's own `-wal`.
- **Before a rollback, let each new client save once.** A new client's first save now
  writes `server.db` first. If it stopped between the two databases, 4.1.0 refuses that
  client with `client.unenrolled`; one save on this version completes it.

No schema changes, and older versions read a device put back.

## Commands that only report no longer change a database

`upkeep changes` used to upgrade a signet with an older schema, one way, and to
write a leftover `-wal` into the file
([#514](https://github.com/acoz-labs/mandalore/issues/514)). Now it refuses an
older signet and tells you to start the server, which upgrades it. `server
clients list` no longer creates or upgrades `server.db`. If a script relied on
either command to upgrade a database, start the server instead.

After a crash, these commands may warn that they can't tell whose `-wal` they
read, or that it is damaged, and commands given only a file's path always warn
beside one. They refuse when the `-wal` belongs to another file, or the
database file was replaced. `signet export` also writes no archive when it read
such a `-wal` and the signet fails `signet check`; it used to write one that
import refuses. `eval replay` now needs a folder it can write to, or a copy
of the signet in one, as the other commands do. [Which commands, and what they don't
see](../server.md#commands-that-only-report).

## `server status` checks the database files for its answer

`mandalore server status` now has the running server check its database files
there and then ([#508](https://github.com/acoz-labs/mandalore/issues/508)). It
used to repeat a result up to a minute old, so it could say `ok` just after a file
was replaced. `docs/server.md` has
[the details](../server.md#how-server-status-checks-the-files).

- **When no server answers within 10 seconds,** the `database files` row is `warn`,
  "Not checked for this answer", where it used to say `ok`. That includes a server
  stopped on purpose or never started. The row gives the last check's time, if one is
  known.
- **Scripts must read the row's `state`, not the exit code.** When another signet's
  file is put at a running server's `signet.db`, status now exits 0 at once with a
  `fail` row and the advice. It used to exit 1 with "database holds another signet"
  until the server's next check. Exit 1 stays when no server runs or the configured
  `signet_id` is wrong.
- The server makes a socket, `live-check.sock`, in `state_dir`. Only its own user and
  root can use it. A kill can leave it there; leave it out when copying the folder.
- `mandalore adopt` no longer says to wait two minutes before running `server status`.
- An older server never answers, so its row says "Not checked for this answer".
