# Plan: structured boards by default, and the 3.5.0 known issues

## Issue

Refs #425. After this change a puck's board says in its data which label
belongs to which shape and which shapes each arrow joins, so an agent can
read the board as a graph without guessing from coordinates. The work has
four parts:

- guidance in the Creed and in `puck_save` on drawing bound labels,
  arrows and captions;
- a server rule that keeps arrow bindings paired, as it already keeps
  labels paired;
- a hand-drawn default font for text saved without one;
- a derived `connections` list in `get`.

It also fixes the other 3.5.0 known issues #424 recorded: the page's
opening view, board-text search delay, two menu entries, and a library
link that fails silently (the serif fallback is the font item above).
Release target 3.6.0 with Creed version 13.

## Decisions

The requester's rulings (R1–R6, relayed by the lead on 2026-12-09), the
reviewer's read-only prep (P1–P15), plan review rounds 1 and 2 (H1–H2,
M1–M6, L1–L8) and the lead's rulings settle these.

- **Creed version 13 and release 3.6.0 (P1).** The Creed's own rule
  (`internal/creed/creed.go`) raises `Version` when a duty, its call or a
  rule changes; `Revision` covers wording-only edits. This change adds
  drawing rules to the show duty's `why`: labels bound by `containerId`
  and `boundElements`, arrows by `startBinding`/`endBinding`, captions on
  arrows, and free text only for notes that belong to no shape. That's a
  rule change inside a duty. Version 12 (#419) set the precedent by
  raising the version for a show-duty text change. So this change raises
  `Version` to 13, records version 13's duty list in `dutiesByVersion`,
  updates the show row and the "Show the user" section in `creed.md`, and
  puts a refit step in the release notes. `connections` in `get` and the
  new receipt fields are new behaviour, so the release is a minor one,
  3.6.0.
- **Font (P5, P6, the requester's ruling A).** The board checker
  (`board.Check`) gives a live text element saved without `fontFamily`
  the value 5 (Excalifont, the page's hand-drawn font), so it is stored.
  The default goes in before the merge for two reasons:
  - An agent that re-sends its own element without a font then matches
    the stored copy, so base_seq doesn't report a false conflict.
  - A page write of a 3.5 text without a font is normalized and stored a
    version on, and the page adopts that copy.

  A text stored by 3.5 without a font needs one more step (review M2,
  M6). The checker records whether it filled the font (`FontFilled` on
  `board.Element`, carried to the merge as `Normalized` is). Where the
  sent font was filled, the merge's content comparisons (`sameContent`
  and `sameAsSent` in `internal/memory/board.go`) treat a missing
  `fontFamily` on the stored or base copy as 5:
  - An agent that read such a text at `base_seq` and sent it back
    without a font, after someone else changed it, gets no conflict it
    didn't cause.
  - An unchanged re-send without a font of a 3.5 text that nobody else
    touched is no change and keeps its version. The font is stored the
    next time the text really changes (the lazy repair, R2).

  An explicit `fontFamily: 5` sent on such a text isn't filled, so it
  compares as sent. It counts as a change, takes a new version and
  stores the font: this is how an agent fixes an old text's serif
  fallback, and the 3.6.0 notes say so. Tests on a fixture holding a
  font-less text cover all three cases.

  A tombstone gets no font. Text stored without a font stays as it is
  until a write touches it: `get` returns it without `fontFamily`, and
  the page draws it in Excalidraw's fallback as on 3.5.0 (no write on
  open, R2). `puck_render` keeps its single Go font for all text, which
  is legibility for agents rather than style (ruling A). The render half
  of acceptance 3 is proved by a comparison: agent text saved without
  `fontFamily` renders exactly as human text saved with 5.
- **Arrow pairs repaired lazily (R2, review H2).** The server rule runs
  on every write that touches a pair: agent writes and page writes
  (`putPage`) alike. There is no write on page open and no sweep of
  stored boards. The page's connect-time repair (`pairs()` in
  `web/holotable/board.jsx`) keeps the label rule only and gains no arrow
  rule; "The page and the server rules differ" below says why that's
  safe.
- **An arrow bound to a label moves to the label's container (R3)** and
  is reported in `repaired`.
- **No server geometry (R4).** The server never moves arrow points. The
  guidance tells agents to send arrow points that touch the shapes they
  bind. Excalidraw re-routes a bound arrow when the owner moves a shape.
