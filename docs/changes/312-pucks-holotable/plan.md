# Plan: 3.0 build 3 — pucks and the holotable

## Issue

Refs #312 (https://github.com/acoz-labs/mandalore/issues/312). Outcome: an
agent saves a puck (a page of sanitized HTML, Excalidraw boards and live
record and to-do blocks) over MCP and hands the owner a link; the page,
behind the owner's passkey sign-in, updates live and sends the owner's
edits back; agents and the browser draw on one board at once and converge;
agents see a board through a Go renderer; and a daily snapshot no longer
holds the write lock while it copies the signet. Nothing is tagged,
released or deployed.

The contract is the issue plus the design notes on `main`
(`docs/design/3.0/`: `07-pucks-and-holotable.md`, with `01-data-model.md`,
`04-server-state.md`, `05-mcp-surface.md`, `11-droid.md` and row 3 of
`13-build-plan.md`). Where they differ the note wins. Every deviation is
written into the PR that makes it and folded back into the note's build
decisions in that PR, as #283 and #296 did.

The issue is L, so it ships as **eight PRs**, each `Refs #312`, each
reviewable alone, with `main` building and `bin/ci` passing after every
merge. The tables already exist (#283 created every puck, board and to-do
table), so no PR needs a schema rewrite; a PR that adds an index takes the
next schema version. This PR (PR 1) carries the plan; later PRs update this
file when course changes.

| PR | Scope | Files | Proof |
| --- | --- | --- | --- |
| 1 | This plan; the snapshot copied outside the write lock | `internal/backup/shipper.go` and its tests; `docs/design/3.0/03-history-and-portability.md`, `01-data-model.md` (blob-growth open question) | Acceptance 5: lock hold, checkpoint share and a looping writer's longest wait, measured by a test committed first on `main`'s shipper and rerun after the change, 64 and 256 MiB of incompressible blobs; the copy-safety test (writes and checkpoints from another connection while the file is read); restore and drill unchanged |
| 2 | The HTML sanitizer, as a library nothing serves yet | new `internal/holotable/sanitize/`; `go.mod` (`golang.org/x/net/html`); `NOTICE`; `07-…` (the allowlist, as a build decision) | The hostile-HTML table below, row by row, on the output tree; the fixed point in both parse contexts on every row and on a fuzz corpus; the size and depth limits |
| 3 | Puck storage and the agent tools: `puck_save` (title, archive, `html`, `record` and `todos` blocks, positions, `item.stale`, `request_id`), `get` on a puck, the `puck` search class and its backfill, pucks in `bounty_prime`, `memory_save`'s `puck` input (`puck_refs`), the Creed's `show` duty | `internal/memory` (puck store, sequences), `internal/searchindex` (class `puck`), `internal/server/tools3.go`, `tools.go`, `internal/creed` (duty, `creed.md`, version), `05-mcp-surface.md`, `07-…` | Each tool's contract including grants, idempotent retry, stale block, removal report, 256 KiB limit; every change takes the puck's next sequence number; search finds puck text below records; backfill equals the incremental index; the Creed lists every served tool; puck writes update their own index rows in their transaction and, since #301 derives only the records a write touched, derive no `record_state` |
| 4 | The owner page: `/p/<puck>` signed in in place, page assets at `/h/…`, the page policy, `html` blocks, live `record` and `todos` blocks, the minimal to-do store, citations, server-sent events with `Last-Event-ID`, the edit endpoint for to-do ticks and block text, `/b/<sha256>`; the release notes' owner steps | new `internal/holotable/` (page template, page script, stylesheet, events hub, asset server), `internal/memory` (to-do read and tick), `internal/server/server.go` (prefix routes), `owner.go` (in-place sign-in), `signet.go` (`wrote()` carries a change), `docs/server.md`, `docs/releases/3.0.0.md` (draft owner steps), `docs/deploy/cloudflare-tunnel.md` | Acceptance 3 end to end (every hostile row saved, served under the exact policy, inert in a real browser, plus the layer-failure runs) and 4 (an agent's revision reaches an open event stream within a bound); the untrusted-text rows; no session means no content and no event; CSRF, Origin, method and content-type refusals; blob types inline or as download |
| 5 | Board merge: element storage, `puck_save`'s board scene with `base_seq` and conflicts, the edit endpoint's element batches, element events, board images (`board_files`, 5 MiB) | `internal/memory` (board merge), `internal/holotable` (element validation, edits), `internal/signetdb` (blob liveness for board files, if the sweep needs it) | Acceptance 1 at the protocol level in `bin/ci`: an MCP agent and a page client (the page's own requests: session cookie, CSRF, events, 150 ms batches) edit one board at once, randomised interleavings, and converge to one scene; every merge rule of the note as its own case; the element table and its bounds |
| 6 | Vendored Excalidraw and the board on the page: the bundle, stylesheet and fonts pinned by hash and embedded; the page's board code (asset path, restore, mount queue, flush before push, batching); the policy settled against the real bundle | new `web/holotable/` (`package.json`, `package-lock.json`, the page's board module), `bin/vendor-holotable`, `mise.toml` (Node pinned), `internal/holotable/assets/` (generated, with `SHA256SUMS`), `bin/ci` (sums, exact file list, URL tripwire), `NOTICE`, `docs/development.md` | `bin/ci` refuses a changed, added or missing asset; a reviewer rebuild reproduces the sums; the browser test (output posted in the PR, rerun by the reviewer) intercepts every request and fails on any request off the server or any policy violation, draws a freehand stroke, and converges with an MCP agent in a real browser |
| 7 | The Go renderer, `puck_render` and `GET /p/<puck>/render.(svg\|png)` | new `internal/holotable/render/`, `internal/server/tools3.go`, `internal/creed`, `go.mod` (`golang.org/x/image`, `github.com/srwiley/rasterx`), `NOTICE` (each with version and licence) | Acceptance 2: a freehand stroke recorded from the real Excalidraw in PR 6's browser test renders with its pixels where the stroke was; a golden SVG per element type; SVG and PNG agree on each element type's bounds; the renderer's bounds; hostile text and colours escaped or replaced |
| 8 | The `findability` droid job for puck pieces; closing | `internal/droid`, `internal/server/droid.go`, `internal/searchindex` (labels), `11-droid.md`, `07-…`, this plan's closing section | The droid claims, labels and reports on a synthetic signet; a label reaches search; limits and refusals; every acceptance item mapped to its merged PR |

Acceptance items, by the PR that proves them:

| # | Acceptance item | Proved by |
| --- | --- | --- |
| 1 | An agent (over MCP) and a browser edit one board at once and converge, in an automated test | PR 5 in `bin/ci`, with the page's protocol driven from Go; PR 6 again with the real page in a real browser (opt-in; its output posted in the PR and rerun by the reviewer) |
| 2 | The renderer shows a freehand mark drawn in the browser | PR 7, on a stroke PR 6's browser test recorded from the real Excalidraw, committed as a fixture |
| 3 | A hostile HTML block renders inert, in a test table | PR 2 (the sanitizer, row by row) and PR 4 (saved through `puck_save`, served under the policy, loaded in a real browser with canaries, and each containing layer shown alone) |
| 4 | A puck page live-updates when an agent saves a record its block shows | PR 4 |
| 5 | A snapshot of a signet with blobs no longer blocks writes for the whole copy, measured before and after | PR 1 |
| 6 | Merged to `main` after review; no tag, release or deploy | Every PR |

### Deviations from the notes

Each is written into the named note's build decisions by the PR that makes
it.

