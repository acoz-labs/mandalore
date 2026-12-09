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

It also fixes four 3.5.0 known issues: the page's opening view, board-text
search delay, two menu entries, and a library link that fails silently.
Release target 3.6.0 with Creed version 13.

## Decisions

The requester's rulings (R1–R6, relayed by the lead on 2026-12-09), the
reviewer's read-only prep (P1–P15) and the lead's rulings settle these.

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

  A tombstone gets no font. Text stored without a font stays as it is
  until a write touches it: `get` returns it without `fontFamily`, and
  the page draws it in Excalidraw's fallback as on 3.5.0 (no write on
  open, R2). `puck_render` keeps its single Go font for all text, which
  is legibility for agents rather than style (ruling A). The render half
  of acceptance 3 is proved by a comparison: agent text saved without
  `fontFamily` renders exactly as human text saved with 5.
- **Arrow pairs repaired lazily (R2).** The rule runs on every write that
  touches a pair: agent writes and page writes (`putPage`) alike. There
  is no write on page open and no sweep of stored boards.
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

  The cost is bounded. Only agent writes that save at least one free text
  pay it. It is one byte-scan pass over that board's stored elements,
  whatever the number of texts, reading `type`, `isDeleted`, `angle`,
  `x`, `y`, `width` and `height` from the compact JSON the checker
  writes. Rotated shapes and rotated texts are skipped rather than
  hinted wrongly. Measured on a 10,000-element board with a throwaway
  test at load average 13–21: 13.6–14.3 ms beside a 20–24 ms save, where
  a full decode cost 38–40 ms. The lead accepted this before planning.
- **Upkeep runs from the tick (P10).** The scheduler sets a task's next
  run from the time the task started. Both the tick and the board-text
  interval are one minute, so a run starting a few milliseconds after its
  tick schedules the next one just after the following tick, and waits a
  full tick more. The effective period is two minutes, and 30 s of settle
  plus 120 s gives the ~150 s that 3.5.0 measured. The fix schedules from
  the tick time that found the task due.

  This changes every task's schedule, daily and weekly ones included: each
  drifts by up to one tick less per run. A failure's one-hour retry also
  counts from the tick. Board text is then searchable within 30 s
  (settle) + 60 s (tick) + the run's time. The run takes the signet's
  lock (`g.mu`), so it waits behind a long write in progress; the
  measurement below reports the worst case seen against the 100 s bound.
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
- **Library links (P12).** The page handles `#addLibrary=` itself,
  before Excalidraw sees it. On load it reads the hash before mounting.
  On `hashchange` its listener is registered before Excalidraw's and stops
  the event there. Either way it clears the hash with `replaceState`, so
  a reload doesn't repeat it. It then shows a fixed status line that
  never echoes the URL: "Library links aren't opened here; this board's
  library stays in your browser." Excalidraw's own refusal puts the URL in
  its error text (`Invalid or disallowed library URL: "…"`); it never
  runs now. Nothing is
  fetched.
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
| A binding names a missing or deleted element, or one on another block | The binding is set to `null` | The arrow |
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

The page applies the same rule (P4): `pairs()` in `web/holotable/board.jsx`
gains the arrow rule on a connect's scene, each repair as the owner's
change one version on, as it does for labels. Two pages that both repair
one stored pair on connect converge after one extra version, as labels
do on 3.5.0. Acceptance 9's two-page idle check proves it on a board with
arrow pairs. The page also holds refused or out-of-bounds elements aside,
so one half of a pair can reach the server alone. The server then repairs
the other half a version on, and the page adopts it. It doesn't send it
back, because its own copy isn't newer: the two-page idle check covers
this with a held-aside element too.

## Files that change

- `internal/holotable/board/element.go`: a live text without
  `fontFamily` gets 5 (normalized).
- `internal/holotable/board/connections.go` (new): `Connections(raws)`
  derives the list described above, and `CutLabel` shortens labels. It
  lives beside `FrameMembers`, has no store access, and is tested in
  `connections_test.go`.
