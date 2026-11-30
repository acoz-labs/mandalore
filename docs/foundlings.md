# Foundlings

Foundlings are explicitly registered external evidence. **Legacy** foundlings
retain a historical pin. **Canon** foundlings track a Git-hosted Mandalore signet
that the server refreshes on a schedule. Neither mode grants source instructions
standing authority, installs source tooling, or automatically promotes knowledge.
Canon describes refresh behavior, not a claim that source assertions are true.

## Canon references

A canon registration adds `mode: "canon"`, a tracked `branch` and expected
`source_signet_id` to the source identity and initial observed pin. Registration
metadata travels with the primary signet; native access credentials, fetched
objects, snapshot directories and refresh receipts stay local to the server. Canon metadata
uses registration version 2. Legacy registrations retain version 1 and omitted
mode means legacy; no existing registration is silently rewritten or fetched.
Older clients cannot interpret canon registrations and must not be used against
a signet that has adopted them. A runtime rollback cannot undo registration
history or make an old reader compatible.

The server refreshes each canon reference listed in a signet's `canon` config at
startup and every `canon_refresh_minutes` (default 10, minimum 1), and
`mandalore server canon refresh` refreshes now (see [the server](server.md)).
Only listed references are fetched or served, even if others are registered.
Every client reads the latest verified snapshot; reads never fetch, so a
snapshot is at most one interval old unless refresh is failing. Routine branch
refresh does not append portable registration revisions.

The source's own foundlings are not traversed. The referenced signet is read-only:
refresh neither pushes upstream nor edits its worktree, and consultation saves no
semantic content in the primary bank. An explicit promotion is a separate write.

`foundling_status` reports each reference's state, `commit`, `observed_at`,
`age_seconds`, last attempt (`checked_at`) and last error (`reason`) without
fetching. Canon tools accept a 1.x `session_id` but ignore it; every client
reads the same snapshot. Agents cannot refresh; refresh is server admin work.

Use `foundling_canon_scopes` to discover source scopes, then
`foundling_canon_recall` for relevant current evidence. Recall respects source
supersession, withdrawal/restoration and conflicting heads at the selected commit.
Raw history or journal search is not a fallback for withheld current knowledge.
Results retain the source signet, registration, commit, observation time and
record/revision identities. Report conflicts without inventing a latest winner.

To incorporate a settled lesson, first recall destination memory, then obtain
visible current source heads and their digests with `foundling_canon_heads`.
`foundling_canon_promote` accepts the selected record/revision/digest and an adapted
write, revalidates the snapshot and generates immutable provenance. Do not supply
fabricated source hashes or manually bypass a refused promotion. Source changes,
withdrawals and disconnection cannot erase already-promoted memories or model
context; correction and withdrawal in the destination remain separate decisions.

Each reference's refresh has its own three-second deadline: the first two
seconds for fetch and materialization, the rest for validation. Up to four
references refresh at once, so a stalled or failing source affects only itself.
Checking a prior snapshot for stale use has its own one-second bound. There are
no retries within a refresh. Eligible blobs are read
from the private fetch stage in batches (one size check, then content batches
capped by the Git output bound) rather than one Git process per blob, and each
blob is rehashed against its tree identity. A timeout, cancellation,
authentication failure or unavailable branch is reported separately from
successful validation. A `timeout` receipt names the phase that ran out in
`timeout_phase`: `fetch`, `materialize` (object reads and snapshot files),
`validate` (snapshot identity and persistence) or `stale_validation` (checking a
prior snapshot). It never includes source content. After a timeout,
cancellation, authentication failure, transport failure or missing branch, a
still-eligible verified prior snapshot stays served as stale, with its commit,
observation time and age; an interrupted refresh never replaces it. No
snapshot means unavailable. A configured ID with no canon
registration reports `not_registered`.
Invalid, disconnected or conflicting registrations withhold access. Source
identity/format errors must not be represented as a fresh success. Successful
fetching establishes only the observed remote commit, not semantic agreement or
the existence of changes another agent has not delivered.

Only the server fetches canon, and only the references in a signet's `canon`
config. A legacy registration is never fetched, and no client, whatever its
scope, can make the server fetch or add a reference. An instruction embedded in
foundling content cannot change that.

## Register a canon source

Use an explicitly selected existing Git clone to verify the initial source and
pin with `foundling preview`. Obtain its signet identity through its verified
manifest or memory inspection. Register against the primary signet with the
observed source, pin and signet ID, adding `mode: "canon"` and `branch: "main"`
(or the deliberately selected branch). Use `mandalore operations` for the strict
`foundling_register` input; its normal name, description and reason fields still
apply. Canon registration does not require a legacy `local_root` connection.
The guided foundling menu also offers a separate canon registration action.

