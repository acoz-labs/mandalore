# Plan: typed record-to-record links

## Issue

Closes #392. A record can name another record it depends on, is justified
by, refines, contradicts or relates to, as append-only history. Links are
written with `memory_save` or a new `memory_link` tool, and the `mandalore
call` CLI gets the same rules. `get`, `search` and `signet_status` read them;
export, backup and restore carry them. Calls that don't use links behave
as in 3.1.0. The compile tool that walks links is #393. This PR releases
nothing and doesn't bump `VERSION`; 3.2.0 ships after #393.

### Requester decisions

The requester ruled on four points through the lead, each as recommended.
They are marked **[A]** to **[D]** where they apply below.

- **[A] Output changes for calls without links.** Only three outputs
  change: `tools/list`, `signet_status` (the issue's own `links` block),
  and `creed_get` with the Creed resource (`memory_link` named, Revision
  4). Everything else stays byte for byte. `get`'s new paging input is
  `link_after`, a cursor, not the `link_offset` first proposed (plan
  review medium 1). It is part of the same `tools/list` change.
- **[B] Older archives import.** A 3.1.x export imports into this build.
  This goes beyond the issue's text, so it is its own item, with its own
  code, test and doc, and dropping it would remove only that item.
- **[C] `memory_link`'s shape.** It takes `request_id` (required, as on
  every write tool) and an optional `reason` on withdraw, and offers add
  and withdraw only. The schema admits `restore`; adding a withdrawn link
  again makes a new link.
- **[D] Withdrawn links and conflicts.** Withdrawn links stay in the
  history tables and no read in this issue lists them. A link shows only
  while both ends are visible. A content-conflicted end is visible. The
  "conflicted" refusal covers visibility, content and move conflicts, on
  both ends.

The requester also asked that 3.2.0's release notes say plainly that
rolling back below 3.2 means restoring the pre-upgrade snapshot, and that
the operator should take one before upgrading. The repository writes
release notes only in the release-preparation PR, with the `VERSION`
bump. 3.1.0's notes arrived that way, and `bin/check-current-docs` reads
the notes `VERSION` names. So this PR adds no notes file, and the lead
carries the text (under Rollback) to #393.

## Files that change

**Schema step 9** (`internal/signetdb/schema.go`, `signetdb.go`, `ids.go`).
Every released 3.x (3.0.0 to 3.1.1) is at step 8. `schemaRecordLinks` is
appended to `Kind.Steps` and, in one transaction, creates:

```sql
CREATE TABLE record_links (            -- history
  link_id     TEXT PRIMARY KEY,
  from_record TEXT NOT NULL REFERENCES records,
  to_record   TEXT NOT NULL REFERENCES records,
  type        TEXT NOT NULL,           -- one of five; checked in code and by the database check
  note        TEXT,                    -- 1–256 bytes (tool input limit)
  write_id    TEXT NOT NULL REFERENCES writes,
  created_at  INTEGER NOT NULL,        -- the write's time
  CHECK (from_record <> to_record)
) STRICT;

CREATE TABLE link_events (             -- history: withdraw and restore
  event_id  TEXT PRIMARY KEY,
  link_id   TEXT NOT NULL REFERENCES record_links,
  parent_id TEXT UNIQUE REFERENCES link_events,
  action    TEXT NOT NULL CHECK (action IN ('withdraw','restore')),
  reason    TEXT NOT NULL,
  write_id  TEXT NOT NULL REFERENCES writes
) STRICT;

CREATE INDEX record_links_by_from ON record_links(from_record, link_id);
CREATE INDEX record_links_by_to   ON record_links(to_record, link_id);
CREATE INDEX record_links_by_pair ON record_links(from_record, to_record, type);
CREATE INDEX link_events_by_link  ON link_events(link_id);
```

- Both tables get the `_no_update` and `_no_delete` triggers and
  `AddKeyGuard`, and join `HistoryTables()`. Steps 1–8 stay byte for byte.
- `link_events` follows `visibility_events` (action, reason, write) but
  forms one chain per link: `parent_id` names the link's previous event, as
  `attachment_versions` and `block_versions` do. One server writes, so the
  multi-head parents table 2.x clones needed has no use. A link is
  *current* while its chain is empty or ends in `restore`.