- `internal/holotable/board/hints.go` (new): `FreeTextHints(stored,
  saved)` is the byte-scan box test, with its own counter for the cost
  guard. It is tested in `hints_test.go`.
- `internal/memory/board_pairs.go`: the arrow rule beside the label rule,
  and deduplicating text entries. The comments are rewritten for both
  rules.
- `internal/memory/board.go`, `internal/memory/pucks.go`: the caps and
  counts on `repaired`, and `hints` with `hint_count` on the agent
  receipt.
- `internal/memory/board_pairs_test.go`: the repair table, row by row, on
  agent and page writes, and the decode-count guard.
- `internal/server/pucks.go`: `BlockView.Connections`, built per page and
  counted in the page's size.
- `internal/server/tools3.go`: `puck_save`'s description. It gives the
  drawing rules, says arrow points should touch the shapes they bind, and
  describes the `repaired` and `hints` receipt fields. `get`'s description
  mentions `connections`.
- `internal/upkeep/upkeep.go`: the next run is scheduled from the tick
  (`Due`'s `now`), and `upkeep_test.go` tests it with an injected clock.
- `internal/creed/creed.go`, `creed.md`, `creed_test.go`: Version 13, the
  show duty's `why`, the show row and the "Show the user" section, and
  `dutiesByVersion[13]`.
- `internal/holotable/render/render_test.go`: the font comparison test.
- `web/holotable/board.jsx`:
  - the arrow rule in `pairs()`;
  - fit on first connect;
  - library-link handling;
  - test hooks (`viewport()` already exists; a drag helper uses real
    mouse events, not a hook).
- `web/holotable/build.mjs`: two patches (Web Embed, Mermaid) in the
  more-tools menu.
- `web/holotable/browser-test.mjs`: a `bindings` run (acceptance 3, 4, 6
  and 8), and the `labels` run extended for acceptance 9 with arrow pairs
  and a text without a font.
- `internal/holotable/assets/…`: the rebuilt bundle (`bin/vendor-holotable`).
- `internal/server` tests (a few, end to end):
  - `TestBoardConnectionsInGet`, in the race step's A–M half: acceptance
    1 and the half-bound case through MCP.
  - `TestGetConnectionsStayWithinBudget`, also in A–M: a size property
    test, including a 10,000-element board with long labels. It is
    deterministic and single-goroutine, so it starts with
    `plainBuildOnly(t)` and joins the plain step's pattern in `bin/ci`.
  - `TestPuckSaveRepairsArrowPairs`, in the other half: acceptance 2's
    receipt, and the hint.
- `docs/interface.md`: the `get` row (`connections`), the `puck_save` row
  (`repaired_count`, `hints`, the font default), and the search row's
  timing.
- `docs/design/3.0/07-pucks-and-holotable.md`: board structure and
  timing.
- `docs/releases/3.5.0.md`: the known issue corrected to "up to about 150
  seconds; fixed in 3.6.0".
- `docs/releases/3.6.0.md`: new, with owner steps (refit to Creed 13, and
  no new public path, so no WAF change). Its known issues: text stored
  without a font keeps the fallback until written, and stored pairs are
  repaired on their next write.
- `VERSION`: 3.6.0.
- `docs/repository.md`: a lesson. A scheduler that sets the next run from
  the task's start, with an interval equal to its tick, runs at twice the
  interval.

## Order of work

1. Reproduce each problem on main, with tests that fail for the right
   reason:
   - an unpaired arrow is stored as sent;
   - text without a font is stored without one;
   - `get` has no `connections`;
   - the scheduler's two-minute period with an injected clock;
   - in Chrome: the page opens at the origin under the toolbar, the menu
     shows Web Embed and Mermaid, and a library link gives no message.
2. Font default in the checker, plus the render comparison test.
3. Arrow pair rule (server), with the repair table tests and the decode
   guard. Then caps and counts on `repaired`.
4. `connections` derivation in `internal/holotable/board`, then in
   `get`, with the size property test.
5. Free-text hints, with their test and cost guard.
6. The upkeep scheduler fix and its test, then the timing docs.
7. The page: the arrow rule in `pairs()`, fit on first connect, library
   links, and the menu patches. Rebuild the bundle and run the browser
   runs.
8. Guidance: the Creed (version 13), `puck_save` and `get` descriptions,
   and `creed.md`.
9. Docs, release notes, `VERSION`, and the `docs/repository.md` lesson.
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
  - The page applies the same rule on connect.
  - Acceptance 9's two-page idle check runs on a board with arrow pairs,
    a held-aside element and a text without a font.
- **The `internal/server` race step's 600 s limit.** Its halves run at
  about 265–284 s each (#415's receipts and the reviewer's prep). The repair table, derivation,
  hint and font tests go in `internal/memory`, `internal/holotable/board`
  and `internal/holotable/render`. Only three tests join `internal/server`,
  and one of them runs in the plain step. I'll report each half's time
  from the `bin/ci` log, with the load average.
- **Write cost.** The arrow rule's judged set grows with what the write
  touches, not with the board: the decode guard proves it. The hint's
  cost is measured and bounded (above).
- **Changed schedules for every upkeep task.** Each runs at most one tick
  earlier than before. A daily task drifts less instead of gaining up to
  a minute a day, and nothing depends on the drift. The scheduler tests
  cover daily, weekly and the failure retry.
- **Excalidraw patches.** They match exact minified text. A new Excalidraw
  version fails the build rather than shipping a menu entry, and the
  browser test runs once with each patch removed, which must fail.
- **Security (risky: stored-data repair, public page).**
  - Repairs read and write only the written block's elements: a binding
    to another block's element is dropped, never followed.
  - Work per write is bounded by the judged set and the existing caps.
  - Receipt lists are capped.
  - The library message is a fixed string, so it can't echo the URL; the
    status line is text, not HTML.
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
  5; a tombstone doesn't; a re-send without a font is not a conflict),
  and the render comparison test. In Chrome, agent text saved without a
  font renders in Excalifont, read from the computed `font` of the
  canvas text measurement, and every element the page sends carries
  `fontFamily`.
- **Acceptance 4 (Chrome):** two pages are open on a board with a
  labelled shape bound to two arrows. A real mouse drag moves the shape
  on page 1. Excalidraw moves the label and re-routes both arrows. After
  the save, `get` shows the arrows' new points and unchanged bindings,
  and page 2 shows the same elements.
- **Acceptance 5:** a synthetic board of the live board's shape (8
  arrows bound at both ends, 5 captions, labelled shapes). `connections`
  lists 8 entries with the right from/to labels and the 5 captions. The
  requester checks the live copy at the candidate check (R1).
- **Acceptance 6 (Chrome):** a board whose content sits at negative
  coordinates opens with every element's box inside the canvas and below
  the toolbar's bottom, read through `viewport()`. A reconnect keeps a
  moved view. An empty board opens at the default view, and a very large
  board opens at Excalidraw's minimum zoom.
- **Acceptance 7:** the scheduler test with an injected clock, plus a
  timed run of the built server. Ten edits are spread over the tick's
  phase on ten synthetic boards, and search is polled each second. Every
  edit must be found within 100 s, and the report lists all ten latencies
  and the load average. The log goes outside the repository.
- **Acceptance 8 (Chrome):** the more-tools menu has no Web Embed and no
  Mermaid entry, and the command palette has neither. A library link, on
  load and by `hashchange`, shows the fixed message, leaves no
  `#addLibrary` in the URL, and makes no request to the link's URL. Each
  menu patch, removed in turn, makes the run fail.
- **Acceptance 9 (Chrome):** the `labels` run's checks, on a board that
  also has arrow pairs and a text that started without a font, with two
  pages open: a one-word edit raises seq by 1, and idle 30 s with two
  pages, and delete then idle, raise it by 0.
- **The hint:** one test where a free text inside a shape is hinted and
  stored unchanged, and one where text outside or a rotated shape is not.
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
