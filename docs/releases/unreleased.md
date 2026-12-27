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

## A meaning-score gate for per-prompt recall (off by default)

A new gate kind, `"gate": {"kind": "meaning"}`, uses embeddinggemma-300M's
meaning score as a second check on the records the rules pick for each
prompt, and can add up to two records they missed. It is off by default and
needs the embedder supervised with embeddinggemma's pinned file
(`bin/fetch-embedder --model embeddinggemma DIR`); the server refuses it with
any other embedder. Until the first fill is done, and whenever the
embedder is absent, starting, down or slower than 150 ms, a prompt gets
exactly 4.0.2's answer with no embedder. The `embedder` health row shows the
gate's state and refused records, and `signet_status` counts prompts that
fell back, by reason. embeddinggemma is under the Gemma Terms of Use and the
Gemma Prohibited Use Policy; Mandalore doesn't ship it. With the gate off,
answers are unchanged from 4.0.2 (#478).

- The embedder now has per-model settings, chosen by the model file's hash.
  Qwen3 runs exactly as before.
- `mandalore eval replay` prints the gate's answer to one prompt on a
  read-only copy of a signet, by record ID only. It takes the embedder file
  as `bin/fetch-embedder` prints it, or the bare object.
- No new public path, so the Cloudflare WAF allowlist doesn't change.
- No schema change. To go back to 4.0.2, remove the `gate` key and remove
  `embedder` or point it back at Qwen3; the database opens as it is
  ([server](../server.md#the-meaning-gate)).

## A file lookup that fails no longer raises a false alarm

This fixes 4.0.2's known issue "A file check that can't read a path can
possibly raise a false alarm". When looking up one of a database's files at
its path failed with an error other than "no such file" (a permission or I/O
error), the server took the file as gone. It did so at four places: before
opening a pool connection, when a connection was returned, in the minute's
`database files` check, and in the attempts to arm that check. The check's
own look at the server's descriptors made the same mistake and reported the
database, its write-ahead log (WAL) and its shared-memory file all "moved
away". Each latched until a restart: the check failed, every new connection
to that database was refused, and for the WAL or shared-memory file the
backup stopped. Saves through connections already open went on and were
kept. It was [reproduced on
4.0.2](https://github.com/acoz-labs/mandalore/issues/469#issuecomment-8009735307)
by removing the search permission of the database's folder: nothing cleared
when the permission came back, and only a restart did.

Now only "no such file" counts as gone. Any other lookup error is a check
that couldn't run: it refuses nothing and latches nothing, the `database
files` check reports at most that it couldn't check, and the next check
that can look clears that. The backup waits while the lookup fails, and
says it can't check rather than naming a file. A connection returned while
the lookup fails is kept open until the stop, as one that may hold a deleted
WAL's saves. A real deletion is still found, also while another of the
database's files can't be looked up, or, once the check is armed, while the
deleted file itself can't be, from the server's own descriptors
([#469](https://github.com/acoz-labs/mandalore/issues/469)).

## Faster prompt lookups, and counted deadline cut-offs

A prompt's lookup no longer slows down with each word in the prompt. Matching
a word's other forms ("caches" for "cache") walked every word of every record
for each prompt term, so on a synthetic 1,000-record signet a 2,048-byte
prompt took about 3 s and was cut off by the 1 s deadline. It now looks those
forms up directly, and every prompt gets the same records in the same order
as before (#476).

- A lookup the 1 s deadline cuts off still answers nothing, so a prompt is
  never held up. It is now counted in `signet_status`'s `prompt_cut_offs`
  (since the server started) and logged in one line with the signet's slug
  and the count, never the prompt. Time spent waiting for the signet's lock
  before the call starts isn't counted (#483).
- No new public path, so the Cloudflare WAF allowlist doesn't change.
- No schema change, and nothing new is stored: going back needs no step.