- **`connections` (P8, P9, R5).** Each entry is `{arrow, from, to,
  from_label, to_label, caption}`:
  - `from` is `startBinding`'s element and `to` is `endBinding`'s, read
    from the arrow's own bindings and whatever the arrowheads. An end
    whose element isn't live and bindable on the same board is `null`,
    and so is its label (a half-bound arrow).
  - An arrow with no live binding at either end is left out.
  - A shape's label is the `originalText` (else `text`) of the first live
    text entry in its `boundElements` that names it back. An endpoint
    that is free text gives its own text, a frame gives its name, and an
    image gives `null`.
  - `caption` is the arrow's own label, found the same way.
  - Each label is cut to 256 bytes at a rune boundary, with "…" appended
    when cut.

  Connections are derived on read, from the arrows' bindings, never from
  the shapes' lists, so a board stored before 3.6 still reads right. They
  are paged with the elements: a page lists the connections of the arrows
  on that page, and the page is sized with them inside `get`'s budget
  (`getPuckBytes`). Labels resolve from the whole board, so a frame read
  lists the connections of the arrows in the frame, with labels of shapes
  outside it. `connections` is present (possibly empty) on every page of
  a live board block and absent on other blocks.
- **A hint for free text over a shape (R6).** When an agent write saves a
  live free text (no `containerId`) that lies wholly inside a live,
  unrotated rectangle, ellipse or diamond on the same board, the receipt
  lists it under `hints`: `{element, shape, hint}`, where the hint is a
  fixed one-line nudge to bind it as the shape's label. The data isn't
  changed and the save isn't refused.
  - Shapes are read as the write leaves the board (review M4): the
    write's own elements over the stored ones, as `boardPairs`' `current`
    does. A shape and a text over it saved together are hinted, and a
    write that moves the shape off the text, or deletes it, is not.
  - "Wholly inside" means the text's box (`x`, `y`, `width`, `height`)
    lies within the shape's box. A text saved without `width` or
    `height`, or with 0 (the checker requires only `x` and `y`), is
    tested as its point (`x`, `y`): the server can't measure a font, and
    Excalidraw sizes the text when it loads (review L4).
  - The scan reads top-level keys only (review M3). The checker writes
    each element's keys sorted, so `boundElements` (with its `"type":
    "arrow"` entries) and an image's `crop` (with its own `x`, `y`,
    `width`, `height`) come before the top-level keys of those names. The
    scanner walks the compact JSON object at depth one: at each
    top-level key it reads a number, string or boolean value, and steps
    over any nested object or array by counting brackets outside
    strings, never matching inside it.

  The cost is bounded. Only agent writes that save at least one free text
  pay it. It is one pass over that board's elements, whatever the number
  of texts, reading the top-level `type`, `isDeleted`, `angle`, `x`, `y`,
  `width` and `height` from the compact JSON the checker writes.
  Rotated shapes and rotated texts are skipped rather than hinted
  wrongly. Measured on a 10,000-element board with a throwaway
  test at load average 13–21: 13.6–14.3 ms beside a 20–24 ms save, where
  a full decode cost 38–40 ms. That scan matched keys anywhere; the
  depth-one walk reads every byte once as it did, so it should cost about
  the same. I'll measure it again on the same board and report it on the
  PR. The lead accepted this cost before planning.
- **Upkeep runs on every tick its interval allows (P10, review H1).** The
  scheduler sets a task's next run from the time the task started. Both
  the tick and the board-text interval are one minute, so a run starting
  a few milliseconds after its tick schedules the next one just after
  the following tick, and waits a full tick more. The effective period
  is two minutes, and 30 s of settle plus 120 s gives the ~150 s that
  3.5.0 measured.

  Scheduling from the tick's measured time alone isn't enough. `Due`
  reads the clock a little after each tick fires, so a tick that wakes
  sooner than the one before would still find the task not quite due.
  The fix has two parts:
  - The next run is set from the time of the check that found the task
    due (`Due`'s `now`), not from when the task started.
  - A task is due when `next <= now + tick/2`. The scheduler learns the
    tick from `Run`; a direct `Due` call (tests, start-up) uses no
    slack. A wake-up delay up to half a tick can no longer skip a run,
    and a task never runs more than half a tick early.

  This changes every task's schedule, daily and weekly ones included: each
  drifts by up to one tick less per run and may run up to half a tick
  early. A failure's one-hour retry also counts from the check. Board
  text is then searchable within 30 s (settle) + 60 s (tick) + the run's
  time. The run takes the signet's
  lock (`g.mu`), so it waits behind a long write in progress; the
  measurement below reports the worst case seen against the 100 s bound.
  A task that runs longer than its interval (review L5) isn't started
  again while it runs (the existing `running` guard); it runs again at
  the first tick after it ends, and other tasks start on their own
  schedule meanwhile, since each runs in its own goroutine.
- **Caps (P7).** `repaired` lists at most 100 IDs (as `deleted` does,
  `maxListedDeletes`) beside a new `repaired_count`. `hints` lists at
  most 100, beside `hint_count`.
- **Page menus (P11).** Excalidraw 0.18.1 has no `UIOptions` switch for
  Web Embed or "Mermaid to Excalidraw". Exact-text patches in
  `web/holotable/build.mjs` remove both entries from the more-tools menu.
  Each patch must match exactly once, or the build fails. The command
  palette's Mermaid entry is already off (its predicate is `aiEnabled`,
  false here) and it has no Web Embed entry; neither tool has a keyboard
  shortcut. The browser test checks the palette too. Mermaid is already
  stubbed to reject, and embeddables are refused (`validateEmbeddable`,
  and the server's type allowlist).
- **Library links (P12, review M1).** Excalidraw 0.18.1 reads
  `addLibrary` from the hash or the query string. The page handles both
  itself, before Excalidraw sees them:
  - On load, before mounting, it reads `#addLibrary=` and `?addLibrary=`.
  - On `hashchange`, its listener is registered before Excalidraw's and
    stops the event there. A query string can't change without a load.
  - Either way it removes `addLibrary` (and its `token`) from the hash
    and the query with `replaceState`, keeping any other parameter, so a
    reload doesn't repeat it.
  - It then shows a fixed status line that never echoes the URL: "Library
    links aren't opened here; this board's library stays in your
    browser."

  `validateLibraryUrl: () => false` stays as the backstop. Excalidraw's
  own refusal puts the URL in its error text (`Invalid or disallowed
  library URL: "…"`), and the page no longer lets it run on either form.
  Nothing is fetched.
