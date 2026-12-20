# Plan: Mandalore 4.0.0 removes the canvas

## Issue

Refs #441. Mandalore 4.0.0 removes pucks, boards, Excalidraw and the
holotable, so the product is memory only. On first start, a schema step
turns every existing puck into attachments on its bounty, with one journal
entry per puck, and then drops the canvas tables. Release target 4.0.0
with Creed version 15.

## Decisions

These come from the issue's criteria and the requester's rulings of
2026-12-19, rounds 1 and 2, posted on the issue. The reviewer's read-only
prep and a throwaway prototype of the migration (see Risks) settle the
rest.

- **What is converted.** Every puck is converted, archived or not. For
  each block in the puck's latest version, in position order:
  - The live board becomes `<name>.excalidraw`.
  - Retired blocks are converted too, each marked as retired in an earlier
    version: html and record blocks go into the Markdown file, and a
    retired board becomes its own `.excalidraw` file.
  - A todos block can't be made by any released version, because 3.0.0
    already shipped the step that retires it. If one is found, the
    Markdown file lists it as a to-do list block whose to-dos were removed
    in 3.0.
  - A retired block contributes the content of its last live version.

  Nothing else of the puck survives the drop except in the pre-upgrade
  snapshot: puck version history, board change logs and tombstoned
  elements.
- **Files per puck.**
  - **`<name>.md`, always written.** It has a title line and a line naming
    the old puck ID, plus "archived" when the puck was archived. Then
    comes a heading per block in position order:
    - an html block's HTML, in a fenced `html` block whose fence is one
      backtick longer than the longest run of backticks in the HTML, and
      at least three (L4);
    - a record block's record ID and the summary of its latest revision,
      or, for a record that isn't visible, its ID and its state
      ("withdrawn", or "in a visibility conflict") with no summary, since
      the Markdown file is searchable attachment text and search withholds
      both (stage A attack M2; the self-review's M1 found the conflict
      case);
    - a board's file name, then the board's text: each live text
      element's text, each frame's name and each element's link, in index
      order (L1). This is what keeps a converted board findable: the
      Markdown file's text is stored as its attachment text, which search
      indexes, while `.excalidraw` isn't a type text extraction reads;
    - for a split board (see Size cap), a table of each image's fileId
      and the attachment that holds it, and how to put them back: in
      Excalidraw, open the `.excalidraw` file and drop each image onto
      its placeholder, or add the image to the file's `files` map under
      its fileId as a data URL;
    - under each block, the citations of the version converted, each with
      its chain code ID, title, locator and quote. Block citations go with
      the citations rebuild, so the Markdown is where their locators and
      quotes survive;
    - a final section listing every attachment made from the puck, each
      with its ID and name (the journal entry points here, M3).
  - **`<name>.excalidraw`**, Excalidraw's own file format: `type`
    `excalidraw`, `version` 2, the live elements in fractional `index`
    order and a `files` map. Media type `application/vnd.excalidraw+json`.
    An empty board still gets a file, so a converted canvas always shows
    up.
  - **A retired board** becomes `<name> (board <block ID>, retired).excalidraw`.
