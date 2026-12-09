# Plan: one Excalidraw canvas per topic, and the 3.4.0 board bugs

## Issue

Refs #419. A topic (bounty) gets at most one puck, and a puck becomes one
infinite Excalidraw canvas that fills the browser window, with frames to
separate discussions and element links to records; HTML and record blocks
go, existing pucks migrate by fixed rules, and the three board bugs found
in 3.4.0 are reproduced in a real browser and fixed. Release target 3.5.0.

## Decisions

The requester's rulings (2026-12-08), the reviewer's read-only prep
(H1–H6, M1–M5, L1–L3) and the reproductions below settle these.

- **Several board blocks in one puck (H1):** the first board block by
  position is the canvas; later board blocks are archived (a removal
  version, kept in history), not folded in. The release notes give the
  count.
- **Several pucks in one topic (H2):** the newest puck that has a live
  board becomes the canvas; a topic with no board at all gets an empty
  canvas added to its newest puck. "Newest" is the puck's creation write
  time, then its ID. Every other unarchived puck in the topic is archived.
  One canvas per topic counts only unarchived pucks: unarchiving a puck in
  a topic that has an unarchived one is refused (`puck.exists`, naming the
  canvas).
- **Concurrent creates (H2):** every puck write runs in one SQLite write
  transaction (`BEGIN IMMEDIATE`, `internal/signetdb`), and the
  one-per-topic check runs inside it, so two agents, or the CLI beside the
  server, are serialised by SQLite's write lock and the second sees the
  first. `CheckDB` (the start-time and daily database check, and import)
  also reports any topic with two unarchived pucks or a puck with a live
  non-board block, so a breach can't stay silent.
- **A second `puck_save` for a topic (ruling 7):** returns the existing
  canvas, applies the save's changes to it, and says so in the receipt
  (`existing: true` and a note naming the puck).
- **Schema step 11 (M1):** the migration is a schema step, so it runs once
  under the upgrade's snapshot. Rollback to 3.4.x is that pre-upgrade
  snapshot (named for the schema it goes to: `signet.db.pre-v12-…` for
  3.5.0, which also has step 12), losing writes since; the release notes
  say so.
  Without a step, 3.4.x would open the signet and could write HTML blocks
  and second pucks again.
- **Old archives (H3, ruling 3):** import of a 3.0–3.4 archive runs the
  same migration on the imported rows, in the import's transaction, so a
  restored archive can't bring back HTML blocks or second pucks.
- **Chain codes (H5, ruling 4):** `puck_save`'s `cites` keep working: they
  attach to the canvas block's version, as they attached to an HTML
  block's, and hide counts work as now. Cites on archived blocks stop
  counting as shown, which the existing query already does
  (`sqlCitedByPuck` reads unremoved blocks). The chain-code page stays,
  reached from the record preview's citations.
- **Findability (H6, ruling 5):** board text and frame names become the
  puck's search pieces, one piece per frame (named by the frame) and one
  for text outside frames. Before any code, step 1 measures the cost
  through the real page edit path: reindexing inline on each edit batch
  against reindexing once per board after edits settle. The plan's
  default is the second (a dirty mark in the write, the pieces rebuilt by
  upkeep at most every 30 s per board); the measurement decides and goes
  to the lead. The droid's staleness check moves from the block version
  to a hash of the piece's text.
- **The HTML sanitizer (H4):** its link rule is the one other user (board
  element links, through `board.Check`). The rule moves, unchanged, into
  the board package and gains record IDs (`rec-…`, and `record-…` from
  2.x migrations); the HTML sanitizer, its tests, its fuzz target, the
  link labels and cite links (`LabelLinks`, `CiteLinks`), the sanitizer
  error mapping and receipt notes, and the hostile-HTML browser table and
  its layer-failure hooks go. The strict page policy stays unchanged; the
  PR shows its policy string before and after (identical, or each change
  explained).
- **Record links and preview (M2):** an element whose `link` is a record
  ID opens a preview panel on the page (summary, body as text, kind,
  state, citations linking `/c/<chaincode>`). The panel reads
  `GET /p/<puck>/records/<record-id>`: the owner session, as the event
  stream; the record looked up only in the puck's own signet; a withdrawn
  record shows only that it was withdrawn, a missing one that it isn't in
  this signet; no CORS; the host and Origin checks the other `/p/` paths
  have. It sits under `/p/`, which the web firewall already allows: no new
  path prefix. The PR and release notes still list it.