- **Opening view (P13).** On the first connect's scene only, the page
  fits the content to the window below the toolbar. It uses
  `scrollToContent(elements, {fitToViewport: true, viewportZoomFactor:
  0.9, maxZoom: 1, animate: false, canvasOffsets: {top: <toolbar
  bottom>}})`, with the toolbar's bottom measured from the DOM. A
  reconnect leaves the owner's view as it is. An empty board keeps
  Excalidraw's default view. Excalidraw's own minimum zoom bounds a very
  large board.

## The arrow pair rule (P2, P3)

It sits beside the label rule in `internal/memory/board_pairs.go` and runs
in the same pass on the board as the write leaves it, before anything is
stored. "Bindable" follows Excalidraw 0.18.1's `isBindableElement`,
limited to the types a board keeps: a rectangle, diamond, ellipse, image
or frame, or a text with no `containerId`. Every repair goes through the
existing `set`, so an element both rules change is still one write: one
`board_changes` row per element per seq, stored one version past both
copies with a new nonce. "Reported" means the element is listed in
`repaired`.

| Case | Outcome | Reported |
|---|---|---|
| A live arrow binds to a live bindable element that doesn't list it | The arrow entry `{id, type: "arrow"}` is added to the element's `boundElements` | The element |
| A live element lists an arrow that binds to it at neither end | The entry is removed. A binding is never invented | The element |
| A binding names a deleted element (a stored tombstone; nothing deletes `board_elements` rows) | The binding is set to `null` | The arrow |
| A binding names an element on another block, in an agent write | The binding is set to `null` (to the rule, which reads only this block, it is missing) | The arrow |
| A binding names an element missing from the block, in an agent write | The binding is set to `null` | The arrow |
| A binding names an element this block has never stored, in a page write | Kept as sent (review M5): the page holds aside an element the server refused or that is over its bounds, so its target may simply not have arrived. Once the element arrives listing the arrow, the pair is judged as usual; if it is deleted, the binding is dropped. An ID stored only on another block looks the same to the rule, so a page write keeps that binding too: kept, never followed (review L7) | No |
| A binding names an element that can't be bound: a line, an arrow (itself included), freedraw | The binding is set to `null` | The arrow |
| A binding names a label (a text with `containerId`) | The binding moves to the label's container if that is live and bindable; otherwise it is dropped (R3) | The arrow, and the container if its list changed |
| A line has `startBinding` or `endBinding` (the checker accepts them; Excalidraw 0.18 never binds lines) | Set to `null` | The line |
| A list entry of type `arrow` names a non-arrow, a deleted or a missing element | Removed | The element |
| Duplicate list entries, arrow or text | Deduplicated, keeping the first. This now applies to text entries too, which the label rule kept before | The element |
| Both ends of an arrow bind to one element | The element lists the arrow once | The element, if changed |
| The element's list is full (256, `BoardListItems`) | The arrow's binding is dropped, as the label rule drops a label | The arrow |
| Free text as an endpoint | Allowed; its own `boundElements` lists the arrow | As above |
| An elbow arrow's binding without `fixedPoint` | Kept as sent: the rule pairs, it doesn't change geometry (R4). The guidance says to draw plain arrows (`elbowed` false) | No |
| An arrow that is also a caption's container | The label rule and the arrow rule both edit its `boundElements` through `set`, so it is one write | The arrow, once |

