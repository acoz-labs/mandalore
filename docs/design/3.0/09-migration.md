# 9. Migration from 2.x

One command converts a format-2 Git signet, and the 2.x server's
state, into a 3.0 signet with no loss, then checks the result against the
2.x reader. It reads the 2.x signet and never changes it, so rollback is
running the previous release against it.

## Decision

### The command

```sh
mandalore migrate from-2x --config FILE --slug SLUG --to DIR
```

It reads the 2.x server config to find the signet's checkout, its
`state_dir` and its foundling settings, and writes a new `signet.db` (and,
on the first signet of a server, `server.db`) under `DIR`. It writes nothing
in 2.x, and its only network use is one read-only `git ls-remote` in
preflight.

### Steps

1. **Preflight, read-only.** The 2.x server must be stopped (its writer lock
   is free). The checkout is a clean Git worktree on `main`, format 2, with
   no pending write intents under `.mandalore/` (2.x's cutover preflight
   rule). Its backup state must say pushed, and the remote's `main`, read
   with `git ls-remote`, must equal the local `HEAD`, so no other writer's
   commits are left behind; `--no-remote-check REASON` skips that comparison
   when the remote is gone and records the reason in the receipt. The 2.x reader in the binary validates the whole signet. Any
   failure stops here with nothing written.
2. **Pin.** Record the checkout's `HEAD` commit. Every file is read from
   that commit's tree, not the worktree, so a later change can't mix in.
3. **Start the receipt.** Insert the `migrations` row with state
   `running`, so every write row the migration makes can name it.
4. **Archive.** Copy every file of the tree, byte for byte, into
   `import_files` with its SHA-256.
