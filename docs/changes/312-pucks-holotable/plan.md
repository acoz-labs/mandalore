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
merge. The tables already exist (#283 created every puck and board table),
so no PR needs a schema rewrite; a PR that adds an index takes the next
schema version. This PR (PR 1) carries the plan; later PRs update this file
when course changes.

| PR | Scope | Files | Proof |
| --- | --- | --- | --- |
| 1 | This plan; the snapshot copied outside the write lock | `internal/backup/shipper.go` and its tests; `docs/design/3.0/03-history-and-portability.md`, `01-data-model.md` (blob-growth open question) | Acceptance 5: lock time and a concurrent writer's wait, measured before (on `main`) and after, on signets of 64 and 256 MiB of blobs; a snapshot taken while writes land restores page for page and replays its segments; the drill passes |
| 2 | The HTML sanitizer, as a library nothing serves yet | new `internal/holotable/sanitize/` (allowlist, URL rules, class list, removal report); `go.mod` (`golang.org/x/net/html`); `NOTICE` | The hostile-HTML table below, row by row, on the sanitizer's output tree; idempotence and parse round-trip on every row and on a fuzz corpus; the size and depth limits |
| 3 | Puck storage and the agent tools: `puck_save` (title, archive, `html`, `record` and `todos` blocks, positions, `item.stale`, `request_id`), `get` on a puck, the `puck` search class and its backfill, pucks in `bounty_prime`, `memory_save`'s `puck` input (`puck_refs`), the Creed's `show` duty | `internal/memory` (puck store, sequences), `internal/searchindex` (class `puck`), `internal/server/tools3.go`, `tools.go`, `internal/creed` (duty, `creed.md`, version), `docs/design/3.0/05-mcp-surface.md`, `07-…` | Each tool's contract including grants, idempotent retry, stale block, removed-content receipt, 256 KiB limit; every change takes the puck's next sequence number; search finds puck text below records; backfill equals the incremental index; the Creed test lists every served tool |
| 4 | The owner page: `/p/<puck>` signed in in place, the page policy, `html` blocks, live `record` and `todos` blocks, citations, server-sent events with `Last-Event-ID`, the edit endpoint for to-do ticks and block text, `/b/<sha256>`; the release notes' owner steps | new `internal/holotable/` (page template, page script, stylesheet, events hub), `internal/server/server.go` (prefix routes), `owner.go` (in-place sign-in), `signet.go` (`wrote()` carries a change), `docs/server.md`, `docs/releases/3.0.0.md` (draft owner steps), `docs/deploy/cloudflare-tunnel.md` | Acceptance 3 end to end (every hostile row saved, served under the exact policy, inert in a real browser in the opt-in browser test) and 4 (an agent's save reaches an open event stream within a bound); no session means no content and no event; CSRF, Origin and method refusals; blob types inline or as download |
| 5 | Board merge: element storage, `puck_save`'s board scene with `base_seq` and conflicts, the edit endpoint's element batches, element events, board images (`board_files`, 5 MiB) | `internal/memory` (board merge), `internal/holotable` (element validation, edits), `internal/signetdb` (blob liveness for board files, if the sweep needs it) | Acceptance 1 at the protocol level in `bin/ci`: an MCP agent and a page client (the page's own requests: session cookie, CSRF, events, 150 ms batches) edit one board at once, randomised interleavings, and converge to one scene; every merge rule of the note as its own case; the element hostile table |
| 6 | Vendored Excalidraw and the board on the page: the bundle, stylesheet and fonts pinned by hash and embedded; the page's board code (restore, mount queue, flush before push, batching); the policy settled against the real bundle | new `web/holotable/` (`package.json`, `package-lock.json`, the page's board module), `bin/vendor-holotable`, `internal/holotable/assets/` (generated, with `SHA256SUMS`), `bin/ci` (hash and no-external-load check), `NOTICE`, `docs/development.md` | `bin/ci` refuses any changed asset or any absolute URL load in the bundle; a reviewer rebuild reproduces the hashes; the opt-in browser test loads a board with no policy violation, draws a freehand stroke, and converges with an MCP agent in a real browser |
| 7 | The Go renderer, `puck_render` and `GET /p/<puck>/render.(svg\|png)` | new `internal/holotable/render/`, `internal/server/tools3.go`, `internal/creed`, `go.mod` (`golang.org/x/image`, `github.com/srwiley/rasterx`), `NOTICE` | Acceptance 2: a freehand stroke recorded from the real Excalidraw in PR 6's browser test renders with its pixels where the stroke was; every element type; hostile element text escaped; a scene with an SVG or unknown file draws a placeholder, never its markup |
| 8 | The `findability` droid job for puck pieces; closing | `internal/droid`, `internal/server/droid.go`, `internal/searchindex` (labels), `docs/design/3.0/11-droid.md`, `07-…`, this plan's closing section | The droid claims, labels and reports on a synthetic signet; a label reaches search; limits and refusals; every acceptance item mapped to its merged PR |

