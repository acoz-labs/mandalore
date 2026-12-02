# 12. Chain codes

A chain code is a read-only snapshot of an outside source an answer relied
on (a web page, a file, a PDF, a screenshot) with its provenance, kept so
records and pucks can cite it. Agents capture one with `chaincode_capture`,
which fetches a URL safely or stores a supplied file, and cite a passage or
section of it. Chain codes are deduplicated by content, searchable on
request, never injected into prompts, and their content is removed, on the
user's acceptance of a proposal, when nothing cites them.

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
| Fetched page or file | 10 MiB fetched; 8 MiB supplied through the tool |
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
without a proposal accepted by the user.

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
    dropped). The served snapshot is a download whatever its type, and
    the extractor's own bounds cover what a PDF decompresses to.
- **Errors.**
  - **Refused** means retrying can't help: the tool will answer
    `input.invalid`, or `limit.exceeded` when `Limit` marks a size
    refusal. That covers a scheme, port, host or address, a type,
    redirects, a content coding, and an HTTP status other than 2xx
    except 429 and 5xx.
  - **Failed** may work later (`capture.failed`): a timeout, a
    connection or resolution failure, 429 or 5xx, or a busy fetcher.
- **Tests** reach only local servers. A resolver the test controls hands
  out public-looking addresses, and the test's dial routes each one to a
  local listener, failing the test if anything non-public is ever
  dialled. The host-form rows run through the production resolver to
  show it's never asked.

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
  so it waits for the user.
- **Storing only URLs.** Pages change and disappear; the point is the
  snapshot.

## Open questions

- **Readable-text extraction quality.** Which HTML main-content extractor
  and PDF text library, in pure Go? Choose in the build by testing on a
  synthetic set of pages.
- **Screenshots' text.** Images have no text unless an agent supplies a
  description. Should `chaincode_capture` accept one, indexed as the
  image's text?
- **Licences of captured content.** Snapshots are for the owner's private
  use; an export carries them. Nothing more is designed.