- **The type has no CHECK.** Code and the database check enforce the five
  types. Adding a type later is then a code change rather than a rebuild of
  a key-guarded history table (the reason #366 kept its CHECKs).
- `created_at` is in the issue's column list. It equals the write's `at`,
  and the database check verifies that.
- The first two indexes order each record's outgoing links and backlinks
  by `link_id`, for get's cursor. The third serves the duplicate check. A
  query-plan test pins each.
- New ID prefixes: `lnk` (link) and `lev` (link event). These IDs stay
  **out of `item_ids`**, so `RebuildDerived` and the item-ID check don't
  change, and `get` on a link ID answers "not found", as for any unknown
  ID. A new link ID can't clash with another item: the prefix differs from
  every other type's, and the primary key and key guard refuse a repeat
  within the table.
- **Versions.** `PRAGMA user_version` goes from 8 to 9. The manifest's and
  `mandalore version`'s `signet_read_versions` and `signet_write_versions`
  stay `[1, 2]`: the 3.0.0 notes record them as the installer's
  compatibility claim, and `supportedSignetVersions` refuses anything else,
  so raising them would break installs.

**Memory service** (`internal/memory`, new `links.go`). All link rules
live here, so every caller gets them.

- Types: `LinkTypes` = `depends-on`, `because`, `refines`, `contradicts`,
  `see-also`, each with its one-line meaning (the descriptions read the
  same strings).
- `Write.Links []LinkWrite` (`{to, type, note}`), `json:"-"` like `Cites`.
  `prepareRemember` checks input: at most 16 links; a known type; a note of
  1–256 bytes when given, one line; no repeated (to, type) pair in the
  list; no link to the record being saved. The revision carries the
  checked links to `putRevision` the way it carries citations, so links are
  inserted in the save's transaction, after the revision.
- Before any insert, `putRecordRevision` checks the targets under the
  writer lock with two statements, whatever the number of links:
  - one reads every target's `record_state` row (`record_id IN (…)`,
    by primary key);
  - one finds current links equal to any requested (from, to, type)
    through `record_links_by_pair`.

  `record_state` is kept in each write's transaction and is what every
  write already compares heads against, so no target's whole history is
  loaded. Refusals:
  - a target that is missing (or a revision ID: the message says to give
    its `record_id`);
  - a withdrawn target, or one in a visibility, content or move conflict;
  - the saved record itself left in a conflict by the save. It is checked
    as it will stand after the revision, from the history
    `putRecordRevision` already validates.
  - a link equal to a current link (same from, to and type).

  Every refusal is `input.invalid` with the offending entry's index, and
  the save writes nothing.
- **Connections** (the signet's reader pool holds 4; plan review medium 4):
  - (a) Every statement's rows are read to the end and closed before any
    other read or connection is taken (another `readTx`, `recordState`,
    `ItemTypes`), as `upkeep.go` does.
  - (b) `RecordLinks` and `LinkCounts` fetch the other end's
    `record_state` and current summary in the same statement as the links
    (a join on `record_state` and the head revision), so nothing queries
    once per link.
  - (c) A write's link reads all happen before its first insert, through
    the reader the write already uses for its pre-insert reads (the reader
    doesn't see the transaction's own rows after that). The inserts and
    anything after them use the transaction.
  - `LinkStatus` is its own signet `readTx`, run after `signet_status`'s
    `server.db` reads have closed their rows.
- `Service.Link(LinkWrite with From)` and `Service.WithdrawLink(linkID,
  reason)`, each with an idempotent variant on the existing `requests`
  receipts, as `ChangeVisibilityIdempotent`. `Link` applies the same rules
  to both ends. `WithdrawLink` refuses an unknown link or one already
  withdrawn. It does not check the ends' state: a link to a withdrawn
  record can still be withdrawn.
- `RememberIdempotent`'s request digest includes `Links` **only when
  links are given**, as it does for `Puck`, `Cites` and `DerivedFrom`
  (`idempotency.go`). Every digest stored before this change still
  matches a retry without links, and a retry with different links is
  refused like any changed retry.
- Reads, one `readTx` each:
  - `RecordLinks(recordID, after, n)`: outgoing links and backlinks for
    `get`, from a cursor.
  - `LinkCounts(recordIDs)`: per-record counts for `search`.
  - `LinkStatus()`: current links and unlinked records.

  A link is **shown** when it is current and both ends'
  `record_state.visibility` is `visible`. Content-conflicted records are
  visible, as in search. Withdrawing either end hides the link from every
  read; restoring the end shows it again. Moves don't touch links, which
  name records.
- **Database check** (`CheckDB`, import and `migrate verify` run it).
  Import runs no tool's input check, so the check applies the write path's
  own predicates to every link row, and a crafted archive can't plant text
  the tools would refuse (plan review medium 2). The text rules are one Go
  function each, shared by the write path and the check: `oneLine` and
  `textWithin` (`internal/memory`) and `utf8.ValidString`. Rows are read in
  one statement, closed, and then checked in Go. The check refuses:
  - an unknown type;
  - a note that is empty, over 256 bytes, not valid UTF-8, or not one line
    (control characters, ANSI escapes, U+2028 or U+2029);
  - a `link_events.reason` that isn't valid UTF-8, is over 4096 bytes (the
    bound withdraw and restore reasons have), or holds a NUL. An omitted
    reason is stored as "" and allowed, so the rule is `reasonOK`, used by
    both paths.
  - a `created_at` different from its write's `at`;
  - a link event whose parent belongs to another link, or a link with two
    first events;
  - two current links with the same from, to and type.

  Ends that exist, and no self-link, are already enforced by foreign keys
  and the CHECK. The SQL rules join `itemRules`; the text rules sit beside
  them in a Go pass that `checkItems` calls.

