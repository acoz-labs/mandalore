# 7. Pucks and the holotable

> **Removed in 4.0.** Mandalore 4.0.0 removed pucks, their boards and the
> holotable ([#441](https://github.com/acoz-labs/mandalore/issues/441)). This
> page is the 3.x design, kept as history; 4.0 converts each puck into
> attachments on its bounty ([4.0.0](../../releases/4.0.0.md#upgrading)).

A puck is a page belonging to a bounty, stored as an ordered list of blocks:
sanitized HTML, Excalidraw boards and live views of records. (Builds 3 and
4 also had a block of the bounty's to-dos; #366 removed it, since to-dos
aren't part of 3.0, [why](README.md).) The holotable is how it reaches the human: an agent saves a puck
through MCP and gives the human a link; the page, behind the owner's passkey
sign-in, updates live over server-sent events and sends the human's edits
back. Agent-written HTML runs no script; all behaviour comes from
Mandalore's own page code.

## 3.5: one canvas per bounty (#419)

The sections after this one describe pucks as 3.0 to 3.4 built them;
where they differ from this section, this section describes 3.5. What
changed:

- **A puck is a bounty's canvas:** one unarchived puck per bounty, holding
  exactly one live Excalidraw board. `puck_save` creates it on first use
  and returns it after (`existing: true`). HTML and record blocks are
  gone; schema step 11 retired them in existing signets (archiving extra
  pucks, removing every block but the first board, and moving the
  retired blocks' citations to the canvas's board), and the HTML
  sanitizer went with them. Board element links keep its link rule.
- **Frames and links.** Agents group work in named frames; `get` and
  `puck_render` take `frame`, and boards page by element `cursor`. An
  element whose `link` is a record ID opens that record in a preview
  panel on the page (`GET /p/<puck>/records/<record-id>`, owner session
  only, the puck's own signet only, JSON shown as text). Other links open
  in a new tab without an opener.
- **Takeaways name their element:** `memory_save`'s `puck.element`
  (`puck_ref_elements`, schema step 12).
- **Search** indexes a board's text, one piece per frame and one for text
  outside frames, rebuilt by an upkeep task once the board's first
  unindexed edit is 30 s old. On 3.5 the task ran every one to two
  minutes, so an edit took up to about two and a half minutes; from 3.6
  it runs every minute (below), and an edit is searchable within about
  90 s.
- **Agents' element order and labels:** an element without an index keeps
  its stored one or gets one above the board's highest; an invalid or
  taken index is replaced; the server keeps a label's `containerId` and
  its container's `boundElements` paired and lists the elements it
  repaired in the receipt.
- **The page** is the canvas filling the window under a title bar, with
  Excalidraw's toolbar, zoom, library and export as image. Off: opening
  or saving a scene file, export to Excalidraw's backend, AI tools and
  embeds; the library's "Browse libraries" and "Publish library" are
  patched out of the build, and installing a library from a link is
  refused. The library is kept in the browser's local storage, never
  sent to the server. Excalidraw's help and social links stay; they open
  its sites in a new tab without a referrer. The page policy is
  unchanged.

## 3.6: structured boards (#425)

Where this section and the ones after it differ, this one describes 3.6.

- **Pairs.** A board's structure is pairs, each stored in both halves:
  a label's `containerId` and its container's `boundElements` entry, and
  an arrow's `startBinding` or `endBinding` and the bound element's
  entry. The server keeps both kinds whole on every agent and page write
  (`boardPairs`, `internal/memory/board_pairs.go`), judging only the
  elements a write touches and the ones they name, and lists what it
  changed in the receipt's `repaired`. It never changes geometry: arrow
  points are the agent's to send touching the shapes, and Excalidraw
  re-routes a bound arrow when the owner moves a shape. Arrow pairs
  stored inconsistent before 3.6 are repaired on the next write that
  touches them, never on page open; a page repairs label pairs when it
  opens, as on 3.5.
- **The page applies only the label rule.** It holds the scene as
  Excalidraw keeps it, which already sets both halves of a binding it
  draws, and never writes an arrow repair; two open pages therefore
  can't trade repairs, and an idle page sends nothing.
- **Connections** are derived on read, never stored: `get` lists each
  arrow with a live binding, its ends and their labels, and its caption.
- **Hints** name free text an agent saved wholly inside a shape, read
  from the board as the write leaves it; the text is stored as sent.
- **Font.** A live text without `fontFamily` is stored with 5
  (Excalifont), so it draws the same on the page and in `puck_render`.
- **Upkeep timing.** The scheduler counts a task due when its next run
  is within half a tick, and sets the next run from the check that
  found it due, so a one-minute task runs on every tick
  (`internal/upkeep`). Scheduling from each run's measured start had
  slipped a tick about half the time.
- **The page** opens fitted to its content below the toolbar on the
  first load, has no Web Embed or Mermaid entry, and takes library links
  out of the address with a note.

## Decision

### What a puck is

- A puck has a title, a bounty and blocks ([data model](01-data-model.md)).
  Each block has a type and its own version chain:
  - `html`: agent-written HTML, sanitized on save (below), at most 256 KiB.
  - `board`: an Excalidraw scene.
  - `record`: a live view of one record's current head.
- Pucks are archived, never deleted. Their `html` text is indexed for search
  and ranks below records ([retrieval](02-retrieval.md)).
- A session's takeaways are saved as records that link back to the puck
  (`memory_save` with `puck`, stored in `puck_refs`; `get` on a puck lists
  them), so conclusions live in memory and the page stays the working
  surface.

### Boards (settled by the prototype)

- **One stored scene per board**, keyed by element ID, with deleted elements
  kept as tombstones (`board_elements`), and every applied version logged
  (`board_changes`).
- **Merge by element version**, Excalidraw's rule: a higher `version` wins; on
  a tie, the lower `versionNonce` wins.
- **One change sequence per puck.** Every change to a block or a board
  element takes the puck's next sequence number (`puck_sequences`).
- **Agents send the scene they want.** `puck_save` takes a board's elements
  and the puck sequence number the agent last read (`base_seq`). The server
  compares each element with the stored one and, for each change, sets
  `version` to the stored version plus one and a new random nonce, so agents
  never manage versions. An element the agent read and left out becomes a
  tombstone. An element added or changed by someone else after `base_seq`
  that the agent didn't mention is kept. An element both changed since
  `base_seq` keeps the other change, and the receipt lists it as a conflict
  so the agent can read and retry. A board too large for one call is
  changed with `partial: true`, listing only the elements to change
  (#312 PR 5).
- **Push and edit.** `GET /p/<puck>/events` is a server-sent events stream of
  block and element changes, each tagged with the puck's sequence number;
  a reconnect sends `Last-Event-ID` and gets what it missed. `POST
  /p/<puck>/edits` takes the page's element changes, batched about every
  150 ms, with the session's CSRF token, and merges them by the same rule.
- **Restore on the page.** The page puts the server's elements in
  fractional-index order, then runs Excalidraw's `restoreElements` on the
  live ones before `updateScene`, which fills defaults, without binding
  repair: the server keeps labels and their containers paired (#419).
  Tombstones are applied to the page's own copy without being restored.
  The page also keeps the two fixes the prototype needed: a scene pushed while Excalidraw mounts is queued and
  applied after mount, and local edits are flushed before applying a push.
- **Render.** `puck_render` (for agents, over MCP with their token) and
  `GET /p/<puck>/render.(svg|png)` (for the page, with the owner session)
  draw a board, including freehand strokes. The renderer is Go code
  in the server that draws element geometry (shapes, arrows, text, freedraw
  paths, images) as SVG with Mandalore's own fonts, and rasterizes the same
  geometry for PNG, with no SVG parser (#312 PR 7). It does not imitate the hand-drawn look; agents need positions,
  shapes and marks, not style. It escapes all element text and never copies
  markup from a scene into the SVG.
- **Excalidraw's bundle and fonts** are vendored at a pinned version,
  bundled with the page's board module from an integrity-pinned lockfile
  (Excalidraw 0.18.1 ships only ES modules), embedded in the binary and
  served by Mandalore at `/h/<digest>/…`, with their licences in `NOTICE`.
  No CDN (#312 PR 6).
- **Images on boards** are stored as blobs (`board_files`), at most 5 MiB
  each.

### What HTML a puck may contain

- `html` blocks are sanitized on save with an allowlist sanitizer: headings,
  paragraphs, lists, tables, `pre` and `code`, `blockquote`, `details` and
  `summary`, `figure`, `hr`, emphasis, and links (`http`, `https` and the
  server's own pages, opened with `rel="noopener noreferrer"`). Images only
  from this server's blob URLs. `class` only from Mandalore's stylesheet's
  names. No `style`, `script`, event handlers, `iframe`, `object`, `form`,
  `input`, `svg` or `math`. Inline citations are `<cite
  data-chaincode="chc-…">`. The save receipt lists what the sanitizer
  removed, so the agent knows.
- **Sandboxing.** Puck pages are served with a strict Content Security
  Policy: `default-src 'none'`; scripts only Mandalore's own, by nonce;
  styles and fonts only from the server; images from the server and as
  `data:` and `blob:` URLs, which the board draws with; `connect-src
  'self'`; `frame-src`, `object-src` and `form-action` `'none'`;
  `frame-ancestors 'none'`; `base-uri 'none'`. No `worker-src`: the page
  starts no worker (#312 PR 4 and PR 6). Under `loopback-trust`, where MCP on
  the same origin needs no token, `connect-src` names only the page's own
  paths and an opener policy cuts off windows it opens (#428). Sanitized HTML is inserted into
  the page as data, never evaluated.
- **Serving stored files.** Blobs (board images, attachments) are served at
  `/b/<sha256>` with the owner session, `X-Content-Type-Options: nosniff`,
  `Cross-Origin-Resource-Policy: same-origin` and a file's own policy,
  `default-src 'none'; sandbox`, as are renders. Only PNG, JPEG, WebP and
  GIF are served inline; every
  other type, SVG included, is served as a download
  (`Content-Disposition: attachment`), so no stored file runs as a page on
  the server's origin.

### Binding to live records

A `record` block shows the record's current head (summary, body, kind,
provenance) and updates when the record is revised, withdrawn, moved or put
in conflict; a withdrawn record shows only that it was withdrawn. Citations render as links to the
chain code's snapshot and locator.

### Link auth for the human

Puck links are `public_url/p/<puck-id>` and need the owner's session, the
same passkey sign-in as OAuth consent, under `loopback-trust` too from 3.7
(#428). From 3.8 they can open at one private HTTPS address, `pages_url`,
through a port that serves only the owner's paths (#433). Without one, the page sends the
browser to sign in and back. A link grants nothing by itself: anyone who
learns it still needs the passkey. Edits from the page are written as the
owner, with `via = 'page'`.

### Several sessions on one puck

- `html` and `record` blocks use optimistic concurrency: a save
  names the block version it read; a stale one gets `item.stale` with the
  current block, and the agent merges and retries. The human's text edits go
  the same way, and the page shows both versions when they collide.
- Boards merge per element as above, so agents and the human can draw at
  once.
- Every open page and every agent sees the same sequence of changes, because
  every change goes through the server's single writer.

### Resource figures (#346, #352)

- **Owner edits waiting and answering** hold at most about 148 MiB
  server-wide, whatever the number of connections or sessions: 4 large
  slots, each a body of at most 12 MiB, its decoded copy and a reply
  capped at 12 MiB (about 4 × 36 MiB), and 16 small places for edits of
  at most 64 KiB (about 4 MiB), from before a body is read until its
  reply is written (#346).
- **An edit under validation** holds up to about 80 MiB more per signet,
  one edit per signet at a time (owner-only, serialised by the signet's
  lock): the checker's JSON encoding escapes `<`, `>` and `&` as six
  bytes, so 12 MiB of such text checks to about 70 MiB before the
  board's bounds refuse it, plus its decoded images (about 9 MiB). The
  requester accepted it with no fix before 3.0.0 (#352, closed as
  decided). Both figures are in the 3.0.0 release notes.

## Reasons

- Blocks keep pucks agent-first: structured data agents can query and
  change piece by piece, rendered into the page the human sees.
- Agent-written HTML can carry text from untrusted pages. Running none of it
  as script, inside the owner's signed-in origin, removes the largest risk;
  every needed behaviour (boards, live records) is Mandalore's code.
- The board rules are what a working prototype needed: version merge,
  server-assigned versions, server-sent events, an edit endpoint, a render
  for agents, local assets.
- A Go renderer avoids running a browser on the server just so agents can
  look at a board.

## Alternatives rejected

- **Arbitrary HTML and script in a sandboxed iframe.** Opaque-origin iframes
  can still phish and beacon out unless every network path is closed, and
  can't easily post the human's edits back. Could return later on a
  separate origin.
- **A headless browser to render boards.** Exact pixels, but a large,
  supervised dependency with its own attack surface, for a job geometry
  does well enough.
- **Requiring an open page to render** (the page uploads its own render).
  Agents must see a board when nobody has it open.
- **Mermaid instead of Excalidraw.** Tested: line breaks and layout break
  down, no freehand, no shared editing.
- **Bearer links** that open a puck without sign-in. Convenient for sharing,
  but anyone who sees the link gets in.
- **One HTML document per puck** edited as a whole. Two sessions would
  overwrite each other's sections.

## Open questions

- **Excalidraw's styles under the policy.** Settled in #312 PR 6: none
  needed. Excalidraw and React set styles through the DOM, which the
  policy allows, and the browser test opened Excalidraw's popovers, menu,
  dialog and sidebar with no violation.
- **Telling an agent about human edits.** Should `memory_context` add a line
  when the human edited a puck of the session's bounty since the agent last
  read it, or is `get` with `since` enough?
- **Mobile.** The prototype's live editor clipped text at high pixel density
  on a phone-sized screen; check on real phones.
- **Sharing a puck read-only** with someone who isn't the owner: not in
  3.0.

### Build decisions (#312 PR 2)

- **The sanitizer's allowlist** (`internal/holotable/sanitize`), positive:
  anything not listed is removed, and a removed element's text is kept
  unless it is removed with its content.
  - **Elements and their attributes**, beside `class` on every one but
    `a` and `img`:
    `h1`–`h6`, `p`, `blockquote`, `pre`, `code`, `hr`, `br`, `ul`, `ol`
    (`start`, 1–6 digits), `li`, `dl`, `dt`, `dd`, `table`, `caption`,
    `thead`, `tbody`, `tfoot`, `tr`, `th` and `td` (`colspan` and
    `rowspan`, 1–100; `scope` on `th`), `details` (`open`), `summary`,
    `figure`, `figcaption`, `em`, `strong`, `b`, `i`, `u`, `s`, `del`,
    `ins`, `mark`, `small`, `sub`, `sup`, `kbd`, `samp`, `var`, `q`,
    `span`, `abbr` (`title`), `cite` (`data-chaincode`, a `chc-` ID), `a`
    (`href`, `title`; the server sets `rel="noopener noreferrer"`) and
    `img` (`src`, `alt`, `width` and `height`, 1–4096).
  - **Class names**: `note`, `warning`, `muted`, `lead`, `center`,
    `nowrap`, `columns-2`, `columns-3`.
  - **Removed with content**: `script`, `style`, `template`, `svg`, `math`
    and anything in their namespaces, `iframe`, `frame`, `frameset`,
    `object`, `embed`, `applet`, `portal`, `noscript`, `noembed`,
    `noframes`, `xmp`, `plaintext`, `title`, `textarea`, `select`,
    `option`, `head`. Comments are removed.
  - **Links** keep an absolute `http` or `https` URL with an ASCII host
    other than the server's own, no user information and a port up to
    65535, after a shape check that refuses anything Go's and a browser's
    URL parsers could read differently (including IPv4 addresses written
    as one number, in hex or octal, or with fewer than four parts),
    rebuilt from its parsed parts; or exactly `/p/<puck id>` or `/creed`.
    The sanitizer is built with the server's public URL, so a link to the
    server's own paths can't pass in absolute form.
    **Images** keep only `/b/<64 lowercase hex>`; an `img` without one is
    removed. Bidi controls and zero-width characters are removed from
    link text, and so are the left-to-right, right-to-left and Arabic
    letter marks.
  - Attributes with a namespace or a colon in the name are removed, and
    so are `id` and `name` (no rule keeps them). Table parts outside a
    table's structure are removed, their text kept.
  - **Limits**: 256 KiB before and after; nesting deeper than 256
    elements is refused (the plan said 512, but browsers flatten trees
    deeper than 512 and count the page's own wrappers); invalid UTF-8 is
    refused. Formatting elements (`a`, `b`, `em`, `strong` and the rest of
    the parser's list) are renamed to custom elements before parsing, so
    the parser keeps no list of active formatting elements and never
    copies one; the walker maps the names back and the output is checked
    with the real parser. Left open across blocks, the parser copies every
    formatting element into each new paragraph, and whether an end tag
    closes one depends on markers and scopes only the parser tracks, so
    counting tags couldn't bound it: a 171 KB input built 1.56 GiB of
    tree (#316 review). Renaming makes the work linear whatever the
    parser does with end tags: every attack form measured at 256 KiB
    finishes in under 40 ms and 32 MiB, where without it the same forms
    took up to 2.4 GiB. The prepass tokenizes the input alone, which
    agrees with the parser everywhere outside foreign content, so `svg`
    and `math` are dropped with everything up to their end tag before
    parsing (a misread there can only drop more). The prepass writes every
    token from its parsed parts, never from the input's bytes: text is
    re-escaped, so it holds no `<` that could start a tag, and a raw-text
    element's contents stay between its own start and end tags; so a
    dropped tag can't let the text around it join into a tag the prepass
    never saw (#316 review round 2), and running the prepass on its own
    output changes nothing. Comments and doctypes are dropped there and
    reported. Renaming means misnested formatting renders as the
    sanitizer's tree, not as a browser would repair the input:
    `<b><p>x</b>y` keeps `y` bold, where a browser would split the `b`.
    The output is consistent and safe; only the input's misnesting is
    read differently. The prepass also bounds the parser's other cost:
    many of its steps scan the stack of open elements, so its work is
    tags × depth (254 nested `span`s and 50,000 `<hr>` took 1.25 s). The
    parser itself refuses more than 512 open elements, so a block may
    hold at most 20,000 tags (`limit.exceeded`), which bounds that work
    at 20,000 × 512 with no imitation of the parser's closing rules: a
    mirror of its stack refused ordinary HTML that leaves `</td>` or
    `</li>` implied (#316 review round 3). The worst accepted block (255
    nested `span`s, then `<hr>` to the cap) takes about 0.5 s and
    15.7–17.8 MiB allocated (measured on the merged code); the attack
    forms otherwise under 60 ms. The cap makes a block's effective size
    smaller than 256 KiB: ordinary HTML reaches 20,000 tags at about
    80–100 KiB, so a longer page is split across blocks. Over MCP a
    block is bounded sooner, near 47 KiB as JSON encodes it (#312 PR 3),
    and `puck_save`'s description tells agents to split long content. A link inside a link is
    removed, as the parser would split them. The parsed tree is also
    capped at 200,000 nodes, and the output is written through a buffer
    that stops at 256 KiB. Every error is one of the package's sentinels.
  - **Reported** besides what the walker removes: `html`, `head`, `body`
    and `frameset` start tags and their attributes, which the fragment
    parser drops by itself, `svg` and `math`, and "content after an
    unclosed svg" (or math) when one never closes.
  - `details`' `open` is kept whatever its value and written empty.
  - **Fixed point**: the output sanitizes to itself and parses to the same
    tree in a `div` and in a `template`. The sanitizer runs extra passes
    until it settles, and refuses input that doesn't settle in four
    passes or parses differently in a `template`.
  - **Removal report**: element and attribute names and counts, at most
    32 kinds; a name the input made up is reported as "other", so the
    report never repeats content.

### Build decisions (#312 PR 3)

- **Storage.** A puck's title and archive state are `puck_versions`, a
  linear chain; each block's content and position are `block_versions`,
  a linear chain per block, and the current version is the one with no
  child. Puck and block versions take new ID prefixes, `pv-` and `bv-`.
  `item_ids` lists pucks (`puck`) and blocks (`block`).
- **Positions** are fractional indexes in base 36 that never end in `0`,
  so a block can always go between two others; equal positions sort by
  block ID. A position is at most 64 characters: placing blocks again and
  again at one spot lengthens it by about one character per five, and
  past the cap the save asks for another spot.
- **A puck belongs to a bounty** (a `project`, `account` or `task` scope)
  and keeps it. At most 200 live blocks, 50 changes per save.
- **Blocks.** `html` blocks hold sanitized HTML that must keep some
  content; `record` blocks name any record of the signet. (`todos` blocks,
  which showed the bounty's open to-dos, were removed by #366; schema step
  7 retires any left in a pre-release signet, and a new one is
  `input.invalid`.) A block keeps
  its type, and a removed block can't be changed (add a new one).
- **Indexes (schema step 3).** A puck save and a puck read join by
  `puck_versions.puck_id`, `puck_blocks.puck_id`, `block_versions.block_id`
  and `puck_refs.puck_id`, and a bounty's pucks (and, until step 7, its
  to-dos) by `scope`, so step 3 indexes them. Without them one edit at
  2,000 pucks cost 7.3× one at 100; with them 1.1×, and `bin/ci`'s write-scaling step guards it at 2×.
- **Puck writes keep their own index rows** in their transaction and go
  through the store's ordinary write lock. Since #301 that lock derives
  `record_state` only for the records a write touched, so a puck write
  derives none and the read cache advances past it; a takeaway saved with
  `memory_save` touches its record and derives it.
- **Search pieces** are an `html` block's text (tags dropped, a line per
  block element), split at about 4 KiB, under the puck's title, while the
  block is live and the puck unarchived. A retitle or (un)archive
  reindexes every `html` block of the puck. Puck text is searched by
  keyword only and isn't embedded: meaning search keeps its top hits
  before filtering by class, so long pucks would crowd records out of the
  per-prompt context. Embedding it waits for a class-aware vector search. The tool surface is in
  [the MCP surface](05-mcp-surface.md#build-decisions-issue-3-312-pr-3).

### Build decisions (#312 PR 4)

- **One link form, looked up across signets.** A page is
  `public_url/p/<puck-id>` on every server; the server finds the puck in
  whichever signet holds it. A puck ID in two signets (an imported copy
  served beside its original) is refused with 409 and a `puck links`
  health line naming both. The session is checked first, so an unsigned
  request gets the same sign-in page for any ID.
- **Paths.** `/p/<puck>`, `/p/<puck>/events`, `/p/<puck>/edits`,
  `/b/<sha256>` and the page's assets at `/h/<digest>/<file>`, each matched
  exactly; anything else under them is 404. Only the page path answers an
  unsigned request with the sign-in page; the others answer 401.
- **The page policy** is the plan's: `default-src 'none'`; script by nonce
  only; styles from the server and by nonce; fonts and images from the
  server; `connect-src 'self'`; `frame-src`, `object-src` and
  `form-action` `'none'` (the sign-in posts JSON, not a form);
  `frame-ancestors` and `base-uri` `'none'`. PR 6 may add what the real
  Excalidraw bundle needs.
- **Events wake every open stream** after any write, and each stream
  reads what changed on its own puck: block and title changes after its
  last sequence number, and the full state of each record block,
  sent when it differs from what that stream last sent and always on a
  connect. The plan had `wrote()` carry the changed puck and record IDs; re-reading needs no such list and can't miss a change a list
  left out, at the cost of a read per open stream per write (at most 64
  streams). A write by another process (an admin command) wakes no
  stream, so each stream also reads its puck again at every 25 s
  heartbeat: such a write shows within one beat.
- **The minimal to-do store** and the page's tick were removed with
  to-dos (#366): a `tick` op is no page edit, refused with 400.
- **Page writes** are the owner on the signet's server device, harness
  `mandalore-page`, `via = 'page'`. An `html` edit from the page goes
  through the same sanitizer and the same readable-size check as
  `puck_save` (413 past it), so a page edit can't make a puck unreadable
  over MCP, and is idempotent by the page's `edit_id`, namespaced by
  session. Page edits take the signet's lock, as agents' tool calls do, so
  they queue behind an agent's save rather than fail as busy. Every op of
  an edit batch is checked before any is written; a stale version found
  while writing stops the batch there, and the ops written before it
  stay (the html edits are one write, each board its own).
- **Link labels** are a span of class `host-label` after each external
  link, which the sanitizer's class list can't produce, so agent HTML
  can't forge one; the page's editor drops them before it reads a block
  back, so a save never stores them.
- **One snapshot per stream update.** A stream takes a puck's changes and
  its live blocks from one read, so a live block's state never goes out
  before the block itself; a resume point past the puck's sequence number
  resumes from now.
- **Citations** render as the validated `chc-` ID without a link until
  build 4 adds chain codes and their pages. Since #330 PR 6, a cite of a
  chain code the block's version cites links to its owner page
  (`/c/<chaincode-id>`, a new public path), showing the text with the
  cited range marked; any other cite shows the bare ID as before, and
  nothing is refused, so blocks saved in build 3 and the owner's edits
  keep working. See note 12's build decisions.
- **Live updates** put an `html` block's sanitized HTML into a
  `<template>` and import its content; every other piece of signet text
  goes in with `textContent`.
- **The real-browser test** (`bin/holotable-browser-test`) loads the
  hostile table in Chrome with both layers, each alone, and neither (the
  calibration). With both off, script ran in 16 of the 49 rows; with the
  policy alone, none ran and each of those 16 reported a violation; with
  the sanitizer alone or both, no canary fired and no violation was
  reported.

### Build decisions (#312 PR 5)

- **Elements by allowlist** (`internal/holotable/board`). The types and keys
  are Excalidraw 0.18.1's own (`rectangle`, `diamond`, `ellipse`, `line`,
  `arrow`, `freedraw`, `text`, `image`, `frame`); any other type
  (`embeddable`, `iframe`, `magicframe`, a later one) is refused, and
  unknown keys and `customData` are dropped. Each key's value is checked
  by kind and written back as normalized JSON. A colour outside a fixed
  form becomes the default; a `link` the html link rule refuses becomes
  null.
- **Bounds.** Numbers are finite; coordinates within ±1,000,000 and sizes
  within ±100,000; text up to 64 KiB; lists of ids, bindings and segments
  up to 256. An element's JSON is at most **48 KiB**, not the plan's
  256 KiB, so `get` can return every element over MCP (a tool result is
  64 KiB): an agent can always read an element it might otherwise leave
  out of its scene and delete. So a stroke holds at most **2,000 points**,
  not 10,000. A board holds at most 10,000 live elements and 8 MiB of
  their JSON, and 100,000 tombstones. A tombstone keeps only what
  identifies it (id, type, version, nonce, `isDeleted`, `updated`), so
  erasing doesn't fill a board for good. Versions and nonces are at most
  2^31 − 1, exact in JavaScript. IDs can't be JavaScript object property
  names (`__proto__`, `constructor` and the like).
- **Images** are PNG, JPEG, WebP or GIF by their own bytes, at most 5 MiB,
  with dimensions read from the header before anything decodes them (at
  most 8,192 a side and 16 Mi pixels). A fileId names one image for good.
- **Agents send the scene they want** (the note's rule): with `base_seq`
  from `get` on the block, the server versions each change, tombstones
  what the agent read and left out, keeps what others changed since, and
  lists both-changed elements as conflicts, and the receipt names what it
  deleted (the first 100 and a count). A whole-scene write that would
  delete elements it could have read, by leaving them out or sending
  them with `isDeleted: true`, but keeps none of them is refused: it
  most likely never read the board (#357). **A partial write** lists only
  the elements to change and deletes nothing left out (delete one by
  sending it with `isDeleted: true`), because an MCP request is capped at
  64 KiB: a board of a few hundred elements can't be sent whole.
- **The page sends its own versions**; a higher version wins, on a tie
  the lower nonce. Page edits take the signet's lock like any write. An
  element the checker changed (a key dropped, a colour or link
  rewritten) is stored a version on with a new nonce, so the page adopts
  the stored form when it streams back instead of keeping its own for
  good. A batch that changes nothing writes nothing and takes no
  sequence number.
- **`get` on a block** (`blk-…`) returns a board's live elements, as many
  as fit one result, with the puck's `seq` to send as `base_seq`, and its
  images as `/b/` paths. A reader that sees the `seq` change between pages
  reads again.
- **Events.** A connect sends each board's whole scene (`scene`); later
  updates send the elements set after the stream's sequence number,
  tombstones included (`elements`), from the same snapshot as the blocks.
- **Acceptance 1** is shown at the protocol level by
  `TestAgentAndPageConvergeOnOneBoard`: an agent over MCP and the page's
  own requests edit one board in random interleavings and end with the
  same scene, nothing either added lost.

### Build decisions (#312 PR 6)

- **The bundle.** Excalidraw 0.18.1, React and React DOM 18.3.1 and the
  page's board module, bundled into one script with no code splitting
  (`bin/vendor-holotable`; `docs/development.md`), beside Excalidraw's
  stylesheet and all its fonts. The page script loads the bundle by its
  own nonce when the first board event arrives, so pages without a board
  never fetch it. The binary grows by about 16 MiB (36.2 to 52.1 MiB for
  `cmd/mandalore`); 12 MiB of that is Xiaolai, the handwriting font
  Excalidraw loads only for Chinese, Japanese and Korean text. It stays,
  since Excalidraw loads it; dropping it would draw such text in a
  system font.
- **Changes to Excalidraw's code**, made by the build and each checked
  to apply exactly once. Excalidraw lists a public font CDN after
  `EXCALIDRAW_ASSET_PATH` as a fallback; the build drops it, so fonts load
  only from `/h/`. The font-subsetting worker (used on export) never
  starts. The image resizer (pica, which Excalidraw runs on every
  inserted image) is asked for plain script only, in Excalidraw's call
  and in the defaults of both copies of pica the bundle holds, so it
  never compiles WebAssembly or starts a worker, for any input. The
  policy therefore needs neither `worker-src` nor `'wasm-unsafe-eval'`;
  the browser test fails if the page so much as constructs a worker
  (#312 PR 6 review: it drops a 3,600 × 2,400 image, which the resizer
  scales down). Mermaid import and languages other than English are left
  out.
- **The board's settings.** Embeds are off (`validateEmbeddable`), AI
  tools are off, and loading, saving and exporting files are hidden: the
  server holds the scene. Only the element types the server keeps are
  sent, and only elements within its bounds. Anything else stays on the
  page with a note.
- **The page's board code** follows the note. A push goes through
  `restoreElements`, then `reconcileElements`, which applies Excalidraw's
  rule and keeps an element the owner is editing. A push that arrives
  before Excalidraw has loaded waits in a queue. Local edits go out about
  every 150 ms, and any waiting edits are sent before a push is applied.
  A send waits while the owner is mid-gesture (drawing, dragging,
  typing), so half-made elements aren't saved. A connect's scene drops an
  element the page had synced that the server no longer holds. Images
  come from `/b/` and are handed to Excalidraw as data URLs. An inserted
  image is sent only once it has its fileId: Excalidraw sets the fileId
  after resizing the file, without a new version, so an image sent
  before then would never be sent again with its file (#312 PR 6
  review: images of about 1,400 pixels or more, whose resize outlasts a
  batch, never saved).
- **Refusals and losses.** An element or image the server refuses is
  named in the refusal (`elements[j] (<id>)`, or `files`). The page holds
  it aside, with a note, until it changes, so it never stops the rest
  saving. Any other refusal pauses sending for 10 s, and a signed-out
  session stops it. An element the page sent that lost to the stored one
  comes back in the edit's response (200 with `stale`, the stored forms,
  instead of 204), because nothing changed to stream it; the page adopts
  it. Links on elements open in a new tab without the page as opener:
  Excalidraw would open a link it takes for local (any containing the
  page's origin) in the page's own tab. Styles that Excalidraw's popovers
  add carry the page's nonce.
- **Conflicts (PR 5 review).** An element an agent sends back unchanged
  since `base_seq` is no conflict. The check reads the element's last
  change at or before `base_seq` from `board_changes`, finding it from
  the log's key columns, then reading only the matching rows. It still
  scans the block's log up to `base_seq`, once per agent save that meets
  a change made since: about 12 ms on a board with 100,000 logged
  changes. An index on `(block_id, element_id, seq)` would bound it; it
  needs a schema step and waits for board-history compaction (note 01's
  open question).
- **The policy** gains `data:` and `blob:` in `img-src`. Excalidraw's
  stylesheet uses `data:` images, Excalidraw draws every board image from
  a data URL, and it previews an inserted image through a `blob:` URL.
  Neither loads anything from the network, and the sanitizer still keeps
  only `/b/` images in HTML blocks. Nothing else was needed: no
  `worker-src` (no worker ever starts, above), no style exceptions.
- **Acceptance 1 in a real browser.** The browser test's board run draws
  each element type with Excalidraw's own tools while an agent saves over
  MCP, and the page and the server end with the same scene. It also
  records what the page sent for each element, which the board package
  checks the allowlist keeps unchanged, and the freehand stroke PR 7's
  renderer draws (acceptance 2).

### Build decisions (#312 PR 7)

- **The renderer** (`internal/holotable/render`) builds one geometry per
  element type, which both outputs draw:
  - rectangles (rounded when Excalidraw rounds them), diamonds and
    ellipses, stroked and filled;
  - lines, arrows (with simple arrowheads) and freehand strokes as
    polylines;
  - text in the Go font, line by line, aligned as the element says;
  - images in their box, with a frame's name above it.
  Each element is rotated about its centre (a line's, arrow's or
  stroke's is the centre of its points, as in Excalidraw), and elements
  draw in Excalidraw's order: the fractional index, with elements that
  have none kept in stored order. Fill styles all draw solid,
  dashed and dotted strokes draw dashed, and the hand-drawn wobble isn't
  imitated. In the PNG, rotated text is drawn level at its rotated
  position; the SVG rotates it.
- **SVG** writes only numbers it formats, colours parsed to RGBA again
  (anything but a `#` hex colour or a known name becomes the default),
  fixed attribute values, and text escaped as XML. Images are decoded and
  written back as PNG data, at most 1,024 pixels a side, once per file
  and placed by reference. **PNG** is rasterized from the same geometry
  with `rasterx` (strokes and fills) and `x/image` (text and images), with
  no SVG parser. Each shape rasterizes within its own box, and points
  closer than half a pixel to the last are skipped. The tests check that
  the PNG has the SVG's size and keeps its ink inside the SVG's box; they
  don't rasterize the SVG itself.
- **Bounds:**
  - **Size and area:** the PNG is at most 4,096 pixels on its longer side,
    and the drawn area is the scene's bounds plus a margin, clipped to
    ±1,000,000.
  - **Text:** at most 200,000 characters per render.
  - **Images:**
    - only PNG, JPEG, WebP or GIF by their bytes, with the header checked
      (8,192 a side, 16 Mpx) before decoding;
    - GIFs draw their first frame;
    - a JPEG with more than 64 scans isn't decoded (each progressive scan
      is a decoding pass);
    - at most 64 Mpx are decoded per render;
    - anything else, or a missing file, draws a placeholder.
  - **Work:** the store's caps don't bound drawing on their own: a board
    of 10,000 full-canvas shapes, or of 2,000-point zigzags across the
    coordinate range, or one small image drawn huge many times, fits
    them (the PR 7 attacker review). So each render has a budget,
    `render.MaxWork`, of 128 Mi output pixels. It counts:
    - each shape's box, twice when the shape is both filled and stroked,
      plus four times its stroke's length;
    - eight times each image's drawn box;
    - each text run's glyph area.
    Off-canvas text costs nothing. A shape that would cut into more than
    10,000 dashes is stroked solid. Each image is decoded once per render.
    An SVG stops at 32 MiB. A render that reaches its bound stops there,
    writes a note on the image, and says `partial` (in `puck_render`'s
    receipt and as `X-Render-Partial` on the render paths). On a plain
    build, a board at the store's bounds renders in about 0.4 s, and each
    of the review's boards in under 1.5 s.
  - **Time:** one render at a time across the server, each within 30 s,
    its wait for the slot included. The renderer checks for cancellation
    between elements, so a dropped call frees the slot
    (`TestCancelledRenderFreesTheSlot`, #312 PR 8).
  - **Memory:** one render's peak heap is about 430 MiB (PR 7 review):
    the canvas (64 MiB at 4,096 a side) and the decoded images it keeps
    for the render (up to 64 Mpx). The work budget doesn't lower it; the
    single render slot bounds it to one such render. `docs/server.md`
    says so for sizing the host.
- **`rasterx` is pinned at its 2022 version** (`v0.0.0-20220730225603`),
  the one other projects have used for years. A commit from four days
  before this build adds Möbius transforms and CI, which the renderer
  doesn't need, and hasn't had that use.
- **Acceptance 2.** The 42-point freehand stroke the real Excalidraw drew
  in PR 6's browser test renders with ink within a pixel of every point,
  and nowhere outside its box (`TestFreehandStrokeRendersWhereItWasDrawn`).
- **The owner's render paths**, `/p/<puck>/render.png` and `.svg`, sit
  under `/p/`, which the web firewall already allows: no new path
  prefix.

### Build decisions (#312 PR 8)

- **Finding a puck later.** The droid's `findability` job writes a
  one-line context label for each piece of an `html` block. Search weighs
  the label, so a puck can be found by what it is about as well as by
  its words. A label counts only while the block's text is the one it
  was written for (11-droid.md, build decisions #312 PR 8).
- **An owner's change never loses to the server's copy** (#312 PR 8
  review). The server rewrites some ordinary owner input (an upper-case
  link host or hex colour, a link with a space or to the server itself, a
  colour name off the list) and stores it a version on with a new nonce
  (PR 5). An owner's delete or move made before that copy arrived tied
  it, and Excalidraw's rule kept the server's copy half the time. Now,
  when a newer server copy beats an element the owner has changed but
  not yet saved (in a push, or in an edit's response), the page reapplies
  the owner's change on top of it, one version higher with a new nonce,
  and saves that. The change is the keys the owner changed since the
  server copy the element derives from, so another party's change to
  other keys stays. One rule on the page, with no copy of the server's
  rewriting.
  - **Proof:** `TestOwnerChangeBeatsTheServersRewrite` draws with each
    rewrite and deletes or moves at once, with a nonce that loses the tie.
    It fails on every case without the rule.
  - **In the browser:** the browser test's board run does the same with
    the real board module and fails without the rule.
  - **Convergence:** `TestAgentAndPageConvergeOnOneBoard`'s page follows
    the same rule and deletes elements whether or not their server copy
    has reached it.
