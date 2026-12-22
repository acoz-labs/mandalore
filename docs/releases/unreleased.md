# Unreleased

Changes merged since 4.0.0, for the next release's notes. That release's PR
moves this text into its own notes and deletes this file.

## A backup snapshot no longer drops the server's database locks

On a server with a backup, every snapshot (at start, daily, and whenever a new
backup generation begins) dropped the server's SQLite locks on `signet.db` and
`server.db`. A program with an SQLite older than 3.51.0 that then opened one of
them read-write deleted the live write-ahead log (WAL) as it closed. Every save
the server acknowledged afterwards was lost, though the integrity check said
`ok`, unless the server later stopped cleanly as the database's last user; the
backup lacked those saves too. The Debian 13 and Ubuntu 24.04 and 26.04
`sqlite3` packages did this
([#450](https://github.com/acoz-labs/mandalore/issues/450)). The snapshot now
reads the database through SQLite and keeps the locks. Backups, restores and
drills are unchanged: the snapshot is the same bytes, and backups restore both
ways between this release and 4.0.0.

What owners should know, and which versions each point covers, is in
[Looking inside a live database](../server.md#looking-inside-a-live-database):

- **3.0.0 and later:** look inside a live database with `sqlite3 -readonly`, or
  copy a signet with `mandalore signet export`.
- **3.0.0 to 4.0.0, with a backup:** opening a live database read-write with
  an SQLite older than 3.51.0 can lose saves.
- **3.0.0 to 4.0.0, if that may have happened:** check the running server for
  a deleted WAL it still holds (`sudo lsof -a -p PID +L1` on macOS, `sudo ls -l
  /proc/PID/fd` on Linux) before running `mandalore server status`, which hides
  it.
- **If there is one:** close every other program using the database, then stop
  the server cleanly and never with SIGKILL, allowing at least 60 seconds, and
  start it again.

Snapshots take longer, since SQLite now reads each page: on a 1.1 GiB
database, 0.64 s per GiB against 0.16 s on macOS, and 0.72 s against 0.31 s in
a Linux container. Saves don't wait for them, but a server's start does. While a snapshot is read, the server's memory grows
by about the database's size, as before, plus up to 64 MiB.

There is no configuration change, no state file change and no new secret.

## The databases' write-ahead logs stay bounded

Up to 4.0.0 some write-ahead logs (WALs) grew until the server stopped, because
only the backup checkpointed them: `upkeep.db`'s always, as it isn't backed up
(it passed 1 GB in 4 days, [#445](https://github.com/acoz-labs/mandalore/issues/445)),
and on a server with no `backup` section `server.db`'s and every `signet.db`'s,
by about 150 KB a save ([#446](https://github.com/acoz-labs/mandalore/issues/446)).
SQLite now checkpoints those itself, and each WAL normally stays at 4 to 8 MB.
With a backup, `server.db` and each `signet.db` are unchanged: the backup stays
their only checkpointer, and a server refuses to start a backup on a database
that checkpoints itself.

- **A large WAL left by an earlier version** shrinks when the server opens it,
  if no other process has the database open. Without a backup, beside another
  process, it shrinks within the next few saves once that process's reads end.
  With a backup and another process connected at start, it isn't cut but is
  reused without growing, and the server checkpoints that database every second
  instead of every minute while it is over 4 MiB; a clean stop with nothing
  else connected clears it. Never delete a WAL yourself.
- **Reads hold a WAL** while they last. The droid's link queue, which reads
  each unlinked record in turn at every start and hourly, now waits between
  records, at most a second at a time, while the WAL holds more than 8 MiB, so
  it no longer lets a WAL grow for the whole run (past 3 GiB on a large backlog
  under steady saves). Under very heavy saving (200 a second) the queue runs two
  to three times slower. The database check, and with a backup the weekly
  restore drill, still add what is saved while they run: the check takes about
  10 s on a 50,000-record signet, which adds about 42 MB at 25 saves a second
  ([Write-ahead logs](../server.md#write-ahead-logs)).
- **Saves that include a checkpoint take about 10 ms more.** On a 10,000-record
  signet, over 6,000 saves, the slowest 1% took 13.5 ms where they took 3.9 ms,
  and the slowest save 34 ms where it took 23 ms; the median doesn't change, and
  no save took 100 ms.

There is no configuration change, no state file change and no new secret. A
downgrade opens the files as before, and the WALs grow again.