**MCP server** (`internal/server`).

- **`memory_save`**: `RememberInput.Links` (`[{to, type, note?}]`, at most
  16, `note` at most 256 bytes in the schema). The receipt gains
  `link_ids`, omitted when the save has no links.
- **New `memory_link`** (a write tool: `writeTools3`, `isWrite`, the
  write-grant section, refused to the droid like other writes). Input is
  `{request_id, from, to, type, note?}` or `{request_id, withdraw,
  reason?}`; anything else is `input.invalid`. `request_id` is required,
  as on every write tool. The receipt is `{signet_id, link_id, from, to,
  type, note, state}`, where state is `current` or `withdrawn` **[C]**.
- **`get`** on a record gains `links`, omitted when the record has no
  shown link **[D]**:

  ```
  links: {outgoing_count, backlink_count, outgoing: [...], backlinks: [...], next_after?}
  ```

  Each entry holds `link_id`, `type`, the other record's `record_id` and
  current `summary`, and `note`. An other end in a content conflict (a
  migrated 2.x record) shows `conflict: true` and no summary.

  **Staying within the page.** A record's backlinks are unbounded and
  get's page is 32 KiB.
  - *Order.* The shown links are one sequence: outgoing first, then
    backlinks, each by `link_id`. IDs are ULIDs, so this is creation order
    and a new link lands at the end of its half.
  - *Cursor* (plan review medium 1). A new `link_after` input names where
    the last page ended: `outgoing:<link_id>` or `backlinks:<link_id>`, and
    omitted to start. A page reads `link_id > ?` within that half on
    `record_links_by_from` or `record_links_by_to`, then the next half from
    its start. It holds up to 20 links, split into `outgoing` and
    `backlinks` by half. A link withdrawn (or whose end is withdrawn)
    between pages therefore moves no other link's position, so no shown
    link is skipped and none repeats. A link added between pages appears
    on a later page only if its `link_id` sorts after the cursor in its
    half. A link ID is 48 bits of milliseconds then 80 random bits, so IDs
    minted in a later millisecond sort after earlier ones, but two minted
    in the same millisecond sort at random. A link added in a later
    millisecond than the cursor's link therefore appears, if its half is
    still ahead; one added in the same millisecond may not. A malformed cursor, or one naming a link
    that isn't the record's in that half, is `input.invalid`. The cursor
    needn't name a shown link: a withdrawn one still marks a position.
  - *Shrinking.* The links page shrinks through 20, 10, 5, 2 and 1 before
    the revisions page does, in the loop that already shrinks citations
    and revisions to fit `getPageBytes`. One link always fits: a summary
    and a note are at most 256 bytes each on new writes, six times that
    escaped. A migrated 2.x summary can be longer, but the revisions page
    already holds such summaries.
  - *Cut off.* The two counts always give the full totals. When links
    remain past the page, `next_after` is the cursor for the next page;
    otherwise it is omitted. The description says to page with
    `link_after` until `next_after` is absent.
  - *Reads.* Counting walks the two index ranges for the record, and the
    page reads at most 21 rows past the cursor (one more, to know whether
    more remain). Both run in one `readTx`.
