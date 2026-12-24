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