- **Size cap (ruling round 1, 4; review M1).** The bound is
  `DefaultMaxBlobBytes`, 25 MiB. A schema step receives only the
  transaction and can't see an owner's configured blob limit, so it uses
  this fixed bound, and the tests test it. The 8 MiB `MaxAttachmentBytes`
  is what the attachment tool carries in one request, not a store limit,
  so it plays no part.
  - **Embedded up to the bound.** A board's `.excalidraw` file holds its
    images as data URLs in `files` while the whole file is at most 25 MiB.
  - **Split past it.** Past 25 MiB, each image the board uses is stored as
    an attachment instead, and the file's `files` map omits it. Each image
    element keeps its fileId, position, crop and other fields, and gains
    `customData.mandalore_attachment` with that attachment's ID and name
    (any other `customData` is kept). Excalidraw 0.18 draws an image
    element whose file is missing as a placeholder. The Markdown file maps
    fileIds to attachments and says how to put them back.
  - **One image attachment per (puck, fileId).** Excalidraw derives a
    fileId from the image's content, so a live and a retired board of one
    puck can hold the same image. The step makes one image attachment for
    each fileId a puck's split boards use, and every split board of that
    puck refers to it. Pucks are converted separately, so boards in
    different pucks get different attachments (and different names,
    because the names start from the puck's).
  - **The media type comes from the bytes.** `board_files` stores none, so
    the step sniffs each image with the same detection `/b/` uses
    (PNG, JPEG, GIF or WebP), and the extension follows: `.png`, `.jpg`,
    `.gif`, `.webp`. 3.x refused any other image (`board.CheckFile`), so
    other bytes can only come from a damaged or hand-edited signet. They
    are kept as `application/octet-stream` with `.bin`, and `/b/` serves
    them as a download. Embedded data URLs use the sniffed type too.
  - **No new bytes.** An image attachment names the image's existing blob.
  - **The elements alone past the bound** can't happen under 3.x's caps:
    `MaxBoardBytes` holds a board's live elements to 8 MiB. If it happens
    anyway, the step fails, naming the puck, and nothing is dropped,
    because the step is one transaction.
  - **The Markdown file** is held to the same 25 MiB bound (stage A attack
    L1). 3.4.0 allowed 200 live html blocks of 256 KiB, and retired blocks
    add without limit, so a puck's Markdown file can in principle pass it;
    then the step fails, naming the puck, and nothing is dropped. The bound
    also keeps every migration-made file under import's 100 MiB blob
    ceiling.
  - **Nothing is ever truncated.**
  - **Proof that Excalidraw takes a split file.** Excalidraw leaves the
    repository in step 3, so this check runs at push A, while the vendored
    package is still present: a split `.excalidraw` made by the step goes
    through its `restoreElements`, and the image elements and their
    `customData` survive. The script and its output are posted on the PR.
    The check can't stay in `bin/ci`, because 4.0 removes Excalidraw.

  The PR states this choice.
- **File names (ruling round 1, 4; review M2).**
  - A name starts from the puck's title. Control, format and separator
    characters are dropped, as attachment names refuse them, and
    `/ \ : * ? " < > |` become spaces. Runs of spaces collapse, and
    leading and trailing dots and spaces go.
  - An empty result falls back to the puck ID.
  - Deduplication compares the final stems, after the cut below, without
    case (review 2, N2). When two pucks in one bounty share one, each gets
    ` (<puck ID>)` appended, inside the same 256-byte budget. A test uses
    two titles that share their first 250 bytes and differ after.
  - Each file adds a suffix to that stem:
    - `.md`;
    - `.excalidraw`;
    - ` (board <block ID>, retired).excalidraw`;
    - ` image <fileId>.<ext>`, where a fileId is at most 128 bytes, as
      3.x accepted;
    - ` source <chain code ID><ext>`.
  - **The 256-byte budget comes first.** For each puck, the step takes the
    longest suffix any of its files needs, the ` (<puck ID>)` part
    included, and cuts the title part to 256 bytes minus that, on a UTF-8
    boundary. With a 128-byte fileId the title part keeps at least 80
    bytes. Every name is then checked with the attachment name rules, and
    a failure fails the step, naming the puck. That can't happen once the
    budget holds, but the step never writes a name the API would refuse.
  - Tests cover:
    - a title that empties;
    - a shared title;
    - the worst case: a 256-byte multibyte title on a deduplicated puck,
      with a retired board, a split board with a 128-byte fileId and a
      source copy. Every name is at most 256 bytes, passes the attachment
      name rules and is distinct.
- **Chain codes cited only by a puck (ruling round 2, 3).** Each chain
  code that meets all three conditions below is copied into the puck's
  bounty as an attachment, `<name> source <chain code ID><ext>`:
  - the converted version of one of the puck's blocks cites it;
  - it has no removal;
  - no current, non-withdrawn record revision cites it (the record half
    of `citedBy`).

  A chain code the audit hid (`chaincode_hides`) isn't copied
  (requester ruling 5, which replaces L5's copy). The ruling asked first
  whether 4.0 can ever delete a hidden chain code's content, and it
  can't, so its first branch applies:
  - The audit only hides: organisation-audit calls `HideChaincode`, and a
    hide keeps text and snapshot (`internal/memory/chaincode_hide.go`).
  - No 4.0 code writes `chaincode_removals`; the last writer was an accepted
    removal proposal, before 3.4.
  - The `chaincode_text_removal_only` trigger refuses to delete a chain
    code's text without a removal row (`internal/signetdb/schema.go`,
    step 1's triggers).
  - The blob sweep's `liveBlob` keeps any chain code's snapshot that has
    no removal, hidden or not (`internal/signetdb/remove_canvas.go`).

  So the Markdown file names each hidden one as "hidden in 3.x", not
  copied, with how to unhide it. The journal entry names them by ID while
  the entry has room, and by count in the count form. A copy would have
  undone the hide, making the text searchable and the snapshot served.
  The attachment holds the chain code's captured file (its blob and media
  type) with its extracted text as the attachment's text. The extension
  comes from a fixed table of the media types a capture can have, and
  `.bin` otherwise. A chain code with text and no file gets a `.txt`
  attachment instead. A chain code with neither, such as a bare bookmark,
  gets no attachment: the Markdown file names it with its title and URL
  (L5). The Markdown
  file and the journal entry name each copy. The chain code itself is
  left to the normal audit rules, with no special case. It reuses the
  stored blob, so the size cap can't bite. The test uses a chain code
  that only a board cites.
- **Journal entry per puck (criterion 3, rulings round 1, 4, Q5 and 4;
  review M3).**
  Each puck gets one entry in the puck's scope, of kind
  `canvas_removed`, whose summary always fits the 4,096-byte cap
  (`MaxJournalSummaryBytes`):
  - It names the old puck ID, the title (cut to 200 bytes on a UTF-8
    boundary) and whether the puck was archived.
  - It lists every attachment made from the puck by ID only, the Markdown
    file first: retired blocks, separate images and source copies
    included. The Markdown file gives each ID with its name. IDs are about
    31 bytes, so about 120 fit.
  - If the full list doesn't fit, the short form lists the Markdown file,
    the boards and the source copies by ID, and gives the number of image
    attachments, saying each is listed by ID and name in the Markdown file.
    The requester approved this form (question 5).
  - The short form isn't bounded either (review 2, N1): 3.4 allowed 200
    blocks a puck, each could be a board, retired blocks stay, and each
    block version could cite 20 chain codes. If the short form doesn't fit
    either, the count form names only the Markdown file's ID, gives the
    number of each kind (boards, images, source copies), and says each is
    listed by ID and name in the Markdown file. It is far under the cap
    whatever the counts. The requester approved this form (ruling 4).
  - The step picks the first form that fits, so every entry is one entry
    per puck, every attachment is reached from it, and no entry is ever
    written over 4,096 bytes. That is ruling 4's standing rule for any
    further size case: one entry per puck, always under the limit, with
    every attachment findable from it through the Markdown file.
  - Tests cover each form (Proof, Journal entries).
- **Schema (ruling round 2, 1).**
  - `citations` is rebuilt without `block_version_id`: a column whose
    foreign key names a dropped table is a trap. Only revision citations
    are copied. The table's indexes, append-only triggers and key guard
    are recreated.
  - The `search_items` CHECK keeps `'puck'` (and 3.0's `'todo'`), listed
    in the PR as an allowed exception. The search tables are derived, but
    rebuilding them buys nothing.
- **Routes (criterion 2, ruling round 2, 4).** Every `/p/…` and `/h/…`
  path answers a plain 404, signed in or not, on the main listener and on
  `pages_listen`, with no redirect to sign-in. Old links in record text are
  not rewritten. The release notes tell the owner to drop `/p/` and `/h/`
  from the Cloudflare WAF allowlist.
- **3.0 design docs (ruling round 2, 2).** They count as history. Each page
  under `docs/design/3.0/` that mentions the canvas gets a banner saying
  the canvas was removed in 4.0, and the criterion 7 sweep exempts the
  folder.
- **Snapshots (ruling round 2, 5).** Pruning doesn't change. The release
  notes name `signet.db.pre-v13-*`, say that it holds the full canvas
  history, and say it can be removed once the 4.0 server is accepted.
  They also say that every failed start leaves another full-size snapshot.
- **3.x backups (ruling round 2, 6).** A 3.x backup generation restored by
  a 4.0 binary upgrades at start like any signet. One test covers it.
- **Droid (criterion 6).**
  - The findability job stays for attachments and chain codes. Only the
    puck class goes.
  - Step 13 ends every queued or leased findability job whose items
    include a puck piece or a class-less one: class-less items are html
    pieces from jobs queued before 3.5. It ends them as a job's third
    lapsed lease does, failed (`state = 'failed'`, a finish time, no lease
    holder or lease time), with the outcome `{"failed": "the canvas was
    removed in 4.0"}`. 3.8.0 never uses the schema's `expired` state (a
    lapsed lease goes back to the queue), and a queued job going back to
    the queue would offer the puck pieces again. A droid holding such a
    job across the upgrade has its report refused as not leased, as for a
    lapsed lease, rather than failing on an unknown class.
  - Finished jobs stay as history. A revert of a 3.x board label is
    refused with a message saying the board was removed in 4.0.
- **Stored receipts.** `puck_save`'s stored requests (`tool = 'puck'`) are
  deleted, as step 7 did for `todo_save`: they no longer decode. A stored
  `memory_save` receipt that carries the retired `puck` key keeps decoding,
  with the key ignored. A retry of that request then returns its first
  receipt instead of failing or saving twice.
- **Creed version 15 (criterion 5).**
  - The `show` duty goes, with the drawing rules, `puck_render` and
    `memory_save`'s puck, and so do the cite duty's mention of
    `puck_save`'s cites and the puck and holotable names in `creed.md` and
    the MCP server instructions.
  - `Version` becomes 15, and `dutiesByVersion` gets a version 15 entry
    without `show`.
  - An older harness sends `creed_version` 14 to `memory_context` and gets
    the existing notice "Mandalore's Creed changed (v14 → v15); refit this
    harness". A harness that sends none gets the daily nudge.
  - The release notes include the refit step.

## Files that change

Exceptions to criterion 7 are listed under Proof.

**Migration, schema 12 to 13**
- `internal/signetdb/remove_canvas.go` (new): step 13, `RemoveCanvas`. It
  converts, writes the journal entries, and clears and drops everything in
  the order under Order of work, step 2.
- `internal/signetdb/signetdb.go`: appends the step to `Kind.Steps`.
- `internal/signetdb/schema.go`: steps 1–12 stay exactly as merged.
  - Step 1's blob trigger keeps its frozen definition, as `liveBlobV1`.
  - A current `liveBlob` without the board clause serves the sweep, the
    served-blob check and step 13's recreated trigger.
  - `HistoryTables()` and `TablesAddedAfter` drop the canvas tables.
  - `ids.go` drops the `puck` prefix. It keeps `blk`, `pv` and `bv`,
    because steps 7 and 11 still make those IDs when a 3.x signet
    upgrades; their comment says so without naming the canvas.
- `internal/signetdb/blobs.go`: the sweep and `ServedBlob` stop naming
  `board_files` and `board_elements`.
- `internal/signetdb/one_canvas.go`: kept as 3.x migration code. Step 11
  still runs when a 3.4 signet upgrades.
- `internal/sqlstore/sqlstore.go`: a way to create a database at an
  earlier step, load it, then run the remaining steps in the same
  transaction, for import.
- `internal/portable/portable.go`: import creates the signet at the
  archive's schema, loads and checks the tables against that schema, runs
  the later steps (11, 12 and 13 as needed) through the same step
  functions, then rebuilds derived state and validates. This replaces the
  `OneCanvas` plus `MarkAllBoards` special case. 4.0 exports carry no
  canvas tables, because the tables no longer exist.
- `internal/backup/drill.go` and `upgrade_drill_test.go`: canvas tables
  leave `governingWrite` and `stateTables`. The hand rollback and
  `rollBack` learn step 13, so a rollback below 13 puts the dropped tables
  back.
- How stage C built these (step 5):
  - `sqlstore.CreateAt` creates at step `at`, then runs `load`, the later
    steps and `finish` in one transaction; a later step's failure is a
    `StepError`, which import reports as an invalid archive, as step
    11's refusal was before.
  - Import's `load` checks the archive against its own schema's tables
    and columns, then fills `record_state` alone
    (`memory.RebuildRecordState`, which reads only step 1 tables), because
    step 13 reads it to keep a withdrawn record's text out. `finish`
    rebuilds every derived table and validates, after the steps.
    `signetdb.DerivedBefore13` names `board_text_dirty`, which a schema
    12 signet has and no export carried. `TablesAddedAfter` goes.
  - Step 13's system write records a harness (`signetdb.SystemHarness`):
    its journal entries are read back as authored items, and 2.x
    validation, which `CheckDB` runs, refuses an entry with none. The
    step tests couldn't see it, as signetdb can't call `CheckDB`; the
    end-to-end tests found it.
  - A block's citations are listed by chain code, locator and quote, not
    by citation ID: step 11 copied a block's citations with IDs made in
    one millisecond, which sort at random, so an import and an upgrade of
    one 3.4 signet listed them apart.
  - The hand rollbacks (memory's `rollBack`, the drill's `stepSixTodos`)
    give way to `signettest.RollBack`, which makes a latest signet's
    schema exactly a given step's, object by object, from a database
    created at that step, keeping shared rows. Its test rolls a new signet
    back to each step 1–12 and checks the next open upgrades it to exactly
    a new signet's schema. `docs/repository.md`'s lessons that name the
    hand rollbacks and `tablesAddedBy` change with the docs (step 6).
  - Step 7's upgrade test stops at step 12 to see step 7 alone, then
    finishes the upgrade and checks the database.
  - signetdb tests of the dropped tables go: the step 12 element-ref
    table test and the two board-image sweep tests. The sweep test keeps
    its attachment and chain-code cases.
- `internal/memory/item_checks.go`: the four canvas rules go. The three
  one-canvas rules go with the internals; the todos-block rule stays until
  import runs step 13 (Order of work, step 5), because until then it is
  what refuses a forged archive's live todos block. After that, step 13
  retires such a block, and `TestNoMigrationOrImportMakesATodo` checks it
  is retired and makes no todo.

**Fixture**
- `bin/canvas-removal-fixture` (new), modelled on
  `bin/puck-migration-fixture`. It runs at tag v3.8.0 in a temporary
  worktree, copies in only its generator tests, and edits no v3.8.0 file.
  - The memory half opens the committed v3.4.0 fixture with v3.8.0's code,
    whose step 11 retires the html and record blocks and the extra boards
    and archives pucks. It then adds, through v3.8.0's own writes:
    - a board as Excalidraw 0.18.1 made it (shapes, a bound label, an
      arrow with its caption, free text, a line, a freedraw, a frame and
      two images), then a partial edit that moves one element and deletes
      another;
    - a block citation of a chain code that nothing else cites;
    - two record-to-puck references, one at the frame and one at the
      puck;
    - an archived puck and its successor sharing a title in one bounty;
    - a title made only of characters a file name can't hold.
  - The droid half, also at v3.8.0, builds the board text, then queues,
    leases and reports a findability job that labels one board piece, and
    a day later queues and leases a second one. The fixture then holds a
    finished job, a leased job and a board label row. v3.8.0 queues one
    findability job at a time, so a queued job can't stand beside the
    leased one. The step 13 tests cover a queued job by setting the leased
    job back to queued in a copy of the fixture, labelled as planted. The
    planted row looks exactly like a queued row v3.8.0 writes: no lease
    holder, no lease time, no finish time or outcome, and the lease count
    a never-claimed job has. Ending it then matches what a real queued
    job gets.
  - It then exports with v3.8.0's `signet export`.
- `internal/signetdb/testdata/v3.8.0-pucks/` (new): the generator tests,
  `signet.db.gz`, `ids.json` and `signet.tar.zst`, all synthetic.

**Server surface**
- `internal/server`:
  - These go: `pucks.go`, `render.go`, `preview.go`, the hub, assets and
    links fields, and the canvas routes in `pages.go`: `/p/` with
    `/events`, `/edits`, `/render.*` and `/records/`, plus `/h/`.
  - In `tools.go` and `tools3.go`, `puck_save` and `puck_render` go, and
    so do `memory_save`'s `puck`, `get`'s puck and block types, offsets,
    frames and cursor, and `search`'s `puck` class.
  - `bounty_prime`'s pucks go from `droid.go`, `unlabelled_puck_pieces`
    and the `show` duty evidence from `creed.go`, the board-text upkeep
    task and health line from `upkeep.go`, and the puck class from
    `context.go`.
  - Kept, from `pages.go`: `pagePath` and `ownerPath` (now `/b/` and `/c/`
    only), `admitOwner`, `sameServer`, `linkNote`, the session and header
    handling, and `connectTo`. `pages_url.go`'s `pagesHandler` and
    `besidePages` lose `/p/` and `/h/`. `errDuplicatePuck` is renamed,
    because `/c/` uses it.
- `internal/server/chaincode_page.go` (new): the `/c/` template, its render
  function and a stylesheet move out of the holotable package. The
  stylesheet is inlined with a per-response nonce or hash, or served from
  a `/c/` asset route; the plan's choice is inline, so no `/h/` route
  survives. The page's policy may tighten, never loosen. `TestChaincodePage`
  asserts it exactly.
- These go whole: `internal/holotable/` and `web/holotable/`, plus
  `bin/vendor-holotable`, `bin/check-holotable-assets` and
  `bin/holotable-browser-test`.
- `bin/ci`: the asset check, the renderer timing bounds, and the canvas
  tests in the plain-build patterns go. The patterns are checked by
  `TestPlainBuildStepRunsEverySkippedTest` and
  `TestPlainStepRunsTheRaceSkippedTests`.
- `go.mod`, `go.sum`: `github.com/srwiley/rasterx` goes. So does
  `golang.org/x/image`, provided the only other importer, the extraction
  test page generator (`internal/extract/testdata/pages/gen`, its own
  module), keeps its own requirement for the PDFs it draws with the Go
  fonts. Its Chrome-printed pages (`gen/print`) loaded three fonts from
  the holotable assets. Assistant regular and bold (3.000, OFL 1.1) get
  their own copies in `gen/print/fonts`, byte for byte as the holotable
  vendored them, with `OFL.txt` (their copyright line and the licence)
  and a NOTICE entry. The third, Liberation Sans, was version 1.05, whose
  licence is Liberation's own (GPL v2 with a font exception), not the OFL
  3.8.0's NOTICE claimed (stage B attack, L1). It goes: Assistant becomes
  the body font, and the three PDFs that embedded Liberation Sans
  (`pdf-chrome-article`, `-columns`, `-tables`) are reprinted with
  `print.sh`'s flags. Their scores in `TestPageSet` are unchanged (1.00
  precision and recall each, page counts equal), so no `.want.md`
  changes. 4.0's test data ships only OFL fonts.