Acceptance items, by the PR that proves them:

| # | Acceptance item | Proved by |
| --- | --- | --- |
| 1 | An agent (over MCP) and a browser edit one board at once and converge, in an automated test | PR 5 in `bin/ci`, with the page's protocol driven from Go; PR 6 again with the real page in a real browser (opt-in, run in the PR and by the reviewer) |
| 2 | The renderer shows a freehand mark drawn in the browser | PR 7, on a stroke PR 6's browser test recorded from the real Excalidraw, committed as a fixture |
| 3 | A hostile HTML block renders inert, in a test table | PR 2 (the sanitizer, row by row) and PR 4 (saved through `puck_save`, served under the policy, and loaded in a real browser with a canary that must never fire) |
| 4 | A puck page live-updates when an agent saves a record its block shows | PR 4 |
| 5 | A snapshot of a signet with blobs no longer blocks writes for the whole copy, measured before and after | PR 1 |
| 6 | Merged to `main` after review; no tag, release or deploy | Every PR |

## Files that change

By area; the PR table says which PR touches each.

- **Snapshots** (`internal/backup/shipper.go`). `Start` keeps only the
  complete checkpoint, the WAL position and a new pin under the write lock;
  the file is read, sealed, signed, encrypted and spooled after the lock is
  released, while the pin's read transaction stops any checkpoint from
  writing past the recorded point into the main file. `TestMeasureSnapshotLock`
  grows a blob signet and a concurrent writer's wait.
- **Sanitizer** (new `internal/holotable/sanitize`). Parses with
  `golang.org/x/net/html` as a fragment in a `div` context (where the page
  puts it), walks the tree against the allowlist, rebuilds attributes from
  checked values only, serializes, and reports what it removed.
- **Puck store** (`internal/memory`, beside the record store). Pucks,
  versions, blocks, block versions, sequences, refs, board elements,
  changes and files, written in the write's own transaction with a `writes`
  row (`via = 'mcp'` for agents, `'page'` for the owner's edits); block
  versions carry `seq`; `item_ids` learns `puck` and `blk`.
- **Search** (`internal/searchindex`). Class `puck`: an `html` block's text
  (tags stripped), split like a long record, indexed in the save's
  transaction, ranked by the existing class weight (0.6) and packing rule.
  `search`'s `in` and `get` accept `puck`.
- **MCP surface** (`internal/server/tools3.go`, `tools.go`). `puck_save`
  (write) and `puck_render` (read); `get` on `puck-…` returns title,
  archive state, blocks in order with their versions, the puck's sequence
  number, and the records that link back; `bounty_prime` lists the
  bounty's unarchived pucks; `memory_save` takes `puck` (and optional
  `block`).
- **Creed** (`internal/creed`). A `show` duty: when a result is better
  seen than read, save a puck and give the human its link; save
  takeaways as records with `puck`. `creed_version` rises in PR 3 and the
  duty gains `puck_render` in PR 7.
- **Owner page** (new `internal/holotable`). An `html/template` page, a
  stylesheet with the class names the sanitizer allows, a small
  hand-written page script (no framework) for events, record and to-do
  blocks and edits, and the board module from PR 6. An events hub per
  signet: `wrote()` carries the changed puck IDs and record IDs, and each
  open stream reads what changed since its last sequence number.