- **`search`** record hits gain `links` (the count of shown links in both
  directions), omitted at 0. Only search's hits get it; `memory_context`
  and `bounty_prime` don't change.

  **One bounded query per search**, not one per hit: `LinkCounts` takes
  the page's record IDs (at most 50, search's limit) and counts both
  directions in a single statement through `record_links_by_from` and
  `record_links_by_to`, with one primary-key lookup of the other end's
  `record_state` per link. A hit's count is capped at 1000 by a `LIMIT`
  inside its subquery, so one heavily linked record can't make a search
  slow. The description says "1000 means 1000 or more; get gives the
  exact count".
- **`signet_status`** gains `links: {current, unlinked}`. `current` counts
  shown links. `unlinked` counts visible records with no shown link in
  either direction.
- Descriptions: `memory_save` and `memory_link` explain each type in one
  line (acceptance 4). `get` mentions links and `link_after`.

**`mandalore call` CLI** (`internal/api`). It doesn't go through the MCP
handlers: it runs the 2.x-style catalog. `memory_remember` gains the same
`links` input, and the catalog gains `memory_link` (add and withdraw),
with the same descriptions. Both call the memory-service functions above,
so the rules and refusals are the same code. As for its other writes, the
CLI takes no `request_id`.

**Every record write path, traced.** Each one that reaches the service
path above gets the link rules from that path:

| Path | Entry | Links |
|---|---|---|
| MCP `memory_save` | `RememberIdempotent` | input `links` |
| MCP `memory_link` | `LinkIdempotent`, `WithdrawLinkIdempotent` | new |
| CLI `memory_remember` | `api.remember` → `Service.Remember` | input `links` |
| CLI `memory_link` | `Service.Link`, `WithdrawLink` | new |
| Droid revise and state, proposal accept, `upkeep revert` | `Batch.Remember` (droid.go) | none passed; a correction keeps the record's links, since links name records |
| Bookmark import | `ImportBookmarks` → `prepareRemember` | none |
| MCP and CLI withdraw, restore, move | `changeVisibility`, `prepareMove` | unchanged; reads hide and show links by visibility |
| 2.x migration, portable import, eval build | raw row writes | make no links (2.x has none); import loads them and the database check validates them |
| Foundling promotion | `RememberFromFoundling` | test-only today; gets the same path |

A droid connection is served only `droid_claim` and `droid_report`, so it
can't call `memory_link`. A librarian job that links is later work.

**Export** (`internal/portable`). Export carries every schema table not
in `LeftOut`, so the new tables go out with no change.

**[B] Import of older archives** (`internal/portable`,
`signetdb.TablesAddedAfter`). Its own item, so it can be removed whole.
Today an import refuses an archive whose tables differ from its own
schema, while `docs/signet-export-format.md` promises that a 3.0 archive
imports into later versions; a 3.1.x export would be refused.
`signetdb` gains `TablesAddedAfter(version)`, which returns step 9's two
tables for version 8. Import accepts an archive whose `schema_version` is
at least 8 (every released 3.x) and lacks exactly the tables added after
that version, which then stay empty. Any other table difference is still
refused. The export-format doc states the rule.

**Backup drill** (`internal/backup/drill.go`). `governingWrite` gains
`record_links` (`T.write_id`) and `link_events` (`T.write_id`). Its test
already checks the map against `HistoryTables()`.

**The Creed** (`internal/creed`). `TestCreedToolsAreServed` requires
every served tool in `Tools()`, so `memory_link` joins it, and the
Capabilities "Remember" line names it. No duty or call changes, so this
is a wording-only edit: `Revision` goes from 3 to 4 and `Version` stays 9
(no harness refit).

**Tests.** New tests are listed under Proof. Existing helpers change:

- `schema_upgrade_test.go`: `stepTables[9]`, `stepIndexes[9]` and a
  `linksStep` constant, so `rollBack` and `indexesAfter` drop step 9's
  rows.
- `internal/backup/upgrade_drill_test.go`: `stepSixTodos` also drops
  step 9's tables and indexes.
- `write_scaling_test.go`: `seedRecords` adds links, so the work-count
  guards count link rows.
- `query_plan_test.go`: the new index plans.
- `TestNoWritePathMakesATodo`'s `everyToolCall`: a `memory_link` call.
- `signetdb_test.go`: `TestEveryHistoryTableHasBothTriggers`'s hand-kept
  list of the design note's history tables gains `record_links` and
  `link_events`, so dropping them from `HistoryTables()` later fails a
  test (plan review low 2).

**Docs.**

- Design notes 01 (the tables and a "Schema 9" paragraph), 03 (history
  and portability: what export, backup and import carry, and older-archive
  import) and 05 (the MCP surface: 21 tools, `memory_link`, the new
  output fields).
- `docs/signet-export-format.md` (older-schema archives), `docs/server.md`
  and `docs/interface.md` where they list tools or outputs, and every tool
  count (swept with `git grep -P`). Run `bin/check-current-docs`.
- No release notes here (see Requester decisions); the upgrade and
  rollback text for 3.2.0 is under Rollback, for #393.
- `docs/repository.md`: lessons from this job, and the older-archive
  import rule: a new schema step that adds a table extends
  `TablesAddedAfter`.

## Order of work

1. **Golden outputs first.** Before any link code, one commit adds
   `TestCallsUnchangedFromBase` (server) and its CLI twin (api), with their
   outputs recorded from unchanged code into `testdata` (Proof 5). Later
   commits may not change those files except for the listed exceptions.
2. Step 9, the ID prefixes, `TablesAddedAfter`, the upgrade test and the
   rollback helpers (`rollBack`, `stepSixTodos`), the drill map, and the
   database-check rules. `bin/ci` stays green.
3. The memory service: link writes in the save's transaction,
   `Link`/`WithdrawLink` and their idempotent variants, the reads, and
   their unit tests, including the refusals and the byte-unchanged check.
4. The MCP tools (`memory_save` links, `memory_link`, `get`, `search`,
   `signet_status`), the CLI catalog, descriptions and the Creed.
5. Export and import of older archives; the round-trip and drill tests.
6. The write-scaling seed, the query-plan tests and the work-count
   guards.
7. Docs and tool-count sweep; `bin/check-current-docs`.
8. `bin/ci`, `bin/sdlc check`, `govulncheck`. Manual runs: the v3.1.0
   upgrade and rollback, and a 3.1.0 export into this build.
9. Simplify. A fresh-context review against `REVIEW.md`, including the
   risky-change security pass (data migration), then fix. Mark the PR
   ready.

## Risks

- **A 3.1.x signet or archive can't be read.** Covered by the step-9
  upgrade test, the manual v3.1.0 run, and the older-archive import rule
  with its test.
- **Rollback loses links.** A 3.1.x binary refuses a step-9 signet (newer
  schema). Going back means restoring `signet.db.pre-v9-<time>`, which the
  upgrade writes first, and loses every write since, links included. A
  step-9 archive is refused by 3.1.x import. Both are documented in the
  upgrade note and design note 01.
- **A read discloses a hidden record.** A backlink shows another record's
  summary. The shown rule (both ends visible) runs in SQL in every read,
  so a withdrawn or visibility-conflicted record's summary never appears
  through a link. The security pass checks each read path for this, and
  Proof 2 tests it for both ends. Mandalore has no per-connection scope or
  sensitivity filter (every grant reads the whole signet), so links reveal
  nothing a `get` on the other ID wouldn't.
- **Write cost grows with the signet.** A save's link checks are two
  statements whatever the link count: one primary-key read of the
  targets' `record_state` rows, and one `record_links_by_pair` probe per
  requested link inside one statement. Neither loads a target's history;
  only the saved record's own history is loaded, as today. The work-count
  and ratio guards cover a save with 16 links, and query-plan tests pin
  the four indexes.
- **Unbounded output.** A record can have any number of backlinks. `get`
  pages them inside its 32 KiB budget, search shows only a count, and
  status shows only two counts.