A write judges these pairs:

- every live arrow it stores;
- every arrow listed, before or after the write, in the `boundElements`
  of any element it stores;
- the binding targets the stored copy of an arrow it stores named before
  the write, so an arrow moved from A to B leaves A's list clean;
- for every element it deletes, the arrows that bind to it, listed or
  not. They are found with a byte scan of the stored compact JSON for
  `"elementId":"<id>"`, as the label rule finds labels with `containerIn`.
  A tombstone keeps no `boundElements`, so the lists come from the stored
  copy from before the delete.

Bindings resolve only within the same board block, since the rule reads
only that block's elements. `TestBoardPairsDecodeOnlyWhatTheyJudge` gains
a binding case: deleting a shape on a 3,000-element board decodes only
the arrows bound to it.

## The page and the server rules differ (P4, review H2)

The page's connect-time repair keeps the label rule only. The two rules
differ for three reasons:
- The requester ruled out a write on open (R2).
- A label out of pair is visible damage: Excalidraw doesn't draw it
  inside its shape. An arrow out of pair is drawn as it is and only fails
  to follow a dragged shape until a write touches the pair, as on 3.5.0.
- Excalidraw on the page itself keeps pairs it makes consistent. Drawing
  a binding sets both halves, and a delete unbinds
  (`fixBindingsAfterDeletion`).

Two open pages can't loop on an arrow pair:
- Neither page ever writes an arrow repair of its own, so an idle page
  sends nothing for a pair, consistent or not. The server repairs only
  inside a write that touches the pair.
- A repaired copy is stored one version past both copies, with a new
  nonce. Each page takes it as a newer server copy. If the page has no
  unsaved change to that element, it adopts the copy and sends nothing
  (it is synced at that version).
- If the owner has an unsaved change to it, the page reapplies only the
  keys the owner changed since its base copy (`rebase`). A change that
  didn't touch `boundElements` or the bindings keeps the repair. One that
  did is sent, and the server judges it again: it repairs at most what
  that change broke, and the page then has no unsaved change left. Each
  further write needs a new owner edit, so the exchange ends with the
  owner's last edit.

Acceptance 9's two-page idle check runs on a board stored with
inconsistent arrow pairs, made by rows written directly as 3.5 could
store them. It proves nothing is written on open or while idle (seq +0),
and that a later write repairs the pair.

The page holds aside an element the server refused or that is over its
bounds, such as a large image, and can send an arrow bound to it alone
(review M5). The server keeps that arrow's binding, because the block has
never stored the target (the table's page-write row). The page's copy and
the stored copy keep the binding. When the owner brings the image within
bounds, the page sends it with its list naming the arrow, and the pair is
complete. A browser case covers this.

Two edge cases stay as they are (review L6). Both are rare, since page
IDs are random, and the owner can redraw what they lose:
- A target that arrives with that ID but doesn't list the arrow (an
  agent choosing that ID, or a page copy whose list was trimmed) isn't
  in the judged set. The half-pair stays unrepaired until a write
  touches the arrow, and `connections` reports the arrow as joined.
  Finding it would mean scanning the whole board on every create.