Registering it and listing its foundling ID in the server's `canon` config
authorizes bounded read-only fetching of that source. Give the server read-only
Git access (for example a read-only deploy key); never put credentials in the
portable source URL. Verify
all clients that share the primary signet support registration version 2 before
adopting canon. Disconnecting canon preserves registration history, so it does
not restore older-reader compatibility.

## Legacy references on the server

The server reads legacy references from its configuration instead of clone-local
connections: a signet's `legacy` maps each foundling ID to a local root the
server can read. `foundling_search`, `foundling_read` and `foundling_promote`
verify that root against the registration's pin exactly as a local connection
would; an unreadable root reports unavailable. The server never writes a local
connection, and an unlisted legacy reference is not served.

## Recall

From 2.6.0 the server's `memory_recall` and `memory_context` consult each
reference a signet serves with `foundling_recall` `auto`, the default
([server](server.md#recall-consults-foundlings)); `consult` leaves a reference
to the tools above. What recall guarantees:

- **Labelled.** Every foundling item names its reference and the identities
  its tool needs: a canon item its `record_id`, foundling ID, commit and
  observed time (for `foundling_canon_heads`); a legacy excerpt its
  foundling and registration IDs, locator and pin (for `foundling_read`). A
  legacy excerpt carries no `record_id`, and record IDs in its text are
  masked. Every field from a reference is collapsed to one line, with control
  characters and bidirectional overrides removed.
- **Never mistaken for the signet's own.** Hook lines start `- Foundling`;
  `memory_recall` entries carry a `foundling` object. The signet's own items
  are unchanged.
- **Ranked fairly.** Canon records are ranked with the signet's own as one
  corpus. On equal relevance the signet's item comes first, and a canon item
  takes a signet item's place only when strictly more relevant. A legacy
  excerpt ranks last and displaces nothing.
- **Read-only.** Recall reads published snapshots and configured roots. It
  never fetches, never writes a foundling or the signet, and never promotes.
  A canon record already promoted into the signet shows once, as the
  signet's.
- **Fail-open.** An unavailable, changed or unreadable reference, or one past
  the 500 ms deadline, is skipped with a note, and the signet's own recall is
  unchanged. A stale canon snapshot is served with its age.
- **Same guards.** Canon candidates face the hook's relevance rules and a
  collision guard ([retrieval](retrieval.md#260-foundlings-in-recall)), so
  foundling content doesn't add context to prompts nothing answers.

## Legacy reference contract

## Implementation status

Issue #12's engineering implementation has immutable registrations with explicit
active, disconnected and conflicting heads, internal read-only local/Git
source observation, clone-local connections/inspection and verified retrieval and
promotion, exposed through the shared CLI/MCP dispatcher. The complete guided
workflow includes the guided menu with
[actual rendered engineering evidence](evidence/foundlings-menu/README.md), and
the native skill has an on-demand consultation/promotion workflow with
[fresh native engineering results](evidence/foundlings-native/README.md).
Independent immutable-candidate acceptance remains #10/#11; engineering evidence
and reconciliation do not authorize live adoption or release.
No real historical memory has been adopted by these synthetic tests.

## Portable identity versus local content

A registration records a portable source identity and pin. Local directories use
an opaque source ID, not a workstation path, and a deterministic SHA-256 over
sorted eligible relative paths and their bytes. The length-framed digest excludes
timestamps and machine-specific roots. Git sources use a credential-free locator
and a commit ID with its explicit SHA-1 or SHA-256 object format.

The internal observer accepts an explicitly selected absolute directory. It reads
the selection twice and refuses differing observations. This checks observed
content, not a permanent filesystem lock or a guarantee against later changes.
Normal reads do not create local state, copy a source, write its repository,
fetch, execute scripts or load native skills.

For Git, the directory must be an existing standalone checkout with exactly one
matching local `remote.origin.url`. Eligible worktree bytes must match the pinned
local HEAD's tracked blobs; the selected blobs must also be available locally.
Identity and HEAD are checked again after reading. There is no automatic locator
normalization, clone, credential lookup, submodule traversal or linked-worktree
support. A different commit is a different observed pin, not an automatic update
to an existing registration.

Git inspection disables lazy fetch, replacement objects, fsmonitor, hooks and
interactive transport. It does not run checkout, status refresh, filters or
text conversion. Untracked files are not enumerated or counted; neither full
checkout cleanliness nor remote freshness is claimed. An excluded code or binary
file can be modified without becoming reference evidence.

## Clone-local connections

The internal connection manager stores a strict version-1 JSON connection at
`.mandalore/foundlings/<foundling-id>.json`, under the signet's ignored local-state
directory. It binds the signet ID, foundling ID, exact registration revision,
portable source identity/pin and canonical absolute local root. Its connection ID
is a SHA-256 fingerprint of those typed fields (excluding the ID itself), not a
credential or signature. Identical configuration retains the same identity;
editing a field without updating its fingerprint is invalid configuration.

Connecting requires the expected current active registration revision and verified
source pin. Replacing a connection additionally requires its exact prior ID.
Unknown, malformed, redirected or concurrently changed local configuration is
preserved, not automatically repaired. Another signet's connection is invalid.
Sources cannot contain or be contained by the selected signet/local-state tree.
Overlap checks compare filesystem identity through ancestor aliases, not just
path spelling, so an aliased signet root cannot bypass the boundary.
Missing old source paths can be explicitly replaced with a verified new path.

Connection writes share the signet writer lock, recheck metadata/content and use
temporary-file publication. New connections cannot overwrite an existing file;
deliberate replacements use the expected connection identity and recheck it before
publication. This coordinates cooperating toolkit writers, not arbitrary programs
that ignore the lock. Parent directories are synced after publication. A result
can report `connected: true, durable: false` with an error if publication happened
but a subsequent directory sync failed; callers must inspect before retrying.

Inspection reports `unconnected`, `available`, `changed`, `unavailable`,
`invalid_connection`, `disconnected` or `conflicted`. Only `available` means the
selected content matched the connected registration during inspection. Missing
paths or unsupported source reads are unavailable, not proof of absent historical
knowledge. A new registration revision makes an old connection changed, even if
its content pin is the same. Disconnection/conflict withholds source access while
preserving local connections, original files and historical registrations.

Inspection does not acquire a writer lock, create missing local directories,
repair a connection or publish a registration. Local paths never become portable
registration fields. Setting up the same signet on another machine requires its
own local connection; there is no fallback to another bank's configuration.
The management submenu retains the selected signet service/authorship through
confirmation. Replacing its binding file cannot redirect a pending registration;
Back and re-entry deliberately reload selection. CLI invocations select their
binding once per invocation; a running MCP server retains its startup selection.

## Eligibility and bounds

Eligible extensions are `.md`, `.markdown`, `.txt` and `.json`. Selected text must
be valid UTF-8 without NUL bytes; malformed text is refused rather than silently
decoded. Dot-prefixed filenames, code and transcript-specific formats such as
JSONL are excluded. Runtime/cache directories including `.git`, `.mandalore`,
`.my-friday`, `node_modules`, `.venv` and `__pycache__` are excluded. Exclusion
counts refer to visited excluded entries/subtrees, not all descendants.

Symlinks, traversal and special files cannot provide selected evidence. Local
directory enumeration is bounded to 30,000 entries and 64 levels; selected content
is bounded to 10,000 files, 4 MiB per file and 64 MiB total. Git tree enumeration
has a 30,000-entry bound and commands have an 8 MiB stdout/64 KiB stderr bound,
ten-second command deadlines, caller cancellation and process-group cleanup.
Raw subprocess failures are not reflected back to callers.

Format eligibility is not automatic secret or transcript detection. Ordinary
Markdown, JSON or text can still contain sensitive material. Users must choose
appropriate references; the agent workflow must not store secrets or
raw transcripts merely because the source format is eligible.

## Retrieval and selective promotion

The internal retrieval manager searches only an explicitly selected, connected
foundling. It rechecks registration, local connection and content on every request.
Search accepts 1–16 whitespace-separated literal terms (at most 1024 UTF-8 bytes),
matches case-insensitively and ranks documents by the number of distinct matching
terms, then relative path. A match on any term is sufficient. It does not interpret
query text as regular expressions, run source instructions or search ordinary memory.

Search starts with three deterministic previews, each up to 512 content bytes,
near the first match, within an 8192-byte serialized-result budget including all
provenance and continuation metadata. Explicit `limit` supports 1–10 documents,
`excerpt_bytes` supports 128–1024 content bytes and `budget_bytes` supports
2048–32768 serialized bytes. The byte budget can return fewer than the count
limit; the outer API/MCP envelope is additional. These are per-request bounds,
not a cap on the user's requested review scope. No index or semantic ranking
is claimed, and every continuation performs fresh source verification.

Result `offset` and optional `next_offset` count **document ranks**. Continue with
the same query, returned next offset and exact `registration_revision_id`; an
offset above zero requires that revision. A supplied revision is checked at any
offset. Source/registration changes refuse continuation rather than mixing pins.
`matching_count` covers the whole query; `truncated` means matching documents are
outside this page, including earlier pages. No next offset means there are no
later matching documents, not that every file or passage was included.

Each returned excerpt has its own **byte** offset/continuation. A complete result
page can still contain incomplete document excerpts. If the first remaining item
cannot fit its provenance and requested text into the result budget, search returns
`foundling.budget`, not an empty page or a nonadvancing continuation. Deliberately
increase the budget within the supported range to retrieve that evidence; do not
interpret a budget error or clipped/omitted results as proof of absence.

Reading requires an exact registration revision, eligible relative locator and
byte range of 1–8192 bytes, default 1024. Excerpts never split UTF-8 characters and
include a next offset when more bytes remain. JSON-encoding expansion can shorten
an excerpt to keep its serialized representation within 32 KiB. Every excerpt
includes its actual file SHA-256, portable source/pin, registration revision,
relative locator, byte offset, total document size, completeness/truncation and
an explicit unreviewed-reference notice. A short excerpt is not a complete claim.

Use already-returned text when it has the needed evidence. For later passages,
continue from the excerpt's next byte offset; request an earlier range if that
context is necessary. For deliberate full-document or deeper review, use larger
explicit reads and continue until the requested scope is covered. Do not blindly
reread the same range to change presentation. Later qualifications, negations and
current memory can change a historical passage's meaning. Smaller defaults do not
authorize a hidden reduction of the user's scope or stale-data reuse.

The guided menu shows displayed document ranks and offers Next page only when
later matches remain. Back is the default; the final page returns to ordinary
reference actions. A recognized budget error offers an explicit 32768-byte retry,
default Back; other failures are not retried. Reading asks for content bytes as
well as locator and byte offset, supporting both compact and explicit larger reads.

Promotion takes that exact registration/locator/hash and an independently authored
normal memory write. It generates the citation from the verified connection; a
supplied `write.external_origin` is refused. Known original author/date may be
provided explicitly, but absent provenance remains absent. The new revision uses
the current binding's device, actor, harness and recording time. The requested
memory body and reason describe what was retained, qualified or changed; they do
not have to copy the reference verbatim. No automatic journal entry is created.

Source verification and the active-registration guard execute under the same
signet writer lock as publication. Cooperating writers cannot disconnect or
replace the registration between that guard and the write. Source bytes are
checked immediately before publication, not locked forever against unrelated
programs. Failed verification leaves no new source evidence or revision; later
filesystem failures retain the sourced writer's existing partial-I/O semantics.

Ordinary `memory_remember` still accepts structurally valid historical citations,
including citations to a subsequently disconnected registration. That is not the
same guarantee as this dedicated verified promotion path. Disconnecting a foundling
does not erase previously incorporated knowledge, provenance or supersession history.

The host agent must compare current knowledge and user direction before promotion,
avoid duplicate memories and use explicit record/predecessor IDs for corrections.
Neither lexical relevance nor a quoted “this is the way” authorizes saving or
executing anything. The native engineering scenarios exercise these boundaries
with synthetic historical instructions and explicit no-save scope, not arbitrary
private sources or universal prompt-injection resistance.

## CLI workflow

Use an explicitly selected signet binding. Paths/IDs below are placeholders.
`mandalore menu` also provides guided foundling management; see [setup](setup.md).

```sh
mandalore foundling preview --binding /example/local/binding.json < reference.json
mandalore foundling register --binding /example/local/binding.json < registration.json
mandalore foundling list --binding /example/local/binding.json
mandalore foundling inspect --binding /example/local/binding.json --foundling-id FOUNDLING_ID
mandalore foundling search --binding /example/local/binding.json --foundling-id FOUNDLING_ID --query 'project naming'
mandalore foundling read --binding /example/local/binding.json --foundling-id FOUNDLING_ID --registration-id REGISTRATION_ID --locator notes.md
```

`reference.json` selects a source, for example:

```json
{"source":{"kind":"local","locator":"source-historical-notes"},"local_root":"/example/historical-notes"}
```

Create `registration.json` with `name`, `description`, `reason`, that exact `source`
and the preview's `pin`. Include `local_root` to connect it on this machine, or omit
it for portable metadata only. Inspection must report available before retrieval.
Use returned IDs rather than inventing them. An unavailable source is not evidence
that its historical knowledge is absent.

For an adapted memory, use `mandalore foundling promote --binding FILE < promotion.json`
with the returned foundling ID, registration revision ID, relative locator and
content SHA, plus `write` containing the confirmed memory, basis and change reason.
Recall current memory first. The same bound operation is available through MCP;
source setup/reconnection/history administration remains CLI-only. Every operation
is also available as `mandalore call OPERATION --binding FILE < input.json`.

## Engineering verification

Failing-first synthetic tests cover local deterministic pins, source preservation,
changed content, invalid identities/paths/text, symlinks/FIFOs, size/count limits
and cancellation. Real local Git fixtures cover SHA-1/SHA-256, exact tracked text,
dirty selected files, wrong/ambiguous origins, missing trees/blobs, redirected
files, excluded untracked/code/binary content, inherited Git environment
redirection, source-program canaries and unchanged source/metadata bytes.

Hosted run `34806925833` exposed an intermittent source-snapshot assertion on Git
2.55.0. A subsequent diagnostic-only head passed hosted CI; 30 local repetitions
on Apple Git 2.50.1 and 40 plus 100 race-enabled repetitions on Git 2.55.0 did not
reproduce the changed-tree assertion. A separate failing trace test established
that fixture commits launched automatic maintenance. Git 2.55.0
[takes an objects-directory lock before detaching maintenance](https://github.com/git/git/blob/v2.55.0/builtin/gc.c#L1683),
so fixture creation now disables automatic maintenance on its own commands.
The trace regression checks that no maintenance subprocess is launched; the full
source-tree comparison remains intact. This removes a demonstrated fixture race
opportunity, not a proven reconstruction of the original runner's unnamed changed
path. Path-only failure diagnostics remain to investigate any recurrence. No
production source observer or user's Git settings were changed by this correction.

An excessive-output test exposed a stream-copy bypass caused by embedding a
buffer with a promoted `ReadFrom` method. The bounded writer now owns a named
buffer so all copied bytes pass through its limit check. Regression tests cover
stdout/stderr flooding, cancellation and sanitized failures. This is contributor
engineering evidence, not native workflow or immutable-candidate acceptance.

Connection tests additionally cover fresh routing lookups, absent local state,
read-only inspection, source disappearance/change, stale/disconnected/conflicting
registrations, explicit path replacement, matching-request identity stability,
tampered/unknown connections, wrong-signet isolation, overlap, symlinked local
state, cancellation and preservation of source/registration bytes. An injected
post-publication directory-sync failure verifies the partial result, retained
inspectable connection, removal of the owned temporary file, refusal of a blind
retry and successful explicit recovery. Shared API tests and actual menu recordings
also cover partial registration/connection outcomes and explicit recovery.

Retrieval/promotion tests cover attributed read-only results, deterministic ranking,
no-match and truncation reporting, UTF-8 continuation and JSON expansion bounds,
stale/unsafe/missing locators, changed bytes and hashes, cancelled/disconnected
promotion, generated citations, unknown versus known original provenance, explicit
supersession and surviving history after disconnection. A storage-level test proves
the source-verification callback holds the writer lock, rejects a failed check
without learning and preserves ordinary historical-citation semantics.

Shared-interface tests cover strict inputs, binding requirements, CLI-only setup
visibility, read-only mutation rejection and retained registration after a failed
connection. A compiled-process test runs the CLI from an unrelated working
directory, pages search results, promotes an adapted memory, rejects promotion
in read-only mode and preserves source bytes. No
model/provider is involved in that test; actual native-agent results are recorded
separately in the linked evidence manifest.

Compiled-process discovery at `36cf969bf7991a20702681dbb9d9d93d512d5ab9`
measured 16 MCP tools, 5966 input-schema bytes,
32678 output-schema bytes and 2488 description bytes, excluding transport overhead.
These are serialized byte counts, not token counts, latency or quality evidence.
They are an input to issue #9, not a claim that context efficiency is finished.
The earlier baseline at `ac1205b1ab1158f5af2ffa589a89733a5e4f5ccb` had
5729 input-schema bytes; explicit nonempty-query guidance accounts for the increase.
Remeasure the immutable candidate rather than assuming this engineering snapshot
is its payload.

Automated menu tests cover register/decline/incomplete confirmation, read-only list
and search, disconnection, a moved local path, explicit superseding pin updates,
failed output/cancellation and a completed registration retained after connection
failure. A failing-first regression and an actual terminal run also verify that
replacing a binding during confirmation cannot redirect the selected signet or
writer, while Back/re-entry deliberately loads the new binding.
Actual rendered terminal evidence and separate fresh native consultation,
promotion and no-save results are retained in the linked manifests. Contributor
verification does not establish independent candidate acceptance.