- **Frames and record refs (M4):** `get` on a puck takes an optional
  `frame` and returns that frame's elements; any board read pages by
  element (a `cursor`), with `seq` to detect a change between pages.
  `puck_render` takes `frame` too. `memory_save`'s `puck` reference takes
  an optional `element` (a frame or element ID) stored in a new table
  (`puck_ref_elements`, schema step 12, keyed like `puck_refs`), since
  `puck_refs` is guarded history and import checks exact columns. `get`
  on the puck lists records saved from it with the element, marked
  `deleted` when the element is a tombstone. Old refs that name an
  archived HTML or record block stay valid and list as before. Revision
  restores and the droid's direct changes carry the element on, as they
  carry `puck_refs`.
- **The page (M3):** `/p/<puck>` is the canvas filling the window, with
  Excalidraw's toolbar, zoom, library and export as image
  (`saveAsImage: true`). Still off: export to Excalidraw's backend
  (`onExportToBackend` unset), AI tools, embeds, loading a scene file and
  saving to a file. The library holds the browser's own items; browsing
  Excalidraw's public library site is removed from the UI if Excalidraw
  allows it, and otherwise is a navigation in a new tab, which loads
  nothing into the page. The browser test proves export as PNG and SVG
  works under the unchanged policy with no worker and no off-server
  request.
- **Arrowheads:** not a bug (the agent-written arrows had no
  `endArrowhead`). The renderer keeps one open chevron for every head type
  and the release notes say so (L3).
