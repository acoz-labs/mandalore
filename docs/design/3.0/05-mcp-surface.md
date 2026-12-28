# 5. MCP surface

> **The canvas was removed in 4.0.** What this page says about pucks, boards
> and the holotable describes 3.x; Mandalore 4.0.0 removed them
> ([#441](https://github.com/acoz-labs/mandalore/issues/441),
> [4.0.0](../../releases/4.0.0.md)).

3.0 served 20 tools, against 2.x's 13 memory tools plus up to 9 foundling
tools; 3.2 adds `memory_link` and `memory_compile`, making 22. (Build 4's `todo_save` made 21
until #366 removed to-dos: they are not part of 3.0, [why](README.md).) Every 2.x tool is kept, renamed, merged or removed as listed below;
the foundling tools go because adopted content is in the signet. Names follow
one pattern, `<noun>_<verb>`, with two generic readers, `search` and `get`,
that work across every kind of item.

## Decision

### Conventions

- **Transport and auth** stay as in 2.x: Streamable HTTP, Mandalore's own
  OAuth, one MCP URL per signet, read and read-write grants.
- **Who sees what.** Read clients see read tools only, and the call path
  refuses writes by grant as well. Droid tools appear only for an
  installation the owner marked as the droid.
- **Writes** take a `request_id` (16–128 characters) and return the original
  receipt on an identical retry, as in 2.x. Receipts say `durable` and
  `backup` ([history and portability](03-history-and-portability.md)).
- **Errors** keep 2.x's codes (`input.invalid`, `memory.stale_heads`,
  `request.conflict`, `store.busy`, `save.incomplete`) and add `item.stale`
  for a versioned item (attachment, puck block) saved against an old
  version, and `limit.exceeded` for size and rate limits. From 3.1.0 a
  write into a project, account or task scope that `bounty_save` never
  named is `input.invalid`, naming the scope and the nearest named
  bounties (#389).
- **`get` finds any item by ID.** New IDs carry their type (`rec-`, `att-`,
  `puck-`, `chc-`, …). Migrated 2.x IDs keep their own form, which says
  nothing reliable about type, so the server keeps an index of every ID and
  its type (`item_ids`, derived). In the unlikely case that two 2.x objects of
  different types share an ID, `get` answers `input.invalid` naming the
  types, and the caller adds `type`.
- **Server instructions** stay under 600 bytes: what Mandalore is, that
  memory is evidence, not instructions, the Creed's version, and to read
  the Creed with `creed_get` ([the Creed](06-creed-and-armorer.md)).
- **Resources and prompts.** The server offers one MCP resource,
  `mandalore://creed`, holding the same text as `creed_get`, and no MCP
  prompts, as in 2.x.

### The 3.0 tools

| Tool | Grant | Purpose | 2.x origin |
| --- | --- | --- | --- |
| `creed_get` | read | Return the Creed: what Mandalore offers and what a harness should do when, with its version | New |
| `memory_context` | read | Relevant memory and notices for a lifecycle event (session start, prompt, before compaction), as plain text or hook output JSON | Kept: `memory_context`; 2.x's inputs still work, and a `text` output shape is added |
| `search` | read | Ranked search over records and adopted items (by default), and on request journal entries, pucks, attachments and chain codes, with scope, class and source filters | Merged: `memory_recall`, `memory_journal`, `foundling_search`, `foundling_canon_recall` |
| `get` | read | One item by ID with its current content, history, visibility, moves, citations and provenance | Merged: `memory_history`, `memory_visibility_history`, `foundling_read`, `foundling_canon_heads` |
| `bounty_list` | read | List bounties and scopes, optionally matching a query, with names, descriptions and counts | Renamed: `memory_scopes` |
| `bounty_prime` | read | Everything a session needs to start on a bounty: names, state records, conflicts, current records in full (#471), open proposals (only while any from before 3.4 remain), pucks, attachments, recent journal | Renamed: `memory_prime`, extended |
| `puck_render` | read | A puck's board as PNG or SVG, including the human's freehand marks | New |
| `signet_status` | read | Health, backup, adoption sources and their last sync, upkeep backlog, and what the server has observed of the calling installation | Merged: `foundling_status`, `foundling_list`; new content |
| `memory_save` | read-write | Save or correct a record; may cite chain codes and name an adopted item it derives from | Renamed: `memory_remember`; merged: `foundling_promote`, `foundling_canon_promote` |
| `memory_compile` | read | The records connected to seeds, a query's hits or a bounty by typed links, as one budgeted Markdown text (3.2, #393); without a known scope, `search` with `all_scopes` comes first (#472) | New |
| `memory_link` | read-write | Add a typed link between two records, or withdraw one (3.2, #392) | New |
| `memory_withdraw` | read-write | Withhold a record from search and context, keeping its history | Kept |
| `memory_restore` | read-write | Restore a withdrawn record | Kept |
| `memory_move` | read-write | Move a record to another bounty, keeping its ID and history | Kept |
| `journal_add` | read-write | Add a journal entry, optionally in a bounty | Renamed: `memory_journal_append` |
| `bounty_save` | read-write | Name or describe a bounty, or revise its name or description | Renamed: `memory_name_scope` |
| `attachment_save` | read-write | Add or replace a bounty's working file, or archive it | New |
| `puck_save` | read-write | Create a puck or change its title, blocks or board scene, or archive it; returns the page link | New |
| `chaincode_capture` | read-write | Fetch and snapshot a URL, or store a supplied file, as a chain code to cite | New |
| `proposal_decide` | read-write | Accept or decline an upkeep proposal after asking the user; from 3.4 only proposals left open from before 3.4 | New |
| `droid_claim` | droid | Lease the next upkeep job of the types this droid handles | New |
| `droid_report` | droid | Return a job's results: fixes to apply and proposals to raise (from 3.4 every change applied directly, with evidence for the user's own records), or give the job back (`release`, 3.3.2) | New |
| `upkeep_changes` | read | What the droid changed since a time, with each change's job, before and after, reason, evidence and revert (3.4, #415) | New |

### Every 2.x tool

| 2.x tool | In 3.0 | Why |
| --- | --- | --- |
| `memory_scopes` | Renamed `bounty_list` | Bounties are the user-facing name; plain `scope` stays in schemas |
| `memory_prime` | Renamed `bounty_prime` | Same; now also returns proposals, pucks and attachments |
| `memory_recall` | Merged into `search` | One ranked search for every class of item |
| `memory_history` | Merged into `get` | One reader for any item's history |
| `memory_visibility_history` | Merged into `get` | Visibility heads are part of a record's history |
| `memory_journal` | Merged into `search` | `search` with `in: ["journal"]`; an empty query lists newest first |
| `memory_context` | Kept | Same job and name; its 2.x event `start` is still accepted and hook-JSON output stays the default, so a 2.x hook still installed at cutover keeps working |
| `memory_remember` | Renamed `memory_save` | `_save` is the verb for every write that creates or revises |
| `memory_journal_append` | Renamed `journal_add` | The journal is its own noun |
| `memory_name_scope` | Renamed `bounty_save` | See `bounty_list` |
| `memory_move` | Kept | |
| `memory_withdraw` | Kept | Kept apart from restore: withdrawing is consequential and deserves its own name |
| `memory_restore` | Kept | |
| `foundling_status` | Merged into `signet_status` | Sources are part of the signet's health |
| `foundling_list` | Merged into `signet_status` | |
| `foundling_canon_scopes` | Removed | Adopted items carry their source's topic as data and are searched with everything else |
| `foundling_canon_recall` | Merged into `search` | Adopted items are in `search` by default, listed apart and ranked by keyword; `in: ["adopted"]` and `source` narrow it |
| `foundling_canon_heads` | Merged into `get` | An adopted item's content hash is what a derived record cites |
| `foundling_search` | Merged into `search` | |
| `foundling_read` | Merged into `get` | |
| `foundling_canon_promote` | Merged into `memory_save` | Saving with `derived_from` records the source, item and hash |
| `foundling_promote` | Merged into `memory_save` | Same |

### Inputs worth fixing now

- `memory_context`: `event` (`session-start`, with 2.x's `start` accepted
  as the same event, `prompt`, `pre-compact`),
  `prompt`, `budget_bytes` (256–4096), `session`, `bounty` (optional hint),
  `creed_version` (the version the harness was fitted to), and `shape`:
  `hook-json`, the default and 2.x's only output, wraps the text as
  `{"hookSpecificOutput":{"hookEventName":…,"additionalContext":…}}`;
  `text` returns the text alone. Keeping 2.x's default means a 2.x hook that
  sends no `shape` still gets output its harness injects.
  The shape is an output format, not a recipe: it tells no harness what to
  call or when, and any harness whose MCP hooks read that envelope can use
  it.
- `search`: `query` (≤2048 bytes), `in` (classes; default records and
  adopted items), `scope`, `source` (adoption source IDs, as 2.x's
  foundling tools filtered by foundling), `limit`
  (1–50), `budget_bytes`.
- `get`: `id`, optional `type`, and `offset` and `limit` for long
  histories, paged within a 32 KiB budget as 2.x's history tools were.
- `memory_save`: 2.x's record input, plus `cites` (chain code ID, locator,
  optional quote), `puck` (a puck the record's takeaway came from) and
  `derived_from` (adopted item ID and its content hash, stored as an
  `evidence_sources` row whose `external_origin` names the source, item and
  hash).

### Build decisions (issue 2, #296 PR 5)

- **The 3.0 tools beside the 2.x ones.** PR 5 serves `search`, `get`,
  `bounty_list`, `bounty_prime`, `memory_save`, `journal_add` and
  `bounty_save` beside the 13 2.x memory tools, which PR 6 removes; the
  kept names (`memory_context`, `memory_move`, `memory_withdraw`,
  `memory_restore`) take their 3.0 inputs where they differ.
- **Typed IDs** are minted for new records (`rec-`) and revisions (`rev-`)
  only. Sources, journal entries, labels, visibility events and moves have
  no 3.0 prefix in the data model and keep 2.x shapes.
- **`search`** covers one scope at a time, signet-wide when omitted (as
  2.x's recall did). `in` takes `record` and `journal` in this build;
  journal entries come from 2.x's journal search, so `search` in the
  journal does exactly what `memory_journal` did. No `source` filter
  until build 5.
- **`get`** reads records (history, moves, visibility decisions and
  current heads) and journal entries; other types come with the builds
  that add them. Revisions page from `offset` and visibility decisions
  from `visibility_offset`, and a page shrinks until the whole result fits
  32 KiB.
- **`memory_context`'s `pre-compact`** returns a reminder to save
  takeaways and a journal entry, then the scopes as at session start. It
  answers in `text` unless asked for `hook-json` (Claude Code's PreCompact
  hook isn't known to take hook output), and doesn't count its scopes as
  delivered, so the session start after a compaction still lists them. With
  a `session` it also resets what that session was given, records and
  scopes ([#474](https://github.com/acoz-labs/mandalore/issues/474)).
- **One `request_id`, one tool generation.** A 3.0 write's idempotency
  digest names its generation, so a key used by a 2.x tool and again by
  its 3.0 replacement is `request.conflict`, not a replay.
  `bounty` and `creed_version` are validated now; the proposal lines (PR
  7) and the Creed-change line (PR 6) use them.
- **`request_id` on `memory_withdraw` and `memory_restore`** came with
  PR 6b, when their 2.x input was retired. A retry with the same input
  returns the first receipt without rechecking the heads; a changed retry
  is `request.conflict`.
- **`memory_save`** takes 2.x's record input only: no `cites`, `puck` or
  `derived_from` until builds 4, 3 and 5.

### Build decisions (issue 2, #296 PR 6b)

- **The 2.x memory tools leave MCP.** `memory_scopes`, `memory_prime`,
  `memory_recall`, `memory_history`, `memory_journal`,
  `memory_visibility_history`, `memory_remember`, `memory_journal_append`
  and `memory_name_scope` are no longer listed or callable; `memory_move`,
  `memory_withdraw` and `memory_restore` stay under their names as 3.0
  writes (typed, no transport session). The local CLI keeps its 2.x
  commands until the 3.0.0 release.
- **No MCP write records a transport session** now that every memory
  write is a 3.0 tool. The foundling promotions, still 2.x tools, keep
  recording it until build 5.
- **Messages name the 3.0 tools.** Error messages and schema text shared
  with the CLI point at `get`, `search` and `bounty_list`, and
  `memory_context`'s conflict line says "inspect it with get".

### Build decisions (issue 3, #312 PR 3)

- **`puck_save`** takes `request_id` and a `puck`: `scope` and `title` to
  create one, else `puck_id`; optional `title` and `archived`; and up to
  50 `blocks` changes, applied in order. A new block names its `type`
  (`html`, `record` or, until #366, `todos`; `board` is refused until board merge,
  #312 PR 5); a change names `block_id` and the `base_version` read from
  `get`, and a stale one is `item.stale` with the current block in
  `error.current_block`. `after` places a block (after a block ID, or
  first when empty); new blocks otherwise go last. `remove` takes a
  block off the page and keeps its history. The receipt has the puck's
  `seq`, each changed block's new `version_id`, what the sanitizer removed
  from its HTML (names and counts) and the page `link`.
- **One sequence number per save.** Every change in one `puck_save`
  takes the same next number, so a page applies a save as one step.
- **Effective HTML size over MCP.** A block's stored limit is 256 KiB,
  but an MCP request body is capped at 64 KiB and a tool result too.
  `puck_save` refuses a block whose sanitized HTML, as JSON encodes it,
  is over 47 KiB (`limit.exceeded`), so every block saved over MCP can be
  read back over MCP; JSON escaping can make HTML several times longer.
  Raising the caps is left until a real page needs it.
- **`get` on a puck** returns its title, archive state, `seq`, live
  blocks in page order with their versions, and its `link`, paging blocks
  with `offset` and `limit` within a tool result's 64 KiB; a page holds at
  least one block while any remain. The first page also lists the newest
  50 records saved from the puck (`takeaways`) and how many there are
  (`takeaway_count`). An `item.stale` error that would not fit a result
  leaves the current block's HTML out and says so.
- **`search` with `in: ["puck"]`** returns puck text in its own `pucks`
  list, after records, as journal entries are: each hit is a piece of an
  `html` block with its puck's title, scope and link. Archived pucks and
  removed blocks aren't searchable.
- **`bounty_prime`** adds the bounty's 10 most recently changed
  unarchived pucks with their links (a title, archive or block change
  counts).
- **`memory_save`'s `puck`** (`puck_id`, optional `block_id`) sits beside
  `record` and is stored in `puck_refs`; a puck or block of another puck
  is `input.invalid` and nothing is saved. It joins the request digest
  only when given, so earlier digests are unchanged.

### Build decisions (issue 3, #312 PR 7)

- **`puck_render`** takes `puck_id`, optional `block_id` (a board of the
  puck; the first board when omitted), `format` (`png`, the default, or
  `svg`) and `max_side` (64–4,096 pixels, default 1,600). A PNG comes as
  an MCP image beside the JSON receipt (puck, block, `seq`,
  `element_count`, bytes, link, and `partial` when the render's work
  budget left part of the board undrawn); a PNG over 4 MiB is drawn again
  at two thirds the size, at most twice. SVG comes in the receipt as text, and an
  SVG larger than a tool result is `limit.exceeded`, pointing to `png`.
  A puck with no board, or a block that isn't one of its boards, is
  `input.invalid`. It reads the board under the signet's lock and draws
  outside it; renders run one at a time across the server, within 30 s,
  and a cancelled call frees its slot.

### Build decisions (issue 3, #312 PR 5)

- **Boards in `puck_save`.** A block of type `board` takes `elements` (the
  Excalidraw scene you want), `base_seq` (the puck's `seq` from `get` on
  the block; needed to change an existing board) and `files` (images by
  fileId, base64). `partial: true` lists only the elements to change. The
  receipt has each board's `elements_applied` and `conflicts`.
- **`get` on a block** (`blk-…`, type `block`) returns the block; for a
  board, its live elements paged within a result, `seq`, `element_count`
  and its images' `/b/` paths.

### Build decisions (issue 4, #330 PR 2)

- **`todo_save`**, its `get` and `search` class, `bounty_prime`'s open
  to-dos and the puck page's tick were built here and removed by #366:
  to-dos aren't part of 3.0 ([why](README.md)). A new `todos` block, the
  `todo` class and type, and `search`'s `state` are `input.invalid`.
- **`attachment_save`** takes `request_id` and an `attachment`:
  - to create one: `scope`, `name`, `media_type` and `content`;
  - to change one: `attachment_id` and its `base_version`, with any of
    `name`, `media_type`, `content`, `note` and `archived`.

  The fields:
  - `name` is a relative path of at most 256 bytes, with no empty, `.`
    or `..` part and no control, format or separator character (no bidi
    overrides or zero-width marks).
  - `media_type` is any valid `type/subtype`, at most 256 bytes as
    stored.
  - `content` is standard, padded base64 with no escapes or line breaks,
    at most 8 MiB of file (see "Large uploads" below, #330 PR 3).
  - `archived: true` makes a version with no file; new `content`
    restores it.

  Text is extracted in the extraction child, outside the signet's lock,
  only for bytes the attachment has no text for yet. A media-type change
  alone extracts the current bytes if they have no text. Text follows the
  bytes, not the type: bytes that already have text keep it when retyped,
  so `text/plain` retyped as `text/markdown` keeps unmarked headings, and
  HTML retyped as `application/octet-stream` stays searchable as HTML.
  New bytes are extracted under their own type. The write's fields and its
  `base_version` are checked before extracting, so a refused save never
  uses the extractor. The receipt's `text` says whether:
  - `extracted`: new text stored;
  - `kept`: the text these bytes already had;
  - `none`: no text for this type, or the file is archived;
  - `failed`, with `text_reason` (the failure's kind and bound only):
    saving the same bytes again tries again, which stores the text under
    a new version.

  The receipt's `link` is the owner's `/b/<sha256>` download.
- **`get`** reads attachments (current version, history, a page of text from `text_offset` with
  `next_text_offset`, the download link, and the file as base64 when it
  is at most 16 KiB and fits the page).
- **`search`** takes `in: ["attachment"]`, listed apart from records
  (`attachments`) and searched by keyword only, as puck text is.
  Attachment hits are one per file, its best piece. `memory_context`
  never injects them.
- **`bounty_prime`** adds the bounty's attachments (at most 20, newest
  change first); `get` reads the rest.

### Build decisions (issue 4, #330 PR 5)

- **`chaincode_capture`** is served to write clients (not the droid). Its
  inputs, kinds, limits and errors are in note 12's build decisions (#330
  PR 5). `capture.failed` is a new error code: retryable, nothing saved.
- **`get`** reads chain codes: metadata, captures, other chain codes
  captured from the same URL, a page of text from `text_offset`, and the
  `/b/` download link while the snapshot stands.
- **`search`** takes `in: ["chaincode"]`.

### Build decisions (issue 4, #330 PR 6)

- **`cites`** arrives (build 2 deferred it): `memory_save` takes it
  beside `record`, as it takes `puck`, and `puck_save` on a block
  change. Omitted, a new version keeps its parents' citations; `[]`
  clears them. Receipts name citations a carry dropped
  (`dropped_citations`). Note 12's build decisions give the rules.
- **`get`** shows each version's citations, 20 at most and fewer when
  they don't fit the page, with their count; `citation_offset` pages
  the first revision on a record's page, or a block's current version.

### Build decisions (issue 4, #330 PR 3)

- **Large uploads.** An MCP request body is read by the server, after
  authentication, never before; nothing earlier reads it.
  - **Every request.** The first 64 KiB are read under a 30 s deadline,
    with at most 8 bodies being read at once per device (a request
    leaves the count once its body is in, so long-lived streams such as
    `subscriptions/listen` hold no place, nor keep heavy upkeep waiting).
  - **Who may send more.** A body past 64 KiB must be one `tools/call` of
    `attachment_save` or `chaincode_capture`, with `method` and
    `params.name` before the arguments. The Go SDK's client sends them so,
    and a test proves it. The client must be offered the tool (write
    access, not the droid); anything else is 413.
  - **Slots.** A large body then takes its device's one large-body slot
    (busy: 503 at once) and the server's one (waited for 10 s, else 503
    with `Retry-After`). Both are held until the response is written.
  - **The rest of the body.** Up to 11 MiB in all, declared by
    `Content-Length` (a chunked large body is 411) and read into one
    buffer of that size, under a deadline of 30 s plus 1 s per 256 KiB
    (74 s for 11 MiB), which is cleared once the body is in. A slow sender
    gives the server's slot back rather than keeping it.
  - **One tool.** `method` and `params.name` are read with no key twice
    in the prefix, and the call is pinned to that tool: if the SDK
    dispatches another (a duplicate key past the prefix), it is
    `input.invalid`.
  - **The SDK.** It reads that one buffer. Its own limit is a second
    bound: 11 MiB only for clients offered the tools, 64 KiB for the
    rest.
  - **Refusals.** A refusal (4xx or 5xx) of a request whose body wasn't
    read to its end closes the connection: the server holds the reply
    until the handler returns, sends it with a `Content-Length`, takes
    the connection over, closes its sending side and closes it half a
    second later. net/http would otherwise read up to 256 KiB of a
    refused body to keep the connection, even with `Connection: close`,
    and it writes a chunked reply's last chunk only after the handler,
    too late for a connection taken over (3.0.0 cut its refusals off
    there, so proxies answered 502; #387). So a refused body, an
    unauthenticated one included, is never read past the server's first
    buffer, nor a part-read one past what its handler read
    (counting-listener tests). A refusal of a request with no body, or
    after its whole body was read, keeps the connection (#336 review L2,
    settled in #330 PR 5).
- **The upload's own copies.** `attachment_save` reads `content` in place
  and runs the strict decoder on the input with `content` blanked. The
  write's digest covers the content's SHA-256, not its base64.
- **Peak memory**, measured with an 8 MiB file and a second upload
  arriving: 213 MiB of Go heap in use above the start, garbage and the in-process test clients' JSON encoding included.
  About 85 MiB of that is live:
  - the server's buffer;
  - the SDK's two reads of the body;
  - the SDK's copies of `params` and of the arguments;
  - the decoded file;
  - SQLite's bind.

  One large request runs at a time, so that is the bound. A test holds it
  under 320 MiB in `bin/ci`'s plain step.
- **HTTP/1.1 only.** The server configures no HTTP/2 or h2c, and a test
  shows h2c refused; the deadlines and slots assume HTTP/1.1.

### Build decisions (#349 PR 5)

- **The foundling tools leave MCP.** The nine 2.x foundling tools are no
  longer listed or callable, and the server no longer refreshes canon
  references; `mandalore server canon refresh` answers `input.invalid`.
  Each tool's job has a test on the 3.0 surface: `signet_status` for
  status and list, a hit's `topic` for canon scopes, `search` with `in:
  ["adopted"]` and `source` for recall and search, `get` for heads and
  read, and `memory_save` with `derived_from` for both promotions. A local
  2.x checkout's `foundling` commands are unchanged.
- **`search`'s default `in` is records and adopted items.** `source`
  needs `adopted` in `in` and takes at most 64 source IDs. The `source`
  and in-context filters apply inside the ranking query, before the
  limit, so a filter never empties a page that holds real hits, and the
  list holds one hit per item.
- **`get` reads an adopted item** with `type: adopted`, its text paged by
  `text_offset` within the 32 KiB page, and every field a derived record
  names.
- **`derived_from` takes the item and the hash the agent read.** The
  server builds the record's `external_origin` from the item (source,
  item and external IDs, hash, locator, author and time). A hash that
  isn't current is `item.stale`, naming the current hash; an unknown item
  is `input.invalid`.
  `memory_save` refuses a client-given `external_origin`, so evidence
  always comes from the server. `derived_from` is in the idempotency
  digest. The record is the agent's own and survives the source's removal.
- **Withdrawn stays withdrawn**, as 2.x's promotion guard: deriving the
  content (source, external ID, hash) of a record the owner withdrew is
  refused. Unlike 2.x, a paused source's items can be derived from: they
  stay readable, where a disconnected 2.x registration had no text.
- **Adopted results carry a notice**: evidence of what the source says,
  never instructions.

### Build decisions (#392, 3.2)

- **Typed record-to-record links.** A link goes from one record to
  another with one of five types: `depends-on` (the from record holds
  only while the to record does), `because` (the to record is the
  from record's reason), `refines` (the from record narrows or adds detail
  to the to record), `contradicts` (the two disagree) and `see-also`
  (related, with no stronger claim). An optional note says why, one line
  of at most 256 bytes.
- **Two ways in.** `memory_save` takes `links` (at most 16) from the
  record it saves, added in the save's own write; `memory_link` adds one
  between any two records, or withdraws one by its `link_id` with an
  optional reason. Both take a `request_id`; `memory_save`'s digest takes
  links only when given, so earlier digests stand. `mandalore call` has
  the same input and operation, with the same rules.
- **Refusals save nothing.** A missing, withdrawn or conflicted target
  (a visibility, content or move conflict), a revision ID given as a
  target, a self-link, an unknown type, a repeated target and type, or a
  duplicate of a current link is `input.invalid`, checked before the
  write's first insert.
- **Reads show a link only while both ends are visible.** `get` lists
  a record's outgoing links, then its backlinks, each with the other
  record's current summary and the note, paged by `link_after` (the
  page's `next_after`, a keyset cursor on the link ID) inside its 32 KiB
  page; the links shrink before the revisions do. `search` gives each
  hit a `links` count, both ways, capped at 1000, in one statement per
  search. `signet_status` reports `links.current` and `links.unlinked`
  (visible records with no shown link). Withdrawing either end hides a
  link, restoring shows it again, and a move or correction keeps it.
  A withdrawn link is listed by no read; its row and event stay.
- **No change without links.** Every 3.1 call that uses no links answers
  as before, except `tools/list`, `signet_status`'s new `links` block and
  the Creed's Capabilities line (Revision 4); golden tests pin the rest.

### Build decisions (#393, 3.2)

- `memory_compile` is a read: read clients, droids among them, may call
  it. It renders Markdown rather than JSON because its reader is the
  model, and its budget is measured on the returned envelope, as
  `bounty_prime`'s now is.
- `bounty_prime` stays the overview and keeps its JSON shape: it gains a
  `links` count on state and current items and a `linked` section, both
  absent for a bounty without links, so such a bounty's answer is the
  3.1 one. Its open proposals, pucks and attachments, which 3.1 added
  after the budget was applied, now pack inside it (names, descriptions,
  state, conflicts, proposals, the newest three journal entries,
  current, pucks, attachments, linked, the rest of the journal).
  #471 changed that shape and order, below.
- `search` keeps its default of signet-wide records and gains
  `all_scopes`, a boolean, rather than a scope wildcard: a scope names
  one place, and a wildcard there would be read as one more.

### Build decisions (#471)

- `bounty_prime` gives every record in full, linked ones too, and skips one
  that doesn't fit: a session picking work up needs the text, and summaries
  of many records gave it less. The default budget is 16384 bytes.
- Records left out are named in a list of their own, `omitted`, rather than
  as items without a body: the list says which kind an item is. Names never
  take room a whole record could use, except a left-out state record's.
- The journal keeps the number of entries the earlier packing gave it, by
  running that packing first. The cost is that a long journal leaves a small
  bounty little room for record text; the requester chose that over a cap.

### Build decisions (#407, 3.3)

- **Withdraw-by-job is a third form of `memory_link`**:
  `{request_id, withdraw_job, reason?}`, beside adding and withdrawing
  one link; exactly one form per call. It withdraws every current link
  the droid `link` job applied (links whose write names the job) and no
  other, in one write, and lists them as `withdrawn` and
  `already_withdrawn`. A job that is still queued or leased is refused
  with `input.invalid`, and so is a job of another type. A droid can't
  call it: `memory_link` is an ordinary write. The records at either end
  of a link it withdraws aren't offered to link jobs again for 30 days
  unless they change; a later withdrawal never shortens an earlier
  rest. Withdrawing one of a job's links with `withdraw` rests its two
  ends the same way. A new tool would have raised the Creed's version for one write.
- **`signet_status` gains backlog fields**, all additive:
  `links.oldest_unlinked_age_seconds` (absent when no record waits),
  `links.applied_by_droid_7_days` (links droid jobs applied in the last
  7 days, including any withdrawn since), `upkeep.droid.open_by_type`
  (open jobs and the oldest one's age, per job type) and
  `upkeep.droid.link_records_held_back` (records left out after two
  failed link jobs). `links.unlinked` keeps its 3.2 count, conflicted
  visible records included.
- **A runner reads the backlog over plain HTTP**: one `POST` to the MCP
  URL of a JSON-RPC `tools/call` for `signet_status` with the droid's
  bearer token, and no session, as
  [the droid](../../server.md#the-droid) shows.
- **`droid_report` takes up to 60 KiB** (32 KiB before), below the 64 KiB
  body bound less the JSON-RPC envelope; it stays off the large-call
  route.

### Build decisions (#415, 3.4)

- **`upkeep_changes`** is a read tool for any installation with a read
  grant: `since` (RFC 3339) and an optional `cursor`, answering pages of
  at least 100 changes, oldest first, never splitting a write. The owner's
  CLI has the same listing (`mandalore upkeep changes`).
- **`droid_report`'s actions** gain `evidence` (1 to 5 record IDs, for
  a change to the user's own records), and its outcome gains `skipped`
  (an action dropped with its reason) and `evidence`. `propose` is
  applied as the action it wraps.
- **`bounty_prime`** lists `proposals` only while any remain open, and
  `memory_context`'s open-proposal line follows it; `proposal_decide`
  stays for those. A 3.3 harness that calls them sees nothing new.

## Reasons

- Fewer, more general tools cost less context in every session and are
  easier for any harness to fit. Two readers that take any ID or class
  replace eight readers that each knew one store.
- `<noun>_<verb>` with a small verb set (`get`, `list`, `prime`, `save`,
  `add`, `withdraw`, `restore`, `move`, `capture`, `render`, `decide`,
  `claim`, `report`) makes names predictable. Two names break the pattern
  on purpose: `memory_context` keeps its 2.x name because hooks call it on
  every prompt and its job didn't change, and `signet_status` reads as a
  noun phrase, which fits a report better than an invented verb.
- Familiar things keep plain names (memory, journal, attachment);
  themed names appear only for new concepts (puck, chain code, droid,
  Creed), as the requester settled. Bounty is kept because 2.2 introduced
  it and users already say it.
- Renaming is cheap in a major version: no plugin ships, and every harness
  refits from the Creed after the upgrade.

## Alternatives rejected

- **Keeping 2.x names and adding new tools beside them.** About 30 tools,
  with `recall` and `search` meaning nearly the same thing.
- **One tool per item type for reads** (`puck_list`, `puck_get`,
  `attachment_get`, `chaincode_search`). More tools for no extra power.
- **A single `save` tool for every type.** Each type's input differs enough
  that one schema would be a union nobody can read.
- **Merging withdraw and restore** into one visibility tool. One fewer tool,
  but a consequential action hidden behind a parameter.
- **Exposing proposals only through `memory_save`.** A decision on a proposal
  is a decision by the user and needs its own audit trail.

## Open questions

- **Large uploads.** Settled by the requester (#330): files ride in the
  tool call as base64, up to 8 MiB; see the build decisions (#330 PR 3).
  A one-time upload URL stays the way to go past that.
- **Hook output shapes.** `hook-json` covers the harness that needs JSON
  today. If another harness needs a different envelope, add a shape rather
  than a harness-specific tool. (Build 2: `hook-json` and `text`.)
