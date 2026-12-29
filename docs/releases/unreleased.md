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

A start refused before is still refused, and one that worked still works. No
schema or stored data changes.