5. **Map.** In one transaction, fill the tables from the files as the
   [data model's mapping](01-data-model.md#mapping-from-every-2x-signet-object)
   says: devices; one `writes` row per distinct authorship and time;
   scopes; labels; records, revisions and their edges; source evidence;
   visibility events; moves; journal entries; foundling registrations as
   adoption source revisions and sources.
6. **Derive.** Build `record_state`, `item_ids` and the keyword index; queue
   every item for embedding. (Build 1, #283: `record_state` and `item_ids`
   only. Issue 2, which owns full-text search and the embedder, builds
   `search_items` and `embed_queue`, and backfills both for every signet
   build 1 migrated.)
7. **Server state.** Convert `oauth.json` and each signet's `devices.json`
   into `server.db`, so installations, grants, live tokens and passkeys keep
   working and nobody approves clients again. (As built in #283 PR 3, this
   step runs after `signet.db` verifies, and the migration is marked
   verified only once it is done; see the open question on several slugs.)
8. **Verify** (below). A passing check sets the migration to `verified`
   with its receipt; a failing one sets `failed`, and the server refuses to
   open a signet whose latest migration isn't `verified`.

### Verification: count and sample

- **Counts.** For every object type (revisions, records, sources, journal
  entries scoped and unscoped, visibility events, labels, moves, devices,
  registration revisions), the 2.x reader's count equals the 3.0 table's count, and
  `import_files` holds every file in the pinned tree.
- **Every record's state,** not a sample: current heads, visibility
  (visible, withdrawn, conflict), current scope and move conflict, as the
  2.x reader computes them and as `record_state` holds them. These are the
  rules most likely to be ported wrong, and checking all of them is cheap.
- **Every bounty's current names**, the same way.
- **A sample of content:** 200 revisions and 200 journal entries chosen at
  random (all, if fewer), each rebuilt as 2.x JSON from the tables and
  compared field by field with the original file (authorship's
  `session_id` from `transport_session`); timestamps compare as
  instants (3.0 stores nanoseconds in UTC, the original offset is in
  `import_files`).
- **Search parity:** each sampled record's summary, searched with `search` in
  its scope, returns the record. (Build 1, #283: searched with 2.x keyword
  recall, which the served tools use until issue 2, and checked as "found
  on both stores or on neither". A record 2.x's ranking can't find by its
  own summary isn't a migration fault.)
- The receipt lists every count, the sample IDs and the result, and
  `mandalore migrate verify DIR` re-runs the check at any time.

### Foundlings

2.x canon and legacy foundlings become adoption sources ([adopting
foundlings](08-adopting-foundlings.md)): a canon reference becomes a
`signet2` canon source, a legacy Git reference a `git` legacy source at its
pin, and a legacy local reference a `folder` legacy source. 2.x config
lists them per signet (`canon` IDs and a `legacy` map from ID to local
root) and has no recall setting: 2.x reaches foundlings only through its
foundling tools. Migrated sources start with `in_context` on, the 3.0
default, so adopted items can join per-prompt context within their quarter
of the budget; the owner can turn it off per source (`adopt repin --in-context off`). Credentials and local paths move into 3.0 server config,
not the signet. (Build 1 migrates the registrations and adoption sources;
carrying each source's local path and credentials into 3.0 config belongs
with the adapters in issue 5, which also starts syncing them.) Adopted items arrive with each source's first sync after
cutover, not during migration. Records 2.x promoted from foundlings keep
their citations in `evidence_sources`.

### Cutover and rollback

- Cutover: stop the 2.x server, run the migration, start 3.0 on the new
  directory, refit harnesses from the Creed. Clients keep their OAuth
  grants; MCP URLs are unchanged.
- Rollback: stop 3.0 and start the previous 2.x release on the untouched
  checkout and state directory. Anything saved in 3.0 after cutover is not
  in 2.x, and neither are tokens 3.0 issued or rotated, so clients that
  refreshed under 3.0 sign in again. That is the accepted cost, and the
  reason to run the migration's verification before starting 3.0.
- Format-1 signets are refused: upgrade them to format 2 with 2.x first.

### Request keys

Completed 2.x write intents (the `request_id` records under the ignored
`.mandalore/` folder) are not migrated, so a retry across cutover isn't
deduplicated. Importing them can't work: 2.x stores only a hash of its
key, which covers the client but not the installation, and no time, so
3.0 could neither match nor expire them. Nothing is lost by it: the 2.x
server is stopped before migration, so no request is in flight. A 2.x
client retrying after cutover either calls a 2.x tool name 3.0 doesn't
serve (`memory_remember`, `memory_journal_append`, `memory_name_scope`, the
foundling promotions), which fails, or one 3.0 keeps (`memory_withdraw`,
`memory_restore`, `memory_move`), which needs the heads the first call
already moved, so the retry is refused as stale heads. Neither writes
twice. A harness refitted to 3.0 starts with new keys.

## Reasons

- Archiving every file verbatim makes "no loss" provable regardless of how
  well the columns fit, and keeps 2.x's original timestamp strings.
- Reading from the pinned commit makes the input fixed even if someone
  touches the worktree during migration.
- Checking every record's computed state against the 2.x reader catches the
  likeliest porting error (graph rules) completely, where sampling would not.
- Never writing the 2.x signet makes rollback trivial, as the requester
  asked.

## Alternatives rejected

- **Migrating in place** (a format-3 Git signet). Keeps every Git problem 3.0
  is leaving.
- **Live dual-running** (2.x and 3.0 writing in parallel). Two writers is
  what 2.0 removed.
- **Migrating only current state.** Loses history, conflicts and withdrawals.
- **Re-approving every client** after cutover. Avoidable by carrying
  `oauth.json` over, and approvals need the owner present.
- **Adopting foundling content during migration.** Canon sources need the
  network and changing remotes; keeping adoption out of migration keeps it
  repeatable.

### Build decisions (#283)

- **Layout.** `migrate from-2x --to DIR` writes `DIR/signets/<slug>/signet.db`
  and `DIR/server.db`; a migrated server uses `DIR` as its `state_dir`.
- **Preflight** also refuses while 2.x's OAuth lock is held or anything
  answers on the 2.x server's `listen` address: the server must be
  stopped, not only its writer lock free.
- **Verification** compares every source, device, label, visibility event,
  move and registration field by field, besides the counts and the sample.
- **Empty strings.** 2.x accepts an empty model and session; they stay `''`,
  not NULL, so they read back as written.
- **`signet_meta.origin`** records how a signet began (created, or migrated
  from 2.x), so a migrated signet whose migration row is missing is still
  refused.
- **Foundling local paths and credentials** don't move at migration: issue
  5's adoption work gives them their 3.0 configuration. The 2.x foundling
  tools keep reading the references the server configuration names, until
  #349 PR 5 removes them.
- **Commands retired on `main`** (#283 PR 5): `server migrate init`,
  `server migrate verify` and `server reconcile`, which set up or repaired
  a Git-backed 2.x server, stay on the `2.x` branch and return
  `input.invalid` on `main`. The local 2.x checkout commands stay until the
  3.0.0 release PR removes them.

### Build decisions (#349 PR 4)

- **What the 2.x server served is kept.** `migrate from-2x` reads the 2.x
  configuration's `canon` list and `legacy` map and, after the signet
  verifies, pauses every active source the 2.x server didn't serve: a
  `signet2` source not in `canon`, a `git` or `folder` source not in
  `legacy`. Each pause is a 3.0 settings revision by the owner through the
  CLI; the receipt lists the paused sources, and `adopt repin --resume`
  resumes one. So 3.0 fetches nothing the 2.x server didn't. After
  migration the 3.0 server doesn't read `canon`; it accepts the key so a
  migrated configuration loads, and each source's state decides.
- **`mandalore server canon refresh` is retired** with the foundling tools
  (#349 PR 5) and answers `input.invalid`; the local 2.x checkout's
  `foundling` commands stay until the 3.0.0 release PR.
- **Re-verification after 3.0 changes.** `migrate verify` still compares
  every 2.x registration revision, field by field, and a paused source's
  current settings in every field but its state. It doesn't compare the
  current settings of a source a later `mandalore adopt` changed (a
  repin, a resume, a removal), which are 3.0's now.
- **Local paths and credentials.** A migrated configuration's `legacy`
  map still gives each legacy source its root in 3.0, so a migrated
  `git` or `folder` source syncs with no new setting. A source fetched
  over SSH needs `adoption.sources.<id>.ssh_key_file` and
  `ssh_known_hosts` (#364): 2.x reached it through the server user's
  `~/.ssh` and Git configuration (a host alias, an `insteadOf` rewrite),
  which 3.0 never reads. A private canon source
  over HTTPS needs `adoption.sources.<id>.https_token_env` (and
  `https_token_user` if its host wants another user) and the variable
  set: 2.x read the server user's Git credential helpers, which 3.0 never
  loads. Until then it shows `source.unavailable`; the 3.0.0 release notes
  carry this step for the owner.

## Open questions

- **Writes after cutover on rollback.** If a rollback ever happens after real
  use, should a tool export 3.0's new records in a form a 2.x server can
  import? The requester asked for no more rollback design; noted only.
- **Signets with several slugs on one server** (settled in #283 PR 3).
  They migrate one at a time.
  - The first imports `oauth.json` into `server.db` and records the
    file's SHA-256. Later slugs import nothing from it and refuse if it
    changed, so all slugs must migrate within one stop of the 2.x server.
  - Each slug replaces only its own `client_devices`. Shared
    installations and grants come over once, with the OAuth state.
  - A slug's server state is written only after its `signet.db`
    verifies, and its migration is marked verified only after that. A
    rerun removes a failed `signet.db` and repeats the server step,
    which is idempotent.
