# Plan: one Excalidraw canvas per topic, and the 3.4.0 board bugs

## Issue

Refs #419. A topic (bounty) gets at most one puck, and a puck becomes one
infinite Excalidraw canvas that fills the browser window, with frames to
separate discussions and element links to records; HTML and record blocks
go, existing pucks migrate by fixed rules, and the three board bugs found
in 3.4.0 are reproduced in a real browser and fixed. Release target 3.5.0.

## Decisions

The requester's rulings (2026-12-08), the reviewer's read-only prep
(H1–H6, M1–M5, L1–L3), plan review round 1, the lead's rulings within
the requester's, and the reproductions below settle these.

- **Several board blocks in one puck (H1):** the first board block by
  position is the canvas; later board blocks are archived (a removal
  version, kept in history), not folded in. The release notes give the
  count.
- **Several pucks in one topic (H2):** the newest puck that has a live
  board becomes the canvas; a topic with no board at all gets an empty
  canvas added to its newest puck. "Newest" is the puck's creation write
  time, then its ID. Every other unarchived puck in the topic is archived.
- **Every puck is board-only (review H1, the lead's ruling):** the
  migration retires the non-canvas blocks (HTML, record, and board blocks
  after the first by position) of every puck, archived or not, so history
  keeps them and no puck anywhere has a live non-board block. In an
  archived puck the canvas is its first live board block, if it has one.
- **Unarchive runs the one-canvas rule:** unarchiving a puck in a topic
  that has an unarchived puck is refused (`puck.exists`, naming the
  canvas); otherwise it succeeds, and a puck with no live board gets an
  empty board in the same write. So unarchiving can't bring back HTML,
  record or several boards: the migration already retired them.
- **Concurrent creates (H2):** every puck write runs in one SQLite write
  transaction (`BEGIN IMMEDIATE`, `internal/signetdb`), and the
  one-per-topic check runs inside it, so two agents, or the CLI beside the
  server, are serialised by SQLite's write lock and the second sees the
  first. `CheckDB` (the start-time and daily database check, and import)
  also reports three rules, so a breach can't stay silent: a topic with
  two unarchived pucks (reading unarchived pucks only); any puck, archived
  or not, with a live non-board block or more than one live board block
  (reading every puck); and an unarchived puck with no live board
  (reading unarchived pucks; review L4). The last can't arise through the
  surface, since create, unarchive and the migration each leave a board
  and no write removes the canvas's board, so the rule guards against a
  bug or a hand edit.
- **A second `puck_save` for a topic (ruling 7, review M4):** returns the
  existing canvas and says so in the receipt (`existing: true` and a note
  naming the puck). The agent never read that canvas, so any elements it
  sent go in as a partial write: nothing is deleted for being left out,
  an element sent with `isDeleted: true` is checked by #357's blind-write
  refusal as any write is, and a conflict is reported as usual. A
  different `title` is not applied: the canvas keeps its title, and the
  note says the title was kept (renaming is a save that names the puck).
- **Schema step 11 (M1):** the migration is a schema step, so it runs once
  under the upgrade's snapshot. Rollback to 3.4.x is the pre-3.5.0
  snapshot taken at the upgrade, before step 11 (named for the schema it
  goes to, `signet.db.pre-v12-…`, and covering steps 11 and 12), losing
  writes since; the release notes say so.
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
  through the real page edit path, reindexing inline on each edit batch
  against reindexing once per board after edits settle, and sends both to
  the lead. The requester chose the second: a dirty mark in the write,
  the pieces rebuilt by upkeep at most every 30 s per board. Measured
  (step 1, below): inline reindexing makes a page edit 2–4 times as
  costly, growing with the board. The search index's own check
  (`searchindex.Check`, run by the database check) derives the index from
  history, so it reindexes boards marked dirty before comparing; the
  droid's staleness check moves from the block version to a hash of the
  piece's text.
  As built (PR 3): the mark is a `board_text_dirty` row (step 12, derived,
  left out of exports). A board keeps the time of its first unindexed
  edit; an upkeep task rebuilds boards whose mark is at least 30 s old.
  The upkeep scheduler (`internal/upkeep`, unchanged since 3.0) looks for
  due tasks once a minute and schedules a task's next run a minute after
  its last run started, so a run that starts just after a tick waits for
  the tick after next: the task runs every 60 to 120 s. An edit is
  searchable after about 30 s plus up to 120 s (138 to 148 s measured in
  the 3.5.0 acceptance), and a board that keeps being edited is rebuilt
  every one to two minutes. (Two earlier wordings were wrong: PR 3's "30
  to 90 s after its last edit" timed from the last edit, and PR 4's
  "within about 90 s" assumed a run every minute; the release record
  corrects both.) The
  index check leaves marked boards out of both sides instead of
  rebuilding them, so an edit landing during a check can't read as a
  mismatch and trigger a whole-index rebuild; the search index's own
  upkeep rebuilds every marked board before its check, and opening a
  signet rebuilds any left marked when its server stopped. A retitle or an
  archive change rebuilds the board's pieces in its own write.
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
  stream; signed out it answers a bare 401, never the sign-in page that
  `/p/<puck>` itself serves; the record is looked up only in the puck's
  own signet; no CORS; the host and Origin checks the other `/p/` paths
  have. It sits under `/p/`, which the web firewall already allows: no new
  path prefix. The PR and release notes still list it. What the panel
  shows, by the record's state (review M7):
  - withdrawn, by anyone (the owner, an agent, or a droid's direct
    change): only that it was withdrawn, with no summary or body;
  - missing (not in this signet): only that it isn't in this signet;
  - content or visibility conflict: every current head, with a conflict
    note, as the 3.4 record block did;
  - move conflict (placed in more than one bounty): the record, with a
    note that its placement is in conflict;
  - a foundling (not yet placed in a bounty): the record, with a note
    that it is unplaced.
  Citation links carry the citation (`/c/<chaincode>?cit=<citation>`),
  which the chain-code page reads to mark the cited range; a chain code
  hidden by a droid shows on its page as it does today.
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
  (`onExportToBackend` unset), AI tools, embeds, and the `.excalidraw`
  file menu only (`canvasActions.loadScene` and `saveToActiveFile`: open
  and save a scene file).
- **Images stay on (requester's ruling, review M2):** the image tool
  (`tools.image: true`), paste and drop all keep working. Turning off the
  scene-file menu doesn't touch them: Excalidraw inserts images through
  its own image path, not the scene loader. Images keep the existing
  checks (PNG, JPEG, WebP or GIF by their bytes, at most 5 MiB, header
  dimensions checked before decoding) and the unchanged
  `img-src 'self' data: blob:`.
- **The library (review M1, the lead's ruling):** it holds the browser's
  own items. "Browse libraries" (which opens Excalidraw's public library
  site with the page's origin and path as its referrer) and "Publish
  library" (which posts the chosen items to Excalidraw's library backend)
  are removed from the UI. Excalidraw 0.18.1 has no option for either, so
  the build removes them the way it already patches Excalidraw: entries
  in the patch list of `web/holotable/build.mjs`, which fails the build
  unless each applies exactly once. If a patch can't reach them, a page
  stylesheet rule hides them instead; PR 4 says which shipped (review
  L5). The
  page policy's `connect-src 'self'` stays as a second layer, not the
  protection. The browser test opens the library menu, clicks every entry
  and fails on any off-server request or navigation, including a new tab.
- **Export as image** is proven in the browser test: PNG and SVG export
  work under the unchanged policy, with no worker, no off-server request
  and no policy violation.
- **Arrowheads:** not a bug (the agent-written arrows had no
  `endArrowhead`). The renderer keeps one open chevron for every head type
  and the release notes say so (L3).
- **Seq bound (acceptance 4, L2):** a one-word edit to an existing label
  on one open page raises `seq` by at most **2** (the text and its
  container's re-measure); an idle page, alone or beside a second page on
  the same canvas, changes `seq` by 0 over 30 s. Measured in the real
  browser test and stated in the PR.
- **The sustained idle rise is pinned (step 1):** it is the tombstone
  loop described under "Step 1 on 3.4.0" below, fixed by PR 1. No fix may
  leave the page's copy of an element different from the server's at the
  same or a higher version (review M3): every fix below converges the two
  copies, never just suppresses a send.
- **#329** (rebase wording, the Go page model) is not folded in: the fixes
  are in the board module and are tested in Chrome, and the Go model does
  no binding repair. It is folded in only if code review finds the model
  needs it.

## Reproductions on 3.4.0 (before any fix)

Chrome (headless, the pinned `puppeteer-core`) against the existing browser
harness, on a synthetic board: an agent's ellipse and arrow, the owner
double-clicks each and types a label, clicks away, reloads; then an
orphaned label seeded by an agent. Logs are retained by the author
($RETAINED/repro-*.log). Six runs:

- Runs 1–3 are not evidence about labels: the script's double-click never
  opened Excalidraw's text editor, so nothing was typed. Run 1's idle
  periods (30 s, no label) count for the idle row only.
- Runs 4–6 opened the editor and typed both labels. Runs 4 and 6 idled
  30 s between steps; run 5 idled 2 s. Run 6 had two pages open on the
  board and stopped on a browser-protocol timeout after the arrow label,
  before its reload, orphan and later idle checks.

| Hypothesis | Result | Evidence |
|---|---|---|
| The page repairs bindings on a partial push (reviewer, from code) | **Confirmed** | After clicking away, the page's ellipse lost its `boundElements` entry for the new label at the same version while the server kept it, in 2 of the 3 runs that typed a label (runs 5 and 6); the arrow did too in run 5. Excalidraw then stops drawing the label. Excalidraw 0.18.1's `restoreElements(…, {repairBindings: true})` drops a binding whose text isn't in the pushed elements, in place. |
| The page applies pushes while the text editor is open | **Partly confirmed** | Pushes aren't held while editing; the edited text survives (Excalidraw keeps it) but its container doesn't, which is the row above. |
| The merge treats a container and its bound text as unrelated | **True, not the cause of the vanishing** | The server stored the seeded orphan as given (a second text in the ellipse, unlisted; run 4). It is the cause of acceptance 2's inconsistent `get`, fixed by the server rule below. |
| The page saves non-element state (selection, pointer, zoom) | **Rejected** | One page left idle: 0 saves and `seq` unchanged in every idle period of runs 1, 4 and 6 (30 s each). |
| Something else sends unchanged elements | **Found** | After a label edit the page also re-sent a text element nobody touched, at a new version (runs 5 and 6; Excalidraw re-measures text). With two pages open (run 6), one label cost 4 saves and `seq` +4. The sustained idle rise itself wasn't reproduced by these runs; step 1 pinned it to deletions (below). |
| The page loses `containerId` on reload | **Observed once** | In run 4 the reloaded page showed the ellipse label with no `containerId` while the server had it, at the same version, so nothing re-sent it. Step 1 pins the mechanism. |
| The renderer skips bound text | **Rejected** | It draws any live text (code, and renders of the given rows). |
| Why the stored rows rendered blank | **Cause confirmed** | The renderer paints by fractional index, and Excalidraw gives a label an index before its container's (seen in the browser); a filled container then paints over its label (0 dark pixels where the label is, in a synthetic render). The owner confirmed the real shape was filled (a solid fill, a non-transparent background) and that its bound label's index, and the orphan copy's, sorted before the shape's. The rows first given weren't the live elements: without a fill they draw the label in both SVG and PNG. Font family 5 plays no part: SVG text is `Go, sans-serif` and PNG uses the embedded Go font, whatever `fontFamily` says. |
| Arrowheads missing | **Rejected** | Not a bug (above). |

## Step 1 on 3.4.0 (after plan review)

**The sustained idle rise: pinned.** Any deletion makes every open page
save forever, with nobody touching it (logs $RETAINED/step1-idle-*.log):

1. The page sends a deleted element. The server stores it as a tombstone
   holding only `id`, `type`, `version`, `versionNonce`, `isDeleted` and
   `updated`: no fractional `index`.
2. The tombstone streams back to every open page, which runs Excalidraw's
   `restoreElements` on it. That fills defaults and, finding no index,
   assigns one through `syncInvalidIndices`, whose `mutateElement` raises
   the version and nonce.
3. The page's copy is now ahead of what it knows the server holds, so it
   sends it; the server strips it to a tombstone again; repeat.

Measured while idle after one delete: one page, 122 saves and `seq` +122
in 20 s (one per batch round trip); two pages, 13,386 saves and `seq`
+6,694 in 20 s; the owner's flow (delete a free text, label the shape)
with two pages, `seq` +18,947 in 60 s. A background tab's throttled
timers slow it to rates like the issue's. An agent's delete starts it
too, since every page receives the tombstone. The reproductions' earlier
"idle: 0 saves" held only because those runs deleted nothing; the idle
row above is right about non-element state and wrong as a general claim.

**Findability reindexing** through the real page edit path (a throwaway
prototype, one piece per frame, inside the edit's write; 40 one-text
edits per size, plain build, load average 3–4):

| Board (text elements) | Page edit (median) | With inline reindex | One reindex alone |
|---|---|---|---|
| 200 | 1.1 ms | 2.5 ms | 1.3 ms |
| 1,000 | 2.7 ms | 8.0 ms | 5.6 ms |
| 5,000 | 9.4 ms | 38.6 ms | 28.9 ms |
| 9,700 | 19.3 ms | 81.3 ms | 61.9 ms |

Inline, a large board drawn on every 150 ms would hold the signet lock
about 40% of the time; reindexing after edits settle costs one such
write per board at most every 30 s.

**A second loop, found by PR 1's browser test (a change of course from
the reviewed plan).** With the tombstone loop fixed, the label test
still lost 8 to 12 of 20 runs with two pages open (logs
$RETAINED/pr1-browser-full-*.log and pr1-browser-debug-*.log):

1. An agent's element is stored without a fractional `index` when the
   agent sends none, and an agent's edit that leaves it out drops the
   stored one.
2. The server sends a board's elements in ID order, not index order.
3. Excalidraw's `restoreElements` gives every element without an index,
   or out of index order, a new one at a new version, which the page
   then sends. Each page chose its own, so two pages re-indexed one
   agent shape back and forth: one ellipse was sent 6 times in one run,
   versions 2 to 11, though only one page edited it.
4. A page holding such a copy at a version above an agent's later delete
   won the merge and brought the shape back (the agent's delete is the
   stored version plus one).

Fixed by (c) the page sorting incoming elements by index before
restoring them, and (d) the server keeping the stored index when an
agent leaves it out and giving a new agent element one above the board's
highest, by fractional-indexing's key-after rule (a valid index the
agent sends stands; an omitted or invalid one isn't a change or a
conflict, and an invalid one never counts as the highest). An element
3.4 stored without an index gets one the first time an agent sends it,
counted as applied: a one-time repair, which pages would otherwise make
at a new version anyway. With both fixes, each labelled shape is sent
once, by the page that labelled it.

The pair rule also drops stale text entries (a deleted label, or one
naming another container) from a container's list when it judges that
container's labels, since Excalidraw reads the first text entry as the
label; and a write that deletes a container frees every label naming
it, listed or not (both from the self-review).

## Files that change

The work ships as four PRs, each reviewed on its own (code review budget 3
each); this plan covers all four and is updated in the PR that departs
from it.

**PR 1, the board bugs** (no model change):

- `web/holotable/board.jsx`:
  - an incoming tombstone is applied without `restoreElements`: the page
    marks its own copy deleted at the server's version and nonce, and
    ignores a tombstone for an element it doesn't have. So a tombstone
    stored by 3.4 without an index can't start the loop either;
  - live elements are restored without binding repair, so nothing changes
    an element in place at the server's version; `known` and `base` stay
    the server's copy;
  - pushes wait while a text or linear editor is open and apply when it
    closes;
  - on every whole scene (a connect), the page applies the server's pair
    rule (below) to what it holds, as the owner's change at a new version,
    so a pair stored inconsistent before 3.5 converges once.

  - incoming live elements are put in fractional-index order before
    `restoreElements`, which otherwise re-indexes any out of order at a
    new version (fix (c), step 1's second loop).

  Excalidraw re-measuring a text (seen once per label edit) is sent and
  stored like any change: it converges and doesn't repeat, so it stays.
- `internal/memory/board.go`: a tombstone keeps the element's `index`, so
  restoring it changes nothing.
- `internal/memory/board_index.go`: an agent's element keeps the stored
  index when the agent leaves it out, and a new one gets an index above
  the board's highest (fix (d)), with tests of the key rule and of agent
  saves.
- `internal/holotable/board` and `internal/memory/board.go`: a pair rule
  on every board write, agent or page, judged on the board as it stands
  after the write's merge (review M5), never on the stored state before
  it: a live text naming a container that lists another live text is
  stored as a tombstone (a new version); a text naming a container that
  lists none is added to the container's `boundElements` (a new container
  version); a live text whose container is deleted or missing has its
  `containerId` cleared (a new version), as Excalidraw's own repair does;
  a text naming a container whose list is already full (256 items) is
  stored as a tombstone.
  The receipt names repairs. Tests: one batch that deletes label A and
  adds label B with the container listing B, in both orders (text before
  container and after); a text whose container is deleted in the same
  write. The rule is judged on the merged board in memory, before
  anything is written, since the change log takes one write of an
  element per sequence number.
  Re-recorded real 0.18.1 bound-text and arrow-label elements in
  `testdata/excalidraw-elements.json`, with `Normalized == false`
  asserted.
- `internal/holotable/render`: draw each text that names a container
  (`containerId`) right after that container, centred in it (arrow labels
  at the arrow's midpoint), as Excalidraw does, whether or not the
  container lists it in `boundElements`, so a stored orphan is drawn on
  top too; a text whose container is deleted or missing is drawn at its
  own position, with a golden (review L7); a single-frame render (the
  frame's box and the
  elements in it).
- `web/holotable/browser-test.mjs` and the Go harness: acceptance 1, 2 and
  4 in Chrome, including two pages and a reload (below), and two
  tombstone cases: one stored as 3.4 stored it (no index) reaching an open
  page, and one for an element the page doesn't have; neither may start
  any save.
- `internal/holotable/assets/excalidraw/board.js` rebuilt by
  `bin/vendor-holotable` (same pinned dependencies).

**PR 2, one canvas per topic:**

- `internal/signetdb/schema.go`: step 11, the migration (below), plus the
  `CheckDB` rules; `internal/memory/schema_upgrade_test.go`
  (`stepIndexes`, `rollBack`) and the backup drill's hand rollback
  (`stepSixTodos`). Step 11 adds no table.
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
  test: removed with the HTML they tested. The board's hostile-text case
  stays (review L3): a text element holding script-like text, which must
  stay inert on the page (no canary request, no policy violation) and be
  drawn as escaped text in both renders.
- As built, five departures and one decision:
  - Step 11 doesn't log its counts, since the upgrade has no log at that
    point. It stores them in `signet_meta` (`one_canvas_migration`) only
    when it changed something, and PR 4's release notes say how to read
    them there.
  - The search index's HTML-piece code stays until PR 3 replaces it with
    board pieces. Step 11 drops every puck piece and no save can make an
    HTML block, so puck search and findability on pucks find nothing
    between PR 2 and PR 3, which ship together in 3.5.0. Droid and
    baseline tests plant a 3.4-style HTML block to keep exercising them.
  - `RecordView` (`page.go`) stays for PR 3's record preview.
  - The browser test's layer modes stay for the chain-code page, whose
    policy and escaping they still check; only the puck HTML rows and
    their hooks go.
  - The interface, architecture and server docs' puck rows, the search
    tool's description and `NOTICE` are corrected here, where they became
    false; the Creed and design note stay in PR 4.
  - Decision (ruling 7 doesn't say): a second create's `cites` are not
    applied, as its title and archive state aren't, and its note says so.
    A block's cites replace its list, so a blind one would drop citations
    the agent never read.

**PR 3, frames, links and findability:**

- As built, PR 2's review L1 (the requester's ruling, option 1), changed
  in step 11 itself, which no released signet has run: in a surviving
  canvas, the citations of the blocks the step retires move to a new
  version of the board, beside the board's own, the same chain code and
  locator once, so no chain code cited there changes cited state; a
  board the step adds takes them on its first version. A removed chain
  code's citations are dropped, as carrying drops them. The citations of
  the pucks the step archives stay with their blocks and stop counting;
  the counts give both numbers (`citations_carried`,
  `citations_archived`), and PR 4's release notes give the archived one.
  The 3.4.0 pucks fixture, rebuilt by v3.4.0's own code, gains chain
  codes cited each way; after an upgrade and after an import, one cited
  only by a retired block in a canvas stays cited and isn't a removal
  candidate 8 days on.

- `internal/server` (`get`, `puck_render`, `memory_save`), and
  `internal/memory`: frame filter and paging, frame render, element refs,
  the record preview path.
- `internal/signetdb/schema.go`: step 12 adds `puck_ref_elements`, a
  history table, and `board_text_dirty`, the derived findability mark
  (as built), with the same wiring as any (review L1): its key guard
  (`AddKeyGuard`) and place in the history-table list
  (`TestEveryGuardedTableRefusesReplace`), `tablesAddedBy[12]`,
  `stepIndexes` and `rollBack`, and the backup drill's hand rollback.
- `internal/searchindex` and `internal/droid`: board text and frame
  pieces, the hash-based staleness check, the job's text.
- `web/holotable/board.jsx`: record links open the preview panel; other
  links keep opening in a new tab without an opener.
- `internal/holotable/assets/page.js` and `page.css` (as built): the
  preview panel itself, which the record links need, ships here rather
  than with PR 4's page work; PR 4 restyles it with the full-window page.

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
- From PR 1 (code review round 1, L3): `puck_save`'s description and the
  interface docs say what agents now see. An element sent without an
  index keeps its stored one, or gets one above the board's highest. An
  index that isn't a valid key, or that another element holds, is
  replaced silently. Label repairs come back in the receipt's `repaired`
  list. Design note 07's "Restore on the page" bullet ("fixes ordering
  keys and bindings") is rewritten: the page puts elements in index
  order, restores live elements without binding repair, and applies
  tombstones to its own copy without restoring them.
- `VERSION` 3.5.0 and `docs/releases/3.5.0.md`: migration counts, the
  archived content, the record preview path for the firewall list, the
  chevron note, and rollback in these terms (review L2): copy the signet
  before swapping the binary; to go back to 3.4.x, restore the snapshot
  3.5.0 writes at its first start, before steps 11 and 12
  (`signet.db.pre-v12-…`), losing writes since.
- As built (PR 4): the library's browse and publish entries are removed
  by two build patches (`web/holotable/build.mjs`), not a stylesheet
  rule. The browser test selects a library item, so "Publish" would
  show, clicks every entry, and fails with either patch removed. The
  Creed goes to version 12: the `show` duty's call is unchanged and its
  guidance names the canvas, frames and element references, so fitted
  harnesses refit once.
- As built (PR 3 code review L1, folded into PR 4): a new reference with
  `element` must name the puck's live board; a `block_id` naming another
  block (a board step 11 retired) is refused. References carried by a
  restore or a droid change keep the block their revision named, and
  references without an element are unchanged. Tested on the migrated
  3.4.0 fixture.
- As built (PR 4 self-review): Excalidraw's package keeps a library only
  for the page's life, so the board keeps it in the browser's local
  storage (`useHandleLibrary` with an adapter), shared by every board the
  browser opens and never sent to the server; installing a library from a
  link is refused for every URL. The browser test reloads the page and
  fails if the library item is gone. Excalidraw's help and social links
  stay (a user's click opens its site in a new tab without a referrer);
  the docs say so.

## The migration (step 11, and import)

One system write; history stays append-only (guarded tables are never
updated or deleted).

1. For each topic, in order: the canvas puck is the newest unarchived puck
   with a live board block; if none has one, the newest unarchived puck,
   which gets a new empty board block. Topics whose pucks are all
   archived are left as they are.
2. Every other unarchived puck in the topic gets an archived puck version.
3. In every puck, archived or not, the first live board block by position
   stays; every other live block (HTML, record, later boards) gets a
   removal version, as step 7 retired to-do blocks, and the puck's
   sequence advances once.
4. An archived puck may end with no live block. Unarchiving it later runs
   the one-canvas rule and adds an empty board.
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
   an HTML-only topic; an archived HTML-only puck, whose blocks are
   retired; a topic whose pucks are all archived, followed by an
   unarchive that gives a board-only canvas, then a refused second
   unarchive; a 3.4 archive imported), then step 11, the surface and the
   removals.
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
  the bug was racy; each run asserts that Excalidraw's text editor opened
  and the label's text was typed before it checks anything else, so a
  run that typed nothing fails instead of passing.
- **Acceptance 2 (Chrome):** a scene seeded with an orphaned bound text
  shows the label once after load; `get` afterwards returns a consistent
  pair. A Go test of the server's pair rule covers agent writes.
- **Acceptance 3:** renderer goldens for a label centred in a filled
  container whose index sorts first; an orphan (a text whose
  `containerId` names a filled shape that doesn't list it in
  `boundElements`, its index sorting first), asserted drawn on top of
  its container in SVG and PNG; an arrow label at the midpoint,
  arrowheads, and one frame.
- **Acceptance 4 (Chrome):** after deletes by the owner and by an agent,
  30 s idle with one page and with two pages: `seq` unchanged. A one-word
  edit: `seq` rises by at most 2.
- **Acceptance 5:** create on first use; a second save returns the
  existing canvas with `existing: true`, keeps its title, deletes nothing
  it left out, and refuses a blind delete; `html` and `record` blocks are
  refused; unarchiving a second puck is refused, and unarchiving a puck
  with no board gives it an empty one; two concurrent creates (server and
  CLI) leave one canvas.
- **Acceptance 6:** a record link opens the preview for the owner;
  signed out the path answers a bare 401 (not the sign-in page); a record
  of another signet is 404; a withdrawn record shows only that; conflict,
  move-conflict and foundling records show with their notes; citation
  links carry `?cit=`; a record saved with a frame reference is listed by
  `get` on the puck.
- **Acceptance 7:** the migration tests above, at step 11 and through
  import of a 3.4 archive, with the counts checked.
- **Images (requester's condition):** in Chrome, an image inserted with
  the toolbar and one pasted from the clipboard (headless Chrome has no
  clipboard to paste from, so the test dispatches a `paste` event whose
  clipboard data holds the image file, which runs Excalidraw's paste
  handler, not its drop handler; review L6) both survive a reload,
  show in a second page, are returned by `get` and drawn by
  `puck_render`, with no policy violation, worker or off-server request.
- **The library:** the browser test clicks every library-menu entry and
  fails on any off-server request or navigation; "Browse libraries" and
  "Publish library" aren't there.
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
the pre-3.5.0 snapshot the upgrade writes before step 11
(`signet.db.pre-v12-…`, covering steps 11 and 12), losing writes made
since the upgrade. Nothing is deleted by the migration, so content archived or
retired by it can also be read back from history on 3.5.