- `NOTICE`: the Excalidraw, fonts, React, rasterx and x/image entries go.
- `mise.toml`: Node goes if nothing else needs it.

**Memory, search and droid internals**
- `internal/memory`:
  - These go whole: `pucks.go`, `board*.go`, and `page.go`'s board
    functions.
  - In `citations.go`, the block branches of `citeOwner`, `putCitations`
    and `checkCitations` go. `chaincode_removal.go`'s `citedBy` loses its
    puck half.
  - `restore_revision.go` and `batch.go` stop carrying a puck reference.
    Citation copying stays.
  - `labels.go` loses the puck class and `writeBoardLabel`, and `prime.go`
    its puck extras.
  - `sqlite.go`'s `derivedItemIDs` loses puck and block, and its
    `putPuckRef` goes.
  - `idempotency.go` drops the receipt's `puck` field and ignores the key
    on decode.
  - `memory.go` and `service.go` lose `Write.Puck` and `Revision.Puck`.
- `internal/searchindex`: `board.go` goes. `puckChunkBytes` is renamed,
  because attachments, chain codes and adopted items use it.
  `MarkAllBoards` and `FlushBoardText` go.
- `internal/droid`: the puck label apply and revert paths and the
  `Unlabelled` count go. The findability job keeps the attachment and
  chain-code classes.