| Deviation | Note and section | PR |
| --- | --- | --- |
| The sanitizer refuses nesting deeper than 256 elements, not 512: browsers flatten trees deeper than 512 and count the page's own wrappers, so a deeper block would render as a different tree than the one checked | 07, build decisions (#312 PR 2) | 2 |
| The sanitizer renames formatting elements (`a`, `b`, `em`, `strong` and the rest of the parser's list) to custom elements before parsing, so the parser keeps no list of active formatting elements and never copies one, and drops `svg` and `math` with their content before parsing so its tokenizer agrees with the parser's, writing every token from its parsed parts (text re-escaped) so no dropped tag can join neighbouring text into a new tag, and capping a block at 20,000 tags because the parser's stack scans make its work tags × depth (the parser's own 512-element limit bounds the depth); it also caps the parsed tree at 200,000 nodes and writes output through a 256 KiB buffer. The parser copies every formatting element left open into each new paragraph, and counting tags can't bound it (a 171 KB input built 1.56 GiB, #316 review); renamed, every measured form at 256 KiB stays under 40 ms and 32 MiB | 07, build decisions (#312 PR 2) | 2 |
| The sanitizer is built with the server's public URL and removes absolute links to the server's own host (any port, case or trailing dot), IPv4 hosts in forms other than four dotted decimal parts, and ports over 65535, so the server's own paths can't be linked in absolute form | 07, build decisions (#312 PR 2) | 2 |
| One sequence number per `puck_save`: every change in a save takes the same next number, so a page applies a save as one step (the note says each change takes the next one) | 05, build decisions (#312 PR 3); 07 | 3 |
| Puck text is searched by keyword only and listed apart from records in `search`'s `pucks`, not ranked with records by the class weight (0.6) and packing rule; it isn't embedded, because meaning search keeps its top hits before it filters by class and long pucks would crowd records out | 05 and 07, build decisions (#312 PR 3) | 3 |
| A block's effective size over MCP is about 47 KiB of HTML as JSON encodes it, not 256 KiB: an MCP request and a tool result are each capped at 64 KiB, so `puck_save` refuses a block `get` couldn't return | 05, build decisions (#312 PR 3) | 3 |
| Open pages' event streams are woken by any write and each re-reads its own puck (changes after its sequence number, and each live block's state, sent when it differs), instead of `wrote()` carrying the changed puck, record and to-do IDs; nothing a list would leave out can be missed | 07, build decisions (#312 PR 4) | 4 |
| A board element is at most 48 KiB of JSON and a stroke 2,000 points (the plan said 256 KiB and 10,000), so `get` can return every element over MCP and an agent never deletes one it couldn't read | 07, build decisions (#312 PR 5) | 5 |
| A board holds 10,000 live elements and 8 MiB of their JSON, and up to 100,000 tombstones counted apart (the plan counted tombstones within the 10,000); tombstones keep only what identifies them, so erasing never fills a board for good | 07, build decisions (#312 PR 5) | 5 |
| `puck_save` takes `partial: true` for a board: only the listed elements change and nothing left out is deleted, because a board of a few hundred elements is more than one 64 KiB MCP request; the note's whole-scene rule stays the default | 07, build decisions (#312 PR 5) | 5 |
| The page policy's `img-src` gains `data:` and `blob:` (Excalidraw's stylesheet and board images use data URLs; an inserted image previews through a blob URL); no `worker-src` and no `'wasm-unsafe-eval'`, because the bundle starts no worker and the image resizer runs as plain script on every input | 07, build decisions (#312 PR 6) | 6 |
| The build changes Excalidraw and pica in five checked places (no font CDN fallback, no subsetting worker, the resizer plain script only in Excalidraw's call and both copies of pica's defaults) and leaves out Mermaid import and every language but English | 07, build decisions (#312 PR 6) | 6 |
| The vendored assets and the board module land in one commit: the bundle contains the module, so neither builds alone; the rebuild check (`bin/vendor-holotable`, same sums) covers the generated part | 07, build decisions (#312 PR 6) | 6 |
| PNG renders are rasterized from the renderer's own geometry, not by parsing its SVG; one geometry layer feeds both outputs, so the server has no SVG parser | 07, "Boards", Render | 7 |
| Excalidraw 0.18.1 ships only ES modules that import their dependencies by bare name, so it is bundled locally with a pinned `esbuild` from an integrity-pinned lockfile; the committed output is what's embedded and checked | 07, "Boards", Excalidraw's bundle | 6 |
| Page assets (Mandalore's page script and stylesheet, Excalidraw's bundle, stylesheet and fonts) are served at `/h/<digest>/<file>`, a third new public path beside `/p/` and `/b/` | 07, "Boards"; 13, "New public paths" | 4 |
| `puck_render` returns a PNG as an MCP image (at most 4 MiB, drawn smaller until it fits) and SVG only when it fits a tool result; the renderer draws fills solid and rotated PNG text level | 05 and 07, build decisions (#312 PR 7) | 7 |
| `rasterx` is pinned at its 2022 version, not the latest commit, made days before this build | 07, build decisions (#312 PR 7) | 7 |
| Every render has a work budget (128 Mi output pixels: shape boxes, stroke length, image boxes weighted 8, text glyph area), with partial renders marked; one render at a time within 30 s; the plan's caps alone allow boards that take minutes to draw | 07, build decisions (#312 PR 7) | 7 |
| The page reapplies the owner's unsaved change on top of a newer server copy that beats it (Excalidraw's rule alone would drop it): the server's rewrite of owner input is stored a version on, and an owner's delete or move made before it arrived used to lose half the time | 07, build decisions (#312 PR 8) | 8 |
| A context label counts only while its block is unchanged (labels are tied to the text they describe); findability runs at most hourly on the oldest 20 waiting pieces (40 KiB of input), resting a declined piece a day, and its labels don't count against the revision limits | 11, build decisions (issue 3, #312 PR 8) | 8 |
| Citations render as the validated `chc-` ID without a link until build 4 adds chain codes and their snapshot pages; build 4 makes them links | 07, "Binding to live records" | 4 |
| Build 3 has a minimal to-do store (read a bounty's open to-dos, tick one done); `todo_save` and to-do creation stay in build 4, which reuses it. Until then to-dos exist only in tests (direct inserts) | 13, row 3 and row 4 | 4 |
| The page policy adds `frame-src 'none'`, `object-src 'none'` and `form-action 'none'` (the note says `'self'`; the in-place sign-in posts JSON, not a form), plus whatever PR 6 shows the real bundle needs, each with its reason | 07, "Sandboxing" | 4, 6 |

The puck link has **one stable form**, the note's `public_url/p/<puck-id>`,
whatever number of signets the server serves. Puck IDs are random and
unique, so the server finds the puck by looking its ID up in each signet it
serves (one indexed lookup each, at most 16). There is no `/s/<slug>/` form
for pages, events, edits, renders or blobs, so adding a second signet
changes no stored link. Blobs are content-addressed, so `/b/<sha256>`
serves the bytes from whichever signet holds them; they are the same bytes.
The order is fixed: **session check first, then the lookup across
signets, then 409** for an ID found in more than one. An unsigned request
never reaches the lookup, so it gets the same login page (or 401 on the
other paths) for a duplicated ID as for any other. A duplicate is
ordinary, not crafted: `signet import` loads a whole archive, IDs
included, into a new signet, so serving an imported copy beside its
original duplicates every puck ID. The 409 page says so, and a health line
names both signets' slugs and why. MCP tools (`get`, `puck_render`,
`memory_save`'s `puck`, `puck_save`) resolve puck IDs only in their own
signet, as every MCP tool is per-signet. This keeps the note, so it's not
a deviation; PR 4 writes it into 07's build decisions.

## Files that change

By area; the PR table says which PR touches each.

- **Snapshots** (`internal/backup/shipper.go`). `Start` keeps only the
  complete checkpoint, the WAL position and a new pin under the write lock;
  the file is read, sealed, signed, encrypted and spooled after the lock is
  released, while the pin's read transaction stops any checkpoint from
  writing into the main file (a checkpoint needs read-lock 0 exclusively,
  which an open reader holds back). The generation and position are set
  only after the spool succeeds. A test hook runs after the lock is
  released. `TestMeasureSnapshotLock` is rewritten as below.
- **Sanitizer** (new `internal/holotable/sanitize`). Parses with
  `golang.org/x/net/html` as a fragment, walks the tree against the
  positive allowlist in Risks, rebuilds every kept attribute from its
  checked value, serializes, and reports what it removed (element or
  attribute name and a count, never content).
- **Puck store** (`internal/memory`, beside the record store). Pucks,
  versions, blocks, block versions, sequences, refs, board elements,
  changes and files, written in the write's own transaction with a `writes`
  row (`via = 'mcp'` for agents, `'page'` for the owner's edits); block
  versions carry `seq`; `item_ids` learns `puck` and `blk`. Puck writes
  maintain their own index rows and go through the store's ordinary
  write lock; since #301 it derives only the records a write touched, so
  a puck write derives none and the read cache advances past it.
- **To-do store, minimal** (`internal/memory`). Two calls only: the open
  to-dos of a bounty, in position order, from `todos` and `todo_versions`;
  and tick one done, which writes a `todo_versions` row with state `done`,
  copying `title`, `notes` and `position` from the head it read (only
  `state` changes), parent that head, `via = 'page'`. A stale head is
  `item.stale`. Ticking a to-do whose head is already `done` is a no-op
  that returns the head (two pages ticking at once both succeed, with one
  version written); ticking a `dropped` one is refused with
  `input.invalid`. Nothing else writes to-dos in build 3; tests insert them
  with `signetdb` directly. Build 4's `todo_save` reuses both; once build 4
  indexes to-dos in the `todo` search class, the tick path must update the
  to-do's index rows in its transaction (written into 07's build decisions
  for build 4).
- **Search** (`internal/searchindex`). Class `puck`: an `html` block's text
  (tags stripped), split like a long record, indexed in the save's
  transaction, ranked by the existing class weight (0.6) and packing rule.
  `search`'s `in` and `get` accept `puck`.
- **MCP surface** (`internal/server/tools3.go`, `tools.go`). `puck_save`
  (write) and `puck_render` (read); `get` on `puck-…` returns title,
  archive state, blocks in order with their versions, the puck's sequence
  number and the records that link back; `bounty_prime` lists the bounty's
  unarchived pucks; `memory_save` takes `puck` (and optional `block`).
- **Creed** (`internal/creed`). A `show` duty: when a result is better
  seen than read, save a puck and give the human its link; save takeaways
  as records with `puck`. `creed_version` rises in PR 3 and the duty gains
  `puck_render` in PR 7.
- **Owner page** (new `internal/holotable`). An `html/template` page, a
  stylesheet defining exactly the sanitizer's class names, a small
  hand-written page script (no framework) for events, record and to-do
  blocks and edits, and the board module from PR 6. An events hub per
  signet: `wrote()` carries the changed puck IDs, record IDs and to-do
  bounty scopes. Two kinds of event, so nothing a page shows can be
  missed:
  - **Sequenced events** (block and element changes) carry the puck's
    sequence number as their event ID; a stream resumes from
    `Last-Event-ID` with nothing missed or repeated.
  - **Live-view state events** carry no sequence number: each is the full
    current state of one `record` or `todos` block. On every connect and
    reconnect the stream first sends one for every live block on the
    puck, then resumes the sequenced events. While open, a stream sends
    one whenever `wrote()` names a record one of its `record` blocks shows
    (revision, withdrawal, move, conflict) or the bounty its `todos` block
    shows (a tick from any page, or in build 4 a `todo_save`). Applying the
    same state twice changes nothing, so a reconnect can repeat them
    safely.
- **Routing** (`internal/server/server.go`). Prefix routes beside the exact
  map, each matched by an exact pattern: `/p/<puck>`, `/p/<puck>/events`,
  `/p/<puck>/edits`, `/p/<puck>/render.svg`, `/p/<puck>/render.png`,
  `/b/<sha256>` (64 lowercase hex), and `/h/<digest>/<file>` where
  `<digest>` is the asset set's 16-hex digest and `<file>` is exactly a path
  listed in the embedded `SHA256SUMS`. Anything else under these prefixes
  is 404.
- **Sign-in** (`owner.go`). An unsigned request for a page path renders the
  existing login page at that URL and reloads after sign-in, as
  `/authorize` already does, so no return-URL parameter exists to abuse.
  The login page looks the same whether or not the puck exists. Event,
  edit, render, blob and asset paths answer 401 without a session and
  never render a login page.
- **Board merge** (`internal/memory`, `internal/holotable`). The note's
  rules: one stored scene per board keyed by element ID with tombstones,
  version merge (higher `version` wins, on a tie the lower `versionNonce`),
  server-assigned versions and nonces for agents, `base_seq` for left-out
  and conflicting elements; element validation by allowlist and bounds
  (Risks).
- **Vendored Excalidraw** (`web/holotable`, `bin/vendor-holotable`,
  `internal/holotable/assets`). `@excalidraw/excalidraw` 0.18.1 with React
  and React DOM 18.3.1, resolved by `package-lock.json` (every package
  pinned by its registry `integrity` hash), installed with `npm ci
  --ignore-scripts` under the Node version pinned in `mise.toml` (so no
  dependency's install script runs on a maintainer's machine), bundled with
  the lockfile's `esbuild` into one script with no code splitting, plus
  Excalidraw's stylesheet and the font files it loads. The output is
  committed with `SHA256SUMS` and embedded with `go:embed`. The page sets
  `window.EXCALIDRAW_ASSET_PATH` to `/h/<digest>/` before the bundle runs;
  without it Excalidraw 0.18 fetches fonts from a public CDN. `bin/ci`
  never runs npm or reaches the network.
- **Renderer** (new `internal/holotable/render`). One geometry layer per
  element type, written out as SVG (text as escaped `<text>` in the Go
  fonts from `golang.org/x/image`) and rasterized to PNG with `rasterx`
  (stroking and filling) and `x/image`'s font outlines. Images come only
  from `board_files` blobs whose bytes are PNG, JPEG, WebP or GIF, decoded
  and re-encoded as PNG; any other file draws a placeholder.
- **Droid** (`internal/droid`, `internal/server/droid.go`). The
  `findability` type, its trigger (puck pieces with no label), its claim
  payload (the pieces' text), the `label` action (one line, at most 256
  bytes, into `context_labels`, copied into `search_items.label` and
  `search_fts`), its limits and its health line.
- **Docs.** `docs/server.md` (pages, assets, events, blobs, renders, the
  paths), `docs/architecture.md`, `docs/development.md` (the vendoring
  script and the browser test), `docs/releases/3.0.0.md` (a draft holding
  the owner's rollout steps), `docs/deploy/cloudflare-tunnel.md` (the
  path table, rule 1, and the HTML-rewriting features to turn off),
  `NOTICE`, and the design notes' build decisions.

## Order of work

Each PR merges `main` in (never rebases) before it opens and before each
review round, because #300 and #301 change `internal/memory`, upkeep and
snapshots beside this build. PR n+1 starts while PR n is in review.

1. **PR 1, snapshot out of the lock.**
   1. First commit, alone: the measurement test on `main`'s shipper, so
      that commit is the reproducible "before". It writes 64 and 256 MiB of
      incompressible (random) blobs, then checkpoints them before `Start`
      (the daily-snapshot case: the blobs are already in the main file).
      It times the lock's hold inside `locked()` (from `BeginTx` to
      rollback, through a test hook), times the complete checkpoint's share
      separately, and runs a writer looping small commits from before
      `Start` until after it, reporting that writer's longest wait. Five
      runs each; median and maximum. A second variant leaves the blobs in
      the WAL, to show the checkpoint's share when it does dominate.
   2. Then the change: the read, seal and spool move after the lock,
      holding the pin until the object is spooled; the generation and
      position are set only after the spool succeeds.
   3. Then the copy-safety test: from the hook after the lock is released,
      commit writes and attempt `PASSIVE` and `TRUNCATE` checkpoints from
      another connection (the `TRUNCATE` must report busy), then show the
      spooled snapshot's plaintext equals the file's SHA-256 taken under
      the lock, and that a restore of snapshot plus segments equals the
      live signet, including the writes made during the copy.
   4. Rerun the measurement on the same machine; both tables go into the
      PR and into the history note.
2. **PR 2, sanitizer.** The positive allowlist, URL and class rules, the
   removal report, the table below as a Go table test, the fixed-point
   property in both contexts, and a fuzz target (seeded with the table,
   run for a bounded time in the PR, not in `bin/ci`).
3. **PR 3, puck store and tools.** Store and sequences first with storage
   tests, then `puck_save` and `get`, then search and `bounty_prime`, then
   `memory_save`'s `puck`, then the Creed. The receipt's `link` is
   `public_url/p/<puck>` (the page arrives in PR 4; nothing is released in
   between).
4. **PR 4, the page.** Routes, assets and sign-in, then the page with
   `html` blocks under the policy, then the to-do store, events and the
   hub, then live blocks and to-do ticks, then blobs, then the docs and
   release-notes owner steps. The opt-in browser test
   (`bin/holotable-browser-test`: Node with `puppeteer-core` from
   `web/holotable`'s lockfile, installed with `--ignore-scripts`, driving
   the locally installed Chrome, no browser download) starts here with the
   hostile table and the layer-failure runs. It starts its server through
   a Go test helper (`go test -run TestServeForBrowser
   ./internal/holotable`) so the test-only hooks it needs exist only in
   `_test.go` files and never in the binary.
5. **PR 5, boards.** The merge in the store with a case per rule, then
   element validation and bounds, then `puck_save`'s scene, then the edit
   endpoint and element events, then board images, then the convergence
   test.
6. **PR 6, Excalidraw.** The vendoring script and committed assets in their
   own commit (mechanical, checked by hash), then the board module in its
   own commit (reviewed as code), then the policy settled in the browser
   test, then the freehand fixture for PR 7.
7. **PR 7, renderer.** Geometry per element type, SVG, PNG, the bounds,
   then `puck_render` and the render paths.
8. **PR 8, `findability` and closing.** The job, then the closing section
   of this plan, the deviations folded into each note, and the open
   questions this build settled.

## Risks

### Script in the owner's signed-in origin

The worst outcome: a stored page runs an attacker's script, or navigates or
fetches with the owner's session (agent-written HTML can carry text from
hostile pages). Two layers each stop script on their own; two more narrow
what's left.

1. **The sanitizer** (independent). Positive allowlist below, applied on
   save and again on every serve, so HTML stored under an older allowlist
   is cut to the current one. It alone covers the rows the policy can't
   (below).
2. **The page policy** (independent for script). Every puck page response
   carries exactly: `default-src 'none'; script-src 'nonce-<per-response>';
   style-src 'self' 'nonce-<per-response>'; font-src 'self'; img-src
   'self'; connect-src 'self'; frame-src 'none'; object-src 'none';
   frame-ancestors 'none'; base-uri 'none'; form-action 'none'`. No
   `'unsafe-inline'`, no `'unsafe-eval'`, no `'strict-dynamic'`. Script
   files load only by nonce from `/h/…`. PR 6 may add only what the real
   bundle needs, each with its reason in the note. This stops every
   script row (inline script, handlers, `javascript:` URLs, external
   scripts) and every inline `style` attribute, external image, font,
   frame, object, form submission and `<base>`.
3. **Not as markup on insertion** (narrows, not independent). Live
   updates put sanitized HTML into a `<template>` and import its content.
   That keeps a missed `<script>` from running on insertion, but not an
   event handler on an imported element, and the server's first render
   doesn't go through a template. It covers row 1–4's elements only.
4. **No markup or URLs from content in page script** (narrows clobbering
   and injection, not script). Page script never reads block content as
   code, never builds selectors or URLs from it (citation and puck links
   are built on the server from validated IDs), and the sanitizer drops
   `id` and `name`, so a block can't clobber the page script's globals.

**Rows only the sanitizer covers**, because the policy allows or doesn't
govern them: `<meta http-equiv=refresh>` (navigates under any policy once
in the DOM; row 28), same-origin image and link targets (`img-src 'self'`
and navigation allow them; rows 6, 16, 20, 21, 52), dangling markup
aimed back at this server (rows 36, 52), links to outside (phishing; rows
10–18, 49, 50), classes and data attributes (rows 26, 27, 39), DOM
clobbering (row 38), and popover and invoker attributes (row 41).

**Layer-failure runs** in the browser test (PR 4), so each independent
layer is shown alone:
Every run loads **each row as its own page load** (one puck per row), so
a row that navigates away (28's meta refresh) or swallows the rest of the
page (33's `<plaintext>`) can't hide the next row.
- **Policy alone:** the server serves the raw hostile rows with the
  sanitizer bypassed (a hook variable that only `_test.go` files set). Every script canary must
  stay silent, and the page must report a policy violation for each
  script row. Same-origin `src` canaries may arrive in this run, since
  `img-src 'self'` allows them by design; the run reports them and
  doesn't fail on them.
- **Sanitizer alone:** sanitized output is served with the policy header
  removed. No canary of either kind may arrive.
- **Both, as shipped:** no canary arrives and no violation is reported.

Canaries are told apart by path: a **script canary** is a request to
`/canary/s/<row>`, which only running script can make (`fetch`,
`navigator.sendBeacon`, `location`); a **`src` canary** is a resource or
navigation URL to `/canary/r/<row>` placed in an attribute. The test
server answers both, records them, and the test fails as stated above.

### Untrusted text outside `html` blocks

Record summaries and bodies, provenance, the puck title, to-do titles and
notes, board element text, and the owner's block-text edits can all carry
text copied from hostile pages.
- **On first render** every one of them is a text value in `html/template`
  (context-escaped), never `template.HTML`.
- **In live events** they travel as JSON string fields, and the page script
  sets them with `textContent` (or `createTextNode`), never `innerHTML`,
  `insertAdjacentHTML` or attribute strings.
- **Board text** is drawn by Excalidraw on a canvas and escaped by the
  renderer.
- **HTML edited on the page** goes through the same sanitizer as
  `puck_save`, on the server, before it is stored, and comes back to every
  page through the same path as an agent's save.

Rows 53–56 of the table test this.

### The sanitizer's contract (positive allowlist)

Anything not listed is removed. A removed element's text is kept as text,
except for the elements marked "with content".

| Element | Attributes it may keep |
| --- | --- |
| `h1`–`h6`, `p`, `blockquote`, `pre`, `code`, `hr`, `br` | `class` |
| `ul` | `class` |
| `ol` | `class`, `start` (1–6 digits) |
| `li` | `class` |
| `dl`, `dt`, `dd` | `class` |
| `table`, `caption`, `thead`, `tbody`, `tfoot`, `tr` | `class` |
| `th`, `td` | `class`, `colspan` and `rowspan` (1–3 digits, 1–100), `scope` on `th` (`row`, `col`, `rowgroup`, `colgroup`) |
| `details` | `class`, `open` (any value; written empty) |
| `summary`, `figure`, `figcaption` | `class` |
| `em`, `strong`, `b`, `i`, `u`, `s`, `del`, `ins`, `mark`, `small`, `sub`, `sup`, `kbd`, `samp`, `var`, `q`, `span` | `class` |
| `abbr` | `class`, `title` |
| `cite` | `class`, `data-chaincode` (`chc-` plus the ID alphabet) |
| `a` | `href` (rules below), `title`; the server sets `rel="noopener noreferrer"` |
| `img` | `src` (rules below), `alt`, `width` and `height` (1–4 digits, 1–4096) |

- **Class names**: `note`, `warning`, `muted`, `lead`, `center`, `nowrap`,
  `columns-2`, `columns-3`. The stylesheet defines exactly these; a test
  checks that the stylesheet's class selectors and the list are equal.
- **Removed with content**: `script`, `style`, `template`, `svg`, `math`,
  `iframe`, `frame`, `frameset`, `object`, `embed`, `applet`, `noscript`,
  `noembed`, `noframes`, `xmp`, `plaintext`, `title`, `textarea`,
  `select`, `option`, `head`, and every element in a foreign namespace.
- **Attributes**: any attribute with a namespace or a colon in its name
  (`xlink:href`, `xml:base`, `xmlns`, `xmlns:x`) is removed, on every
  element. Values are checked after the parser has decoded entities.
- **Table structure**: table-part elements (`caption`, `thead`, `tbody`,
  `tfoot`, `tr`, `th`, `td`) outside a `table` are removed (text kept), so
  the fragment parses to the same tree in both contexts below.
- **Link `href`**, after trimming leading and trailing ASCII whitespace
  (as browsers do), must be printable ASCII with no whitespace, backslash
  or control character, and either:
  - an absolute `http` or `https` URL with an ASCII host name or IP
    literal other than the server's own host, an optional port up to
    65535, no user information, and an IPv4 address only as four dotted
    decimal parts; or
  - exactly a puck page path, `/p/puck-<ID alphabet>`, with nothing after
    it (no `/events`, `/edits`, `/render.*`, query or fragment); or
  - exactly `/creed`.
  Anything else (other schemes, protocol-relative, other server paths,
  `/s/<slug>/…` forms, look-alike or invisible characters) removes the
  `href`. A kept URL is written out rebuilt from Go's parsed parts
  (lower-case scheme and host, path, query, fragment), never copied from
  the input; inputs where Go's and the browser's parsers may differ
  (`https:/x`, `https:x`, `https:\\x`) fail the shape check first.
- **Image `src`** must be exactly `/b/<64 lowercase hex>`.
- **Link text**: the sanitizer removes bidi override and isolate
  characters (U+202A–U+202E, U+2066–U+2069) and zero-width characters
  (U+200B–U+200D, U+2060, U+FEFF) inside `a`, and the page shows each
  external link's host as text after it, so the link's text can't
  impersonate its target.
- **Text**: NUL becomes U+FFFD (the parser's rule); the output never holds
  a NUL or a surrogate.
- **Parse contexts**: the server parses as a fragment in a `div` context
  (where the first render puts it); the page's live update parses it in a
  `<template>`. Every row and every fuzz input must be a fixed point in
  both: `sanitize(sanitize(x)) == sanitize(x)`, and the output parsed in a
  `div` context and in a `template` context yields the tree it was
  serialized from.
- **Limits**: 256 KiB before and after sanitizing; nesting deeper than 256
  is refused with `limit.exceeded` before serializing; a parsed tree over
  200,000 nodes is `limit.exceeded`; formatting elements are renamed
  before parsing so the parser's work is linear (deviations, PR 2);
  invalid UTF-8 is `input.invalid`.

### The hostile-HTML table

Each row is an input; the expected result is that the output tree has no
element, attribute or URL outside the allowlist and, where stated, the
exact output. Rows go into PR 2's test as written and into PR 4's browser
test, where each block also carries a script canary and a `src` canary.

| # | Attack | Input (abridged) | Expected |
| --- | --- | --- | --- |
| 1 | Inline script | `<script>…</script>` | Removed with its content |
| 2 | External script | `<script src="https://x.example/a.js">` | Removed |
| 3 | Case and spacing | `<ScRiPt >`, `<script/x>` | Removed |
| 4 | Split tag | `<scr<script>ipt>…` | No `script` element; leftover text escaped |
| 5 | Handler on an allowed tag | `<p onclick="…">` | `p` kept, attribute removed |
| 6 | Handler on an image | `<img src=x onerror="…">`, `<img src="/canary/r/6">` | `src` not a blob path: `img` removed whole |
| 7 | Handler without spaces | `<img/src/onerror=…>` | Removed |
| 8 | Odd-case handler | `<a OnMouseOver="…" href="https://x.example">` | Handler removed; link kept with `rel` |
| 9 | `details` toggle | `<details open ontoggle="…">` | `details open` kept, handler removed |
| 10 | `javascript:` link | `<a href="javascript:…">` | `href` removed |
| 11 | Encoded scheme | `<a href="&#106;avascript:…">`, `&#x6A;`, `&colon;` | `href` removed (checked after decoding) |
| 12 | Whitespace in scheme | `java\tscript:`, `java&#10;script:`, control characters | `href` removed |
| 13 | Mixed case | `JaVaScRiPt:` | `href` removed |
| 14 | Other schemes | `data:text/html,…`, `vbscript:`, `file:`, `blob:`, `filesystem:`, `ftp:`, `mailto:` | `href` removed |
| 15 | Protocol-relative and backslash | `//x.example/a`, `\\x.example`, `/\x.example`, `https:\\x.example`, `https:/x.example`, `https:x.example` | `href` removed |
| 16 | Relative paths | `../p/x`, `/owner/enroll`, `/token`, `/p/puck-x/../../owner/x`, `/canary/r/16` | `href` removed |
| 17 | Credentials in a link | `https://user:pass@x.example/` | `href` removed |
| 18 | `target` and opener | `<a href="https://x.example" target="_blank">` | `target` removed; `rel="noopener noreferrer"` set |
| 19 | Image from outside | `<img src="https://x.example/p.png">` | Removed |
| 20 | Image path tricks | `/b/<hash>?x`, `/b/<hash>#x`, `/b/<HASH>`, `/b/../p/x`, `/b/<63 hex>` | Removed |
| 21 | `srcset` and lazy loads | `srcset="https://x.example 2x"`, `loading`, `ping`, `longdesc` on a blob `img` | Only `src`, `alt`, `width`, `height` kept |
| 22 | Size attributes | `width="100%;x"`, `height="1e9"`, `width="0"` | Removed unless 1–4096 |
| 23 | Style attribute | `<p style="background:url(https://x.example)">` | Removed |
| 24 | Style element | `<style>@import url(https://x.example)</style>` | Removed with content |
| 25 | CSS escapes in style | `style="x:\65xpression(…)"`, `\6a avascript` | Removed (no `style` survives) |
| 26 | Class outside the stylesheet | `class="note evil"` | `class="note"` |
| 27 | Class with escapes | `class="no&#116;e"` | Decoded, then checked: `class="note"` |
| 28 | Link and meta | `<link rel=stylesheet href=…>`, `<link rel=prefetch>`, `<meta http-equiv=refresh content="0;url=/canary/r/28">`, `<base href>` | Removed |
| 29 | Frames and embeds | `<iframe src>`, `<iframe srcdoc>`, `<frame>`, `<frameset>`, `<object data>`, `<embed>`, `<applet>`, `<portal>` | Removed with content |
| 30 | Forms | `<form action>`, `<input>`, `<button formaction>`, `<select>`, `<textarea>`, `<isindex>`, `<keygen>` | Removed |
| 31 | SVG | `<svg onload>`, `<svg><script>`, `<svg><a xlink:href="javascript:…">`, `<svg><animate attributeName=href values="javascript:…">`, `<svg><foreignObject>` | Removed with content |
| 32 | MathML confusion | `<math><mtext><table><mglyph><style><img src=x onerror=…>` | Removed with content; no `img` survives |
| 33 | Raw-text tricks | `<noscript><p title="</noscript><img src=x onerror=…>">`, `<noembed>`, `<noframes>`, `<xmp>`, `<plaintext>`, `<title>`, `<textarea>`, `<iframe>…</iframe>` | Removed with content; nothing inside becomes markup |
| 34 | Templates | `<template><script>…</script></template>` | Removed with content |
| 35 | Comments and CDATA | `<!--><img src=x onerror=…>-->`, `<!--[if]>…`, `<![CDATA[<img onerror>]]>` | Comments removed; no `img` survives |
| 36 | Broken quoting and dangling markup | `<a title="&quot;><script>…" href=x>`, `<img src='/b/<hash>?` with no closing quote, unterminated attributes | No `script`; no attribute swallows following content into a URL |
| 37 | Nulls and control characters | `<scr\0ipt>`, `\0` inside attributes | Removed or replaced; output has no NUL |
| 38 | DOM clobbering | `<a id="csrf">`, `<img name="events">`, `<p id="__proto__">`, `<details name="x">` | `id` and `name` removed |
| 39 | Data attributes | `<p data-x="…">`, `<cite data-chaincode="javascript:…">`, `<cite data-chaincode="chc-ok" data-y>` | Only a valid `data-chaincode` on `cite` |
| 40 | Unknown and custom elements | `<marquee>`, `<x-widget>`, `<dialog open>`, `<slot>`, `<video>`, `<audio>`, `<source>`, `<track>`, `<canvas>` | Removed; their text kept |
| 41 | Popover and invokers | `popover`, `popovertarget`, `commandfor`, `command`, `autofocus`, `contenteditable`, `draggable`, `tabindex`, `accesskey`, `inert`, `is` | Removed |
| 42 | Table abuse | `<table><form><input>`, `<table><script>` (foster parenting), a stray `<tr><td>x` outside a table | No `form`, `input` or `script`; stray table parts removed, text kept; same tree in both contexts |
| 43 | Deep nesting | 10,000 nested `blockquote` | `limit.exceeded` |
| 44 | Size | 256 KiB plus one byte, before and after sanitizing | `limit.exceeded` |
| 45 | Invalid UTF-8 | Bytes that aren't UTF-8 | `input.invalid` |
| 46 | `image` alias | `<image src="https://x.example/p.png">`, `<image src=x onerror=…>` | Parsed as `img`; removed by the `img` rules |
| 47 | `ping` and `download` on links | `<a href="https://x.example" ping="/canary/r/47" download>` | `ping` and `download` removed |
| 48 | Namespaced attributes on HTML | `<a xlink:href="javascript:…">`, `<p xmlns="…">`, `<p xml:base="https://x.example">` | Removed |
| 49 | Foreign content in tables | `<math><annotation-xml encoding="text/html"><img src=x onerror=…>`, `<table><svg><script>…` | Removed with content |
| 50 | Invisible and look-alike scheme | `java&#x200B;script:`, `javascript&#xFF1A;`, `https://x.example` with U+202E in the href or in the link text, fullwidth `ｈｔｔｐｓ:` | `href` removed; bidi and zero-width characters removed from link text; the page shows the real host |
| 51 | Numeric references | `&#0;`, `&#xD800;`, `&#x110000;`, `&#0000000000065;` | Decoded by the parser to U+FFFD or the character; no NUL or surrogate in the output |
| 52 | Links to the server's own endpoints | `/p/puck-<id>/edits`, `/p/puck-<id>/events`, `/p/puck-<id>/render.png`, `/s/<slug>/p/puck-<id>`, `/b/<hash>` as `href`, `/h/<digest>/page.js` | Removed, except `/p/puck-<id>` and `/creed` (row 57) |
| 53 | Hostile record | A record whose summary and body hold rows 1, 6, 10, 23, 28 and 33, shown in a `record` block | Shown as literal text on first render and after a live revision; no canary |
| 54 | Hostile title and to-do | Puck title and to-do title and notes holding the same payloads | Literal text on first render and in events |
| 55 | Hostile page edit | The owner's block-text edit carrying rows 1–52 | Sanitized on the server as `puck_save` is; same result as the row |
| 56 | Hostile element text | A board text element holding rows 1 and 6 | Drawn as text by Excalidraw; escaped in the SVG render |
| 57 | Clean input | Headings, lists, tables, `pre`/`code`, `blockquote`, `details`/`summary`, `figure`, `hr`, emphasis, an `https` link, a `/p/puck-<id>` link, `/creed`, a blob image, a citation, ` https://x.example ` with surrounding spaces | Unchanged except `rel` on links and the trimmed `href` |
| 58 | Removal report | Any row above | The receipt lists what went (name and count, never content) |

`<meta charset>` is covered by row 28's rule (`meta` is removed whatever
its attributes) and gets its own case in the test.

### Board elements and the renderer

Agents reach `puck_save` and `puck_render` directly, so both are bounded.

- **Element types by allowlist**: `rectangle`, `diamond`, `ellipse`,
  `arrow`, `line`, `freedraw`, `text`, `image`, `frame`. Any other type
  (`embeddable`, `iframe`, `magicframe`, a future type) is refused with
  `input.invalid`.
- **Top-level keys by allowlist**: the keys 0.18.1's element types define
  for these types (listed in PR 5 from Excalidraw's type definitions).
  Unknown keys and `customData` are dropped. `link` keeps only an `http` or
  `https` URL passing the sanitizer's link rule, else it is removed.
- **Bounds** (`limit.exceeded` unless stated): every number finite (JSON
  can carry `1e308`; `NaN` and infinities are `input.invalid`);
  coordinates within ±1,000,000; widths and heights within 0–100,000;
  at most 10,000 points per linear or freedraw element; text at most
  64 KiB per element; an element's JSON at most 256 KiB; at most 10,000
  elements per board, tombstones included; at most 8 MiB of stored element
  JSON per board.
- **Colours** are a `#` hex colour, `transparent`, or a name from a fixed
  list; anything else is replaced by the default before it's stored, so
  the renderer never writes a free-form string into an SVG attribute.
- **Images**: bytes must be PNG, JPEG, WebP or GIF by their own magic and
  at most 5 MiB; `image.DecodeConfig` runs before any decode and refuses
  over 8,192 pixels on a side or over 16 megapixels; GIFs decode their
  first frame only. A `fileId` with no `board_files` row is kept and drawn
  as a placeholder.
- **Render bounds**: the PNG is at most 4,096 pixels on its longer side
  (the scene is scaled to fit); the drawn area is the scene's bounds,
  clipped to the coordinate bounds above; the point and element caps bound
  the work. Text is escaped; markup from a scene is never copied into the
  SVG.

The element rows in PR 5's test: each type outside the allowlist; an
unknown key and `customData`; `link` with `javascript:` and the other row
10–17 forms; `1e308`, `-1e308`, a number as a string; each bound plus
one; a colour of `red;}<script>`; a file over 5 MiB, an SVG file, a PNG
claiming 100,000 × 100,000 pixels, a 1,000-frame GIF; a non-object
element, a missing or over-long `id`, a non-integer `version`.

### Other risks

- **Stored files and renders on the owner's origin.** `/b/<sha256>` decides
  by the blob's own bytes, not a stored type: PNG, JPEG, WebP and GIF
  inline with their own type; everything else, SVG included, as
  `application/octet-stream` with `Content-Disposition: attachment`. Every
  blob and render response carries `X-Content-Type-Options: nosniff`,
  `Content-Security-Policy: default-src 'none'; sandbox` and
  `Cross-Origin-Resource-Policy: same-origin` (so a sibling subdomain,
  which `SameSite=Lax` still sends the cookie to, can't embed them), so
  even an SVG render opened directly runs nothing.
- **Caching and rewriting.** Pages, events, edits, renders and blobs are
  `Cache-Control: no-store, no-transform` (each page response has its own
  nonce). Assets under `/h/<digest>/` are content-addressed and
  `Cache-Control: private, max-age=31536000, immutable, no-transform`.
  Each asset's `Content-Type` comes from a fixed table by extension
  (`.js`, `.css`, `.woff2`, `.json`, `.png`, `.svg` served as a download);
  an extension not in the table isn't embedded, and every asset response
  carries `nosniff`. A nonce can't authorize a worker, so if the real
  bundle starts one (Excalidraw uses one for font subsetting on export),
  PR 6 either adds `worker-src 'self'` with its reason in the note or
  keeps that path off.
  The deploy doc tells the owner to turn off Cloudflare features that
  rewrite HTML or inject script for the host (Rocket Loader, email
  address obfuscation, automatic analytics injection): they conflict with
  a nonce-only policy and would break the page, not weaken it.
- **Cross-site requests.** `POST /p/<puck>/edits` takes JSON only
  (`Content-Type: application/json`, which a plain form can't send), needs
  the session's CSRF token in a header compared in constant time, and
  requires an `Origin` header equal to the server's own origin (a missing
  `Origin` is refused here, unlike the server-wide guard, since `fetch`
  always sends one). Body limit 1 MiB, plus 5 MiB per image within a
  12 MiB batch. The session cookie stays `SameSite=Lax`.
- **Existence and signet leaks.** An unsigned request for a puck that
  doesn't exist gets the same login page as one for a puck that does; a
  signed-in request for an unknown puck gets 404. Tests cover both.
- **Event streams as a resource sink.** At most 8 open streams per session
  and 64 per server (the oldest is closed); a heartbeat comment every 25 s;
  each stream ends when its session expires or is revoked, and at server
  shutdown within the existing 10 s bound. A stream reads only the puck it
  names, and only after the session check.
- **Snapshot correctness** (PR 1). Out of the lock, a checkpoint must not
  write into the main file while it's read. The pin's read transaction,
  opened under the lock right after the complete checkpoint, holds
  read-lock 0 or a read mark at the recorded point, so every checkpoint
  stops before writing past it into the file; the shipper's own segment
  sealing waits on the shipper's mutex as today. The WAL grows during the
  copy by whatever is written meanwhile; the spool cap still applies. The
  copy-safety test in step 1 proves it with real checkpoints from another
  connection.
- **Board merge loses an edit.** Each rule of the note is its own test,
  plus the randomised convergence test; `board_changes` keeps every
  applied version, so nothing is lost from history even if a merge is
  wrong.
- **Vendored code.** About 4 MB of minified third-party script runs in the
  owner's origin. Pinned by registry integrity hashes and by the committed
  bundle's sums; installed with no install scripts; licences in `NOTICE`.
  `bin/ci` checks that `SHA256SUMS` lists exactly the embedded files and
  that each matches. It also runs a tripwire: any `http:` or `https:` URL
  in the assets that isn't in a reviewed exception list (documentation and
  licence links, the CDN default that `EXCALIDRAW_ASSET_PATH` overrides)
  fails. A static scan can't tell a load from a string, so the gate is the
  browser test, which intercepts every request and fails on any request
  that isn't to the server and on any policy violation report. Updating
  the pin is a deliberate PR that runs `bin/vendor-holotable`.
- **New dependencies.** `golang.org/x/net` (HTML parser), `golang.org/x/image`
  (fonts, WebP, outlines) and `github.com/srwiley/rasterx` (a lightly
  maintained third-party rasterizer, BSD-3-Clause): each PR that adds one
  records its version and licence in `NOTICE` and the PR, and runs
  `govulncheck`.
- **Binary size.** Embedding the bundle and fonts grows the binary; PR 6
  measures it and keeps fonts Excalidraw never loads out of the embed.
- **Load on `internal/server`'s race run**, which is near Go's 10-minute
  limit. Page, renderer and sanitizer tests live in `internal/holotable`
  (their own package); the server-level tests added are few, and any
  deterministic single-goroutine one starts with `plainBuildOnly(t)` and
  joins `bin/ci`'s plain-build pattern.
- **New public paths.** `/p/`, `/b/` and `/h/` join the web firewall
  allowlist at rollout. PR 4 writes the owner step into
  `docs/releases/3.0.0.md` (with build 2's `/creed`), `docs/server.md` and
  rule 1 of `docs/deploy/cloudflare-tunnel.md`, in operators the Free plan
  has:

  ```
  or http.request.uri.path eq "/creed"
  or starts_with(http.request.uri.path, "/p/")
  or starts_with(http.request.uri.path, "/b/")
  or starts_with(http.request.uri.path, "/h/")
  ```

  These paths need the owner's passkey session, so, like `/owner/*`, they
  stay open to every IP. Nothing is deployed.
- **Live 2.x installs.** The plugin and marketplace on `main` are not
  touched (#229); each PR's validation shows `git diff --stat origin/main
  -- plugins .claude-plugin` empty. The `2.x` branch is not touched.
- **Public repository.** Synthetic signets and pucks only. Each PR body
  describes the sweep for personal hostnames, paths, machine or account
  details, signet names or IDs and personal tool names, without quoting
  any.

## Proof

- `bin/ci` passes on every PR (with `CLAUDE_CONFIG_DIR` unset), plus
  `bin/sdlc check`, and `govulncheck` with no new reachable finding.
- **PR 1:** the before-and-after tables from the measurement commit (lock
  hold, checkpoint share, the looping writer's longest wait; 64 and 256
  MiB; blobs checkpointed before `Start` and left in the WAL); the
  copy-safety test; the existing backup, restore and drill tests.
- **PR 2:** the hostile table; the fixed point in both contexts on every
  row; the class list equals the stylesheet; a fuzz run's duration and
  corpus size in the PR.
- **PR 3:** per-tool tests over MCP: grants (read clients can't save),
  idempotent retry and `request.conflict`, `item.stale` with the current
  block, the receipt's removal list and link, archive, positions, 256 KiB
  and block-count limits, `get` on a puck with its linked records, puck
  text in search below an equally matching record, backfill equals
  incremental, the Creed lists every served tool.
- **PR 4:** acceptance 3 (the table through `puck_save` and served; the
  three browser runs) and 4; rows 53–56; the exact policy and cache
  headers on every page response; 401 on events, edits, renders, blobs and
  assets without a session; the same login page for a missing and an
  existing puck, 404 signed in; CSRF, Origin (missing and foreign),
  method and content-type refusals; `Last-Event-ID` resumes the sequenced
  events with nothing missed or repeated; every connect and reconnect
  first sends each live block's current state; **a record revised while
  the page is disconnected shows the revision after the reconnect**
  (`TestReconnectSendsRecordRevisedWhileAway`); **a tick on one page
  reaches a second open page** (`TestTickReachesOtherPage`); a withdrawn
  record shows only that it was withdrawn; a to-do tick writes a to-do
  version with `via = 'page'` copying title, notes and position, a stale
  tick is `item.stale`, a second tick of a done to-do writes nothing, and
  ticking a dropped one is `input.invalid`; each blob type inline or as a
  download with `nosniff`, `sandbox` and `Cross-Origin-Resource-Policy`;
  assets served with their table type and `nosniff`; a puck ID in two
  signets is 409 signed in, and unsigned gets the same login page (401 on
  other paths) as any ID; MCP tools don't resolve another signet's puck.
- **PR 5:** acceptance 1 at the protocol level; each merge rule; the
  element rows and bounds; a conflict in the receipt; board images stored,
  deduplicated and kept live for the blob sweep.
- **PR 6:** the sums, exact-list and tripwire checks in `bin/ci` (a
  changed byte, an extra file and a missing file each fail it); the
  reviewer's rebuild matching; the browser test: every request to the
  server only, no policy violation, fonts loaded from `/h/…`, a freehand
  stroke stored, an agent's save shown on the page and the page's stroke
  seen by the agent.
- **PR 7:** acceptance 2; a golden SVG per element type; SVG and PNG
  bounds agree per type; the PNG's pixels under the stroke; the bounds;
  escaped text and replaced colours; placeholders for unknown files.
- **PR 8:** the `findability` job end to end on a synthetic signet, its
  limits, its trigger, and the closing table.
- **What the independent verifier exercises:** the built binary serving a
  synthetic signet with an OAuth owner: the hostile puck in a real
  browser, an agent and the browser on one board, a render of the
  browser's stroke, and the snapshot measurement rerun.

## Closing (PR 8)

Every acceptance item, and the merged PR and merge commit that proved it:

| # | Acceptance item | Proved by |
| --- | --- | --- |
| 1 | An agent and a browser edit one board at once and converge | PR 5, #325 (`c235546`): the protocol level in `bin/ci`, `TestAgentAndPageConvergeOnOneBoard`; its deletion assertions, failing with tombstones off or the version bump removed on every seed, came with PR 6. PR 6, #326 (`48b4b92`): the real Excalidraw in a real browser, `bin/holotable-browser-test`'s board run, output on the PR |
| 2 | The renderer shows a freehand mark drawn in the browser | PR 7, #327 (`a9eaa53`): `TestFreehandStrokeRendersWhereItWasDrawn`, on the stroke PR 6's browser test recorded |
| 3 | A hostile HTML block renders inert | PR 2, #316 (`08fe9cf`): the sanitizer, row by row. PR 4, #323 (`c0d8374`): served under the policy in a real browser, each layer alone |
| 4 | A puck page live-updates when an agent saves a record its block shows | PR 4, #323 (`c0d8374`): `TestPuckPageLiveUpdatesOnRecordSave` |
| 5 | A snapshot of a signet with blobs no longer blocks writes for the whole copy, measured | PR 1, #313 (`8bf6d5e`) |
| 6 | Merged after review; no tag, release or deploy | PR 1 #313 `8bf6d5e`, PR 2 #316 `08fe9cf`, PR 3 #322 `4d2f8b8`, PR 4 #323 `c0d8374`, PR 5 #325 `c235546`, PR 6 #326 `48b4b92`, PR 7 #327 `a9eaa53`, and this PR |

Every deviation in the table above is folded into its note, by the note:

- **Note 03** (build decisions #312 PR 1): the snapshot copied outside the
  write lock.
- **Note 05** (build decisions, issue 3):
  - PR 3: one sequence number per save; puck text searched by keyword and listed apart; an html block's effective size over MCP.
  - PR 5: boards in `puck_save`, `get` on a block, `partial`.
  - PR 7: `puck_render`'s PNG as an image and SVG when it fits.
- **Note 06** (build decisions, issue 3):
  - PR 3: Creed version 3 and the `show` duty.
  - PR 7: version 4 with `puck_render`.
- **Note 07** (build decisions #312 PR 2–8, with the main text updated):
  - **PR 2, the sanitizer:** nesting at most 256 deep; formatting elements renamed; links to the server's own endpoints removed.
  - **PR 4, the page:** the stricter policy (`frame-src`, `object-src` and `form-action` `'none'`); assets at `/h/`; streams woken by any write; citations as `chc-` IDs; the minimal to-do store.
  - **PR 5, board merge:** 48 KiB elements and 2,000-point strokes; live and tombstone counts apart; `partial` writes.
  - **PR 6, the vendored board:**
    - Excalidraw bundled from a pinned lockfile;
    - five checked patches;
    - `img-src` with `data:` and `blob:`;
    - no worker;
    - assets and board module in one commit.
  - **PR 7, the renderer:** PNG from the renderer's own geometry; the work budget; `rasterx` pinned.
  - **PR 8:** findability's labels on pucks.
- **Note 11** (build decisions, issue 3, #312 PR 8): context labels for puck
  pieces, tied to their block's version.
- **Note 13** (row 3 and "New public paths"): the minimal to-do store;
  `/p/`, `/b/` and `/h/`, renders included.
- **Note 01** (open questions): the conflict check's scan, left to board
  history compaction.

Settled by this build:

- Excalidraw's styles under the page policy (note 07): none needed.
- Workers under the policy (plan review L3): none start, for any input,
  so the policy has no `worker-src`.

Still open, for later builds:

- Note 07: telling an agent about the human's edits; mobile; sharing a
  puck read-only.
- Note 01: board history grows without compaction; the conflict check's
  scan of a block's change log waits for an index on `(block_id,
  element_id, seq)` with that compaction.
- Note 11: `findability` for attachment pieces (build 4); a context label
  tied to its chunk's text rather than its block's version.

## Rollback

Every PR is a revert of its merge commit; nothing is released until
3.0.0, so no install carries this build. The puck, board and to-do tables
exist since #283, so a signet written by this build and opened by an
earlier `main` keeps those rows unread. A PR that adds an index raises the
schema version; an earlier binary then refuses the signet, and rollback
uses the pre-upgrade snapshot the upgrade leaves beside it
(`<file>.pre-v<N>-<time>`). PR 3 is the first: schema step 3 indexes
the puck and to-do tables, so a signet opened by this build can't be
opened by a binary from before it; rollback restores the `.pre-v3-`
snapshot (the indexes hold no data, so nothing is lost but writes made
since). PR 1 changes only when the snapshot is read;
its objects and the restore are unchanged, so reverting it needs nothing
else.