- **Routing** (`internal/server/server.go`). Prefix routes beside the exact
  map: `/p/<puck>`, `/p/<puck>/events`, `/p/<puck>/edits`,
  `/p/<puck>/render.svg`, `/p/<puck>/render.png`, `/b/<sha256>`; among
  several signets the same under `/s/<slug>/`, as the MCP path already is.
  Every path pattern is exact (`puck-` plus the ID alphabet, 64 lowercase
  hex), so nothing else matches.
- **Sign-in** (`owner.go`). An unsigned request for a page path renders the
  existing login page at that URL and reloads after sign-in, as
  `/authorize` already does, so no return-URL parameter exists to abuse.
  Event, edit, render and blob paths answer 401 without a session and never
  render a login page.
- **Board merge** (`internal/memory`, `internal/holotable`). The note's
  rules: one stored scene per board keyed by element ID with tombstones,
  version merge (higher `version` wins, on a tie the lower `versionNonce`),
  server-assigned versions and nonces for agents, `base_seq` for left-out
  and conflicting elements.
- **Vendored Excalidraw** (`web/holotable`, `bin/vendor-holotable`,
  `internal/holotable/assets`). `@excalidraw/excalidraw` 0.18.1 with React
  and React DOM 18.3.1, resolved by `package-lock.json` (every package
  pinned by its registry `integrity` hash), bundled with a pinned `esbuild`
  into one script with no code splitting, plus Excalidraw's stylesheet and
  font files. The output is committed with `SHA256SUMS` and embedded with
  `go:embed`. `bin/ci` checks the sums and that no asset loads anything by
  absolute URL; it never runs npm or reaches the network. 0.18 ships only
  ES modules that import their dependencies by bare name, so the bundle
  step is needed; the script that runs it is for maintainers updating the
  pin and for reviewers reproducing it.
- **Renderer** (new `internal/holotable/render`). Element geometry to SVG
  (text as escaped `<text>` in the Go fonts from `golang.org/x/image`), and
  the same geometry rasterized to PNG with `rasterx` (stroking and filling)
  and `x/image`'s font outlines. Images come only from `board_files` blobs
  whose bytes are PNG, JPEG, WebP or GIF, decoded and re-encoded as PNG; any
  other file draws a placeholder.
- **Droid** (`internal/droid`, `internal/server/droid.go`). The
  `findability` type, its trigger (puck pieces with no label), its claim
  payload (the pieces' text), the `label` action (one line, at most 256
  bytes, into `context_labels`, copied into `search_items.label` and
  `search_fts`), its limits and its health line.
- **Docs.** `docs/server.md` (pages, events, blobs, renders, the paths),
  `docs/architecture.md`, `docs/development.md` (the vendoring script and
  the browser test), `docs/releases/3.0.0.md` (a draft holding the owner's
  rollout steps: the firewall allowlist gains `/creed`, `/p/`, `/b/` and
  their `/s/<slug>/` forms), `docs/deploy/cloudflare-tunnel.md`, `NOTICE`,
  and the design notes' build decisions.

## Order of work

Each PR merges `main` in (never rebases) before it opens and before each
review round, because #300 and #301 change `internal/memory`, upkeep and
snapshots beside this build. PR n+1 starts while PR n is in review.

1. **PR 1, snapshot out of the lock.** Measure on `main` first (64 and 256
   MiB of incompressible blobs, the lock's hold time and a writer's longest
   wait while `Start` runs, five runs each, median and maximum). Move the
   read, seal and spool after the lock, holding the pin until the object is
   spooled. Measure again on the same machine and put both tables in the
   PR and in the history note. Test that writes committed during the copy
   are in the next segment, not the snapshot, and that a restore of the
   snapshot plus segments equals the live signet.
2. **PR 2, sanitizer.** The allowlist, URL and class rules, the removal
   report, the table below as a Go table test, the round-trip property and
   a fuzz target (seeded with the table, run for a bounded time in the PR,
   not in `bin/ci`).
3. **PR 3, puck store and tools.** Store and sequences first with storage
   tests, then `puck_save` and `get`, then search and `bounty_prime`, then
   `memory_save`'s `puck`, then the Creed. The receipt's `link` is
   `public_url/p/<puck>` (the page arrives in PR 4; nothing is released in
   between).
