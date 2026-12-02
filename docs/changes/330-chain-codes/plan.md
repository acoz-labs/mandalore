# Plan: 3.0 build 4 — bounty attachments, to-dos and chain codes

## Issue

Refs #330 (https://github.com/acoz-labs/mandalore/issues/330). Outcome: an
agent keeps a bounty's to-dos and working files through `todo_save` and
`attachment_save`, captures a web page or a supplied file as a chain code
through `chaincode_capture` (fetched only from public addresses, text
extracted from HTML, PDF and text types), and cites a verified passage of it
from a record or a puck block; a bookmark export imports without fetching;
the droid labels attachment and chain-code pieces and proposes removing
chain codes nothing cites. Nothing is tagged, released or deployed.

The contract is the issue plus the design notes on `main`
(`docs/design/3.0/`: `12-chain-codes.md`, with `01-data-model.md`,
`05-mcp-surface.md`, `11-droid.md`, `02-retrieval.md`, `07-pucks-and-holotable.md`
and row 4 of `13-build-plan.md`). Where they differ the note wins. Every
deviation is written into the PR that makes it and folded back into the
note's build decisions in that PR, as builds 1–3 did.

The issue is L, so it ships as **eight PRs**, each `Refs #330`, each
reviewable alone and approved on its exact head, with `main` building and
`bin/ci` passing after every merge. #283 created the attachment, to-do,
chain-code and citation tables, so the build needs one schema step, in
PR 2: indexes and one new history table for attachment text (below). That
step is the next one after `main` when PR 2 merges: 5 if #320's step 4
(PR #331) has merged by then, as expected, else 4. The lead hears before it goes up, so the requester can
object. PR 1 carries this plan and then the text extractor; later PRs update
this file when course changes. PR 4 (the fetcher) depends on nothing
before it and runs beside PRs 2 and 3.

| PR | Scope | Files | Proof |
| --- | --- | --- | --- |
| 1 | This plan; the text extractor as a library nothing calls yet: HTML main content, PDF per page, text types; the candidate test on a synthetic page set; extraction in a bounded child process | new `internal/extract/` (formats, child protocol, candidate test, `testdata/pages/`), `cmd/mandalore` (hidden `extract` child entry), `go.mod`, `NOTICE`, `bin/ci` (plain-step pattern), `12-chain-codes.md` (the choice and the test) | The candidate table (each library's score on every synthetic page, its licence and dependency weight) committed as a test that fails if the chosen extractor's score drops; the bomb table (deep nesting, huge and looping streams, object loops, a declared length far over the input, decompression bombs, quadratic HTML), run on macOS and Linux, each ending within the child's bounds as a failed extraction; forged structure (form feeds, `#` lines in content) escaped; output cut at 2 MiB on a piece boundary and marked; the child makes no network request |
| 2 | Schema step; the full to-do store and `todo_save`; attachments, their stored text and `attachment_save`; `get` on both; to-dos and attachments in `bounty_prime` and `search`; embedding by allow-list; the Creed | `internal/signetdb` (step), `internal/memory` (to-do and attachment stores, the page's tick, `CheckDB` rules), `internal/searchindex` (classes `todo`, `attachment`; embedded classes), `internal/server/embedding.go`, `tools3.go`, `tools.go`, `internal/creed`, `internal/backup/drill.go`, `05-mcp-surface.md`, `01-data-model.md`, `02-retrieval.md` | Each tool's contract: create, change, order, archive, `item.stale`, idempotent retry, grants, limits; a page tick updates the to-do's search entry; search finds attachment pieces and to-dos only when asked; `memory_context` never injects them; nothing but records, journal entries and adopted items is queued for embedding, before or after a restart; backfill equals the incremental index; work-count and cost guards for both tools, seeded with every row kind |
| 3 | Large request bodies for authenticated clients: up to 11 MiB for a `tools/call` of `attachment_save` or `chaincode_capture`, 64 KiB for everything else, one large request at a time | `internal/server` (`serve`, `authorship.go`, `tools.go`, the two tools' input limits), `docs/server.md`, `05-…`, `12-…` | Acceptance 7–9 below: a 5 MiB PDF saves and extracts through `attachment_save`; an unauthenticated request over 64 KiB is never buffered and its connection closes (a chunked body that never ends); a large request held inside the tool makes the next one get 503; a large body to any other method, a batch, a read client or the droid is 413; h2c is refused; peak resident size and heap with a full-size request running and the next waiting, measured and stated in the PR; the attacker pass over auth ordering, slow bodies, many concurrent large requests and base64 expansion |
| 4 | The safe fetcher as a library nothing calls yet | new `internal/fetch/` | Acceptance 1: the address table below, row by row, through a test resolver and local test servers, with no row reaching a non-public listener; redirects, cookies, credentials, proxy, deadline, size cap, encoding and type refusals each as a case |
| 5 | Chain codes: `chaincode_capture` (fetched URL, supplied file, image with description), de-duplication, the rate limit and storage cap, `get` on a chain code, the `chaincode` search class; the snapshot browser test | `internal/memory` (chain-code store), `internal/server` (tool, limiter, config), `internal/searchindex`, `internal/creed`, `bin/holotable-browser-test` (snapshot rows), `docs/server.md`, `12-…`, `05-…` | Acceptance 1 again through the tool; acceptance 4 in a real browser; de-duplication (same bytes, same URL with new bytes, bytes after a removal, supplied bytes equal to fetched ones); a 5 MiB PDF supplied through the tool saves and extracts (acceptance 7); rate limit and storage cap answer `limit.exceeded`; chain codes appear only in `search` with `in: ["chaincode"]` and never in `memory_context`; work-count and cost guards for capture |
| 6 | Citations: `cites` on `memory_save` and on `puck_save` block changes, quote verification, carry-forward to new versions, citations in `get`; the owner's chain-code page `/c/<id>` that inline cites link to | `internal/memory` (citations, `CheckDB` rules), `internal/server` (tools, `/c/` page, `pagePath`), `internal/holotable` (cite links), `bin/holotable-browser-test` (chain-code page rows), `docs/server.md`, `docs/releases/3.0.0.md` (owner step for `/c/`), `07-…`, `12-…`, `05-…` | Acceptance 2: a matching quote saves with its exact range; a quote not in the text, a removed chain code and an out-of-range locator are each `input.invalid` with nothing saved; history keeps each version's citations; carry-forward in each case below; the chain-code page renders hostile extracted text inert in a real browser; cost guards for `memory_save` and `puck_save` with `cites` |
| 7 | `mandalore chaincode import-bookmarks` | `cmd/mandalore` (command), new `internal/bookmarks/` (parser), `internal/memory` (bulk import write), the CLI's help, `12-…` | Acceptance 3: a test that fails on any outbound request (dialer and resolver both trap) imports a synthetic export; non-http schemes and URLs with user info skipped and counted; duplicate URLs imported once; re-import reuses existing bookmarks; one citing record; the 20,000-bookmark cap; the parser's bounds on hostile input; the bookmarks package imports no network package |
| 8 | The `findability` job for attachment and chain-code pieces; chain-code removal proposals in `organisation-audit`; `/b/` refusing removed snapshots; closing | `internal/droid`, `internal/server/droid.go`, `pages.go`, `internal/searchindex` (labels), `internal/memory` (removal), `11-droid.md`, `12-…`, this plan's closing section | Acceptance 5: a chain code no current version cites, older than 7 days, is proposed, not removed; accepting removes text and snapshot and keeps metadata and citations, and `/b/` stops serving the snapshot at once; the weekly sweep, run with its clock moved past 30 days, then deletes the bytes; a chain code cited since the proposal lapses it; a currently cited one can't be proposed; a declined one isn't proposed again until its citations change; labels reach search and retire when an attachment changes; every acceptance item mapped to its merged PR |

Acceptance items, by the PR that proves them:

| # | Acceptance item | Proved by |
| --- | --- | --- |
| 1 | Capture refuses every non-public address in a test table, including a DNS answer that changes between check and connect and a redirect to any of them | PR 4 on the fetcher, PR 5 again through `chaincode_capture` |
| 2 | A matching quote saves with its exact range; a quote not in the text is `input.invalid` | PR 6 |
| 3 | A bookmark export imports without fetching, skips non-http schemes, imports duplicate URLs once | PR 7 |
| 4 | A captured HTML snapshot downloaded from the server can't run script on the server's origin, in a real browser | PR 5 (`/b/`), PR 6 again for the chain-code page |
| 5 | An uncited chain code is proposed for removal, not removed; accepting removes text and snapshot and keeps metadata | PR 8 |
| 6 | Merged to `main` after review; no tag, release or deploy | Every PR |
| 7 | A 5 MiB PDF supplied through `attachment_save`, and the same through `chaincode_capture`, saves and extracts in a test (the requester's addition) | PR 3 (`attachment_save`), PR 5 (`chaincode_capture`) |
| 8 | An unauthenticated request over 64 KiB is refused before its body is buffered (never buffered, and the connection closed), in a test (the requester's addition) | PR 3 |
| 9 | Peak memory under the cap on concurrent large uploads is measured and stated in the PR, bounded by construction (the requester's addition) | PR 3, rechecked in PR 5 for capture |
| 10 | PDFium's WebAssembly module is vendored and pinned by hash, the build checks it, and nothing is fetched at build or run time (the requester's condition on PDFium) | PR 1 (`bin/ci`'s sum check; the child refuses a changed module) |
| 11 | Each extraction has a deadline and a page cap besides the 256 MiB memory cap; a PDF that hits a limit fails with no partial text, and a capture stores none (the requester's condition) | PR 1 (the extractor's bounds and `ErrPDFLimit`), PR 5 (capture stores nothing from a failed extraction) |
| 12 | Hostile PDFs (deep nesting, a decompression bomb, malformed cross-references) each end within those bounds, time asserted only in `bin/ci`'s plain-build step (the requester's condition) | PR 1 |

### Deviations from the notes

Each is written into the named note's build decisions by the PR that makes
it.

| Deviation | Note and section | PR |
| --- | --- | --- |
| Large uploads (the requester's ruling): files keep note 12's 8 MiB, carried as strict base64 in the tool call. A client whose tool list includes `attachment_save` or `chaincode_capture` (write access, not the droid) may send one MCP request body up to 11 MiB, for a `tools/call` of one of those two tools only; every other request, and every request before authentication, keeps 64 KiB. One large request runs at a time server-wide and at most one per device, holding its slot until the response is written. The body isn't decoded straight into the blob: the MCP SDK reads and parses the whole JSON-RPC message before a tool sees it, so memory is bounded by one request's copies (listed under Risks) and measured. A one-time upload URL would use less memory (one streamed buffer, no base64, no SDK copies); it isn't chosen because it adds a public path for the firewall allowlist and a two-step contract (get a URL, upload, then cite the upload in the tool call) that every harness must learn. If PR 3's measured peak is too high, it is the fallback | 05, open question "Large uploads" (settled); 12, Limits | 3, 5 |
| A new history table, `attachment_text (attachment_id, blob_sha256, version_id REFERENCES attachment_versions, text, PRIMARY KEY (attachment_id, blob_sha256))`, holds an attachment's extracted text once per content, as `chaincode_text` does for chain codes: `version_id` is the version that first stored those bytes, and a rename, a note change or a return to earlier bytes reads the same row by one indexed lookup, with nothing copied. Search is derived and rebuilt at every signet open and under the write lock; deriving attachment text there would start an extraction child per attachment inside the lock | 01, Blobs and attachments | 2 |
| Attachment, chain-code and to-do text is searched by keyword only and listed apart from records in `search` (`attachments`, `chaincodes`, `todos`), as puck text is since build 3, not fused with records by class weight. Embedding becomes an allow-list (records, journal entries, adopted items), which also stops today's restart from queueing puck pieces | 02, "What is indexed" and fusion; 05, build decisions | 2 |
| The public evaluation set doesn't grow with attachment questions: those classes never enter the fused ranking `memory_context` uses, so there is nothing for the set to score | 02, Evaluation reports | 2 |
| Extracted text has one format for every type, so locators need no extra columns: UTF-8 lines, headings as Markdown heading lines (`#` to `######`), PDF pages separated by a form feed (U+000C). Content can't forge structure: a form feed in content becomes a space and a content line starting with `#` gets a leading backslash. Agents quote the text as `get` shows it | 12, Capture and Citations | 1 |
| Extraction runs in a child process of the server's own binary, so a library's runaway parse is ended by the operating system and a parent's kill, not by guards around it | 12, Capture | 1 |
| The extractors chosen: Mandalore's own HTML main-content extractor (recall 1.00 on both sets, no new dependency) and PDFium compiled to WebAssembly (go-pdfium, run by wazero; 1.00 on every PDF). PDFium and wazero's compiler add about 14 MB to the binary, beyond the fonts the requester accepted. Six held-out HTML pages, written after the extractor, keep its precision honest. An office suite and TeX weren't available, so a Go PDF writer and a hand-built file are the other PDF producers | 12, open question "Readable-text extraction quality" (settled) | 1 |
| An attachment may have any valid media type; text is extracted only for the extractable ones. The request digest leaves out the extracted text, so a retry returns the first receipt whatever it extracted. `get` returns the file itself as base64 only up to 16 KiB; larger files are read through the `/b/` link. The embedder's "every piece covered" check also reads only embedded classes, which lets an old model's vectors be cleared again | 05 and 02, build decisions (#330 PR 2) | 2 |
| The fetcher refuses `2001::/23` whole (Teredo, benchmarking, ORCHID and a few globally reachable blocks among it), and refuses addresses on the server's own interface networks even when public, as every IPv6 network's are; a NAT router's hairpin on its public IPv4 address stays outside that check. HTTP 4xx other than 429 is a refusal; 429 and 5xx are retryable failures. HTTPS may use HTTP/2. `Referer` is stripped on redirects too | 12, build decisions (#330 PR 4) | 4 |
| Peak memory measured for an 8 MiB upload with another arriving: 213 MiB of Go heap above the start (about 85 MiB live; the rest is garbage not yet collected), held under 320 MiB by a plain-step test. To get there, `attachment_save` reads its content in place and strict-decodes the rest with the content blanked, and the write's digest covers the content's SHA-256 instead of its base64. Every 4xx and 5xx closes the connection, which covers the local authenticator's and the OAuth middleware's 401s, not only `serve`'s refusals | 05, build decisions (#330 PR 3) | 3 |
| Capture's rate limit is per installation and signet. A title defaults to the text's first heading, then the file name, then the URL. Bytes that already make a live chain code skip extraction and the storage check. A capture's receipt lists at most 50 headings within 8 KiB. From #334's review: unreadable interfaces refuse every fetch, `chain_codes.refused_networks` refuses more networks, and the 3.0.0 release notes carry the router-hairpin owner step | 12, build decisions (#330 PR 5) | 5 |
| One new error code, `capture.failed` (retryable): the fetch timed out, the connection failed, or extraction failed. A refused URL, address, scheme, port or type is `input.invalid` with the reason, since retrying can't help. `attachment_save` doesn't fail on extraction: it saves without text and its receipt says so | 05, "Errors" | 2, 4, 5 |
| An image's text is the optional agent-written description (at most 4 KiB), stored as its `chaincode_text` when the chain code is created; any text on an `image` chain code is agent-supplied by construction, and `get` and search results say so. A later capture of the same image keeps the first one's text, or none (the restore drill dates a chain code's text by its creating write) | 12, open question "Screenshots' text" (settled by the requester) | 5 |
| Every chain code has at least one `chaincode_captures` row, bookmarks and supplied files included, so one index finds every chain code by URL. A capture with no `final_url` and no `http_status` is claimed (supplied or imported), not fetched | 01, Chain codes | 5 |
| Character ranges count Unicode code points in the extracted text | 12, Citations | 6 |
| A version that omits `cites` keeps its parents' citations (copied as new rows naming the new version, deduplicated by chain code and range across parents); `cites: []` clears them; a carried citation of a chain code removed since is dropped and the receipt names it. Page edits carry citations the same way. Without this, correcting a typo would silently drop what a record relied on | 12, Citations | 6 |
| An inline `<cite data-chaincode>` links to the chain-code page only when its block version cites that chain code; otherwise it shows the bare ID as in build 3. Nothing is refused, so blocks saved in build 3 and the owner's page edits keep working | 07, "Binding to live records" | 6 |
| Cited links go to a new owner page, `/c/<chaincode-id>`, showing the extracted text (as text) with the cited range marked and a download link for the snapshot. It's a new public path for the firewall allowlist | 07, "Binding to live records"; 13, "New public paths" | 6 |
| Capture's rate limit counts every call that reaches the fetcher or the store, refused ones included, in server memory per installation and signet; a restart resets it. Total chain-code storage is kept as a running total in server memory, summed once at open and updated by each capture and removal, so a capture reads no more than its own rows | 12, Limits | 5 |
| Bookmark URLs are compared after lowercasing scheme and host, dropping a default port and a trailing slash; paths keep their case. A re-import reuses an existing, unremoved bookmark chain code with the same URL. A bookmark's folder path, tags and note are its `chaincode_text`, so they're searchable. The import's record cites every bookmark, beyond `memory_save`'s 20 | 12, One-time bookmark import | 7 |
| "Cited" means cited by a record's current visible head or by the current version of a live block in an unarchived puck. The note's two rules become: a chain code no current version cites is proposed once it is 7 days old (so a capture isn't proposed before the save that cites it), whether it was never cited, cited only by superseded versions, or cited only by withdrawn records or archived pucks. Without this, a chain code dropped by `cites: []` stays forever | 11, First jobs; 12, Removal | 8 |
| Removal proposals are signet-wide (chain codes have no bounty), so they show at session start under the existing one-line rule. At most 20 candidates per `organisation-audit` job, oldest first, within 8 KiB of inputs | 11, Proposals | 8 |
| Context labels for chain-code pieces are keyed by the chain code (its text never changes); attachment labels by attachment version, so a new version retires them without build 3's write-order rule | 01, `context_labels`; 11, build decisions | 8 |
| `/b/<sha256>` refuses a blob named only by removed chain codes, so a removed snapshot stops being served at once; board images and attachments are unaffected. The bytes stay in the database, exports and backups until the weekly sweep deletes them 30 days later | 01, Blobs; 12, Removal | 8 |
| `get` shows each version's first 20 citations with their count; `citation_offset` pages the first revision on a record's page, or a block's current version, so a record citing 20,000 chain codes stays readable. The Creed gains the `cite` duty (capture, then cite), seen when an installation calls `chaincode_capture`, within the unreleased version 6. The heading parser moves to `internal/textformat`, which storage may import (the memory package's dependency rule forbids `internal/extract`) | 05, Tools; 06, Duties; 12, Citations | 6 |

## Files that change

By area; the PR table says which PR touches each.

- **Text extraction** (new `internal/extract`). `Extract(ctx, mediaType,
  bytes) (Text, error)` returns the text in the format above, its headings
  (level, title, code-point offset), its page count and whether it was cut
  at 2 MiB. Text types (plain, Markdown, JSON, XML) are decoded as UTF-8
  (invalid bytes replaced) and Markdown headings kept. HTML is decoded by
  its declared or sniffed charset, reduced to main content by the chosen
  extractor and written with headings marked. PDF is read page by page by
  the chosen library, through its parse-from-bytes API only.
- **The extraction child.** The same binary run as `mandalore extract`
  (hidden), from the executable path the server resolved once at start,
  not looked up again per child. The parent starts it with an empty environment but a Go memory
  limit, no descriptors beyond stdin, stdout and stderr, and a first line
  naming the protocol version and the parent's build; a child from a
  different build (after a binary swap) refuses, and the parent reports a
  failed extraction. So between an atomic binary swap and the restart that
  follows it, captures fail with `capture.failed` and attachments save
  without text; `docs/server.md` says so beside the upgrade steps. Before it reads input, the child replaces the default
  resolver and HTTP transport with ones that fail, so no library call can
  reach the network. One job per child; input on stdin, text on stdout.
- **Candidates.** HTML main content: an extractor written on
  `golang.org/x/net/html` (already a dependency), `go-shiori/go-readability`
  (MIT) and `markusmobius/go-trafilatura` (Apache-2.0). PDF:
  `ledongthuc/pdf` (BSD-3-Clause), `pdfcpu` (Apache-2.0) and a minimal
  reader of our own on `klauspost/compress`'s flate (already a dependency).
  All pure Go. The synthetic set (`internal/extract/testdata/pages/`) holds
  about 20 pages written for the test, with no real content: articles with
  navigation, footers, cookie banners and comment sections; tables and
  lists; code blocks; non-Latin scripts and right-to-left text; legacy
  charsets; PDFs made from the same sources by common producers (a
  browser's print, an office suite, TeX), multi-column and with ToUnicode
  maps; each with its expected text. The score is word-level precision and
  recall against the expected text, plus headings found and page breaks
  right. The choice weighs score, behaviour on the bomb table, licence,
  dependency weight and maintenance; PR 1 records the table and the choice
  in note 12, and the losers leave `go.mod`.
- **Fetcher** (new `internal/fetch`). `Fetch(ctx, url) (Response, error)`
  with its own `http.Client`: a transport whose dialer resolves the name
  through an injected resolver, checks every answer, and connects to the
  checked address, with the socket's `Control` hook checking the address
  actually dialled again; no proxy, no cookie jar, compression off with
  `Accept-Encoding: identity` and any other content coding refused (nothing
  is ever decompressed), a fixed `User-Agent: Mandalore/<version>`, response
  headers at most 64 KiB, the body read through a 10 MiB + 1 limit (over is
  a failure, never a partial page), a 15-second deadline on the whole
  exchange, at most 5 redirects each re-checked, and the type allow-list
  checked on both the declared type and the leading bytes (PDF and image
  magic). URLs with user info are refused; `Authorization` and `Cookie` are
  never sent. Before any lookup, the host is refused if it is `localhost`
  or ends in `.localhost` (trailing dot or not), if it is an IPv6 literal
  with a zone, or if it looks numeric but isn't a canonical dotted quad
  (the WHATWG URL rule: a last label of digits or `0x` hex makes the host
  an IPv4 address, so `2130706433`, `0x7f.1`, `127.1` and `0177.0.0.1`
  are refused rather than passed to a resolver that may read them as
  `127.0.0.1` or `177.0.0.1`). At most 4 fetches run at once server-wide.
- **Address policy.** An allow-list, not a deny-list: IPv4 is public only
  outside every IANA special-purpose block; IPv6 only inside `2000::/3` and
  outside its special-purpose blocks, and every form that embeds an IPv4
  address (`::ffff:0:0/96`, `::/96`, `64:ff9b::/96`, `64:ff9b:1::/48`,
  `2002::/16`, `2001::/32`) is refused outright rather than unwrapped. A
  name with any non-public answer is refused whole.
- **To-do store** (`internal/memory`, extending build 3's `OpenTodos` and
  `TickTodo`). Create, change title, notes, state and order; position by the
  puck store's fractional index (`between`); `item.stale` on an old
  `base_version`. Every to-do write, the page's tick included, updates its
  search entry and `item_ids` in its own transaction.
- **Attachment store** (`internal/memory`). Create with a relative name
  (no `..` segment, no leading `/`, at most 256 bytes) and media type,
  replace content, rename, change the note, archive (a version with no
  blob); linear versions with `item.stale`. When a version's bytes have no
  `attachment_text` row for that attachment yet and their type is
  extractable, the text is extracted before the write lock is taken and
  stored in the version's transaction. A failed extraction stores no row
  and isn't retried in the background; the receipt says so, and saving the
  same bytes again tries again. Search, `get` and `Rebuild` read the
  current version's text by attachment and blob hash.
- **Chain-code store** (`internal/memory`). Capture writes the blob, the
  `chaincodes` row, its text and a `chaincode_captures` row in one
  transaction, after the fetch and extraction, which run outside the write
  lock. De-duplication by blob hash among chain codes without a removal.
  Supplied URLs must be `http` or `https` without user info. Removal writes
  `chaincode_removals`, deletes the text and unindexes in one transaction.
  The capture receipt lists at most 50 headings within 8 KiB; `get` pages
  the rest.
- **Citations** (`internal/memory`). Validated and written in the
  revision's or block version's own transaction: the chain code exists and
  isn't removed, the locator resolves (page within the page count, heading
  path found, range inside the text), a quote of at most 500 bytes matches
  after whitespace normalization (runs of Unicode white space as one space,
  ends trimmed), first within the locator's page or section when one is
  given, and the stored locator holds its exact range. At most 20 citations
  in one `cites` input; carried and imported citations aren't capped. A
  bookmark or an image without text is cited whole (`{}`), with no quote.
  `get` pages a version's citations.
- **Schema step** (`internal/signetdb`, PR 2). The `attachment_text`
  history table, wired by hand because step 1's generated triggers only
  cover the tables step 1 made: added to `HistoryTables()` and
  `guardedTables()` (`internal/signetdb/schema.go`), so
  `TestEveryGuardedTableRefusesReplace` and the backup comparison see it;
  its no-update and no-delete triggers; `AddKeyGuard`; and the restore
  drill's dating row (`internal/backup/drill.go`), the version's write as
  `chaincode_text` is dated by its chain code's. Indexes: `attachments` by `scope`,
  `attachment_versions` by `attachment_id`, `chaincodes` by `origin_url`,
  `chaincode_captures` by `chaincode_id` and by `url`, `citations` by
  `chaincode_id`, `revision_id` and `block_version_id`. No column changes,
  so no state-file rollback note.
- **Integrity checks** (`CheckDB`, import and `migrate verify`, per the
  repository's rule for cross-record rules). One root and a single chain
  per attachment and to-do; every attachment text's version belongs to its
  attachment and names its blob; every citation's chain code exists; every
  citation of a chain code that still has its text matches its stored
  range and quote, checked by chain code: its citations sorted by range
  and its text mapped from code points to bytes in one pass, so the check
  costs one read of each text, not one per citation; a chain
  code with a removal has no text; a bookmark has no blob.
- **Search index** (`internal/searchindex`). Classes `todo` (title and
  notes, current version, any state, filterable by `state`), `attachment`
  (current, unarchived version's stored text, split on headings) and
  `chaincode` (stored text of a chain code without a removal, split on
  headings and pages); each written in its owner's transaction, rebuilt by
  `Rebuild` from stored text and compared by `Check`, never re-extracted.
  The embedder's insert and its startup load both take only the embedded
  classes. `memory_context`'s candidates are filtered to its classes before
  ranking, with a test that seeds every class.
- **Large request bodies** (`internal/server`: `serve`, `authorship.go`,
  `tools.go`, `server.go`). `serve` reads the body itself: the 64 KiB
  prefix under a deadline, the per-device request cap, the large-request
  check on the prefix, the device and server-wide slots held until the
  handler returns, the rest into one buffer under its own deadline; then
  the SDK reads that buffer. `Connection: close` on early refusals; strict
  base64 and a single decode in the two tools. See Risks.
- **Tools** (`internal/server`). `todo_save`, `attachment_save`,
  `chaincode_capture`; `get` on `todo-`, `att-` and `chc-` IDs (paged text
  within 32 KiB; an attachment's bytes as base64 only when they fit a tool
  result, else its download link); `search`'s `in` gains `todo`,
  `attachment` and `chaincode`; `bounty_prime` adds open to-dos and current
  attachments; `memory_save` and `puck_save` gain `cites`; all go in
  `item_ids` and the Creed, whose version moves.
- **Chain-code page** (`internal/server`, `internal/holotable`).
  `GET /c/<chaincode-id>`, joining `pagePath` so the in-place sign-in
  serves it, owner session required, under the puck page's policy with no
  script: title, origin (and "claimed, not verified" for a claimed URL),
  captures, the text as escaped text with the range from
  `?cit=<citation-id>` marked, and a download link to `/b/<sha256>`. A
  removed chain code shows its metadata and "content removed".
- **Bookmark import** (new `internal/bookmarks`, `cmd/mandalore`). One
  pass of `golang.org/x/net/html`'s tokenizer (no tree) over the Netscape
  format, a 64 MiB file cap, folder depth at most 64, 20,000 bookmarks,
  titles and notes cut to the store's limits. The command opens
  `signet.db` as the admin CLI does and writes one `via = 'cli'`
  transaction. The record's summary names the file's base name, never its
  path.
- **Droid** (`internal/droid`, `internal/server/droid.go`). `findability`
  offers attachment and chain-code pieces after puck pieces, oldest first,
  under the same batch and byte limits; health counts unlabelled pieces
  per class; `upkeep revert` withdraws attachment and chain-code labels as
  it does puck labels. `organisation-audit`'s inputs list the removal
  candidates; a `propose` of `remove_chaincode` is accepted only for a
  listed one. The proposal key names the chain code and its newest
  citation, so each chain code has its own proposal and a declined one
  returns only when its citations change; the lapse check asks whether a
  current version cites it now; accepting removes it as above.
- **Config** (`internal/server/config.go`, `docs/server.md`). Total chain-code
  storage (default 1 GiB), extra fetch ports (default none). Both optional.
- **Docs.** Note 12's build decisions (the extractor choice and its test,
  each deviation above), 01, 02, 05, 07 and 11 where a deviation lands;
  `docs/server.md` for `/c/` and the config; the 3.0.0 release notes' owner
  steps gain `/c/` for the firewall allowlist.

## Order of work

1. PR 1: this plan alone on a draft PR; after plan review, the extractor
   and its candidate and bomb tests, the choice in note 12, simplify,
   self-review with a fresh-context attacker on the diff, open for review.
2. PR 4 (fetcher) starts while PR 1 is in review; it touches no shared code.
3. PR 2 after PR 1 merges (attachments extract text), then PR 3 (large
   bodies; its proof uploads an attachment). Tell the lead before
   the schema step goes up for review.
4. PR 5 after PRs 1–4 merge, then PR 6, then PR 7 (its record cites
   through PR 6's citation writer), then PR 8. Each starts while the one
   before is in review, branching from that branch. When `main` moves
   under a PR, `main` is merged in (never rebased, so reviewed heads stay
   valid) and the new head is reviewed again, which is how this repository's
   "rebase, re-review" rule applies here.
5. Each PR: `bin/ci` passing, run without a Claude Code configuration
   directory set in the environment (the lead's rule for this build); an
   attacker subagent on the diff (for PRs 1, 4 and 5 against the bomb and
   address tables); `REVIEW.md` passes listed in the PR's Validation
   section. Any new timing test joins `bin/ci`'s plain-build step and its
   pattern, in whatever package it lives.

## Risks

### The server fetching where an attacker points it

A prompt-injected page could ask an agent to capture `http://10.0.0.1/` or a
name whose DNS answer changes after the check. Contained by construction:
the dialer is the only path to a socket, it connects to the address it
checked, and the socket's `Control` hook refuses a non-public address even
if a future change gets past the dialer. The allow-list refuses whole
classes, including every IPv4 embedding in IPv6. Redirects come back through
the same dialer. No proxy setting from the environment is read.

The address table (acceptance 1), each row through a test resolver and a
local listener that fails the test if it's reached:

| Row | Example |
| --- | --- |
| Loopback | `127.0.0.1`, `127.1.2.3`, `::1` |
| Unspecified and "this network" | `0.0.0.0`, `0.1.2.3`, `::` |
| IETF protocol assignments | `192.0.0.1` |
| Private | `10.0.0.1`, `172.16.0.1`, `192.168.1.1` |
| Shared (carrier NAT) | `100.64.0.1` |
| Link-local | `169.254.169.254`, `fe80::1` |
| Documentation | `192.0.2.1`, `198.51.100.1`, `203.0.113.1`, `2001:db8::1`, `3fff::1` |
| Benchmarking, reserved, broadcast | `198.18.0.1`, `240.0.0.1`, `255.255.255.255` |
| Multicast | `224.0.0.1`, `ff02::1` |
| Unique local and site-local | `fd00::1`, `fec0::1` |
| IPv6 zone | `http://[fe80::1%25en0]/` |
| Local names | `localhost`, `localhost.`, `a.localhost` |
| IPv4-mapped and -compatible IPv6 | `::ffff:127.0.0.1`, `::ffff:10.0.0.1`, `::127.0.0.1` |
| NAT64, 6to4, Teredo | `64:ff9b::7f00:1`, `2002:7f00:1::`, `2001::1` |
| A name with one public and one private answer | refused whole |
| A DNS answer that changes between check and connect | the second answer is never dialled |
| A redirect to each row above | refused at the hop |
| Numeric hosts in other forms, refused before resolving and also run through the production resolver (the system's on macOS, which reads them without any network) to show it is never asked | `http://2130706433/`, `http://0x7f.1/`, `http://127.1/`, `http://0177.0.0.1/`, `http://[::ffff:7f00:1]/` |
| Ports and schemes | `:22`, `:8080` (unless configured), `ftp:`, `file:`, `gopher:` |
| User info | `http://user:pass@host/` |

### Hostile bytes in the extractor

PDF and HTML parsers are where resource bugs live: deep nesting, object
loops, huge or self-referencing streams, decompression bombs, and quadratic
HTML (the sanitizer found one in build 3). Contained structurally, not by
guards that imitate a parser:

- **Time.** A CPU-time limit on the child and a 10-second wall deadline,
  after which the parent kills it by PID.
- **Output.** The child cuts text at 2 MiB on a piece boundary; the parent
  reads through a 2 MiB + 64 KiB limit and fails anything longer.
- **Input.** At most 10 MiB on stdin.
- **Memory.** On Linux, `RLIMIT_DATA` (1 GiB of writable memory) is
  enforced by the kernel; `RLIMIT_AS`, which PR 1 tried first, starves Go's
  runtime, which reserves far more address space than it uses. On
  macOS, which runs the production server, no memory rlimit is
  enforced, so the bound is the child's own watchdog: it reads the memory
  the Go runtime has mapped (which a single huge allocation shows as soon
  as it is made, before it's filled) every 10 ms and exits past 512 MiB,
  with the Go memory limit set below that. Pure-Go libraries allocate only
  through the runtime, so nothing escapes the count. A second bound sits
  outside the child: the parent samples the child's resident size by PID
  every 250 ms (`/proc` on Linux, `ps -o rss=` on macOS) and kills it past
  768 MiB, so a child whose watchdog never runs still ends. The bomb table
  runs on both systems, and each row records which bound ended it.

A crash, a kill or over-long output fails the capture (`capture.failed`),
and nothing is stored. One child runs at a time; a capture waiting longer
than its deadline fails. The bomb table (PR 1) has a case for each named
shape, plus a fuzz corpus run within `bin/ci`'s time budget. Time is
asserted only in the plain-build step.

### Snapshots on the server's origin

A captured HTML page is the bytes the server received, script included.
`/b/` already serves anything but the four raster image types (judged by
their bytes) as `application/octet-stream` with `Content-Disposition:
attachment`, `nosniff`, a `default-src 'none'; sandbox` policy and
`Cross-Origin-Resource-Policy: same-origin`. PR 5's browser rows navigate
to, link to and frame a captured snapshot that would set a canary, and fail
if any script runs or the canary is reached. The chain-code page in PR 6
inserts extracted text only as escaped text under a no-script policy, with
the same canary rows.

### Quotes that pass but point elsewhere

Normalized matching could store a range that doesn't cover the quote in the
original text. The offset map from normalized to original text is built in
one pass and tested with quotes spanning line breaks, tabs, non-breaking
spaces, combining characters and text at either end; `CheckDB` re-verifies
every stored range against the text.

### Large request bodies

Raising the body limit could let anyone make the server hold 11 MiB per
request, or let slow or many senders hold memory and connections. The
server speaks HTTP/1.1 only (no HTTP/2 or h2c is configured), and the
design assumes it; a test shows h2c is refused. Contained in `serve`, which
runs only after authentication (a bearer token or the local authenticator,
both read from headers alone):

- **Refusals read nothing.** Every answer given before the body is read
  (401, 403, 404, 413, 503) sets `Connection: close`, so net/http doesn't
  drain up to 256 KiB of the body to reuse the connection. Acceptance 8 is
  "never buffered, and the connection closed", tested with a chunked body
  that never ends.
- **Every request.** `serve` reads the first 64 KiB + 1 of the body
  itself, under a 30-second read deadline from the headers, and each
  device has at most 8 requests in flight (more get 503 at once), so small
  bodies are bounded at devices × 8 × 64 KiB. `issueSession` parses the
  prefix `serve` holds; its own limit stays 64 KiB (an `initialize` is
  never large).
- **Which requests may be large.** A body that goes past 64 KiB is refused
  with 413 unless the client's tool list includes `attachment_save` or
  `chaincode_capture` and the prefix is a single JSON-RPC object (not a
  batch) whose `method` is `tools/call` and whose `params.name` is one of
  those two, both found within the first 64 KiB. Clients put `name` before
  `arguments` in practice; one that doesn't gets 413 with that reason.
- **Slots.** The device's large-body slot (keyed by `c.device()`, since
  every local client and every client without an installation share an
  installation ID) is taken first and never waited for: busy means 503 at
  once. Then the one server-wide slot, waited for at most 10 seconds,
  else 503 with `Retry-After`. Both are held from that moment until the
  SDK handler returns, covering the read, the parse, the tool (and its
  wait for the signet's write lock), extraction and the response. A test
  holds a request inside the tool and shows the next large request gets
  503.
- **Reading the rest.** Into one buffer sized from `Content-Length` when
  given (never above the cap), under a 120-second read deadline, which is
  cleared once the body is in so a late body can't cancel its own save.
  11 MiB in 120 seconds needs about 94 KB/s upstream; `docs/server.md`
  says so. The SDK then reads that buffer through a `bytes.Reader`; its
  own `MaxRequestBodyBytes` is set to the outer cap so it never binds
  first.
- **Base64.** Strict, padded, standard base64 with no white space or line
  breaks (`StdEncoding.Strict()`, refusing anything else), so 8 MiB of file
  is at most 10.67 MiB of text, leaving about 0.33 MiB of the 11 MiB for
  the rest of the request. The two tools check `content`'s length before
  decoding: over 10.67 MiB is `limit.exceeded`. `strictjson`'s UTF-8 check
  stays first; the two tools skip its generic unmarshal of `content` and
  decode it once.
- **Peak memory.** One large request at a time, and every copy it makes
  is at most 11 MiB: `serve`'s buffer; the SDK's two whole-body reads
  (`ephemeralConnectOpts` and `servePOST`, each growing to about 1.25× by
  appending); its copy of `params` and of the tool's `arguments`;
  `strictjson`'s token walk; the decoded 8 MiB file; and the SQLite
  driver's bind. About 8–10 buffers, 60–110 MiB live, up to about twice
  that in heap before the collector runs. The extraction child, at most
  768 MiB in its own process, comes on top. PR 3 measures the server's
  peak resident size and the runtime's peak heap in use with a large
  request at full size and the next one waiting, in the plain-build step,
  and states both in the PR; `docs/server.md` states the expected
  resident size.

A read client's or the droid's requests never exceed 64 KiB. Fetched
bodies are bounded at 10 MiB, at most 4 at once.

### The schema step colliding with #320

Both builds may take step 4. Whichever merges second merges `main` in and
renumbers to the next step. #320's step indexes adopted items' content
hash and `revision_sources(source_ref)`; nothing here reads those columns
(chain-code de-duplication uses `chaincodes(blob_sha256)`, which #283
already indexed, and citations have their own table), so the two steps
don't overlap. The step creates one empty table and indexes,
so renumbering changes no data. The lead hears before it lands.

### Search and the save cost

New classes are written in their owner's transactions by indexed reads, and
`Rebuild` reads stored text, never extracting. Work-count and cost guards
in the style of `TestSaveWorkDoesNotGrowWithSignet` and
`TestSaveCostDoesNotGrowWithSignet` cover `todo_save`, `attachment_save`,
`chaincode_capture`, and `memory_save` and `puck_save` with `cites`, each
seeded with records, pucks, to-dos, attachments, chain codes and citations,
so a scan over any of them shows. A further guard seeds many citations on
one 2 MiB text and holds `CheckDB`'s citation check to one pass per text.
The cost guards run in the plain-build step.

### The bookmark record's scale

One record cites up to 20,000 chain codes. Correcting it without `cites`
copies them all in one transaction (a measured bound in the plain step);
`get` pages its citations; withdrawing it makes its bookmarks removal
candidates, which the audit offers 20 at a time.

### Public repository

Test pages, bookmark exports and fixtures are synthetic: invented titles,
`example.com`/`example.org` hosts and documentation addresses only.

### Other risks

- **The Claude plugin and marketplace** on `main` don't change (#229).
- **Retrieval quality.** New classes never enter `memory_context`; the
  public evaluation set is unchanged, so `bin/ci`'s baseline check holds.
- **Load-sensitive tests.** Fetch deadlines are tested with a hook, never a
  sleep; extraction's kill is tested with a child that loops, asserting
  only that it ended and how, not how fast.
- **Processes started by tests** (fetch servers, extraction children) are
  stopped by exact PID in cleanup.

## Proof

- **Per PR** as in the table, all in `bin/ci` except the browser rows,
  which run with `bin/holotable-browser-test`, whose output goes in the PR
  for the reviewer to rerun.
- **Failure paths**: every refusal returns its documented code
  (`input.invalid` naming the reason for a refused URL, address, type or
  quote, though never what a host resolved to (note 12, Errors), `item.stale`, `limit.exceeded`, `capture.failed`) and writes
  nothing; a retried `request_id` returns the first receipt; a read client
  can't call a write tool.
- **Bounds** by construction, each tested at its edge: fetch size,
  redirects, headers; request bodies (64 KiB, 11 MiB, 8 per device, slots, both read deadlines); extraction time, memory and output; text 2 MiB; quote
  500 bytes; 20 citations per input; bookmark file and count caps; audit
  candidates per job.
- **Independent verifier** exercises the real binary: captures from a
  local test server through the address table, a supplied PDF, an image
  with a description, a record citing a quote, a bookmark import with a
  resolver that fails every lookup, and a scripted droid's removal proposal
  accepted.

## Closing (PR 8)

Every acceptance item, and the merged PR and merge commit that proved it:

| # | Acceptance item | Proved by |
| --- | --- | --- |
| 1 | Capture refuses every non-public address, including a DNS answer that changes between check and connect and a redirect to any of them | PR 4, #334 (`e23977d`): `TestNonPublicAddressesAreRefused`, `TestADNSAnswerThatChangesIsNeverDialled`, `TestRedirectsAreCheckedAndCounted`, `TestHostFormsAreRefusedBeforeResolving`, `TestTheServersOwnNetworksAreRefused`. PR 5, #339 (`598b889`): `TestChaincodeCaptureRefusesNonPublicAddresses` through the tool, `TestUnreadableNetworksRefuseEverything`, `TestOperatorRefusedNetworks`, `TestRedirectsToLiteralsAndOddHosts`, and `TestCaptureRefusalsRevealNoAddresses` (review M1) |
| 2 | A matching quote saves with its exact range; a quote not in the text is `input.invalid` | PR 6, #342 (`5fbb81c`): `TestCitationsResolveAndRefuse`, `TestCitationsCarryForward`, `TestBlockCitations`, `TestCitationPages` (review M1) |
| 3 | A bookmark export imports without fetching, skips non-http schemes, imports duplicate URLs once | PR 7, #343 (`40a0c93`): `TestImportBookmarksCommand` with the resolver and dialer trapped, `TestParseExport`, `TestParseBounds`, `TestImportsNoNetworkPackage` |
| 4 | A captured HTML snapshot downloaded from the server can't run script on the server's origin, in a real browser | PR 5, #339 (`598b889`): `bin/holotable-browser-test`'s snapshot rows, the HTML snapshot and a PNG/HTML polyglot, calibrated. PR 6, #342 (`5fbb81c`): its chain-code page rows, each layer alone, calibrated |
| 5 | An uncited chain code is proposed for removal, not removed; accepting removes text and snapshot and keeps metadata | This PR: `TestRemovalCandidates`, `TestChaincodeRemovalProposals` (proposed, not removed; a listed one only; declined until its citations change; lapsed when cited since; accepted removes text and keeps metadata and citations; `/b/` refuses at once; the sweep deletes the bytes once marked past 30 days), `TestRemovedSnapshotIsNotServed` |
| 6 | Merged to `main` after review; no tag, release or deploy | PR 1 #332 `0b03028`, PR 2 #335 `54c2f55`, PR 3 #336 `96d6860`, PR 4 #334 `e23977d`, PR 5 #339 `598b889`, PR 6 #342 `5fbb81c`, PR 7 #343 `40a0c93`, and this PR |
| 7 | A 5 MiB PDF through `attachment_save`, and through `chaincode_capture`, saves and extracts | PR 3, #336 (`96d6860`): `TestLargeUploadsSaveExtractAndStayBounded`. PR 5, #339 (`598b889`): `TestChaincodeCapturePDFs` |
| 8 | An unauthenticated request over 64 KiB is refused before its body is buffered | PR 3, #336 (`96d6860`): `TestUnauthenticatedBodiesAreNeverRead`, `TestUnauthenticatedBodiesCostNoRead`. Rechecked after #338 in PR 6 (`TestRefusalClosePathsDoNotOverlap`) |
| 9 | Peak memory on concurrent large uploads measured and stated, bounded by construction | PR 3, #336 (`96d6860`), with the figures in `docs/server.md` (PR 5, #339); capture's heap rechecked in `TestChaincodeCapturePDFs` |
| 10 | PDFium's WebAssembly module vendored and pinned by hash, nothing fetched | PR 1, #332 (`0b03028`): `TestVendoredPDFiumMatchesItsPin`, `bin/ci`'s sum check, `TestChildHasNoNetwork` |
| 11 | Each extraction has a deadline and a page cap; a PDF that hits a limit leaves no partial text, and a capture stores none | PR 1, #332 (`0b03028`): `TestEachBoundEndsTheChild`, `ErrPDFLimit`. PR 5, #339 (`598b889`): `TestChaincodeCapturePDFs` (nothing stored) |
| 12 | Hostile PDFs end within those bounds, time asserted only in the plain step | PR 1, #332 (`0b03028`): `TestHostileInputsEndWithinBounds` |

Every deviation in the table above is in its note, checked note by
note against the deviation rows (#347 review M1):

- **Note 01**: schema 5's `attachment_text` (PR 2); every chain code
  has a capture, claimed captures (PR 5); context labels by owner and
  removed snapshots (PR 8).
- **Note 02** (build decisions #330 PR 2): to-dos and attachments
  searched by keyword only, embedding by allow-list, the evaluation set
  unchanged.
- **Note 05** (build decisions #330 PRs 2, 3, 5 and 6, and the settled
  "Large uploads"): the item tools, large request bodies and their
  refusals, capture and `capture.failed`, `cites` and citation paging.
- **Note 06** (build decisions #330 PR 2, and PRs 5 and 6): Creed
  versions 5 and 6, and the `cite` duty counted on `chaincode_capture`.
- **Note 07** (Citations): cite links to `/c/` only for chain codes the
  block's version cites (PR 6).
- **Note 11** (build decisions #330 PR 8): findability for attachment
  and chain-code pieces, and removal proposals.
- **Note 12** (build decisions for PRs 1 and 4–8, and the settled open
  questions on extraction and screenshots' text): the extractors, the
  fetcher, chain codes and capture, limits, citations and the page,
  the bookmark import, and removal.
- **Note 13** (New public paths): `/c/`.

Still open, for later builds:

- A one-time upload URL instead of large request bodies, if memory ever
  needs it (note 05).
- Moving SQLite's temporary storage into memory for big one-write
  imports (PR 7's measurement), a change to every signet connection.
- Automatic removal, which stays out: nothing removes a chain code
  without the user's accepted proposal.

## Rollback

Each PR is a revert of its merge commit; nothing is released. The schema
step adds one table and indexes: an older binary refuses a newer database,
so rolling a signet back means restoring the pre-step snapshot the upgrade
leaves beside it (`<file>.pre-v<N>-<time>`), which loses writes made since.
Rows written by the new tools stay valid for this build's binaries.