- An agent write that touches the arrow before the target arrives drops
  the kept binding, by the agent-write row, and lists the arrow in
  `repaired`.

## Files that change

- `internal/holotable/board/element.go`: a live text without
  `fontFamily` gets 5 (normalized).
- `internal/holotable/board/connections.go` (new): `Connections(raws)`
  derives the list described above, and `CutLabel` shortens labels. It
  lives beside `FrameMembers`, has no store access, and is tested in
  `connections_test.go`.
- `internal/holotable/board/hints.go` (new): `FreeTextHints(board,
  saved)` is the box test over the board as the write leaves it, with
  the depth-one key scanner and a counter for the cost guard. It is
  tested in `hints_test.go`, including a shape that lists bound arrows
  and an image with `crop`.
- `internal/memory/board_pairs.go`: the arrow rule beside the label rule,
  and deduplicating text entries. The comments are rewritten for both
  rules.
- `internal/memory/board.go`, `internal/memory/pucks.go`: the caps and
  counts on `repaired`, `hints` with `hint_count` on the agent receipt,
  and the font-aware content comparisons (`sameContent`, `sameAsSent`).
- `internal/memory/board_pairs_test.go`: the repair table, row by row, on
  agent and page writes, and the decode-count guard.
- `internal/server/pucks.go`: `BlockView.Connections`, built per page and
  counted in the page's size.
- `internal/server/tools3.go`: `puck_save`'s description. It gives the
  drawing rules, says arrow points should touch the shapes they bind, and
  describes the `repaired` and `hints` receipt fields. `get`'s description
  mentions `connections`.
- `internal/upkeep/upkeep.go`: the next run is set from `Due`'s `now`,
  and a task is due within half a tick. `upkeep_test.go` tests it with an
  injected clock and jittered tick delays, and covers a slow task.
- `internal/creed/creed.go`, `creed.md`, `creed_test.go`: Version 13, the
  show duty's `why`, the show row and the "Show the user" section, and
  `dutiesByVersion[13]`.
- `internal/holotable/render/render_test.go`: the font comparison test.
- `web/holotable/board.jsx`:
  - fit on first connect;
  - library-link handling (hash and query);
  - test hooks (`viewport()` already exists; a drag helper uses real
    mouse events, not a hook).
- `web/holotable/build.mjs`: two patches (Web Embed, Mermaid) in the
  more-tools menu.
- `web/holotable/browser-test.mjs`: a `bindings` run (acceptance 3, 4, 6
  and 8, the held-aside image and the elbow arrow), and the `labels` run
  extended for acceptance 9 with inconsistent arrow pairs and a text
  without a font.
- `internal/holotable/assets/…`: the rebuilt bundle (`bin/vendor-holotable`).
- `internal/server` tests (a few, end to end):
  - `TestBoardConnectionsInGet`, in the race step's A–M half: acceptance
    1 and the half-bound case through MCP.
  - `TestGetConnectionsStayWithinBudget`, also in A–M: a size property
    test, including a 10,000-element board with long labels. It has no
    server and no goroutines (review L3): it saves through the signet's
    memory service and builds each page with the signet's `getBlock`
    directly. It is deterministic, so it starts with `plainBuildOnly(t)`
    and joins the plain step's pattern in `bin/ci`.
  - `TestPuckSaveRepairsArrowPairs`, in the other half: acceptance 2's
    receipt, and the hint.
- `docs/interface.md`: the `get` row (`connections`) and the `puck_save`
  row (`repaired_count`, `hints`, the font default). The search row's
  timing, which #424 recorded as "about 30 s plus up to 2 minutes", is
  replaced from 3.6 by the bound measured for acceptance 7.
- `docs/design/3.0/07-pucks-and-holotable.md`: board structure. The
  Search bullet's "30 s plus up to 2 minutes" (#424) is replaced by the
  measured bound.
- `docs/releases/3.5.0.md`: #424 already corrected its board-text known
  issue. This change only adds a "fixed in 3.6.0" pointer to each known
  issue 3.6 fixes: board text, the two toolbar entries, the silent
  library link, the opening view, and the serif fallback. The closing
  "All four are left for a later release", already off by one under
  five issues, is replaced by those pointers (review L8).