4. **PR 4, the page.** Routes and sign-in, then the page with `html`
   blocks under the policy, then events and the hub, then live blocks and
   to-do ticks, then blobs, then the docs and release-notes owner steps.
   The opt-in browser test (`bin/holotable-browser-test`, Node with
   `puppeteer-core` from `web/holotable`'s lockfile driving the locally
   installed Chrome, no browser download) starts here with the hostile
   table.
5. **PR 5, boards.** The merge in the store with a case per rule, then
   `puck_save`'s scene, then the edit endpoint and element events, then
   board images, then the convergence test.
6. **PR 6, Excalidraw.** The vendoring script and committed assets in their
   own commit (mechanical, checked by hash), then the board module in its
   own commit (reviewed as code), then the policy settled in the browser
   test, then the freehand fixture for PR 7.
7. **PR 7, renderer.** Geometry per element type, SVG, PNG, then
   `puck_render` and the render paths.
8. **PR 8, `findability` and closing.** The job, then the closing section
   of this plan, the deviations folded into each note, and the open
   questions this build settled.

## Risks

- **Script in the owner's signed-in origin.** The worst outcome: a stored
  page runs an attacker's script with the owner's session (agent-written
  HTML can carry text from hostile pages). Contained in four layers, any
  one of which alone stops the table's scripts:
  1. The allowlist sanitizer on save, re-run on every serve, so stored HTML
     written under an older allowlist is cut to the current one.
  2. The policy on every puck page: `default-src 'none'`; `script-src
     'nonce-<per-response>'` (Mandalore's own script files only, no
     `'unsafe-inline'`, no `'unsafe-eval'`); `style-src 'self'
     'nonce-<…>'`; `font-src 'self'`; `img-src 'self'`; `connect-src
     'self'`; `frame-src 'none'`; `object-src 'none'`; `frame-ancestors
     'none'`; `base-uri 'none'`; `form-action 'self'`. PR 6 may add only
     what the real bundle needs (for example `blob:` or `data:` images for
     board files, a worker source), each written into the note's build
     decisions with the reason.
  3. Live updates put sanitized HTML into a `<template>` and import its
     content, so even a missed `<script>` is never run by insertion.
  4. Page script never reads markup from a block as code, never builds
     selectors or URLs from block content, and the sanitizer drops `id` and
     `name`, so a block can't clobber the page script's globals.
- **The sanitizer's parse differs from the browser's** (mutation XSS). It
  parses with the HTML5 algorithm browsers use, in the same `div` context,
  drops every foreign-content element (`svg`, `math`) and every raw-text or
  escapable raw-text element outright, and serializes from the tree.
  Every row and every fuzz input must be a fixed point:
  `sanitize(sanitize(x)) == sanitize(x)`, and parsing the output yields
  the same tree it was serialized from.