- Tests: canvas tests go with their code. Tests of things that stay are
  retargeted, not deleted (Proof, criterion 2).
  - `prime-from-base.golden` can't be re-recorded, so it gets a named
    transform, `withoutPucks`. It replaces `asOneCanvas`, which kept a
    bounty's first puck: with every puck gone it has nothing left to do.
  - The `unchanged-from-*.golden` files are re-recorded, with each changed
    span named in the test's comment.
  - The 3.3.2 proposals fixture (its html block is a record's source) now
    runs through step 13 in the droid upgrade tests.
- `one_canvas_migration_test.go` goes. The step-13 tests take the 3.4.0
  fixture through steps 11, 12 and 13 and check what comes out.
- Upgrade tests of earlier steps that seeded pucks with `puck_save`
  can't any more. Step 7's test (`TestStepSevenDropsTodos`) plants its two
  pucks as rows shaped as 3.x's `puck_save` left them, as it already
  planted its todos blocks (`plantPucks`). Step 3's test seeded a puck
  only in passing and now seeds none: the step adds indexes, which empty
  tables show as well.
- A findability job's stored inputs from before 4.0 can name a board
  piece (class `puck`). It still decodes; labelling it is refused as
  stale. Step 13 drops the label with the canvas, so reverting that job
  writes nothing for it and says `signetdb.RemovedIn4Reason`: "its label
  went with it". The same goes for a class-less html piece from a job
  before 3.5. The droid's failed count, which health
  and `signet_status` show, leaves out jobs step 13 ended with that
  reason (stage A attack, M3).

**Creed, docs, release**
- `internal/creed`: `creed.go` (version 15, tools, instructions),
  `creed.md`, `creed_test.go` (`dutiesByVersion` version 15).
- `README.md` and every current page that mentions the canvas:
  `docs/architecture.md`, `server.md`, `interface.md`, `development.md`,
  `roadmap.md`, `runbook.md`, `migration.md`, `docs/deploy/*` and
  `docs/operations/*`, except the hash-pinned
  `local-verification.md`, which has no canvas text.
- `docs/repository.md`: the canvas lessons that no longer apply go, and
  this job's lessons are added. Lessons about the 3.x migration code that
  stays are kept.
- `docs/design/3.0/*`: the banner on each page that mentions the canvas.
- `bin/check-current-docs`: any rule about plugin or board wording that
  becomes moot is reviewed. No rule is loosened.
- `docs/releases/4.0.0.md` (new) and `VERSION` 4.0.0.
- As built (stage D): the server reference's board-page section becomes
  "Owner pages", covering `/c/` and `/b/` and their policies; the
  development guide's browser-test and vendored-Excalidraw sections go
  with the tools they described; the tunnel guide drops `/p/` and `/h/`
  from its allowlist rule. The version mentions that 3.8.0's release PR
  moved (README, setup, deployment, the server's Docker tag) name 4.0.0.
  The roadmap's link to the GitHub Project says "project", not "board",
  so the sweep needs no new filter phrase. Lessons go when they only
  taught the canvas (Excalidraw's behaviour, the board page's sync, the
  board text timing and browser checks); lessons that still teach
  something lose their canvas detail (the window-route check, the
  rasterizer budget, the golden-file transform, now `withoutPucks`). The
  hand-rollback and `tablesAddedBy` lessons are rewritten for
  `signettest.RollBack` and `CreateAt`, and three lessons from this job
  are added: run a step that writes authored items through `CheckDB`,
  order migration output by content rather than same-millisecond IDs, and
  check the licence of the exact font file shipped.
  The release notes' evidence section is filled from posted evidence
  after acceptance, as for 3.8.0.
- The self-review (a fresh context, before review) added:
  - an end-to-end count-form test, `TestCanvasCountFormThroughARealOpen`:
    the garden puck planted with 200 boards and 100 captured chain codes
    only its board cites, opened for real; its entry takes the count
    form, read through the journal, and its Markdown file names all 302
    attachments (ruling 4's size case; the self-review's M3);
  - the owner pages that stay, in the release notes (criterion 8);
  - `signetdb.IsEnvironment`: import reports a cancelled context or a
    SQLite busy, full, I/O, memory, open, read-only or interrupt failure
    inside a later step as it is, and only a refusal of the archive's
    rows as an invalid archive;
  - the removal of the page-edit slots in `bodies.go`, which nothing
    called once the board page went, and of stale comments naming it.

## Order of work

Each step is a commit that leaves `bin/ci` passing. Pushes come in stages
so the reviewer can attack each one: push A is steps 1–2, push B steps 3–4,
push C step 5, push D step 6.

1. **Fixture.** `bin/canvas-removal-fixture` and
   `internal/signetdb/testdata/v3.8.0-pucks/`. A test only checks the
   fixture's shape: schema 12, every block type, retired blocks,
   references, citations, images and droid jobs.
2. **Conversion.** `RemoveCanvas` and its tests at the signetdb level,
   exported like `OneCanvas` but not yet in `Kind.Steps`. Inside its one
   transaction it works in this order:
   1. Read the pucks and blocks; build the files. With no pucks, nothing in
      steps 2 and 3 runs, and the step reads no `server_device_id` (L3):
      `Create` runs step 13 on a new signet before `signet_meta` has one,
      as `retireTodoBlocks` already allows for.
   2. Insert blobs, attachments, versions, attachment text and item IDs,
      under one system write.
   3. Write the journal entries.
   4. End the findability jobs that offer canvas pieces.
   5. Delete puck search rows (with their FTS deletes), embeddings,
      embed-queue entries, puck and block item IDs, and `puck_save`
      requests.
   6. Delete the piece label rows from `context_labels`: a board's
      (`<block>@<hash>`, 3.5 on), a block version's, and the bare block ID
      that 3.3's and 3.4's `writeLabel` keyed an html piece's label by
      (the self-review's M2). It is a
      step 1 history table, so its `no_delete` trigger is dropped for the
      delete and recreated with its exact step 1 text straight after (M5).
   7. Rebuild `citations`, recreating its indexes, its `no_update` and
      `no_delete` triggers and its key guard.
   8. Mark the board images no attachment names as unreferenced, so the
      30-day sweep clock starts.
   9. Recreate `blobs_sweep_only` with the current `liveBlob`, and drop
      the board mark triggers.
   10. Drop each canvas table's triggers, indexes and table, children
       first: `board_text_dirty`, `puck_ref_elements`, `puck_refs`,
       `board_files`, `board_changes`, `board_elements`, `puck_sequences`,
       `block_versions`, `puck_blocks`, `puck_versions`, `pucks`.
   11. Record the counts in `signet_meta`.

   Push A also carries the Excalidraw check on a split file (Decisions,
   Size cap), run while the vendored package is still present.
3. **Server surface.** Remove the tools, routes and output. Move `/c/` out
   of the holotable package and retarget the criterion 2 tests. Delete the
   holotable, `web/holotable`, the bin scripts, their `bin/ci` steps, the
   dependencies and the NOTICE entries. The tables still exist; nothing
   reads them from the server. Creed version 15 lands here, not in step 6:
   the Creed names the tools, and its tests list the served tools, so it
   changes in the same commit as they do. The droid backlog's
   `unlabelled_puck_pieces` field goes here too, because `signet_status`
   shows it and criterion 1's test reads that answer.
4. **Internals.** Remove the memory, searchindex and droid canvas code, the
   citation block branches, the item rules and the puck reference. After
   this, no code outside the migration reads a canvas table.
5. **Wire the step.**
   - Append step 13 to `Kind.Steps`.
   - Split `liveBlob` and update the sweep and `ServedBlob`.
   - Make import create at the archive's schema.
   - Update the backup drill and its rollback.
   - Add the end-to-end tests: the fixture through a real
     `OpenServiceDB`, then `CheckDB`, search, get, `bounty_prime`, the
     droid and import.
6. **Creed, docs, release.** Creed version 15, the server instructions,
   docs, the design banners, repository lessons, the 4.0.0 release notes
   and `VERSION`.

7. **Pre-release fix (acceptance on the 4.0.0 candidate).** Acceptance
   stopped the release before anything was published, with two findings:
   - A refused step 13 reached `mandalore serve` only as "cannot open its
     database", because the server hides every open error in case it names
     a path. An in-place upgrade now wraps a step's failure in `StepError`,
     as import does, and the server shows a `StepError`'s text. Every
     step's errors were checked: they are fixed text, numbers, constant
     table names, wrapped SQLite or JSON errors, and stored IDs, which a
     step now prints only when they have an ID's shape. A refused
     attachment name isn't quoted; the error says what the file holds
     (the Markdown file, a board, an image or a chain code's copy, by
     ID). `mandalore adopt`'s open, which can upgrade too, reports a
     step's refusal the same way.
   - 3.8.0's last droid health line, which counts the removed piece class,
     showed in `signet_status` until the hourly droid task ran. Start now
     drops that one row, matched by its 3.x clause, with its schedule row,
     so the droid runs on the first tick and rewrites it. Other rows,
     whose text can hold owner-chosen names, are never matched. The
     calling installation's fit in `signet_status` likewise leaves out
     3.x's call and error counts for the removed tools (kept 14 days)
     and sightings of duties the Creed no longer lists, such as show
     (kept 90 days), when it reads them; they age out of `server.db`.
   - The new failed-upgrade test (`cmd/mandalore/serve_upgrade_test.go`)
     joins criterion 7's exclusions, beside the other 3.x upgrade tests.

If the work departs from this plan, `plan.md` changes in the same PR.

## Risks

The prototype ran a draft step 13 on the 3.8.0 fixture before this plan
was pushed. It converted all 13 pucks into 27 attachments plus 4 source
copies, with `foreign_key_check` and `integrity_check` clean, and found
these breaks:

- **The blob sweep fails after the drop** with "no such table:
  board_files". Recreating the trigger isn't enough: the Go sweep query and
  `ServedBlob` build the same `liveBlob` text. Step 5 splits it into the
  frozen step 1 definition and a current one, and a test runs a sweep on
  the migrated fixture.
- **Block citations' locators and quotes would be lost.** Rebuilding
  `citations` drops them, which is why the Markdown file carries them.
- **Journal entry IDs use memory's ID scheme** (`event-` and hex), not
  signetdb's ULID prefixes. Step 13 makes them the memory way, and a test
  checks that the converted entries read through the journal API.
- **Source copies need a file extension** from the chain code's media
  type. Without one they open badly.
- **The search index rebuilds on first start.** `ensureIndex` finds the
  new attachments missing from the index and rebuilds the whole index once.
  Embeddings are a separate table keyed by item and content hash, so the
  rebuild keeps them; step 13 deletes only the puck pieces' embeddings.
  On the fixtures the upgrade and rebuild take well under a second, which
  says nothing about a real signet, so the release notes say the rebuild
  happens once, inside opening the signet, and grows with its searchable
  text, with no figure; acceptance can time it on a large synthetic
  signet.

From the reviewer's prep, each by name:

1. **The blob-sweep trigger** reads `board_files` and `board_elements`.
   Step 13 recreates it without them, and step 1 keeps its original text,
   because `Create` still runs step 1 first. A test creates a fresh 4.0
   signet and checks that no trigger, index or view names a dropped table.
2. **Portable import** creates the signet at the latest schema and wants an
   exact table match, so a 3.x export with pucks would be refused. Import
   creates at the archive's schema, loads, then runs the later steps
   (Order of work, step 5). Tests import the 3.8.0 and 3.4.0 fixtures'
   exports and compare the result with the same signets upgraded in place:
   the same attachments (names, media types, bytes) and journal entries,
   up to IDs.
3. **`/c/` pages render through the holotable package**, with `page.css`
   from `/h/`. The template moves into `internal/server` and the
   stylesheet is inlined. The page policy may tighten, never loosen. The
   browser harness and `TestChaincodePage` follow the move.
4. **Cookie, loopback-trust, `pages_url` and link-note tests target `/p/`**
   or use `puck_save`. The table under Proof, criterion 2, maps each one to
   its new route, or names it for deletion with the reason. The code review
   checks the diff against that table.
5. **Chain codes cited only by a puck** are copied as attachments, as the
   round 2 ruling says.
6. **Queued or leased findability jobs** with puck items are ended as
   failed (Decisions, Droid). A
   test leases a job on the 3.8.0 fixture before the upgrade and reports
   it after, and the report is refused as a lapsed lease. Reporting a
   fresh 4.0 job still works.

Others:

- **Interrupted or failed upgrade.** The step runs inside
  `sqlstore.upgrade`'s one transaction, after the snapshot. It uses only
  SQL on that transaction: no store API, no files, no embedder. A failure
  leaves schema 12 with every table and row intact, and the next start
  redoes the step from scratch. A rerun after success is a no-op, because
  `user_version` is 13. Each attempt writes a full-size snapshot, which
  the release notes say.
- **Memory and time in one transaction.** One board's files are built at a
  time. The largest embedded file is 25 MiB, so a board holds a few times
  that at once, while its images are read and encoded. Step 5 times the
  fixture's migration and the oversized-board test's.
- **Readers opened before the step** keep the old schema. The upgrade runs
  before the server serves, as today.
- **Downgrade.** 3.8.0 refuses a schema 13 signet as newer. Rollback is
  the snapshot (see Rollback).
- **Older clients.** A harness that cached `puck_save` gets an
  unknown-tool error, and the Go SDK client closes its session after one.
  The Creed notice tells it to refit.
- **Old `/p/` links** in record text and in clients' history now 404.
  That's ruled, and the release notes say it.
- **Race-step time.** `internal/server` and `internal/memory` run near Go's
  600 s limit under `go test -race`. Removing code should help. Every
  `bin/ci` receipt states each race step's time from its log.
- **Security pass.** The PR's validation covers it:
  - `/p/` and `/h/` 404 on both listeners, signed in and out, with no
    redirect;
  - the `/c/` policy is equal or stricter;
  - Cross-Origin-Opener-Policy and the owner protections are unchanged;
  - no removed route leaves a handler reachable through `pages_listen`;
  - migration-made attachment names pass `checkAttachmentName`, and a
    hostile title can't make a path;
  - copied HTML lands only inside a Markdown fence and is never served as
    HTML. `/b/` shows only bytes that sniff as PNG, JPEG, GIF or WebP
    inline, and serves everything else as an `application/octet-stream`
    download under the file policy, so converted HTML, Markdown,
    `.excalidraw` files and HTML chain-code snapshots can't run on the
    owner's origin. This stays as it is;
  - image media types come from sniffing the bytes, never from a stored
    or claimed type;
  - every history table keeps refusing UPDATE and DELETE after step 13,
    and every guarded table keeps refusing replacement (M5).
- **Hidden dependents of the dropped tables.** The FK check, a sweep, a
  drill, an export, an import and `CheckDB` all run on the migrated
  fixture. So does a `sqlite_master` scan for the dropped table names,
  where only the `search_items` CHECK may name `puck`.

## Proof

All of these are new or retargeted tests in `bin/ci`. The fixture is
synthetic.

- **Criterion 3, conversion (the 3.8.0 fixture through a real open).**
  - Every puck's live board becomes an `.excalidraw` file whose elements
    equal the board's live elements, in index order, with each image's
    bytes. Every retired board, html block and record block is present
    and marked retired. The citations' locators and quotes appear in the
    Markdown.
  - Each puck has one journal entry in its scope, naming the old puck ID,
    its archived state and every attachment made.
  - The canvas tables are gone, along with every derived row listed under
    Order of work, step 2. `citations` holds exactly the revision
    citations it held before.
  - The referencing records keep their text and revisions, and their
    revision citations stay.
  - `CheckDB` is clean, a blob sweep runs, and an export runs.
  - `search` finds a converted board by its label text and by a frame's
    name, through the Markdown file's attachment text (L1).
  - After step 13, every table `HistoryTables()` lists refuses UPDATE and
    DELETE, and every guarded table refuses a replacing INSERT, including
    `citations` and `context_labels` (M5).
- **Criterion 3, the 3.4.0 fixture** through steps 11, 12 and 13.
- **Criterion 3, a planted todos block** in a copy of the fixture,
  labelled as planted in the test.
- **Criterion 3, oversized board.** A board planted in a copy of the
  fixture, labelled as planted, whose elements and images come to more
  than `DefaultMaxBlobBytes` (25 MiB) once embedded. It shares one image
  with a retired board of the same puck. Then:
  - every image survives byte for byte, as one attachment per fileId for
    the puck, with its sniffed media type;
  - each image element keeps its fields and names its attachment in
    `customData`;
  - the Markdown file maps each fileId to its attachment.

  A board just under the bound stays embedded.
- **Criterion 3, failure.** A board planted with more than 25 MiB of
  elements alone fails the open, naming the puck, and leaves the signet
  at schema 12 with every canvas row intact. A Markdown file planted past
  the bound fails the same way.
- **Journal entries.** Each form is tested, and each entry is at most
  4,096 bytes and reads through the journal API:
  - a puck with a 40-image split board gets the full ID list;
  - one with 200 images gets the short form;
  - a planted puck with 200 boards, live and retired, and over 100 source
    copies gets the count form.
- **Markdown fences.** An html block whose HTML holds a run of four
  backticks is fenced with five, and the file renders it intact (L4).
- **New signet.** `Create` runs step 13 with no pucks and no
  `server_device_id` and succeeds. No trigger, index or view in the new
  signet names a dropped table (L3).
- **Criterion 3, rerun and interruption.** A run cancelled partway, by a
  hook that fails after the drops begin, leaves schema 12 intact. The next
  open converts exactly once: one journal entry per puck, no duplicate
  attachments. Opening the converted signet again changes nothing.
- **File names.** A title that empties falls back to the puck ID, a shared
  title in one bounty gives distinct names, and a hostile title
  (`../`, controls, bidi marks) gives a valid relative name. The worst
  case under Decisions, File names, keeps every name within 256 bytes,
  valid and distinct (M2).
- **Chain code cited only by a board** gets a source copy named in the
  Markdown and the journal entry. A chain code also cited by a record
  doesn't. A hidden one cited only by a board is copied too. A bookmark
  with no text and no file gets no attachment and is named in the
  Markdown with its URL (L5).
- **Criterion 4.** A 4.0 export has no canvas table. Importing the 3.8.0
  and 3.4.0 exports converts them, matching the in-place upgrade.
- **Criterion 6.** A queued or leased puck job ends failed with the
  canvas reason, and a held lease's report is refused as not leased. Upkeep and status counts have no
  puck field. A 3.x board label's revert is refused clearly.
- **Ruling round 2, 6.** A 3.x backup generation restored with a 4.0
  binary opens and is converted.
- **Criterion 1.**
  - The tool list has no `puck_save` or `puck_render`.
  - A walk of every tool's name, description and argument schema finds no
    `puck`, `holotable`, `board` or `excalidraw`, and neither do the
    server instructions.
  - `memory_save` refuses a `puck` argument as unknown.
  - `get` and `search` refuse the removed types and class.
  - `bounty_prime`, `get`, `search` and `signet_status` output have no
    puck field.
- **Criterion 2.**
  - `/p/…` and `/h/…` return 404 on both listeners, signed in and signed
    out, including the old `/events`, `/edits`, `/render.svg`,
    `/render.png` and `/records/` paths.
  - What stays keeps its tests: `/b/` (`TestBlobDownloads`,
    `TestStoredFileThroughTheProxy`), `/c/` (`TestChaincodePage`, its
    policy asserted exactly), `/owner/*` (the oauth owner tests) and
    `/creed` (`TestCreedPage`), each run as in 3.8.0.
  - Every test in `internal/server` that touched `/p/` or `/h/` or used
    `puck_save` is in this table (M4), with its new route or its deletion
    and the reason. The helper `signedIn`, which opened a `/p/` page,
    opens a `/c/` page instead. It is how the plain-http localhost
    cookie's sign-in is exercised. `TestOwnerCookieRule` is a unit test of
    the cookie rule that never used a page, and stays as it is.

    | Test | After 4.0 |
    |---|---|
    | `TestLoopbackOwnerPages` | `/c/` and `/b/`, signed in through `signedIn` over plain http on localhost: the 3.7.0 cookie |
    | `TestLoopbackOwnerGate` | `/c/` and `/b/` |
    | `TestLoopbackPageRefusals` | GETs on `/c/`; the refused POSTs move from `/p/…/edits` to `/owner/login/begin`, whose control answers 200 once a passkey is enrolled (`/owner/register/begin` refuses without an enrollment token, so its control couldn't pass) |
    | `TestLoopbackPageHeaders` | the `/owner`, `/creed` and `/c/` rows stay; the board page's row goes, with its page |
    | `TestLoopbackRedirect` | `/c/` |
    | `TestLoopbackIPPublicURL` | `/c/` |
    | `TestPlantedCookieDoesNotSignOut` | `/c/` |
    | `TestSwitchLoopbackToOAuth` | `/c/` |
    | `TestLinkNoteFitsTheBudgets` | `get` on a long attachment and on a long chain code, each with its `/b/` link and `link_note` within `get`'s page budget: no tool returns a `/c/` link (only `puck_save` did) |
    | `TestLoopbackReadScopeOwnerEdits` | deleted: it proved a read-only `local_scope` doesn't block the owner's board edits, and no owner edit of content remains |
    | `TestPagesPortServesOnlyOwnerPaths` | the `/p/x` and `/h/x` rows become the removed paths `route_removal_test.go` names, still asserting 404; the `/P/x` row, which tested the board route's letter case, goes; the other rows stay |
    | `TestPagesPortHost` | `/c/x` in place of `/p/x` |
    | `TestPagesPortRefusals` | `/c/<chain code>` in place of `/p/<puck>` |
    | `TestPagesPortRefusesOtherSites` | `/c/` and `/b/` |
    | `TestPagesPortRefusesSpeculativeLoads` | `/c/` |
    | `TestPagesHostIsRefusedOnListen` | `/c/x` in place of `/p/x` |
    | `TestOwnerPagesOnListenRedirect` | the `/b/x`, `/c/x` and `/owner/*` rows stay; the `/h/x` and `/p/…` rows move to `TestRemovedPageRoutesAreNotFound`, which asserts their plain 404 on listen's local Hosts |
    | `TestOwnerThroughTheProxy` | `/c/` and `/b/` through the proxy, and a POST to `/owner/login/begin` in place of the `/p/…/edits` POST: refused with `public_url`'s Origin, answered with `pages_url`'s (the control) |
    | `TestSignedOutPeer` | `/c/` |
    | `TestSessionBelongsToItsAddress` | `/c/` |
    | `TestLinkNoteAtPagesURL` | unchanged: it tests `linkNote`'s wording as enrollment and `pages_url` change, and never opened a page |
    | `TestRunServesBothPorts` | `/c/` in place of `/p/` and its `/events` stream |
    | `TestLongAndLargeThroughTheProxy` | deleted: it carried the board page's long-lived event stream and large edit bodies, and no route left streams or takes a large owner body; a large download through the proxy stays covered by `TestStoredFileThroughTheProxy` |
    | `TestBoardLinksToOwnAddresses` | deleted: the board element link rule goes with boards |
    | `unauthenticatedRequests` (`unauthenticated_test.go`) | as the next sentence says, with the two 404 rows' paths named in `route_removal_test.go` (`removedPageEdit`, `removedPageAsset`), so this file stays out of the sweep: "page, signed out" and "page, forged" become GETs of `/c/<chain code>`; "edits, forged" becomes a forged-cookie POST to `/owner/register/begin` with the `Origin` header; "edits, signed out" is already covered by the owner enrollment rows and goes; two new rows assert 404 for `/p/…` and `/h/…` |
    | `TestTricklingOwnerEditIsCutOff`, `TestTricklingOwnerEditCutOffWithinTheDeadline`, `TestEditDeadlineEndsWithTheBody`, `TestOversizedEditIsRefusedAndChunkedIsRead` (`edits_deadline_test.go`) | deleted: they bound the owner's board edit bodies; a trickled body on every remaining route stays covered by `TestTricklingUnauthenticatedBodyIsCutOff` |
    | `edits_reply_test.go` (all) | deleted: the board edit replies go |
    | `TestBlobDownloads` | stays; any board image it served is replaced by an attachment |
    | `TestRevokedSessionEndsTheStream` | renamed `TestRevokedSessionIsRefused`; becomes a check that a revoked session is refused on `/c/` and `/b/`, as no stream remains |
    | `TestHostileTextOnThePage` | moves to `/c/`: a chain code's hostile title and text are escaped |
    | `TestDuplicatePuckAcrossSignets` | deleted; `TestDuplicateChaincodeAcrossSignets` keeps the shared lookup's duplicate check, under the renamed sentinel |
    | `TestPuckPageSessionAndPolicy`, `TestEventsResumeFromLastEventID`, `TestFutureResumePointStillGetsChanges`, `TestEditBatchIsCheckedFirst`, `TestPageEditRefusals`, `TestPageEditsQueueWithAgentSaves` | deleted: the board page, its stream and its edits go; session and policy checks on the staying pages are the rows above |
    | `TestCitationsPageInGet`, `TestDroppedCitationsInReceipts` | `memory_save` citations in place of `puck_save` cites |
    | `TestNoPageEditMakesATodo` | deleted with page edits; `TestNoTodoIsServed` and `TestNoWritePathMakesATodo` stay |
    | `TestServeForBrowser` (`browser_harness_test.go`) | deleted with `web/holotable`, whose scripts drove it; the `/c/` page's policy stays asserted exactly by `TestChaincodePage` |
    | `TestPagePolicyIsExact` | deleted with the board page, whose policy it asserted; `TestChaincodePage` asserts the `/c/` page's exactly |
    | `TestRemovedPageRoutesAreNotFound` (new, `route_removal_test.go`) | `/p/…` and `/h/…`, the old sub-paths included, answer a plain-text 404 with no redirect for GET, HEAD and POST on listen and through `pages_url`, signed out and signed in, with a `/c/` page as the signed-in control; on listen with `pages_url` set they don't redirect where `/c/x` does |
    | `TestToolSurfaceHasNoCanvas` (new, `route_removal_test.go`) | criterion 1: the writer's, reader's and droid's tool lists and the instructions, walked for the canvas words; `memory_save` with `puck` refused, with the same save without it as the control; `get` with the removed types and `search` with the removed class refused; `bounty_prime`, `get`, `search` and `signet_status` answers without `puck` |
    | `board_test.go`, `board_connections_test.go`, `board_text_timing_test.go`, `frame_test.go`, `pucks_test.go`, `render_test.go`, `preview_test.go` | deleted: canvas features only (board merge and connections, board-text latency, frames and cursors, `puck_save`, `puck_render`, the record preview at `/p/…/records/`) |

    Tool-surface tests that mention pucks but no route (`creed_test.go`,
    `context_test.go`, `named_scope_test.go`, `hybrid_test.go`,
    `prime_budget_test.go`, `unchanged_droid_test.go`) change with the
    tools under criterion 1, and the goldens as Files that change says.
- **Criterion 5.** `creed_get` reports version 15. `memory_context` with
  `creed_version` 14 gets the refit notice. `dutiesByVersion` has version
  15 without `show`.
- **Criterion 7.** This sweep, run at the repository root, must print
  nothing:

  ```sh
  git grep -IPn '(?i)\bpucks?\b|puck_|puck-|holotable|excalidraw|\bboards?\b|board_|block_version|\bcanvas(es)?\b|(?<![\w.~-])/[ph]/' -- . \
    ':!docs/changes' ':!docs/evidence' ':!docs/history' ':!docs/plans' ':!docs/discovery' ':!docs/decisions' \
    ':!docs/design/3.0' ':!docs/releases/[0-3]*' ':!docs/releases/4.0.0.md' ':!**/testdata/v3.*' \
    ':!internal/signetdb/one_canvas.go' ':!internal/signetdb/remove_canvas.go' ':!internal/signetdb/remove_canvas_test.go' \
    ':!internal/signetdb/canvas_fixture_test.go' ':!internal/memory/canvas_removal_test.go' \
    ':!internal/memory/schema_upgrade_test.go' ':!internal/memory/drop_todos_test.go' ':!internal/backup/upgrade_drill_test.go' \
    ':!internal/droid/upgrade_test.go' ':!internal/droid/canvas_removal_test.go' \
    ':!internal/portable/canvas_import_test.go' ':!internal/server/route_removal_test.go' \
    ':!cmd/mandalore/serve_upgrade_test.go' \
    ':!bin/puck-migration-fixture' ':!bin/canvas-removal-fixture' \
    ':!internal/extract/testdata/pages/divsoup-bread.html' \
    ':!internal/creed/creed_test.go' ':!internal/server/testdata/prime-from-base.golden' \
    ':!internal/server/prime_budget_test.go' ':!internal/server/unchanged_test.go' \
    ':!internal/server/unchanged_droid_test.go' \
  | grep -viE 'project board|board status|the board now has|[|] Board [|]|report board|board is closed|release board'
  ```

  `-I` leaves out binary files (the bundled pdfium WebAssembly matched).
  The filter's last two phrases are `docs/runbook.md`'s GitHub Projects
  "Report board" and `docs/migration.md`'s note about another project's
  closed board. The recipe page fixture is excluded for a `/p/41` link it
  holds (review 2, N3).

  The bare `/p/` and `/h/` alternative catches docs that write a route in
  backticks (L2). The sweep's output must be empty except for two files
  the PR lists line by line:
  - `internal/signetdb/schema.go`: every remaining hit must lie inside
    steps 1–12 or `liveBlobV1`. The file isn't exempt whole, because
    `HistoryTables` is current code (L2). The current `liveBlob` lives in
    `remove_canvas.go` beside step 13, and `TablesAddedAfter` went once
    import created the signet at the archive's schema.
  - `docs/repository.md`: lessons about 3.x migration code that stays
    (steps 7, 11 and 13, the fixtures).

  The excluded paths, each allowed as a whole:
  - historical records: past plans, evidence, decisions, discovery and
    the 3.0 design docs, with their banners;
  - release notes up to 3.8.0, and the 4.0.0 notes, which describe the
    removal;
  - the 3.x fixtures and their generators;
  - the 3.x migration code: `one_canvas.go`, step 13 and its tests;
  - the tests of upgrades from 3.x: the fixture shape test, the end-to-end
    step 13 test, the schema upgrade test (`rollBack`), step 7's upgrade
    test (`drop_todos_test.go`, which plants 3.x pucks), the backup drill's
    upgrade test, the droid upgrade tests, the 3.x import tests;
  - the 404 test for the removed routes;
  - SDLC wording about the GitHub Project board and the two unrelated
    boards above, filtered by the final `grep`;
  - the extraction test's recipe page fixture;
  - the records of past releases' answers that tests compare with, which
    can't be re-recorded (repository lessons): the Creed's duty history
    (`dutiesByVersion` keeps versions 3 to 14's `show:puck_save`), the
    `bounty_prime` base recording and the transform that takes its pucks
    out (`withoutPucks`), and the two re-recorded goldens' tests, whose
    comments name each re-recording's changed spans, #419's and #441's;
  - the evaluation set's "release board", a synthetic note about a release
    plan, filtered by the final `grep`: changing it would change the set's
    hash and the v2.5.1 baseline.

  `ids.go` needs no exception: its comment on the kept `blk`, `pv` and
  `bv` prefixes names the steps, not the canvas. The `search_items` CHECK's
  `'puck'` is in step 1's text in `schema.go`. If a new test file is needed
  for an upgrade, it joins this list in the same commit, and the PR shows
  the final pattern.
- **Criterion 8.**
  - `bin/ci` passes, with its race step times stated, along with
    `bin/sdlc check` and govulncheck.
  - Before merge, the binary is checked over MCP (loopback-trust,
    `local_scope` read-write, `listen 127.0.0.1`) against a copy of the
    3.8.0 fixture: the tool list, the converted attachments through `get`,
    and `/p/` and `/h/` 404.
  - The release follows the repository's local release path.
  - The 4.0.0 notes (L6) say, in this order where the order matters:
    - first, that 4.0.0 removes the canvas (pucks, boards, Excalidraw,
      the holotable);
    - what happens to existing pucks: the attachments, the Markdown file,
      the journal entry, retired blocks, split images and source copies;
    - that the Creed is now version 15, with the refit step;
    - that the owner pages remain for files (`/b/`) and sources (`/c/`),
      with sign-in, enrollment and `/creed`;
    - that `/p/` and `/h/` should be dropped from the Cloudflare WAF
      allowlist, and that old `/p/` links now 404;
    - the `signet.db.pre-v13-*` snapshot: that it holds the full canvas
      history, and when it can be removed (once the 4.0 server is
      accepted);
    - that each failed start leaves another full-size snapshot;
    - the one-off search-index rebuild at first start (no figure: see
      Risks);
    - rollback by the snapshot, and that writes made on 4.0 are lost by
      it.
- **Independent verifier.** Runs the release binary on a copy of the
  fixture and a 3.8.0-exported archive: the upgrade, the conversion, the
  journal, the routes and `creed_get`.

## Rollback

- **Before release:** revert the PR.
- **After release**, the 4.0 schema step is one-way. 3.8.0 refuses schema
  13, and a 4.0 export can't be imported by 3.8.0.
  - To go back: stop the 4.0 server and restore the
    `signet.db.pre-v13-*` snapshot the upgrade wrote. It is the exact
    schema 12 signet, canvas history included. Then run 3.8.0.
  - Writes made on 4.0 after the upgrade are lost unless they are redone.
    The release notes say so and tell the owner to keep the snapshot until
    the 4.0 server is accepted.
  - The Cloudflare allowlist change and the harness refit are undone by
    hand.

## Release record

4.0.0 is published, tagged `v4.0.0` at `3921205`, the merge of
[#443](https://github.com/acoz-labs/mandalore/pull/443); the removal itself
is [#442](https://github.com/acoz-labs/mandalore/pull/442), merged as
`a8cffa8`. Criteria 1 to 8 passed on the candidate's own files.

- The plan passed review in two rounds and a scoped confirmation. Two stage
  attacks ran on the work in progress, and the code took its four budgeted
  rounds, two on each PR, each risky round with its security pass.
- Acceptance stopped the first candidate, built from #442's merge, before
  nomination: a refused upgrade didn't name the puck, and `signet_status`
  kept 3.x canvas lines. #443 fixed both (Order of work, step 7).
- The 63 black-box checks passed natively on darwin/arm64 and linux/arm64,
  seeded through published 3.8.0's own tools, with the v3.8.0 fixture and a
  planted refused upgrade. The launcher's 14 checks passed on each.
- The rollback this plan describes ran on both: 3.8.0 read and wrote on the
  restored snapshot, and 4.0.0 upgraded it again.
- The published files match the accepted ones, and the public install passed
  on macOS arm64, fresh and over 3.8.0, with a rollback and forward again. It
  wasn't run on Linux.

**No low was accepted:** every review finding was fixed before merge.

**Not covered:** a real owner signet, linux/amd64 and darwin/amd64 beyond
their hashes, a server image (none is published, #188), and the owner pages
in a browser.

The [4.0.0 release notes](../../releases/4.0.0.md#evidence-and-scope) link
each review, receipt and comment.