- `docs/releases/3.6.0.md`: new, with owner steps (refit to Creed 13, and
  no new public path, so no WAF change). It says that re-sending a text
  with `fontFamily: 5` fixes an old text's font (review M6). Its known
  issues: text stored without a font keeps the fallback until a write
  changes it, and stored pairs are repaired on their next write.
- `VERSION`: 3.6.0.
- `docs/repository.md`: #424's upkeep timing lesson ("An upkeep task runs
  every `Every` to `Every` plus one tick") is updated in place rather
  than joined by a second entry. It says that from 3.6 a task runs every
  `Every`, due within half a tick, and that scheduling from a measured
  time alone still slipped a tick about half the time. It keeps the
  advice to measure a latency natively before the notes give a figure.

## Order of work

1. Reproduce each problem on main, with tests that fail for the right
   reason:
   - an unpaired arrow is stored as sent;
   - text without a font is stored without one;
   - `get` has no `connections`;
   - the scheduler's two-minute period with an injected clock;
   - in Chrome: the page opens at the origin under the toolbar, the menu
     shows Web Embed and Mermaid, and a library link, by hash or by
     query, gives no message and leaves an uncaught rejection (as #424
     recorded).
2. Font default in the checker, plus the render comparison test.
3. Arrow pair rule (server), with the repair table tests and the decode
   guard. Then caps and counts on `repaired`.
4. `connections` derivation in `internal/holotable/board`, then in
   `get`, with the size property test.
5. Free-text hints, with their test and cost guard.
6. The upkeep scheduler fix and its test, then the timing docs.
7. The page: fit on first connect, library links, and the menu
   patches. Rebuild the bundle and run the browser
   runs.
8. Guidance: the Creed (version 13), `puck_save` and `get` descriptions,
   and `creed.md`.
9. Docs, release notes, `VERSION`, and the updated `docs/repository.md`
   lesson.
   Then the `bin/ci` and `bin/check-current-docs` runs and the timing
   measurement (acceptance 7).

Each step leaves `bin/ci` passing.

## Risks

