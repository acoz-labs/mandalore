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
  Use `search` or `memory_compile` for breadth.
- A small bounty with a long journal gets few records in full, even at a
  larger budget, because the journal keeps the entries it had.
- `memory_prime`'s budget now covers its whole answer, 42 bytes more than
  before.
