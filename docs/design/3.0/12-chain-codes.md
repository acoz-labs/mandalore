# 12. Chain codes

> **The canvas was removed in 4.0.** What this page says about pucks, boards
> and the holotable describes 3.x; Mandalore 4.0.0 removed them
> ([#441](https://github.com/acoz-labs/mandalore/issues/441),
> [4.0.0](../../releases/4.0.0.md)).

A chain code is a read-only snapshot of an outside source an answer relied
on (a web page, a file, a PDF, a screenshot) with its provenance, kept so
records and pucks can cite it. Agents capture one with `chaincode_capture`,
which fetches a URL safely or stores a supplied file, and cite a passage or
section of it. Chain codes are deduplicated by content, searchable on
request, never injected into prompts, and hidden by the droid's audit when
nothing cites them (3.4; before 3.4 their content was removed when the user
accepted a proposal).

## Decision

### Capture

`chaincode_capture` takes either a `url`, or a file (`content` as base64,
`filename`, `media_type`), plus an optional `title`. It returns the chain
code's ID, title, media type, size, and, for text, the extracted text's
headings so the agent can cite a section.

**Fetching a URL safely:**

- Only `http` and `https`, on ports 80 and 443 unless the operator allows
  more.
- The name is resolved first, and the connection goes to the resolved
  address; loopback, private, link-local, shared, documentation, multicast
  and other non-public addresses are refused (2.x's metadata-document rule),
  so a page can't point the server at the local network, and a DNS answer
  can't change between check and connect.
- At most 5 redirects, each checked the same way. No cookies, no
  credentials, no proxy, a fixed user agent naming Mandalore.
- 15-second deadline, 10 MiB cap; past either, capture fails rather than
  storing a partial page.
- Allowed types: HTML, plain text, Markdown, JSON, XML, PDF, PNG, JPEG,
  WebP, GIF. Others are refused.
- No script runs: the snapshot is the bytes the server received. Text is
  extracted from HTML (main content), PDF (per page) and text types. Pages
  that only render with script, or sit behind a login, are captured by the
  agent itself and supplied as a file; such chain codes record
  `origin = 'supplied'` and the URL the agent names, which is shown as
  claimed, not verified.
- Capture is rate-limited: 30 per installation per hour.

Snapshots are served back only as downloads (`Content-Disposition:
attachment`) or as extracted text, never as active HTML on the server's
origin.

### Citations

`memory_save` and `puck_save` take `cites`: a chain code ID, a locator (PDF
page, heading path, or character range in the extracted text) and an
optional quote of at most 500 bytes. A quote must appear in the extracted
text, after whitespace normalization, or the save is refused with
`input.invalid`; the stored locator then holds the exact range. A citation
belongs to the revision or block version that made it, so history keeps
what each version relied on.

### De-duplication

The same bytes are one chain code: a second capture of identical content
adds a `chaincode_captures` row (when and from where) to the existing chain
code and returns it, unless that chain code was removed: then the bytes
make a new chain code, since removal was a decision about the old one. The
same URL with different content is a new chain code, so a page that changed is cited as it was when each answer relied on
it; `get` on either lists the other captures of that URL.

### Search

Chain code text is split and indexed like attachments (class `chaincode`).
`search` includes it only when asked (`in: ["chaincode"]`); `memory_context`
never injects it.

### Limits

| Limit | Default |
| --- | --- |
| Fetched page or file | 10 MiB fetched; 8 MiB supplied through the tool (an 11 MiB request, one at a time server-wide; 05, build decisions #330 PR 3) |
| Extracted text | 2 MiB per chain code |
| Captures | 30 per installation per hour |
| Total chain code storage | Operator config; capture refuses with `limit.exceeded` past it |

### Removal

A chain code exists only because something cites it. The droid's
`organisation-audit` proposes removing any chain code with no citation from
any revision or block version, and (separately) any cited only by withdrawn
records or archived pucks. Accepting removes its text and snapshot and keeps
its metadata (title, URL, hash, captures), so history still says what was
cited and that the content is gone. A chain code captured and never cited
within 7 days is proposed the same way. Nothing removes a chain code
without a proposal accepted by the user. From 3.4 the audit hides such a
chain code instead, and no proposal is made
([Build decisions (#415, 3.4)](#build-decisions-415-34)).

### One-time bookmark import

`mandalore chaincode import-bookmarks FILE --bounty SCOPE` reads a
bookmark manager's export in the common Netscape bookmark HTML format:

- Each `http` or `https` bookmark becomes a `bookmark` chain code holding
  its title, URL, folder path, tags and note, with no snapshot. Other
  schemes (`javascript:`, `data:`, `file:` and the like) are skipped and
  counted. Duplicate URLs (after normalizing case and trailing slashes)
  are imported once.
- One record in the named bounty, `Bookmarks imported from FILE on DATE`,
  cites them all, which is why they exist.
- Nothing is fetched during import. When an answer relies on a bookmark, the
  agent captures the page, which makes a full chain code with a snapshot.
- At most 20,000 bookmarks per import.

### Build decisions (issue 4, #330 PR 1)

- **Extractors, chosen on a synthetic page set.** HTML main content
  uses Mandalore's own extractor on `golang.org/x/net/html`. It drops
  boilerplate by element (navigation, footers, asides, forms, scripts) and
  by class, id or role words, then keeps the page's `<article>`, else its
  `<main>`, else its `<body>`. PDF text comes from PDFium, compiled to
  WebAssembly by `github.com/klippa-app/go-pdfium` and run by `wazero`.
  Both are pure Go. Text types are decoded by byte-order mark, then the
  `charset` parameter, then UTF-8; Markdown keeps its ATX headings outside
  code fences.
- **The test.** `internal/extract/testdata/pages/` holds 20 pages written
  for it, with no real content:
  - 12 HTML pages with the boilerplate real sites carry, including
    windows-1252, Shift_JIS, a charset given only in the media type,
    Hebrew and a forum thread;
  - 4 PDFs printed by Chrome with the repository's OFL fonts, one of them
    in two columns and one in Hebrew;
  - 3 PDFs from a Go PDF writer: core fonts, an embedded TrueType font
    with Cyrillic, and two columns;
  - 1 PDF built by hand, with kerned `TJ` arrays, a hex string, an octal
    escape and an incremental update.

  Six more HTML pages (`testdata/heldout/`) were written after the HTML
  extractor, which was never tuned on them. The score is word-level
  precision and recall against each page's expected text, plus headings
  found and page breaks. An office suite and TeX weren't available to
  produce PDFs; the Go writer and the hand-built file stand in for a
  second and third producer.

  | Candidate | Set | Precision | Recall | Notes |
  | --- | --- | --- | --- | --- |
  | Own HTML extractor | 12 pages | 0.990 | 1.000 | Every heading |
  | Own HTML extractor | 6 held out | 0.795 | 1.000 | Lets in some boilerplate, loses nothing |
  | go-readability (readeck v2.1.3, MIT) | 12 pages | 0.980 | 0.908 | Kept 0.28 of a recipe's lists and table; drops the title heading |
  | go-readability | 6 held out | 0.922 | 0.950 | |
  | go-trafilatura v1.12.2 (Apache-2.0) | 12 pages | 0.980 | 0.929 | About 20 dependencies, a WebAssembly regex engine among them; often drops headings |
  | go-trafilatura | 6 held out | 0.940 | 0.901 | |
  | PDFium via go-pdfium v1.21.5 | 8 PDFs | 1.000 | 1.000 | Every page break right |
  | ledongthuc/pdf (BSD-3-Clause) | 8 PDFs | 0.857 | 0.833 | Nothing from the Hebrew PDF; lost a third of the hand-built one |

  Recall decides: a citation can only quote text the extractor kept, so
  losing content is worse than keeping some boilerplate. pdfcpu was not
  scored, because it has no text extraction to compare.
  `TestPageSet` and `TestHeldOutPages` hold the shipped extractors to
  these scores: recall at least 0.99 on every page; precision at least
  0.97 on average on the 12 pages and 0.75 on the held-out ones; every
  heading; every PDF page.
- **The extraction child.** Extraction runs in the server's own binary,
  started as the hidden `mandalore extract`. The child gets:
  - an empty environment, input on stdin and text on stdout;
  - a check of the protocol version and the parent's build string, so
    after a binary swap captures fail until the restart;
  - no network in practice: its parsers are pure Go and a WebAssembly
    module with no sockets, nothing in the package links `net/http`, and
    as a second layer its resolver refuses every name;
  - a CPU limit (10 s, ended on `SIGXCPU`);
  - a memory watchdog that exits past 512 MiB of runtime-mapped memory;
  - on Linux, `RLIMIT_DATA` of 1 GiB. The plan named `RLIMIT_AS`, but it
    starves Go's runtime, which reserves far more address space than it
    uses.

  The parent's bounds:
  - it kills the child past 10 s of wall time, counted from the child's
    start;
  - it kills the child past 768 MiB resident, sampled every 250 ms; four
    failed samples in a row stop the child too, so an unmeasured child
    isn't left running;
  - it reads at most 2 MiB of text;
  - it runs one child at a time.

  Only failures of kinds `invalid`, `encrypted` and `limit` say anything
  about the input. A caller that waits more than 10 s for the slot fails
  as `busy`, and one whose context ends fails as `canceled`, so a capture
  queued behind a hostile one isn't blamed for it.

  PDFium gets no filesystem and at most 256 MiB of linear memory. Growing
  that memory copies it, so the child's peak can be about twice the cap,
  and the 512 MiB watchdog ends what the cap doesn't. Its runtime closes
  on context done, so a guest that never returns can't hold off the
  garbage collector and with it the child's bounds
  (`TestPDFRuntimeStopsALoopingGuest`).

  PDFium's compiled code is cached in a directory the server names, which
  must be its own, mode 0700. wazero loads the cache as machine code, so
  `NewRunner` creates the directory 0700, refuses one others can reach,
  and clears temporary files a killed child left mid-write. The first
  compile takes about 1.8 s and 330 MiB; each child after it starts in
  about 60 ms with about 50 MiB resident. `Runner.Warm` fills the cache,
  with a CPU limit of 110 s instead of 10 s for slow hardware.
- **The requester's conditions on PDFium.** They accepted PDFium and
  its binary growth on three conditions, met here:
  - **Pinned.** The module is vendored as
    `internal/extract/pdfium/pdfium.wasm`, copied unchanged from the
    go-pdfium version `go.mod` pins (`bin/vendor-pdfium`). `bin/ci`
    checks it against `SHA256SUMS`, and the child refuses to run a module
    whose sha256 differs from the one compiled in. Nothing is fetched at
    build or run time, and go-pdfium's own copy isn't linked.
  - **Bounded, with no partial text.** Each extraction has the 10 s
    deadline, the 256 MiB memory cap and a page cap of 5,000. A PDF with
    more pages, or with more than 2 MiB of text, fails (`ErrPDFLimit`)
    and yields no text at all. HTML and text types are still cut at 2 MiB
    and marked truncated. The capture refuses to store any text from a
    failed extraction (PR 5).
  - **Hostile-PDF tests.** The rows below, deeply nested objects, a
    decompression bomb and malformed cross-references among them, each
    end within those bounds. The test asserts that each ends within the
    deadline only in `bin/ci`'s plain-build step, not under `-race`.
- **Hostile inputs** (`TestHostileInputsEndWithinBounds`, run on macOS and
  Linux). Each row is held to its exact outcome. `TestEachBoundEndsTheChild`
  shows each of the child's bounds ending a child built to hit it.
  "Refused" means the parser rejected the input: an error and no text.

  | Input | How it ends |
  | --- | --- |
  | A PDF array nested 200,000 deep, or a dictionary nested 100,000 deep | Refused (bad format) |
  | A page tree that contains itself; objects that refer to each other | Refused |
  | A PDF stream declaring 2 GiB | No text |
  | A 512 MiB flate bomb | No text, in under 0.1 s and inside every bound |
  | Forms drawing forms (ten times twelve deep, or twice thirty deep), a PDF "billion laughs" | Ended by the child's memory bound in about half a second, at about 680 MB resident |
  | Malformed cross-references: a chain that loops, entries pointing outside the file, a table declaring two billion entries, a stream with field widths of 2^31 | No text: PDFium rebuilds the table by scanning |
  | `startxref` past the end of the file | Refused |
  | 20,000 pages (over the page cap); 600 pages with more than 2 MiB of text | Failed as over size, no partial text |
  | Random bytes; a PDF cut off half way | Refused |
  | HTML nested 200,000 deep; 5,000 formatting elements reopened in every paragraph | Refused: the HTML parser stops at 512 open elements |
  | 400 formatting elements reopened in 20,000 paragraphs | Text |
  | One 9 MiB HTML paragraph; 10 MiB of Markdown headings | Cut at 2 MiB, marked truncated |
  | An element with 500,000 attributes | Text |
  | 10 MiB of form feeds and NULs | No text |
- **Binary size.** PDFium's module (6 MB) and wazero's compiler add
  about 14 MB to the server binary (55.8 to 69.8 MB on darwin/arm64),
  accepted by the requester with the conditions above. The 3.0.0 release
  notes list it.
### Build decisions (issue 4, #330 PR 4)

- **The fetcher** (`internal/fetch`, a library until PR 5 calls it). Every
  check is an allow-list:
  - **Addresses.** IPv4 is public only outside every IANA
    special-purpose block (this network, private, shared, loopback,
    link-local, IETF protocol assignments, documentation, AS112, AMT,
    the 6to4 relay, benchmarking, multicast, reserved and broadcast).
    IPv6 is public only inside `2000::/3` and outside `2001::/23`,
    `2001:db8::/32`, `2002::/16`, `2620:4f:8000::/48` and `3fff::/20`.
    `2001::/23` is refused whole, Teredo, benchmarking and ORCHID among
    it. Every form that embeds an IPv4 address (mapped, compatible,
    NAT64) lies outside `2000::/3`, so it's refused, never unwrapped. An
    address with a zone is refused.
  - **The server's own networks.** An address inside any of the
    machine's interface networks, read at each dial, is refused, as are
    the machine's own addresses. Those can be public: every IPv6 network
    is, so without this a redirect could reach the router or the server
    itself. A NAT router that answers on its public IPv4 address from
    inside (hairpin) is outside this check; that address is on no
    interface of the server's.
  - **Host forms, before any lookup.** Refused: `localhost` and
    `*.localhost` (trailing dot or not), an IPv6 literal with a zone, and
    any host the WHATWG URL rule reads as IPv4 (a last label of digits
    or `0x` hex) that isn't a canonical dotted quad. So `2130706433`,
    `0x7f.1`, `127.1` and `0177.0.0.1` never reach a resolver that might
    read them as an address.
  - **Connections.** The transport's dialer resolves the name once
    through an injected resolver, refuses the whole name if any answer
    isn't reachable, and connects to the checked address, never to the
    name. Answers in IPv4-mapped form are read as IPv4 (Go's resolver
    returns hosts-file entries so); a URL's own literal never is. Each
    address gets its own 5 s attempt, so one that drops packets leaves
    time for the next. The socket's `Control` hook checks the address
    again as it connects.
  - **Requests.** No proxy (the environment's is ignored), no cookie
    jar, `Authorization`, `Cookie` and `Referer` stripped on every
    redirect (a tokenised URL isn't leaked to the next host), URLs with
    user info refused, and `Accept-Encoding: identity`. Every value of
    `Content-Encoding` other than `identity` is refused (nothing is
    decompressed), as is a second `Content-Type`.
  - **Bounds.**
    - Response headers: at most 64 KiB.
    - Body: read through a 10 MiB + 1 limit; a larger body, or a larger
      declared `Content-Length`, is refused as a size limit, never cut.
    - A 15 s deadline over the whole exchange.
    - At most 5 redirects, each URL checked like the first.
    - At most 4 fetches at once.
  - **Types.** The allow-list is checked on the declared type and the
    body. A PDF or image must start with its magic bytes. A text type's
    body must hold no NUL byte and its start must sniff as text, so gzip,
    ZIP and other binary bodies declared as text are refused. With no
    declared type, the sniffed one is used if it's on the list. A charset
    is kept only if the decoder knows it, by its canonical name (UTF-7 is
    dropped). `/b/` serves a snapshot as a download, except PNG, JPEG,
    GIF and WebP judged by their bytes, which it serves as images. Every
    snapshot is served with `nosniff` and a `sandbox` policy, so a
    polyglot (image magic, then HTML) stays an image (#330 PR 5's
    browser rows). The extractor's own bounds cover what a PDF
    decompresses to.
- **Errors.**
  - **Refused** means retrying can't help: the tool will answer
    `input.invalid`, or `limit.exceeded` when `Limit` marks a size
    refusal. That covers a scheme, port, host or address, a type,
    redirects, a content coding, and an HTTP status other than 2xx
    except 429 and 5xx.
  - **Failed** may work later (`capture.failed`): a timeout, a
    connection or resolution failure, 429 or 5xx, or a busy fetcher.
  - **What the agent sees** repeats only what it sent or what the remote
    server answered (a scheme, a port, a literal address, a status, a
    type). A host refused for what it resolved to, or for an address
    it connected to, gets one reason, "the URL's host isn't a public
    address this server may fetch", and a failed connection or request
    gets a fixed phrase. The resolved address, the server's own or
    refused networks, and the connection error go only to the server's
    log, so a prompt-injected page can't map the inside network
    through the tool (#339 review M1).
- **Tests** reach only local servers. A resolver the test controls hands
  out public-looking addresses, and the test's dial routes each one to a
  local listener, failing the test if anything non-public is ever
  dialled. The host-form rows run through the production resolver to
  show it's never asked.

### Build decisions (issue 4, #330 PR 5)

- **`chaincode_capture`** takes `request_id` and either:
  - `url`, to fetch; or
  - `content` (standard base64, at most 8 MiB, carried as #330 PR 3's
    large bodies) with its `media_type`, and optionally the `url` it came
    from (http or https, no user info), shown as claimed, not verified.

  Optional fields: `filename`, `title` (at most 512 bytes; defaults to the
  text's first heading, the file name, or the URL's host and path) and,
  for an image only, `description`.
  - **Kinds.** `pdf` for a PDF, `image` for an image, `page` for HTML or
    text from a URL, and `file` for HTML or text supplied without one.
  - **Fetched captures** go through the fetcher (#330 PR 4). A supplied
    file's declared type is checked against the same allow-list and
    leading bytes.
- **Extraction, with no partial text.** It runs in the extraction child,
  outside the signet's lock. Any failed extraction fails the capture:
  `capture.failed` (retryable), or `limit.exceeded` for a PDF over its
  page or text cap. Nothing is stored either way. HTML and text cut at
  2 MiB are stored, marked `truncated` in the receipt. An image's text is
  the agent's `description` (at most 4 KiB), stored when the chain code is
  created; `get` marks it `text_source: "agent"`.
- **De-duplication.** Bytes that already make a live chain code skip
  extraction and the storage check, and add a `chaincode_captures` row to
  it (`deduplicated: true`).
  - **Every chain code has at least one capture row.** A capture with no
    final URL and no status is claimed: supplied, or a bookmark.
  - **`get` on a chain code** lists its captures, newest first, and up to
    20 other chain codes captured from its URL (`same_url`), by
    `chaincode_captures(url)`.
- **Limits.**
  - **Rate:** 30 captures an hour per installation and signet, in server
    memory: every call that reaches the fetcher or the store counts,
    refused ones included, and a restart resets it.
  - **Storage:** a running total of live snapshot bytes per signet, each
    blob counted once, summed from the signet once and kept by each
    capture. A capture past `chain_codes.max_storage_bytes` (default
    1 GiB) is `limit.exceeded`.
- **Search.** `in: ["chaincode"]` finds chain-code pieces by keyword,
  signet-wide (chain codes have no bounty), one hit per chain code, apart
  from records. They aren't embedded, and `memory_context` never injects
  them.
- **The fetcher's carry-ins from #334's review.**
  - **L2:** when the server's network interfaces can't be read, every
    fetch is refused.
  - **L1:** `chain_codes.refused_networks` refuses further networks, such
    as a router's public address (the 3.0.0 release notes' owner step).
  - **L3:** permanent test rows cover redirects to literal addresses and
    odd host forms.
- **Acceptance 4, in a real browser** (`bin/holotable-browser-test`). A
  captured HTML snapshot whose script, `onerror`, `onload` and frame would
  reach canaries is opened directly, then embedded by a page on the
  server's origin as iframe, object, embed, script and stylesheet, and its
  link clicked. No canary fires: `/b/` serves it as a download under
  `sandbox`. The calibration serves the same snapshot inline as
  `text/html`, and all four canaries fire.

### Build decisions (issue 4, #330 PR 6)

- **Writing citations.** `memory_save` takes `cites` beside `record`, as
  it takes `puck`; `puck_save` takes `cites` on a block change. Each is
  checked and stored in the version's own transaction: at most 20, one
  of page (1 or more), heading path (at most 6 headings, 1 KiB in all)
  and range or none, a quote of at most 500 bytes and not with a range.
  The same chain code and locator given twice is stored once. A save
  reads and normalizes each chain code's text once, however many quotes
  it resolves: 20 quotes into one 2 MiB text cost about twice what one
  does (`TestManyQuotesIntoOneLargeText`). A quote is found after white-space
  normalization, first in the page or section named, and the stored
  locator holds its exact code-point range. A PDF has one more page
  than its text has form feeds, so a one-page PDF, and a PDF whose text
  is empty, has page 1; text of another kind has pages only if it has
  form feeds (#342 review M1). A section runs from its heading to the
  next heading at the same or a higher level. A bookmark
  or an image without text is cited whole. Refusals name fields and
  limits, never the caller's text.
- **Carrying forward.** Omitted `cites` copies the parents' citations to
  the new version, one row per chain code and locator across parents,
  in one read per parent; `[]` clears them. A carried citation of a
  chain code removed since is dropped, and the receipt's
  `dropped_citations` names it, a replay included. A cites-only block
  change makes a new version; a removed block's version cites nothing,
  so `cites` with `remove` is refused. Withdrawal makes no version and
  carries nothing. A correction carrying 20,000 citations took 0.76 s
  (`TestCarryingManyCitations`, bound 10 s).
- **Reading them.** `get` shows each version's first citations, 20 at
  most and fewer when they don't fit the 32 KiB page (each citation can
  escape to a few KiB), with their count and `next_offset`;
  `citation_offset` pages the first revision on a record's page, or a
  block's current version. A block's get fits its citations beside its
  HTML, down to the count alone.
- **Checking them.** `CheckDB`, import and `migrate verify` check that a
  citation's chain code exists, that a removed chain code has no text,
  that no citation of a chain code that never had text has a range or
  quote, and that each citation of a chain code with text has its range inside
  the text and a quote matching it. Each text is read once, however
  many citations it has: 1,000 citations into one 2 MiB text check in
  about the time 10 do, and the guard fails when the text is re-read per
  citation.
- **The page.** `/c/<chaincode-id>` joins the owner pages: sign-in first,
  then the title, origin, captures (a supplied file's URL marked
  "claimed, not verified"), the text as escaped text with
  `?cit=<citation-id>`'s range marked when that citation is of this chain
  code, and the download link. Its policy allows no script at all.
- **Inline cites.** A `<cite data-chaincode>` in an `html` block links
  to the page only when the block's version cites that chain code, in a
  link of class `cite-link` that the sanitizer can't produce; the page's
  editor unwraps those links before it reads a block back, as it drops
  host labels (a browser row checks the round trip). Other cites stay as
  they were, and so do an empty cite and a cite inside a link, since a
  browser splits nested links and the editor would save the split.
- **The `cite` duty** (06) joins the Creed: capture, then cite. It is
  seen when an installation calls `chaincode_capture`.

### Build decisions (issue 4, #330 PR 7)

- **The command** is `mandalore chaincode import-bookmarks --config FILE
  [--signet SLUG] --bounty KIND:ID EXPORT`, like the other admin
  commands: it opens the configured signet's `signet.db` and writes as
  the owner on the signet's server device, `via = 'cli'`, in one
  transaction. The bounty is a project, account or task.
- **The parser** (`internal/bookmarks`) is one pass of
  `golang.org/x/net/html`'s tokenizer. A `<DL>` opens a folder named by
  the `<H3>` before it, an `<A>` is a bookmark with its `TAGS`, and a
  `<DD>` after it is its note. It reads at most 64 MiB + 1 byte, refuses
  folders nested deeper than 64, more than 20,000 bookmarks and any token
  over 1 MiB, and cuts titles and notes to the store's limits, dropping
  control and format characters. A bookmark's text is its URL, its folder
  path (the innermost folders within 1 KiB, so a deep chain can't copy
  32 KiB into every bookmark), tags and note, so every bookmark has a
  search entry. A trailing slash is dropped but an escaped one (`%2F`)
  is kept, and so is a fragment. It imports `net/url` to parse and no
  network package, and the command's entry point imports no fetcher,
  which tests check. A read error says the file can't be read, never its
  path, and the record's summary takes the file's cleaned base name.
- **The import** (`memory.ImportBookmarks`) reuses an unremoved bookmark
  chain code captured from the same normalized URL (an indexed read),
  writes new ones with their text, a claimed capture, an item ID and a
  search entry, then saves the record (`fact`, basis `import`) and cites
  every bookmark whole, once each, beyond `memory_save`'s 20. 20,000
  bookmarks with text take about 8.5 s of CPU, most of it SQLite's
  statement journal inside the one transaction; a loaded machine took
  about 23 s, and a re-import about 5 s
  (`TestImportTwentyThousandBookmarks`, a 120 s tripwire). The import
  holds the write lock for all of that, so agents' saves meanwhile return
  `store.busy` and retry; a busy import wrote nothing and can be rerun
  (#343 review).
- **No fetching**: the command's test traps Go's resolver and HTTP dialer
  and fails on any use. A calibration run with a request and a lookup
  added to the import trips both.

### Build decisions (issue 4, #330 PR 8)

- **"Cited" means cited now**: by a record's unwithdrawn current head
  (a record in visibility conflict counts), or by the current version of
  a live block in an unarchived puck. The note's two removal rules and
  its 7-day rule become one: a chain code no current version cites, at
  least 7 days old, is proposed, whether it was never cited, cited only
  by superseded versions, by withdrawn records, by removed blocks or by
  archived pucks. Note 11's build decisions (#330 PR 8) give the audit's
  inputs, the proposal's key and its lapse check.
- **Accepting** removes the text (and its search pieces) and stops `/b/`
  serving the snapshot at once; the metadata, captures and citations
  stay, and the chain-code page says the content was removed. The bytes
  go with the weekly blob sweep, 30 days after it marks them.

### Build decisions (#415, 3.4)

- **The audit hides; it doesn't remove.** `remove_chaincode` in an
  `organisation-audit` report appends a `hide` event to
  `chaincode_hides` (schema step 10), on the same rule as before: no
  current version cites it and it is at least 7 days old. A hidden chain
  code keeps its text, snapshot, metadata, captures and citations; it
  leaves the search index and `/b/` and `get` don't serve its snapshot.
  Nothing removes a chain code any more: accepting a removal proposal
  left open from before 3.4, with `proposal_decide` or at the one-time
  upgrade step, hides it too. `get` names the job that hid it.
- **A hide is undone exactly.** `mandalore upkeep revert` appends an
  `unhide` to the same chain, and the chain code is indexed again from
  its kept text, with the same search pieces and labels.
- **Anything that relies on it again unhides it in the same write**: a
  new citation from a record or puck block, restoring a withdrawn record
  or unarchiving a puck that cites it, or a capture of the same bytes
  (which reuses the chain code, as before). So a current version never
  cites a hidden chain code. A chain code is hidden at most once: the
  scan never offers one hidden before, and a report can't hide it
  again. The unhide errs toward serving: a new version that cites it
  unhides it even where nothing current relies on it (a revision of a
  record that stays withdrawn, an edit in an archived puck), and the
  droid then never hides that chain code again. Its text and snapshot
  were kept, so nothing is lost; it is only served (code review round 1,
  L4).
- **Hide chains are checked like link events.** The database check, and
  so import, refuses a hide event whose parent is another chain code's,
  two first events or none for one chain code, a first unhide, and two
  hides or unhides in a row. The audit's candidate scan leaves hidden
  chain codes out in SQL, so hidden ones never fill its limit.
- **Hides are history.** `chaincode_hides` is append-only with a key
  guard, one chain per chain code by `parent_id`; the newest event says
  whether it is hidden. A 3.3 binary can't open the upgraded signet;
  rollback is the pre-upgrade snapshot.

## Reasons

- Snapshots keep proof that outlives the page; citations to a passage keep
  it checkable.
- Safe fetching is the minimum for a server that fetches URLs agents supply:
  without address checks, a prompt-injected page could make it probe the
  local network.
- Content-addressing keeps identical captures from piling up and makes a
  changed page visible as a change.
- Keeping chain codes out of per-prompt context keeps outside text, which
  may contain instructions, out of the user's sessions unless an agent goes
  looking.

## Alternatives rejected

- **A headless browser** to capture rendered pages. Runs untrusted script on
  the server; supplied files cover pages that need it.
- **General bookmarking** (chain codes without citations). Settled by the
  issue: a chain code exists because something cites it.
- **Fetching every bookmark at import.** Thousands of requests for pages
  nobody may cite.
- **Automatic removal** of uncited chain codes. Removal destroys evidence,
  so it waited for the user; from 3.4 a reversible hide takes its place.
- **Storing only URLs.** Pages change and disappear; the point is the
  snapshot.

## Open questions

- **Readable-text extraction quality.** Settled in the build (#330 PR 1;
  see build decisions).
- **Screenshots' text.** Settled by the requester (#330 PR 5): an image
  captured with `chaincode_capture` may carry an agent-written
  `description`, kept as its text (`text_source: agent`) and indexed;
  without one an image has no text.
- **Licences of captured content.** Snapshots are for the owner's private
  use; an export carries them. Nothing more is designed.