- **A repair that loops between two pages.** A server repair bumps a
  version, and a page that disagreed would bump it back. This is
  contained by three things:
  - The rule matches what Excalidraw 0.18.1 does itself: deleting
    unbinds arrows and drops list entries (`fixBindingsAfterDeletion`),
    and drawing a binding sets both halves.
  - The page never writes an arrow repair itself (above, "The page and
    the server rules differ").
  - Acceptance 9's two-page idle check runs on a board with
    inconsistent arrow pairs, a held-aside element and a text without a
    font.
- **The `internal/server` race step's 600 s limit.** Its halves run at
  about 265–284 s each (#415's receipts and the reviewer's prep). The repair table, derivation,
  hint and font tests go in `internal/memory`, `internal/holotable/board`
  and `internal/holotable/render`. Only three tests join `internal/server`,
  and one of them runs in the plain step. I'll report each half's time
  from the `bin/ci` log, with the load average.
- **Write cost.** The arrow rule's judged set grows with what the write
  touches, not with the board: the decode guard proves it. The hint's
  cost is measured and bounded (above).
- **Changed schedules for every upkeep task.** Each runs up to one tick
  sooner than before, and up to half a tick early. A daily task no longer
  gains up to a minute a day, and nothing depends on the drift. A
  minute task slower than a minute runs back to back, never twice at
  once (review L5). The scheduler tests cover daily, weekly, the failure
  retry and a slow task.
- **Excalidraw patches.** They match exact minified text. A new Excalidraw
  version fails the build rather than shipping a menu entry, and the
  browser test runs once with each patch removed, which must fail.
- **Security (risky: stored-data repair, public page).**
  - Repairs read and write only the written block's elements: a binding
    to another block's element is dropped, never followed.
  - Work per write is bounded by the judged set and the existing caps.
  - Receipt lists are capped.
  - The library message is a fixed string, so it can't echo the URL; the
    status line is text, not HTML. Both link forms (hash and query) are
    handled before Excalidraw's refusal, which echoes the URL, can run.
  - A page write's binding to a never-stored element is kept, not
    followed: it names an ID on the same block and nothing else.
  - No new origin goes into `allowed-urls.txt`, and the CSP and nonce
    are unchanged.
  - No new public path is added.
  - Labels in `connections` are signet text the agent can already read
    in `elements`.

## Proof

All boards are synthetic. Receipt test commands run with
`GOFLAGS=-count=1`.

- **Acceptance 1:** `TestBoardConnectionsInGet` saves a shape with a bound
  label and an arrow bound at both ends to two labelled shapes, with a
  caption. `get` returns every binding as sent, and `connections` lists
  the arrow with both labels and the caption.
- **Acceptance 2:** the repair table tests (each row, on agent and page
  writes), and `TestPuckSaveRepairsArrowPairs` for the receipt's
  `repaired`, `repaired_count` and both directions plus the dropped
  binding.
- **Acceptance 3:** a checker test (a live text without `fontFamily` gets
  5 and is marked filled; an explicit 5 isn't; a tombstone gets none),
  merge tests on 3.6 text and on a fixture's 3.5 text without a font (a
  re-send without a font is not a conflict and, unchanged, keeps its
  version; an explicit `fontFamily: 5` is applied and stored),
  and the render comparison test. In Chrome, agent text saved without a
  font renders in Excalifont, read from the computed `font` of the
  canvas text measurement, and every element the page sends carries
  `fontFamily`.
- **Acceptance 4 (Chrome):** two pages are open on a board with a
  labelled shape bound to two arrows. A real mouse drag moves the shape
  on page 1. Excalidraw moves the label and re-routes both arrows. After
  the save, `get` shows the arrows' new points and unchanged bindings,
  and page 2 shows the same elements. Two more cases:
  - An arrow bound to an image the page holds aside (over the size
    bound) keeps its binding on the page and in `get`. Once the image is
    brought within bounds and saved, the pair is complete on both sides
    (review M5).
  - An agent's elbow arrow bound without `fixedPoint` opens with nothing
    written and no page error, and the bound shape can be dragged
    (review L1).
- **Acceptance 5:** a synthetic board of the live board's shape (8
  arrows bound at both ends, 5 captions, labelled shapes). `connections`
  lists 8 entries with the right from/to labels and the 5 captions. The
  requester checks the live copy at the candidate check (R1).
- **Acceptance 6 (Chrome):** a board whose content sits at negative
  coordinates opens with every element's box inside the canvas and below
  the toolbar's bottom, read through `viewport()`. A reconnect keeps a
  moved view. An empty board opens at the default view, and a very large
  board opens at Excalidraw's minimum zoom.
- **Acceptance 7:** scheduler tests with an injected clock and jittered
  tick delays. In one, the second tick's `now` lands earlier in its
  phase than the first's; in another, later; in a third, at random
  across 1,000 ticks. Each shows the minute task runs on every tick, and
  that an edit's text is built within 30 s + 60 s + the run's time,
  under the 100 s bound. A slow task test shows a task never runs twice
  at once while the others stay on time. Then a timed run of the built
  server. Ten edits are spread over the tick's
  phase on ten synthetic boards, and search is polled each second. Every
  edit must be found within 100 s, and the report lists all ten latencies
  and the load average. The log goes outside the repository.
- **Acceptance 8 (Chrome):** the more-tools menu has no Web Embed and no
  Mermaid entry, and the command palette has neither. Absence is checked
  by each entry's label, because in 0.18.1 both entries carry
  `data-testid="toolbar-embeddable"` (review L2). A library link as
  `#addLibrary=` on load, as `?addLibrary=` on load, and as
  `#addLibrary=` by `hashchange` each shows the fixed message. Each
  leaves no `addLibrary` in the URL, makes no request to the link's URL,
  and raises no uncaught page error. Each menu patch, removed in turn,
  makes the run fail.
- **Acceptance 9 (Chrome):** the `labels` run's checks, on a board that
  also has arrow pairs stored inconsistent and a text that started
  without a font, with two pages open. Opening both pages raises seq by
  0. A one-word edit raises it by 1. Idle 30 s with two pages, and
  delete then idle, raise it by 0.
- **The hint:** a free text inside a stored shape is hinted and stored
  unchanged. A shape and a text over it saved together are hinted
  (review M4). A write that moves the shape off the text gives no hint,
  and nor does text outside or a rotated shape. A shape listing bound
  arrows, and an image with `crop`, are read by their top-level keys
  (review M3). A text without `width` and `height` is tested as its
  point (review L4).
  The cost guard counts the elements the hint inspects: none on a save
  without free text.
- **Checks:** `bin/ci` (each `internal/server` race half's time read from
  the log), `bin/check-current-docs`, `bin/sdlc check`, `govulncheck`,
  and `bin/holotable-browser-test`.
- **Independent verifier:** the candidate binary's page in Chrome
  (acceptance 4, 6, 8 and 9), `get` on the live board's copy (acceptance
  5), and the timed search (acceptance 7).

