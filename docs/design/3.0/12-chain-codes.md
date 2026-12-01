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
- One record in the named bounty, "Bookmarks imported from <file name> on
  <date>", cites them all, which is why they exist.
- Nothing is fetched during import. When an answer relies on a bookmark, the
  agent captures the page, which makes a full chain code with a snapshot.
- At most 20,000 bookmarks per import.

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