- **The table**. Each row is an input; the expected result is that the
  output tree has no element, attribute or URL outside the allowlist, and,
  where stated, the exact output. Rows go into the PR 2 test as written
  and into PR 4's browser test, where each block also carries a canary (an
  `onerror` or `src` naming `/canary/<row>`): the test fails if the server
  sees any canary request or the page reports any policy violation.

  | # | Attack | Input (abridged) | Expected |
  | --- | --- | --- | --- |
  | 1 | Inline script | `<script>…</script>` | Removed with its content |
  | 2 | External script | `<script src="https://x.example/a.js">` | Removed |
  | 3 | Case and spacing | `<ScRiPt >`, `<script/x>` | Removed |
  | 4 | Split tag | `<scr<script>ipt>…` | No `script` element; leftover text escaped |
  | 5 | Handler on an allowed tag | `<p onclick="…">` | `p` kept, attribute removed |
  | 6 | Handler on a removed tag | `<img src=x onerror="…">` | `img` with a non-blob `src` removed whole |
  | 7 | Handler without spaces | `<img/src/onerror=…>` | Removed |
  | 8 | Odd-case handler | `<a OnMouseOver="…" href="https://x.example">` | Handler removed; link kept with `rel` |
  | 9 | `details` toggle | `<details open ontoggle="…">` | `details open` kept, handler removed |
  | 10 | `javascript:` link | `<a href="javascript:…">` | `href` removed |
  | 11 | Encoded scheme | `<a href="&#106;avascript:…">`, `&#x6A;`, `&colon;` | `href` removed (checked after entity decoding) |
  | 12 | Whitespace in scheme | `java\tscript:`, `java&#10;script:`, leading spaces or control characters | `href` removed |
  | 13 | Mixed case | `JaVaScRiPt:` | `href` removed |
  | 14 | Other schemes | `data:text/html,…`, `vbscript:`, `file:`, `blob:`, `filesystem:`, `ftp:` | `href` removed |
  | 15 | Protocol-relative and backslash | `//x.example/a`, `\\x.example`, `/\x.example`, `https:\\x.example` | `href` removed |
  | 16 | Relative paths | `../p/x`, `/owner/enroll`, `/token`, `/p/puck-x/../../owner/x` | `href` removed (only exact page patterns pass) |
  | 17 | Credentials in a link | `https://user:pass@x.example/` | `href` removed |
  | 18 | `target` and opener | `<a href="https://x.example" target="_blank">` | `target` removed; `rel="noopener noreferrer"` set |
  | 19 | Image from outside | `<img src="https://x.example/p.png">` | Removed (tracking pixel) |
  | 20 | Image path tricks | `/b/<hash>?x`, `/b/<hash>#x`, `/b/<HASH>`, `/b/../p/x`, `/b/<63 hex>` | Removed |
  | 21 | `srcset` and lazy loads | `<img src="/b/<hash>" srcset="https://x.example 2x">`, `loading`, `ping`, `longdesc` | Only `src`, `alt`, `width`, `height` kept |
  | 22 | Size attributes | `width="100%;x"`, `height="1e9"` | Removed unless 1–4096 digits |
  | 23 | Style attribute | `<p style="background:url(https://x.example)">` | Removed |
  | 24 | Style element | `<style>@import url(https://x.example)</style>` | Removed with content |
  | 25 | CSS escapes in style | `style="x:\65xpression(…)"`, `\6a avascript` | Removed (no `style` survives) |
  | 26 | Class outside the stylesheet | `class="note evil"` | Only listed names kept: `class="note"` |
  | 27 | Class with escapes | `class="no&#116;e"` | Decoded, then checked against the list |
  | 28 | Link and meta | `<link rel=stylesheet href=…>`, `<link rel=prefetch>`, `<meta http-equiv=refresh>`, `<base href>` | Removed |
  | 29 | Frames and embeds | `<iframe src>`, `<iframe srcdoc>`, `<frame>`, `<frameset>`, `<object data>`, `<embed>`, `<applet>`, `<portal>` | Removed with content |
  | 30 | Forms | `<form action>`, `<input>`, `<button formaction>`, `<select>`, `<textarea>`, `<isindex>`, `<keygen>` | Removed |
  | 31 | SVG | `<svg onload>`, `<svg><script>`, `<svg><a xlink:href="javascript:…">`, `<svg><animate attributeName=href values="javascript:…">`, `<svg><foreignObject>` | Removed with content |
  | 32 | MathML confusion | `<math><mtext><table><mglyph><style><img src=x onerror=…>` | Removed with content; no `img` survives |
  | 33 | Raw-text tricks | `<noscript><p title="</noscript><img src=x onerror=…>">`, `<noembed>`, `<noframes>`, `<xmp>`, `<plaintext>`, `<title>`, `<textarea>`, `<iframe>…</iframe>` | Element removed with its content; nothing from inside it becomes markup |
  | 34 | Templates | `<template><script>…</script></template>` | Removed with content |
  | 35 | Comments and CDATA | `<!--><img src=x onerror=…>-->`, `<!--[if]>…`, `<![CDATA[<img onerror>]]>` | Comments removed; no `img` survives |
  | 36 | Broken quoting | `<a title="&quot;><script>…" href=x>`, unquoted and unterminated attributes | No `script` element; text escaped on output |
  | 37 | Nulls and control characters | `<scr\0ipt>`, `\0` inside attributes | Removed or replaced; output has no NUL |
  | 38 | DOM clobbering | `<a id="csrf">`, `<img name="events">`, `<p id="__proto__">` | `id` and `name` removed |
  | 39 | Data attributes | `<p data-x="…">`, `<cite data-chaincode="javascript:…">`, `<cite data-chaincode="chc-ok" data-y>` | Only `data-chaincode` on `cite`, only matching `chc-` plus the ID alphabet |
  | 40 | Unknown and custom elements | `<marquee>`, `<x-widget>`, `<dialog open>`, `<slot>`, `<video>`, `<audio>`, `<source>`, `<track>`, `<canvas>` | Removed; their text kept as text where the element isn't raw text |
  | 41 | Popover and invokers | `popover`, `popovertarget`, `commandfor`, `command`, `autofocus`, `contenteditable`, `draggable`, `tabindex`, `accesskey`, `inert`, `is` | Removed |
  | 42 | Table abuse | `<table><form><input>`, `<table><script>` (foster parenting) | No `form`, `input` or `script` |
  | 43 | Deep nesting | 10,000 nested `div` (or `blockquote`) | Refused with `limit.exceeded` past a fixed depth (512) before serializing |
  | 44 | Size | 256 KiB plus one byte, before and after sanitizing | Refused with `limit.exceeded` |
  | 45 | Invalid UTF-8 | Bytes that aren't UTF-8 | Refused with `input.invalid` |
  | 46 | Removal report | Any row above | The receipt lists what went (element or attribute and a count, never the content) |
  | 47 | Clean input | Headings, lists, tables, `pre`/`code`, `blockquote`, `details`/`summary`, `figure`, `hr`, emphasis, a `https` link, a blob image, a citation | Unchanged except `rel` on the link |

  The element hostile table (PR 5) adds, for board elements arriving from
  agents or the page: a `link` with any scheme other than `http` or
  `https` (removed); `embeddable` and `iframe` element types (refused);
  text with markup (stored as text; the renderer escapes it, Excalidraw
  draws it on a canvas); an element over 256 KiB or a board over 10,000
  elements (`limit.exceeded`); a `fileId` with no `board_files` row
  (kept, drawn as a placeholder); a file whose bytes aren't PNG, JPEG,
  WebP or GIF, or over 5 MiB (refused); a non-object element, a missing
  or over-long `id`, or a non-integer `version` (refused).
