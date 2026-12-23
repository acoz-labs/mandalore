# Unreleased

Changes merged since 4.0.1, for the next release's notes. That release's PR
moves this text into its own notes and deletes this file.

## The server notices a database's files deleted or replaced under it

If another program deleted, replaced or moved a live database's write-ahead log
(WAL), database file or shared-memory file while the server ran, the server
went on saving into a file nothing else could see, and nothing said so. A
SIGKILL, crash or reboot then lost every save since, and on 3.0.0 to 4.0.0
an SQLite older than 3.51.0 could cause it
([#450](https://github.com/acoz-labs/mandalore/issues/450)). The server now
checks each database's files every minute
([#451](https://github.com/acoz-labs/mandalore/issues/451)). On a change:

- A new `database files` check fails, and so `/healthz`, `server status` and a
  session start's notices, until the server restarts. Its message says recent
  saves are at risk and how to keep them. For the WAL or shared-memory file:
  no SIGKILL or reboot, close other programs using the database, stop the
  server with SIGTERM and allow 60 seconds. For a deleted database file, which
  no stop keeps: wait until the backup is current, then stop and restore. For a
  replaced one: open it with nothing, stop, and restore to the change. For a
  moved one: move it back while the server runs, then stop cleanly.
- For the WAL or shared-memory file, or a replaced database file, that
  database's backup stops and its `backup` check fails at once, rather than
  shipping frames the server didn't write. For a deleted or moved database
  file, the backup keeps shipping, since it is then the only other copy of
  the server's saves.
- The server's pools open no new connection to a database whose files at
  their paths aren't the ones the server holds; one would open the WAL by
  path, and no connection makes an empty database at a missing database
  file's path, which SQLite would pair with the server's WAL there. The pools'
  connections open at start.
- The pools record which files each connection opened, and refuse a new
  one once those aren't the files at the paths, whether or not the check
  could be armed at start
  ([#459](https://github.com/acoz-labs/mandalore/issues/459)). Once a file
  has changed, connections the pools drop (a client disconnecting mid-save,
  say) stay open until the stop, which closes them so one holding the saves'
  WAL closes last. If arming failed because the WAL was deleted, an
  interrupted save followed by a clean stop lost every earlier save; now
  every acknowledged save is kept.
- A server that can't arm the check on files that are untouched (descriptors
  exhausted, a disk error, a filesystem the check doesn't support) reports
  "couldn't arm its check" with its own advice, keeps serving, still
  compares the files each minute, and tries again. Once an attempt succeeds,
  the check passes and the backup starts again within the hour.
- A WAL deleted or replaced while the server opens its databases at start
  refuses the start with an error that names the file; the saves made
  before are kept, and the next start succeeds.
- The `database check` and `restore drill` tasks skip a database whose files
  changed, since they open it by path.
- `server status` no longer opens an affected database, or one whose `-wal`
  or database file is missing while the server runs, since that hid the
  problem.

The check opens no database file. It keeps one idle SQLite connection per
database, never reopened and closed last at a stop, so a deleted WAL's saves
still reach the database. The server writes `state_dir/live-check.json` each minute for
`server status`, and removes it when it stops. See [A deleted or replaced
write-ahead log](../server.md#a-deleted-or-replaced-write-ahead-log) and [A
deleted, replaced or moved database
file](../server.md#a-deleted-replaced-or-moved-database-file).

## The launchd agent gives a stop 60 seconds

`mandalore server install-launchd` now writes `ExitTimeOut` 60. Without it
launchd sends SIGKILL 5 seconds after SIGTERM (4.0.1's notes said 20), and a
clean stop can take about 20. An existing agent keeps the old limit until it
is reinstalled or the key is added, after upgrading:
[A 60-second stop for an existing agent](../deploy/local.md#a-60-second-stop-for-an-existing-agent).

## Rollback

A downgrade drops the check and the key's effect on new installs; an agent
that has the key keeps it, which older versions don't mind. An older server
ignores `live-check.json` (with its `unarmed` field, #459), and an older
`server status` ignores it too.
