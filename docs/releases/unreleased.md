# Unreleased

Changes merged since 4.0.2, for the next release's notes. That release's PR
moves this text into its own notes and deletes this file.

## A start refused after a deleted WAL names the file

This fixes 4.0.2's known issue "A start refused after a WAL that held saves
was deleted can give a plain error". When a signet's write-ahead log (WAL)
that still held saves is deleted while the server opens its databases at
start, SQLite's own open fails. The server now looks at the database's files
after a failed open as well, and refuses the start with an error that names
the database and the file and gives the same advice as the other cases,
instead of "signet NAME: cannot open its database for serving". The saves
are kept: make sure no other program moves, deletes or replaces the
database's files, then start the server again, which succeeds with every
save. A failed open with no file changed still gives SQLite's own error, and
the pools refuse new connections only when a file has changed
([#465](https://github.com/acoz-labs/mandalore/issues/465)).