- **Stored files on the owner's origin.** `/b/<sha256>` decides by the
  blob's own bytes, not a stored type: PNG, JPEG, WebP and GIF inline with
  their own type; everything else, SVG included, as
  `application/octet-stream` with `Content-Disposition: attachment`.
  Every blob and render response also carries `X-Content-Type-Options:
  nosniff` and `Content-Security-Policy: default-src 'none'; sandbox`, so
  even an SVG render opened directly runs nothing.
- **Cross-site requests.** `POST /p/<puck>/edits` takes JSON only
  (`Content-Type: application/json`, which a plain form can't send), needs
  the session's CSRF token in a header compared in constant time, passes
  the existing Origin check, and has a body limit (1 MiB, plus 5 MiB per
  image within a 12 MiB batch). The session cookie stays `SameSite=Lax`.
  Event and edit paths never answer with a login page.
- **Event streams as a resource sink.** At most 8 open streams per session
  and 64 per server (the oldest is closed); a heartbeat comment every 25 s;
  each stream ends when its session expires or is revoked, and at server
  shutdown within the existing 10 s bound. A stream reads only the puck it
  names, and only after the session check.
- **Snapshot correctness** (PR 1). Out of the lock, a checkpoint must not
  write into the main file while it's read. The pin's read transaction,
  opened under the lock right after the complete checkpoint, stops every
  checkpoint from copying frames past its point into the file (SQLite's
  WAL rule for open readers), and the shipper's own segment sealing waits
  on the shipper's mutex as today. The WAL grows during the copy by
  whatever is written meanwhile; the spool cap still applies. The test in
  step 1 proves the restore.
- **Board merge loses an edit.** Each rule of the note is its own test,
  plus the randomised convergence test; `board_changes` keeps every
  applied version, so nothing is lost from history even if a merge is
  wrong.
- **Vendored code.** About 4 MB of minified third-party script runs in the
  owner's origin. Pinned by registry integrity hashes and by the committed
  bundle's sums; licences in `NOTICE`; no CDN or runtime fetch, enforced by
  `bin/ci` and the policy. Updating it is a deliberate PR that runs
  `bin/vendor-holotable`.
- **Binary size.** Embedding the bundle and fonts grows the binary; PR 6
  measures it and keeps fonts Excalidraw never loads out of the embed.
- **Load on `internal/server`'s race run**, which is near Go's 10-minute
  limit. Page, renderer and sanitizer tests live in `internal/holotable`
  (their own package); the server-level tests added are few, and any
  deterministic single-goroutine one starts with `plainBuildOnly(t)` and
  joins `bin/ci`'s plain-build pattern.
- **New public paths.** `/p/`, `/b/` and their `/s/<slug>/` forms join the
  web firewall allowlist at rollout. Each PR that adds one lists it in its
  body, and PR 4 writes the step into `docs/releases/3.0.0.md` (with
  `/creed` from build 2). Nothing is deployed.
- **Live 2.x installs.** The plugin and marketplace on `main` are not
  touched (#229); each PR's validation shows `git diff --stat origin/main
  -- plugins .claude-plugin` empty. The `2.x` branch is not touched.
- **Public repository.** Synthetic signets and pucks only. Each PR body
  describes the sweep for personal hostnames, paths, machine or account
  details, signet names or IDs and personal tool names, without quoting
  any.

## Proof

- `bin/ci` passes on every PR (with `CLAUDE_CONFIG_DIR` unset), plus `bin/sdlc
  check`, and `govulncheck` with no new reachable finding.
- **PR 1:** the before-and-after table (lock hold time and a concurrent
  writer's longest wait, 64 and 256 MiB of blobs); the restore-equals-live
  test with writes during the copy; the existing backup and drill tests.
- **PR 2:** the hostile table, idempotence and round-trip on every row, a
  fuzz run's duration and corpus size in the PR.
- **PR 3:** per-tool tests over MCP: grants (read clients can't save),
  idempotent retry and `request.conflict`, `item.stale` with the current
  block, the receipt's removal list and link, archive, positions, 256 KiB
  and block-count limits, `get` on a puck with its linked records, puck
  text in search below an equally matching record, backfill equals
  incremental, the Creed lists every served tool.
- **PR 4:** acceptance 3 and 4 as above; the exact policy header on every
  page response; 401 on events, edits, renders and blobs without a
  session; a login page, with no puck content, on a page path without one;
  CSRF, Origin, method and content-type refusals; `Last-Event-ID` resumes
  with nothing missed or repeated; a withdrawn record shows only that it
  was withdrawn; a to-do tick writes a to-do version with `via = 'page'`;
  each blob type served inline or as a download.
- **PR 5:** acceptance 1 at the protocol level; each merge rule; the
  element hostile table; a conflict in the receipt; board images stored,
  deduplicated and kept live for the blob sweep.
- **PR 6:** the sums and external-load check in `bin/ci` (and a mutation
  of one asset byte failing it); the reviewer's rebuild matching; the
  browser test: no policy violation, a freehand stroke stored, an agent's
  save shown on the page and the page's stroke seen by the agent.
- **PR 7:** acceptance 2; a golden SVG per element type; the PNG's pixels
  under the stroke; escaped text; placeholders for unknown files.
- **PR 8:** the `findability` job end to end on a synthetic signet, its
  limits, its trigger, and the closing table.
- **What the independent verifier exercises:** the built binary serving a
  synthetic signet with an OAuth owner: the hostile puck in a real browser,
  an agent and the browser on one board, a render of the browser's stroke,
  and the snapshot measurement rerun.

## Rollback

Every PR is a revert of its merge commit; nothing is released until
3.0.0, so no install carries this build. The puck and board tables exist
since #283, so a signet written by this build and opened by an earlier
`main` keeps its puck rows unread. A PR that adds an index raises the
schema version; an earlier binary then refuses the signet, and rollback
uses the pre-upgrade snapshot the upgrade leaves beside it
(`<file>.pre-v<N>-<time>`). PR 1 changes only when the snapshot is read;
its objects and the restore are unchanged, so reverting it needs nothing
else.
