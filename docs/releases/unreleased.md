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