- **Seq bound (acceptance 4, L2):** a one-word edit to an existing label
  on one open page raises `seq` by at most **2** (the text and its
  container's re-measure); an idle page, alone or beside a second page on
  the same canvas, changes `seq` by 0 over 30 s. Measured in the real
  browser test and stated in the PR.
- **#329** (rebase wording, the Go page model) is not folded in: the fixes
  are in the board module and are tested in Chrome, and the Go model does
  no binding repair. It is folded in only if code review finds the model
  needs it.

## Reproductions on 3.4.0 (before any fix)

Chrome (headless, the pinned `puppeteer-core`) against the existing browser
harness, on a synthetic board: an agent's ellipse and arrow, the owner
double-clicks each and types a label, clicks away, reloads; then the
requester's stored rows for the blank render. Logs are retained by the
author ($RETAINED/repro-*.log).

| Hypothesis | Result | Evidence |
|---|---|---|
| The page repairs bindings on a partial push (reviewer, from code) | **Confirmed** | After clicking away, the page's ellipse and arrow lost their `boundElements` entry at the same version while the server kept it; Excalidraw then stops drawing the label. Excalidraw 0.18.1's `restoreElements(…, {repairBindings: true})` drops a binding whose text isn't in the pushed elements, in place. Racy: seen in 2 of 4 runs. |
| The page applies pushes while the text editor is open | **Partly confirmed** | Pushes aren't held while editing; the edited text survives (Excalidraw keeps it) but its container doesn't, which is the row above. |
| The merge treats a container and its bound text as unrelated | **True, not the cause of the vanishing** | The server stores an orphan pair as given (a second text in the ellipse, unlisted). It is the cause of acceptance 2's inconsistent `get`, fixed by the server rule below. |
| The page saves non-element state (selection, pointer, zoom) | **Rejected** | 30 s idle on one page: 0 saves, `seq` unchanged, in every run. |
| Something else sends unchanged elements | **Found** | After a label edit the page also re-sent a text element nobody touched, at a new version (Excalidraw re-measures text); with two pages open one label cost 4 saves and `seq` +4. Two pages are the likely source of the reported idle rise. The sustained idle rise itself (hundreds of saves) isn't reproduced yet: step 1 continues with two pages, the orphan pair and font family 5 before the fix. |
| The page loses `containerId` on reload | **Observed** | In one run the reloaded page showed the ellipse label with no `containerId` while the server had it, at the same version, so nothing re-sent it. Step 1 pins the mechanism. |
| The renderer skips bound text | **Rejected** | It draws any live text. |
| Why the stored rows rendered blank | **Cause found** | The renderer paints by fractional index, and Excalidraw gives a label an index before its container's (seen in the browser); a filled container then paints over its label (0 dark pixels where the label is). The requester's rows as given (unfilled ellipse) draw the label in both SVG and PNG, once per text, so the orphan draws twice. Font family 5 plays no part: the renderer draws all text in the Go font. |
| Arrowheads missing | **Rejected** | Not a bug (above). |

## Files that change

The work ships as four PRs, each reviewed on its own (code review budget 3
each); this plan covers all four and is updated in the PR that departs
from it.

**PR 1, the board bugs** (no model change):

- `web/holotable/board.jsx`: run `restoreElements` with repair over the
  whole local scene with the push applied, never over the push alone;
  keep `known` and `base` on the server's unrepaired copy, so a repair is
  never taken for an owner's change; hold pushes while a text or linear
  editor is open and apply them when it closes; on load, repair an orphan
  bound text (one whose container lists another live text) by deleting
  it, as an owner's change, so the server converges; don't send a text
  element whose only change is Excalidraw's re-measure of an unchanged
  text (if step 1 confirms that as the churn).
- `internal/holotable/board` and `internal/memory/board.go`: a pair rule
  on every board write, agent or page: a live text naming a container
  that lists another live text is stored as a tombstone (a new version);
  a text naming a container that lists none is added to the container's
  `boundElements` (a new container version). The receipt names repairs.
  Re-recorded real 0.18.1 bound-text and arrow-label elements in
  `testdata/excalidraw-elements.json`, with `Normalized == false`
  asserted.
- `internal/holotable/render`: draw each bound text right after its
  container, centred in it (arrow labels at the arrow's midpoint), as
  Excalidraw does; a single-frame render (the frame's box and the
  elements in it).
- `web/holotable/browser-test.mjs` and the Go harness: acceptance 1, 2 and
  4 in Chrome, including two pages and a reload (below).
- `internal/holotable/assets/excalidraw/board.js` rebuilt by
  `bin/vendor-holotable` (same pinned dependencies).

**PR 2, one canvas per topic:**

- `internal/signetdb/schema.go`: step 11, the migration (below), plus the
  `CheckDB` rules; `internal/memory/schema_upgrade_test.go`
  (`stepIndexes`, `rollBack`) and the backup drill's hand rollback
  (`stepSixTodos`).
- `internal/portable`: import runs the step 11 migration on rows from an
  archive before schema 11.
- `internal/memory/pucks.go`, `page.go`, `item_checks.go`: one puck per
  topic, create-or-return, the unarchive refusal, board-only blocks;
  HTML search pieces and sanitizer notes go.
- `internal/server/pucks.go`, `pages.go`, `signet.go`, `tools3.go`,
  `tools.go`: `puck_save` takes a title, archive state, the canvas's
  elements and cites; `html` and `record` block types are refused
  (`input.invalid`); the page's html op goes; the sanitizer goes.
- `internal/holotable/sanitize`: removed; the link rule moves to
  `internal/holotable/board/link.go` with its tests, plus record IDs.
- `internal/holotable/holotable.go`, `assets/page.js`, `page.css`: block
  rendering, link labels and cite links go.
- `web/holotable/hostile.json` and the layer-failure modes of the browser
  test: removed with the HTML they tested.

**PR 3, frames, links and findability:**

- `internal/server` (`get`, `puck_render`, `memory_save`), and
  `internal/memory`: frame filter and paging, frame render, element refs
  (schema step 12, `puck_ref_elements`, in `tablesAddedBy`), the record
  preview path.
- `internal/searchindex` and `internal/droid`: board text and frame
  pieces, the hash-based staleness check, the job's text.
- `web/holotable/board.jsx`: record links open the preview panel; other
  links keep opening in a new tab without an opener.

**PR 4, the page and the release:**

- `internal/holotable/holotable.go`, `assets/page.js`, `page.css`,
  `web/holotable/board.jsx`: the full-window canvas and the UI options
  above.
- `internal/creed/creed.md`, `creed.go`: the puck definition and the
  `show` duty name a canvas, frames and links; `creed.Version` and
  `dutiesByVersion` move if a duty changes (M5).
- Docs: design note 07 gets a 3.5 section with the final shape;
  `docs/architecture.md`, `docs/interface.md`, `docs/server.md`, tool
  descriptions, `docs/repository.md` lessons, `bin/check-current-docs`
  if wording rules change.
- `VERSION` 3.5.0 and `docs/releases/3.5.0.md`: migration counts, the
  archived content, the rollback rule, the record preview path for the
  firewall list, the chevron note.

## The migration (step 11, and import)

One system write; history stays append-only (guarded tables are never
updated or deleted).

1. For each topic, in order: the canvas puck is the newest unarchived puck
   with a live board block; if none has one, the newest unarchived puck,
   which gets a new empty board block. Topics whose pucks are all
   archived are left as they are.
2. Every other unarchived puck in the topic gets an archived puck version.
3. In the canvas puck, the first live board block by position stays; every
   other live block (HTML, record, later boards) gets a removal version,
   as step 7 retired to-do blocks, and the puck's sequence advances once.
4. Archived pucks keep their blocks as they are: they aren't shown, and
   unarchiving is refused while the topic has a canvas.
5. HTML search rows of retired blocks are removed with them; their history
   stays readable through `get` on the block version.
6. The step logs, and the release notes report, how many pucks were
   archived and how many HTML, record and extra board blocks were
   retired.

The `puck_blocks.type` CHECK keeps its values, as step 7 kept `todos`:
rebuilding a guarded table would risk history for no change in behaviour.

## Order of work

1. **Finish the reproductions on 3.4.0** (the sustained idle rise, the
   reload's lost `containerId`), and measure findability reindexing
   through the real edit path; send both to the lead before PR 1's code.
2. **PR 1:** failing browser tests first (acceptance 1, 2, 4 and the
   renderer goldens), then the page, server pair rule and renderer fixes.
3. **PR 2:** migration tests on synthetic signets first (a multi-block
   puck; a topic with two pucks; a topic whose newest puck has no board;
   an HTML-only topic; an archived puck; a 3.4 archive imported), then
   step 11, the surface and the removals.
4. **PR 3:** frames, refs (step 12), the preview path with its auth tests,
   findability.
5. **PR 4:** the full-window page, Creed and docs, 3.5.0 notes and
   `VERSION`. Then a candidate build, and a stop for the requester's go
   before nomination. No deploy.

Each PR leaves `bin/ci` green.

## Risks

- **Migration hides content.** Only archive and removal versions are
  written, so everything stays in history; the rules are the rulings', the
  counts are in the notes, and each rule has its own test.
- **Rollback.** After the upgrade, 3.4.x refuses the signet; the only way back
  is the pre-upgrade snapshot, losing writes since. The notes say so.
- **Removing the sanitizer** could drop the link rule boards rely on; it
  moves first, with its tests, before the sanitizer goes.
- **The record preview** reaches record text from the page: owner session
  only, own signet only, text never HTML, and tests for signed out, a
  record in another signet, and a withdrawn record.
- **Excalidraw's full UI** could reach the network or need a looser policy:
  the browser test fails on any off-server request, worker or policy
  violation, with export and the library exercised.
- **Race step time (L1).** `internal/server`'s race run is split in two
  (about 265 s each on #415). Migration, renderer and pair-rule tests are
  single-goroutine and go in other packages or the plain step
  (`plainBuildOnly`); browser tests stay in the opt-in
  `bin/holotable-browser-test`. Each `bin/ci` run's race step times go in
  the PR.
- **Findability cost** on frequent page edits: measured before code, and
  bounded by the settle-then-reindex default if inline is too costly.

## Proof

- **Acceptance 1 (Chrome):** double-click a shape, type a label, click
  away; the label stays, survives a reload, shows in a second page, and
  `get` returns exactly one text bound to the shape and listed in its
  `boundElements`. Same for an arrow label. Run 20 times in a row, since
  the bug was racy.
- **Acceptance 2 (Chrome):** a scene seeded with an orphaned bound text
  shows the label once after load; `get` afterwards returns a consistent
  pair. A Go test of the server's pair rule covers agent writes.
- **Acceptance 3:** renderer goldens for a label centred in a filled
  container whose index sorts first, an arrow label at the midpoint,
  arrowheads, and one frame.
- **Acceptance 4 (Chrome):** 30 s idle, one page and two pages: `seq`
  unchanged. A one-word edit: `seq` rises by at most 2.
- **Acceptance 5:** create on first use; a second save returns the
  existing canvas with `existing: true`; `html` and `record` blocks are
  refused; unarchiving a second puck is refused; two concurrent creates
  (server and CLI) leave one canvas.
- **Acceptance 6:** a record link opens the preview for the owner;
  signed out it is refused (401); a record of another signet is 404; a
  withdrawn record shows only that; a record saved with a frame reference
  is listed by `get` on the puck.
- **Acceptance 7:** the migration tests above, at step 11 and through
  import of a 3.4 archive, with the counts checked.
- **Acceptance 8:** the existing convergence and freehand tests pass.
- **Security pass (risky):** the policy string diff, the preview's auth
  tests, the moved link rule's tests (including record IDs and refusals),
  `govulncheck`, and the browser test's off-server, worker and violation
  checks.
- **The independent verifier** runs `bin/ci`, `bin/holotable-browser-test`
  and the migration on a synthetic 3.4 signet with the release candidate
  binary.

## Rollback

Before release: revert the PRs. After release: reinstall 3.4.x and restore
the pre-upgrade snapshot the upgrade writes (`signet.db.pre-v12-…`),
losing writes made since the upgrade. Nothing is deleted by the migration, so content archived or
retired by it can also be read back from history on 3.5.