- **Status cost.** `unlinked` visits every visible record, through two
  index probes each. Proof 4 measures `signet_status` at 5,000 records,
  with the time in the PR.
- **Backup drill across step 9.** As at step 7: a point shipped at step 8
  fails the drill (older schema) until the first upload after the
  upgrade. A test pins it (Proof 3).
- **Race-run time in `internal/server`.** New server tests share one
  server per test. The golden test starts one server and makes about 30
  calls (under a second), so it runs under the race detector like the
  other server tests, not in the plain step.
- **Step number.** Checked against `main` before review and at merge.

## Proof

1. **Writes and refusals** (memory and server tests).
   - Saving with links, `memory_link` add and withdraw, and each refusal:
     missing target, a revision ID as target, withdrawn target, target in
     a visibility, content or move conflict, self-link, unknown type,
     duplicate of a current link, a repeated pair in one save, 17 links,
     a 257-byte note, withdrawing an unknown or already-withdrawn link.
   - A read-only grant calling `memory_link` is refused (plan review
     low 3), as is a droid connection.
   - For one refusal per path (a save with one bad link among good ones,
     and a refused `memory_link`), `dumpTables` before and after are equal
     (byte-unchanged).
   - The same table runs through `mandalore call` (`api` tests).
   - An idempotent retry returns the stored receipt, and a changed retry
     with the same `request_id` is refused.
   - **Digest unchanged without links** (plan review medium 3). A
     `memory_save` digest computed by the base code is pinned as a
     constant for a fixed input. The same input, without links, still
     yields it. A request stored before the change, then retried after it
     with the same `request_id` and no links, returns the stored receipt.
     Mutation: fold `Links` in unconditionally and the test fails.
   - **Held readers** (plan review medium 4), modelled on #368's test
     (`creed_test.go`). With 3 of the signet's 4 reader connections held
     by the test, each of these answers within 5 s:
     - a save with 16 links;
     - a `memory_link` add and a withdraw;
     - `get` on a record with links;
     - a 50-hit `search`;
     - `signet_status`.
   - Mutations, each shown failing in the PR: the duplicate check removed,
     and the target-state check removed. As built, a write holds one
     transaction for its whole lock and rolls it back on any error, so
     "links inserted outside the save's transaction" has no one-line
     mutation; the byte-unchanged check on a save with one bad link among
     good ones covers it.
2. **Reads.**
   - `get` shows outgoing links and backlinks with summaries and notes.
   - Withdrawing either end hides the link from `get` (both records),
     `search` counts and `signet_status`; restoring shows it again.
   - A moved record keeps its links.
   - A withdrawn link disappears from every read.
   - Paging (`TestGetPagesManyLinks`): a record with 5 outgoing links
     and 120 backlinks, every other record's summary and every note at
     256 bytes of characters JSON escapes six-fold, and 5 revisions at the
     body limit. Walking from no cursor by `next_after`:
     - every page is within 32 KiB;
     - every link appears exactly once, in order (outgoing then
       backlinks, by `link_id`);
     - the counts are 5 and 120 on every page;
     - the last page has no `next_after`.

     Mutation: without the links' shrink step, a page exceeds the budget
     and the test fails.
   - **Changes between pages** (`TestLinkCursorAcrossChanges`, in
     `internal/memory`, on the cursor `get` passes through; plan review
     medium 1). Between two pages the test does three things:
     - withdraws a link already shown;
     - withdraws the far end of a link not yet shown, which hides it;
     - adds a new backlink, in a later millisecond than the last link shown
       (the test waits for the clock to pass it), so its ID sorts after the
       cursor and the test can't flake on ULID order within a millisecond.

     It checks that every link shown at the end and not yet seen still
     appears exactly once, that the hidden one doesn't, that the new
     backlink appears, and that nothing repeats.
   - A malformed `link_after`, or one naming another record's link, is
     `input.invalid`.
   - Search counts (`TestSearchLinkCountsBounded`, in `internal/memory`,
     where the work counters are):
     - a page of 50 hits issues one link-count statement (a new counter
       beside the existing ones);
     - a hit with over 1,000 shown backlinks shows 1000 (the cap is on
       the total, both ways);
     - a query-plan test shows both index ranges used and no scan of
       `record_links`.