## Rollback

There's no schema step. To roll back, reinstall 3.5.x and refit to Creed
12:

- 3.5.0 reads everything 3.6 writes. Bindings and `boundElements` were
  already stored and checked, and `fontFamily` 5 is Excalidraw's own
  value.
- Repairs already made stay, and they're valid on 3.5.
- `get` on 3.5 simply has no `connections`.
- The receipt fields `repaired_count`, `hints` and `hint_count` disappear.
- The upkeep schedule rows are timestamps, read the same by 3.5.

The page bundle ships in the binary, so it rolls back with it.

## Changes during the build

Where the build departed from the sections above:

- **Files.** The render comparison test is
  `internal/holotable/render/font_test.go`, not `render_test.go`. The
  hint code is in `internal/memory/board_hints.go`, not the checker's
  package, because memory doesn't import the checker; its hint text is
  exported (`memory.FreeTextHint`) for the server's receipt test. The
  font default is also a memory constant (`BoardDefaultFont`), with
  `TestDefaultFontAgrees` holding it equal to the checker's.
- **A page write keeps a list entry naming an arrow the block has never
  stored,** the mirror of the binding kept to a never-stored element
  (review M5): the page can hold the arrow aside as it holds an image.
- **The command palette.** Excalidraw 0.18.1 renders the palette only
  when the host includes its `CommandPalette` component, and the page
  doesn't, so its shortcut opens nothing. Acceptance 8's run checks that
  no palette opens, rather than reading its entries.
- **The labels run** converts its clicks through the page's view, read
  after each load, since pages now open fitted. Its one-word edit bound
  is 1, as Proof states, down from #419's 2.
- **Acceptance 7's timed run** is `TestBoardTextSearchLatency`
  (`MANDALORE_BOARD_TEXT_TIMING=1`, about 15 minutes): the server code
  in-process with production timing, driven over MCP. It is the
  contributor's proof, measured in-process, not on the built binary; the
  reviewer times the built binary, and the requester times the
  candidate at its check.
- **Current-release pointers** (the README, `docs/deployment.md`,
  `docs/setup.md` and `docs/server.md`) move to 3.6.0, as 3.5.0's release
  change did.
- **A full list is judged in the target pass,** on the list as it will
  stand (stale entries removed, the write's earlier arrows counted). An
  arrow that finds no slot has the binding naming that target dropped
  and is reported. The arrow pass had judged fullness per arrow on the
  stored list, so two new arrows could share one slot and store a
  half-pair (self-review).
- **An agent write drops a binding to a never-stored element only on
  arrows it sent.** An arrow it reaches through a shape's list keeps a
  page's binding to an element held aside, so the loss review L6
  accepts stays limited to an agent write that touches the arrow
  (self-review).
- **The list pass reads an index** from each element to the judged arrows
  binding it, built once in ID order. Walking every judged arrow for every
  judged element cost 6.1 s for one write of 4,000 shapes and 4,000
  arrows; `TestArrowRuleGrowsLinearly` counts the reads at n and 2n
  (code review round 1, M1).

## Release record

Every step in Order of work is done, in
[#426](https://github.com/acoz-labs/mandalore/pull/426):

- The plan passed review in two rounds and a confirmation; code review
  took two rounds of the three budgeted (round 1's medium, the list
  pass's cost, and its low fixed in `2ca6b30`), and `2ca6b30` was
  approved and merged as `b298f93`.
- Acceptance 1, 2, 3 (storage) and 7, the Creed refit, the repair of a
  board 3.5.0 stored, installation and the rollback to 3.5.0 ran on the
  candidate's darwin/arm64 binary. Acceptance 7 measured 34.4 to 89.2 s.
- The page checks (acceptance 3's drawing, 4, 6, 8 and 9) ran in Chrome
  on `2ca6b30`, whose tree the merge has. Acceptance 5 on a real board
  was the owner's check.
- 3.6.0 is published, tagged `v3.6.0` at `b298f93`.

The [3.6.0 release notes](../../releases/3.6.0.md#evidence-and-scope)
link each review, receipt and comment.