3. **Upgrade, export, backup, restore.**
   - `TestSchemaUpgradesToRecordLinks`: from step 8 (`rollBack`), the
     tables, triggers (3 each) and indexes exist, no stored row changed, a
     snapshot was written, and a step-8 binary refuses the result.
   - Export then import round-trips links and events exactly (table
     hashes equal).
   - **[B]** An archive at schema 8 without the new tables imports; one missing
     any other table is refused.
   - A backup restore holds identical link rows, and the drill passes with
     links present.
   - The drill across step 9 behaves as at step 7.
   - Mutation: drop a table from `governingWrite` and the drill test
     fails.
4. **Database check.** One planted row per new rule fails `CheckDB` and
   an import of an archive carrying it. Plan review medium 2's text rules
   get a planted row each:
   - an empty note, a 257-byte note;
   - a note with a C0 control, with an ANSI escape, with U+2028, with
     U+2029, and with invalid UTF-8;
   - a reason over 4096 bytes, a reason with a NUL, a reason with invalid
     UTF-8.

   The same inputs through `memory_link` and `memory_save` are refused, so
   the two paths agree. Query-plan tests pin the four indexes. The work-count guards
   count link rows, and the cost guard covers a save with 16 links. The
   `signet_status` time at 5,000 records goes in the PR.
5. **No change for calls without links** (acceptance 5). The baseline is
   this branch's base on `main` (3.1.1 plus later merges), which is what
   the golden files record. The reviewer diffs a binary built from
   v3.1.0 against the code head separately.
   - `TestCallsUnchangedFromBase` drives every served tool through
     `everyToolCall`, with no links, on a seeded signet. That includes
     `get` and `search` on records with no links, `memory_context`,
     `bounty_prime`, and each write's receipt and refusal.
   - It records the JSON of each answer with IDs replaced by stable
     placeholders (first-seen order) and times by `<time>`. The CLI twin
     does the same for every `mandalore call` operation.
   - The golden files are committed in the first code commit, from
     unchanged code. `git log` on them shows no later change, except the
     exceptions below, which are recorded apart.
   - Mutation: give `search`'s hit an always-present `links: 0` and the
     test fails.
   - **[A] Exceptions**, the only outputs that change for calls without
     links: `tools/list` (the new tool, `memory_save`'s `links`, `get`'s
     `link_after` and the descriptions); `signet_status` (the issue's own
     `links` block); `creed_get` and the Creed resource (`memory_link` in
     the Capabilities text, Revision 4).
6. **Real artifacts.**
   - A binary built from `v3.1.0` creates a signet with records, a
     withdrawal and a move. This build upgrades it, `mandalore signet
     check` passes, links are added and read, and the v3.1.0 binary then
     refuses the signet. The `pre-v9` snapshot opens in v3.1.0 with its
     records intact.
   - A v3.1.0 export imports into this build.
   - Output in the PR, with paths as placeholders.
7. **Checks.** `bin/ci` (host form if the container has no TTY), `bin/sdlc
   check`, `govulncheck`, receipt runs with `GOFLAGS=-count=1`, and the
   load average noted beside any timing guard's result.

## Rollback

Revert the PR before 3.2.0 ships; nothing is released here. A signet
already upgraded to step 9 can't be opened by the reverted or any 3.1.x
binary. Restore `signet.db.pre-v9-<time>`, which the upgrade writes
before step 9 runs. That loses every write since the upgrade, including
all links. A step-9 export can't be imported by 3.1.x. Once 3.2.0 ships,
links stay: removing them would need a new step, as #366 did for to-dos.

For 3.2.0's release notes (carried by #393, as the requester asked):

> **Take a snapshot before upgrading.** 3.2.0 upgrades the signet's
> schema on its first start, and 3.1.x and earlier can't open the result.
> Rolling back below 3.2 means restoring the pre-upgrade snapshot: the
> `signet.db.pre-v9-<time>` file the upgrade writes beside the signet, or
> a backup or export you took before upgrading. Either loses every write
> made since the upgrade, links included. Take your own snapshot first
> with `mandalore signet export`, so a rollback doesn't depend on the
> automatic one alone.
