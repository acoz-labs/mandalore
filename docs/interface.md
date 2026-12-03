# CLI and operation catalog

Mandalore 2.0 serves agents only through the [server](server.md)
(`mandalore serve`), which takes its tools from this catalog by scope. The 1.x
stdio MCP server, native lifecycle hooks, 1.x session transport, the
save-and-sync tools and the 1.x connection installers are gone from the build;
Git history keeps them.

The development CLI uses one typed operation dispatcher. It does
not supply a model, replace native agent identity, discover memory from cwd,
or discover permission from conversation text. Default administrative
CLI calls retain their declared local/network effects. The
[guided menu](setup.md) delegates to these same operations. Explicit Git work is
described in [synchronization](synchronization.md). Exact-candidate/release
acceptance and publication are recorded for [v1.0.0](releases/1.0.0.md).
No live migration is implied.

## Explicit withdrawal, restoration and format upgrades

Development format2 adds `memory_withheld`, `memory_visibility_history`,
`memory_withdraw` and
`memory_restore` to the shared CLI and server contract (over MCP since 3.0,
visibility history is read with `get`). Ordinary format1 use remains
supported. These operations do not automatically upgrade a bank.

For explicit historical inspection/restoration when the ID is unknown,
`memory_withheld` returns only record IDs, scopes, kinds and visibility states.
It includes withdrawn, visibility-conflicted and unreviewed-content records,
never visible records or ordinary content conflicts. Like recall, omitted scope
selects only bank-wide memory; discover stored scope IDs before selecting others.
An optional query (up to 2048 bytes) matches case-insensitive substrings for all
whitespace-separated terms within one current structural head's summary/record
ID, not bodies or superseded summaries. Empty query lists that scope's withheld
records. Results sort by record ID, with default limit 5, maximum 50 and a 32 KiB
page ceiling. Page offsets can shift after writes. This is intentional historical
routing, not a fallback for ordinary empty recall; use content/visibility history
to inspect candidates and fresh heads before deciding. Human equivalent:
`mandalore memory withheld --query TEXT --scope-kind KIND --scope-id ID`.

```sh
mandalore memory visibility-history --binding /example/binding.json --record-id record-example
mandalore memory withdraw --binding /example/binding.json < reviewed-heads.json
mandalore memory restore --binding /example/binding.json < reviewed-heads.json
```

Mutation input contains `record_id`, explicit `expected_content_heads` and
`expected_visibility_heads` arrays, and a `reason`. Read visibility history first;
the supplied heads must still match under the writer lock. Each head list is
bounded to 256 IDs and the reason to 4096 bytes. An empty visibility list must be
supplied explicitly. Stale decisions fail with `memory.stale_heads`, not an
automatic retry or timestamp winner. Through the CLI these are
non-idempotent saves; over MCP (3.0) they also take a `request_id`, and a
retry returns the first receipt. CLI calls
save locally; through the server, the server backs them up. Read-only rejects
them before decoding. The receipt distinguishes event identity, resulting
visibility, confirmed local durability and whether publication may have occurred. Partial or
cancelled writes retain `error.visibility_result`; inspect the exact event before
retrying. Only these two MCP tools advertise the additional error receipt schema.

Withdrawal preserves content, provenance and Git history. It does not delete
journals or source references, revoke offline copies, or remove already-read
model context. Restore resolves the selected visibility heads, not conflicting
content revisions. History (`get` over MCP, `mandalore memory history` in
the CLI) still exposes historical content; visibility
history supplies the separate decisions and their provenance, paged under a
32 KiB result bound. Neither kind of history is automatically current guidance.

Upgrade maintenance is CLI-only and takes explicit JSON, without `--binding`:

```sh
mandalore call signet_upgrade_preview < explicit-binding.json
mandalore call signet_upgrade_apply < reviewed-upgrade.json
mandalore call signet_upgrade_recover < reviewed-upgrade.json
```

Preview input is `{"binding_path":"/example/binding.json"}`. Apply/recover input
contains the exact returned `plan` and `stopped_writers: true`, acknowledging that
affected writers are stopped. Inspect the effects before applying: older clients
refuse format2. Preview requires a valid clean format1 Git checkpoint and does
not checkpoint or fetch. Activation retains the same bank/repository and private
recovery preparation, publishes upgrade evidence and atomically changes the
manifest. It does not checkpoint or deliver; those are separate operations.
Partial failures retain `error.upgrade_result`. Recovery requires the original
pins and existing preparation; it does not start an absent upgrade, downgrade,
delete evidence or automatically roll back. Changed binding/source/HEAD requires
inspection. A format1 clone seeing a format2 remote reports `upgrade-required`;
explicitly upgrade the local clone before requesting synchronization again.

Runtime installation and bank upgrade remain separate. The released 1.1.0
installer accepts only format1 compatibility declarations, so its built-in
release updater cannot accept a release declaring formats1/2. For that runtime
transition, use the reviewed release bootstrap or its verified platform binary
to open the new installer's preview. Do not weaken the old verifier or alter an
immutable release. Installing the new runtime still does not upgrade a bank or
refresh an already-open native connection automatically.

## Retention review without expiry or deletion

`retention_preview` is a typed CLI-only, read-only operation. It has no apply
counterpart and does not withdraw records, expire anything, initialize Git,
checkpoint or synchronize. Supply an explicit binding inside JSON, not a
`--binding` flag or ambient default:

```sh
mandalore call retention_preview --read-only < review.json
```

```json
{
  "binding_path": "/example/binding.json",
  "selection": {"record_ids": ["record-example"]},
  "policy": {
    "id": "policy-review",
    "visibility": "any",
    "age": {"timestamp": "recorded_at", "before": "2026-01-01T00:00:00Z"}
  }
}
```

Selection requires record IDs, exact stored scopes, or separately named journal
IDs. There is no implicit whole-bank selection or record-to-journal inference.
Limits are 128 records after scope expansion, 16 scope selectors, 128 journal
IDs, and 32 KiB for the complete result. Unknown/duplicate selectors and oversized
results are refused rather than silently truncated. Source reads reuse the bounded
128 MiB portable snapshot reader and recheck its digest and pinned binding.

Policy requires an identifier and `visibility` of `any` or `withheld`. Optional
`age` requires an absolute RFC3339 cutoff and `timestamp` of `recorded_at`,
`effective_from`, or `last_verified_at`. Every structural current content head,
including future-effective and conflicting heads, must strictly precede the
cutoff; equality is not a match. Missing verification timestamps are reported as
`timestamp-missing`, never guessed. No current clock or default TTL is involved.

Visibility filtering applies only to records. Explicit journals remain separate;
only `recorded_at` is applicable to them, and another age field yields
`timestamp-not-applicable`. With no age rule, an explicitly selected journal
matches independently of record visibility.

The result pins source identity/data digest, binding bytes, selection and policy.
It reports selected IDs, match reasons, visibility/current heads, revision/source
IDs, shared source references and known foundling/registration IDs. It excludes
bodies, summaries, decision reasons, authorship and external locators. Metadata is
still sensitive. Foundling relationships are historical attribution, not a check
of external availability. Git history, external originals, offline copies and
prior model context persist; unmodeled relationships are not inferred. This is a
review report, not authority to erase data or an atomic snapshot against arbitrary
external filesystem changes.

## MCP result presentation

The server returns each tool's complete envelope in `structuredContent` and as a
JSON text block for client compatibility. `isError` agrees with the envelope's
`ok` flag. Keep both wire representations. `memory_context` is the exception: it
returns only the hook output as text (see [the server](server.md#tools)). Do not
retry an operation merely to render its receipt differently.

The 1.x memory skill also told agents in raw code-mode wrappers how to print one
envelope; the 2.0 skill has no such guidance. The
[synthetic presentation checks](evidence/mcp-rendering/README.md) are 1.x
engineering history.

`mandalore version` is read-only and does not need a signet binding. It reports
the runtime version, source commit (empty for an unstamped development build),
actual Go version, OS/architecture, protocol, and supported signet read/write
schema versions.
These declarations support verification; they are not publisher authentication or
proof that the binary has passed independent acceptance. See
[candidate builds](development.md#local-distribution-candidates).

## Read-only release inspection

```sh
mandalore release inspect --candidate /example/candidate --read-only
mandalore release inspect --read-only
```

The first command checks all files in an explicitly selected local candidate,
without executing them or contacting a provider. The second checks the official
latest stable release when one exists. Use `--version VERSION` for an explicit
published version, including a prerelease. `--candidate` and `--version` are
mutually exclusive. An absent selected release reports `release.unavailable`,
not a fabricated update. Public [v1.0.0](releases/1.0.0.md) is available.

Agents can use the equivalent typed `release_inspect` operation with
`{"candidate":"/example/candidate"}` or `{"version":"1.0.0"}` as structured
stdin. It is advertised as CLI-only, unbound, read-only and potentially networked;
it is not listed or callable through memory MCP and adds no memory-tool schema.
An invalid or absent memory binding does not affect release inspection.

The result distinguishes local byte/content verification from published-release
inspection. Published inspection checks the official immutable release ID, exact
tag commit, manifest/checksum bytes and GitHub asset IDs/sizes/digests. It does
not claim that every executable was downloaded or run. Standalone asset downloads recheck
the pinned release ID and exact inspection before accepting matching bytes;
`latest` is not reselected silently. None of these checks installs a runtime,
activates a native connection, writes memory or establishes independent acceptance.

Only public HTTPS GitHub API/release hosts are used, with bounded redirects,
headers, responses and timeouts. No GitHub CLI login, provider token or cookies
are borrowed. Unavailable, incompatible, mutable, corrupt or rate-limited releases
fail visibly; local candidate inspection remains available offline.

Current-source builds distinguish supported quota refusals as
`release.rate_limited`, with `error.release_retry` containing `http_status`,
`kind` (`primary` or `unspecified`), and optional `retry_after_seconds` and
`reset_at` (UTC RFC3339). This is post-v1.0.0 behavior, not a change to the
published immutable release. A 429 indicates rate limiting; a 403 requires
validated remaining-zero or Retry-After evidence. Reset alone is insufficient.
Ordinary refusal remains `release.failed`; unavailable/cancel codes are unchanged.

Advice uses only bounded, single-valued numeric response headers. Malformed,
duplicate, overflowing, stale or more-than-24-hour timing is omitted, not
clamped. Retry-After accepts seconds, not HTTP-date syntax. Timing is advisory:
wait until all reported limits have passed before an explicit retry, which may
still fail. No automatic retry, credential fallback or quota polling occurs.
Provider bodies and raw headers/URLs are never included. Installation effects
come from `release_result` and the existing write/inspect flags, not HTTP status.
These administration-only details do not inflate memory MCP tool schemas.

## Read-only CLI installation planning

```sh
mandalore release plan --candidate /example/candidate --prefix /example/tools --read-only
mandalore release plan --version 1.0.0 --prefix /example/tools --read-only
```

`release_plan` is the equivalent typed, CLI-only operation. Its input is
`{"candidate":"/example/candidate","prefix":"/example/tools"}`. Prefix is
required for this machine-readable preview; select at most one candidate directory,
published version or retained manifest SHA-256 (`--retained SHA256`). Omitting all
three selects the latest stable published release and pins its exact release ID,
version, manifest and asset identities in the plan. No binary is downloaded or run
by published planning. Local planning verifies the complete candidate bytes.
Neither interface requires a signet binding or adds a tool to memory MCP.

The plan names the current machine's exact target, executable and plugin digests,
launcher, retained runtime, observed directory identities and current receipt/target.
It describes CLI-only effects: memory connections, signets, credentials and shell
settings remain unchanged. Local byte verification is not publisher authentication;
choosing a local source for later execution requires trusting that source.

The selected prefix may resolve an explicit alias, such as macOS `/tmp`. Managed
descendants must be real directories owned by the current user, not writable by
other users. Only `PREFIX/bin/mandalore` and `PREFIX/lib/mandalore` are in scope;
the rest of the prefix is not owned by Mandalore. A pre-existing launcher must
match a valid ownership receipt and the verified retained target. Regular files,
foreign/dangling links, redirected managed directories, edited retained bytes,
unrecognized state and pending activation are refused without writing anything.

Retained selection verifies a compatible manifest and platform binary beneath
`PREFIX/lib/mandalore/releases/sha256-MANIFEST/OS_ARCH/`. A serialized plan is not
proof that its observations remain current or authorization to change connections.
Activation is a separate explicit operation described below. The interactive
equivalent is [the guided release journey](#guided-cli-installation).

## Apply a reviewed CLI installation

```sh
mandalore release plan --candidate /example/candidate --prefix /example/tools > reviewed-plan.json
mandalore release apply < reviewed-plan.json
```

Review the exact source, destinations and effects before applying. Human CLI apply
accepts its own successful plan envelope or a raw plan object; typed
`release_apply` accepts the raw object. `--read-only` refuses apply before reading
stdin. Plan input is bounded at 32 KiB (64 KiB for the human envelope); planning
refuses a result too large for the typed input budget. These administrative
operations and their error details stay out of the bound memory MCP.

Apply rechecks the source and destination, stages and hashes the selected bytes,
and verifies the actual executable's Go build settings and native `version`
response against the manifest. The version probe runs with a minimal environment,
no inherited home, memory binding or provider credentials, a 15-second deadline
and a 16 KiB output limit. This is execution of the explicitly trusted selected
source, not a sandbox or independent publisher approval. Staged bytes are checked
again after the probe. Current-source builds reuse original manifest bytes from
the same live apply preflight and hash the selected binary against its verified
asset identity. The original serialized preview cannot supply those bytes.
Apply still refreshes the entire source and destination after staging and the
probe, before destination changes. An unavailable/corrupt payload does not
activate anything. No verified data is cached across commands or callers.

Installation writers coordinate with a persistent file lock in their owned state.
An initial state tree is assembled privately and published without replacing an
existing directory. Updates retain content-keyed runtime directories and switch
only the verified launcher. Files and affected directories are synchronized around
atomic publication. Existing runtimes are not removed, and neither PATH nor native
memory connections are changed. These guards coordinate installers and reject
observed foreign paths; they are not a security boundary against a malicious
process running as the same user.

Results expose the phase, exact plan digest, launcher/runtime, previous runtime,
pending record if present, destination changes and unchanged connections. Errors
include `release_result`; successful cleanup is required for `installed: true`.
Do not infer success solely from a launcher that already points at the new binary.
CLI success also does not imply any native connection was updated.

An interrupted activation retains `PREFIX/lib/mandalore/pending.json`, with the
exact reviewed plan, previous receipt bytes and observed directory identities.
After inspecting that record and resolving the reported problem, the human CLI
can read it directly using the original Mandalore executable:

```sh
mandalore release apply < /example/tools/lib/mandalore/pending.json
```

The menu quotes its exact pending path and prints the command without hard line
breaks, indentation or color escapes. Select the whole logical line even when a
terminal visually wraps it; do not reconstruct a command from wrapped receipt
fields. Control-bearing or invalid display text is suppressed, not sanitized into
a different command. Typed receipts remain the automation source of truth.

This extracts only its exact digest-matching reviewed plan; apply independently
re-reads the current pending record and performs the existing ownership checks.
Do not use a partially activated launcher or edit the record to force a retry.
Pending input is bounded at 256 KiB; the extracted plan still obeys the 32 KiB
typed-operation limit. No extra memory MCP operation or parser dependency is added.

Reapplying that **same plan** can finish only if the retained bytes, directories,
launcher and receipt still match an expected old/new state. Recovery refuses
foreign or conflicting files, missing/corrupt runtime bytes and a different plan.
It does not guess ownership or roll back memory. A completed exact-plan replay
is recognized by the final receipt and verified runtime and performs no writes.
If staging stopped before a pending record was published, inspect a fresh plan;
new directories or a retained target can make the original preview stale.

To roll back the CLI, select the older retained **manifest SHA-256**, review the
new plan and apply it through the same interface:

```sh
mandalore release plan --retained MANIFEST_SHA256 --prefix /example/tools > rollback-plan.json
mandalore release apply < rollback-plan.json
```

Only compatible declared protocol/schema and the current platform are accepted.
The newer runtime stays retained. No signet data is rewritten, and a CLI rollback
does not by itself roll back a separately installed native connection.

## Guided CLI installation

```sh
mandalore release install --candidate /example/candidate --prefix /example/tools
mandalore release install --version 1.0.0 --prefix /example/tools --plain
```

This uses the same `release_plan` and `release_apply` contracts, with a readable
preview and default-No confirmation. The main menu also offers published versions,
explicit local candidates and retained runtimes. Without `--prefix`, it asks for a
user-owned destination, defaulting to the user's `.local` directory. It never edits
PATH or shell configuration. `--read-only` refuses the journey before reading input;
use inspect/plan instead. EOF, Back and cancellation stop subsequent steps without
undoing an installation already completed.

Agents do not need to drive menu keys: use the typed release operations. This adds
no memory MCP tools. An interrupted CLI activation is
still recovered by reapplying its saved exact plan as described above, not by
selecting a different release in the menu.

## Try a synthetic signet

Build with the pinned toolchain:

```sh
mise exec go@1.26.11 -- go build -o ./mandalore ./cmd/mandalore
./mandalore --help
./mandalore operations
```

Use new, explicit paths of your choosing; the following are placeholders, not
existing configuration:

```sh
./mandalore signet create --repository /example/signet --name Example --device-label Test
./mandalore signet bind --repository /example/signet --binding /example/local/binding.json --device-label Test --actor Example
./mandalore memory inspect --binding /example/local/binding.json
./mandalore memory remember --binding /example/local/binding.json < confirmed-memory.json
./mandalore memory recall --binding /example/local/binding.json --query project
```

`confirmed-memory.json` can contain:

```json
{"kind":"fact","summary":"Fictional project","body":"The project is Copper Finch.","basis":"user-direction","reason":"The user confirmed this name."}
```

Record prose enters through structured stdin, not shell interpolation. Do not
store secrets or raw transcripts. A correction supplies the returned `record_id`
and the predecessor revision ID in `supersedes`, plus a new body and reason.
`memory history --record-id ID` preserves original and correction provenance.
Omitting scope means only this signet's global scope, not every project; use
`memory scopes` to discover stored IDs before selecting a project/account/task
when the relevant ID has not already been discovered. Reusing a known ID routes
a fresh recall, not a cached answer. Recall defaults to five hits and an 8192-byte
result budget; increase these only when needed. See [retrieval](retrieval.md) for
lexical limits, completeness/conflict semantics and measured scale behavior.

Topics (bounties) are named project, account or task scopes; the
[server guide](server.md#topics-bounties) describes them. The CLI reaches the
same operations: `memory scopes --query TEXT`, `memory journal --scope-kind
KIND --scope-id ID`, and `memory prime` and `memory name-scope` with JSON on
stdin, for example:

```sh
./mandalore memory name-scope --binding /example/local/binding.json < topic.json
./mandalore memory prime --binding /example/local/binding.json <<<'{"scope":{"kind":"project","id":"copper-finch"}}'
```

where `topic.json` is
`{"scope":{"kind":"project","id":"copper-finch"},"name":"Copper Finch","description":"The fictional Copper Finch project.","reason":"The user named this topic."}`.
A journal entry joins a topic with `"scope"` in its `memory journal-append`
input. The CLI forms have no `request_id`; only the server's tools do.

A misfiled record moves to another scope with `memory move` (2.3.0), which
keeps its `record_id`, kind, content and history; the
[server guide](server.md#moving-a-record) describes the rules. Its input is
the `move` object of the server tool, for example:

```sh
./mandalore memory move --binding /example/local/binding.json < move.json
```

where `move.json` is
`{"record_id":"record-example","scope":{"kind":"project","id":"example-y"},"expected_content_heads":["revision-example"],"expected_move_heads":[],"reason":"Filed under the wrong project."}`.
The receipt adds `scope` and `moved` to `durable_locally` and
`synchronization`. `memory history` output gains `scope`, `move_heads`,
`move_count` and `moves` on every record from 2.3.0, moved or not; a
revision's own `scope` is where the record was saved.

## SQLite signets (3.0, in progress on `main`, not released)

Mandalore 3.0 keeps each signet in one SQLite database, `signet.db`
([design](design/3.0/README.md)), and the [server](server.md) serves only
that. Two commands create and check one. Their names avoid the 2.x
`signet create`, which still makes a Git checkout; the 3.0.0 release renames
them. The local commands for Git checkouts (`signet create` and `bind`,
`memory` and `call` with a binding, the menu, export preview, retention
review, the format upgrade and the 1.x conversion) are unchanged and act only
on checkouts. A 3.0 server refuses a checkout until it is migrated with
`mandalore migrate from-2x`.

- `mandalore signet create-db --to FILE --name NAME --device-label LABEL`
  creates an empty signet with a new server device and prints its signet ID,
  device ID and path. It refuses an existing file. Name it as a signet's
  `database` in the server configuration and the server serves it.
- A signet.db with an older schema upgrades in place, after a snapshot
  beside it, the first time this binary opens it for writing:
  `mandalore serve` does at start. Until then the read-only commands
  (`signet check`, `signet export`) refuse it and say so. Schemas 2 (#301)
  and 3 (#312, for pucks and to-dos) add indexes only. Schema 7 (#366)
  drops the to-do tables: to-dos aren't part of 3.0, so any `todos` puck
  block still current gets a removal version and the to-do search pieces
  go.
- `mandalore signet check FILE` checks a signet without changing it:
  SQLite's integrity and foreign-key checks, the 2.x validation of every
  record, source, device, registration, label and journal entry, and the
  derived `record_state` and `item_ids` rebuilt from history and compared.
  A failed check exits nonzero with code `signet.check_failed` and lists
  what disagreed.
- `mandalore signet export FILE --out ARCHIVE` writes the signet at `FILE` to
  a new portable archive, from one consistent snapshot, so it can run beside
  the server. `mandalore signet import ARCHIVE --into DIR` loads one into a
  new `DIR/signet.db`, checking every hash and count, and never merges into an
  existing signet. Both print the signet ID and each table's row count; the
  format, and what it leaves out, is in [the export format](signet-export-format.md).
  Export first runs the whole-graph check and reports it as `validation`
  (`clean`, or `failed; run mandalore signet check on the signet`), but always
  writes the archive. Import refuses an archive whose graph fails validation
  with `signet.import_failed`.

Migration from 2.x:

- `mandalore migrate from-2x --config FILE --slug SLUG --to DIR
  [--no-remote-check REASON]` migrates one signet of a stopped 2.x
  server into `DIR/signets/SLUG/signet.db`, and its server state into
  `DIR/server.db`. It writes nothing in 2.x: it reads the checkout's
  pinned `HEAD` commit through Git with optional locks off, and it probes
  the 2.x locks without creating them. Its preflight refuses a running
  2.x server (anything answering on its `listen` address), a write in
  progress, a dirty checkout or one not on `main`, format 1, pending write
  intents, an unpushed backup, and a remote `main` that differs from
  `HEAD`. `--no-remote-check REASON` skips only the last of these, and
  the reason is recorded in the receipt. Every file is kept verbatim in
  the signet, and the result is verified against the 2.x reader before
  the migration counts as done. A failed migration leaves its
  `signet.db` for inspection; remove it to rerun. Migrate every signet of
  a server within one stop of it, into the same `DIR`, and use `DIR` as the
  3.0 server's `state_dir` ([Moving from 2.x](server.md#moving-from-2x)).
  The server refuses a signet whose latest migration isn't verified.
- `mandalore migrate verify DIR` re-runs that verification for every
  migrated signet under `DIR`, from the archived files, without changing
  anything or needing the 2.x checkout.

Backup and restore read the `backup` section of the server configuration
([Backup](server.md#backup)); the server runs the backup itself:

- `mandalore backup restore --config FILE --stream NAME --to DIR [--at TIME]
  [--destination NAME] [--max-object BYTES]` restores a stream (a signet
  slug, or `server`) into `DIR/NAME.db`. It verifies every object's
  signature, place and chain, refuses a gap or a tampered object while naming
  the last verified point, and reports the point it reached. It refuses an
  object above the live bound (twice the live database plus 64 MiB, at most
  8 GiB; 8 GiB with no live database) before reading it; `--max-object`
  raises that bound to the given number of bytes and never lowers it. It
  needs the age identity from the environment variable the configuration
  names, but not the signing key.
- `mandalore backup drill --config FILE --stream NAME [--destination NAME]
  [--max-object BYTES]` restores the latest point into a private temporary
  directory, checks it, compares it with the live database the configuration
  names (`server.db` for `server`), records the result in `upkeep.db` (its
  health and `last_drill`), and deletes the copy. It refuses an object above
  the same live bound as restore; `--max-object` raises it the same way. The
  server's scheduled drill always uses the live bound.

A SQLite signet keeps machine-local state (foundling connections and canon
snapshots) in a directory beside it, `signet.db.local`, which a serving
process creates on first open.

## The 3.0 MCP tools (in progress on `main`, not released)

From #296 PR 6b the server serves only the 3.0 memory tools over MCP
([the design](design/3.0/05-mcp-surface.md)); the 2.x memory tools remain
local CLI commands (`mandalore memory …` and `mandalore call`) until the
3.0.0 release:

| Tool | Grant | Does |
| --- | --- | --- |
| `search` | read | Hybrid ranked search of one scope's records (signet-wide when omitted), with conflicts apart; `in: ["journal"]` adds journal entries, newest first for an empty query; `"puck"` adds puck text, with each puck's link |
| `get` | read | A record (revisions, moves, visibility decisions and current heads), a journal entry, a puck (blocks with their versions, takeaways, link) or a puck block (a board's elements, paged, with its `seq`) by ID; an ID two items share needs `type` Each version shows its first 20 citations and their count; `citation_offset` pages the first revision's, or a block's. |
| `bounty_list` | read | Bounties and other scopes, with names, descriptions and counts (2.x's `memory_scopes`) |
| `bounty_prime` | read | What a session needs to start on a bounty (2.x's `memory_prime`), with its open upkeep `proposals`, its `pucks` and its `attachments` |
| `puck_render` | read | A puck's board, freehand marks included, as a PNG image beside its receipt (at most `max_side` pixels a side, default 1,600) or as SVG text if it fits a tool result |
| `memory_context` | read | Context for `session-start` (or 2.x's `start`), `prompt` and `pre-compact`; `shape` `hook-json` (the default) or `text`; `bounty` and `creed_version` accepted. A session start begins with notices: one line per failing check, one for all warnings, a one-time line when a reported check recovers, the Creed-change line while `creed_version` is older than the server's, and once a day a pointer to the Creed for a harness that sends no version. A session's first prompt (with a `session` ID) also carries that session-start block when the session hasn't had a `session-start` answer; a session start's text is at most 4,096 bytes, notices first |
| `creed_get` | read | The Creed: `creed_version`, `revision`, the Markdown text and the duties as JSON. The resource `mandalore://creed` holds the same text |
| `signet_status` | read | This signet's and the server's health checks with their worst state, backup, the embedder (`up`, `down`, `refused` or `off`), adoption sources, the vector queue and the droid's jobs and open proposals, and the calling installation's fit over 14 days: duties seen and missing, the Creed version it reported, calls and errors by tool; and when it last saw each duty, and whether a first prompt carried the session-start block |
| `memory_save` | read-write | Save or correct a record (2.x's `memory_remember`); new records and revisions get `rec-` and `rev-` IDs; `puck` links a takeaway to the puck it came from; `cites` cites chain codes, at most 20, by page, heading path, range or whole, with a quote checked against the text (omitted, a correction keeps its parents' citations; `[]` clears them; the receipt's `dropped_citations` names any removed since) |
| `puck_save` | read-write | Create a puck (a page in a bounty) or change its title, archive state or blocks (`html`, sanitized on save; `record`; `board`, an Excalidraw scene merged by element version with `base_seq`, whole or `partial`), returning the page link; a stale block is `item.stale` A block change takes `cites` as `memory_save` does. |
| `attachment_save` | read-write | Add a bounty's working file (`content` as standard base64), or change its name, note or content, or archive it, with its `base_version`; text is extracted from HTML, PDF and text types for search, and the receipt says whether it was; a stale one is `item.stale` |
| `chaincode_capture` | read-write | Keep a snapshot an answer relies on as a chain code: fetch a public URL, or store a supplied file (`content` as base64, `media_type`, and the `url` it came from, shown as claimed); an image takes an agent-written `description` as its text. The same bytes join the existing chain code. 30 an hour per installation; `capture.failed` (retryable) when a fetch or extraction fails |
| `journal_add` | read-write | Add a journal entry (2.x's `memory_journal_append`) |
| `bounty_save` | read-write | Name a bounty or revise its name (2.x's `memory_name_scope`) |
| `memory_move`, `memory_withdraw`, `memory_restore` | read-write | As in 2.x, with heads from `get`; `memory_withdraw` and `memory_restore` now take a `request_id`, and a retry returns the first receipt |
| `proposal_decide` | read-write, agents | Record the user's answer to an upkeep proposal: `accept` applies its action as the agent's write (the proposal ID in the change reason), `decline` closes it. Deciding again the same way returns the decision; a proposal whose record changed lapses |
| `droid_claim`, `droid_report` | read-write, the droid only | Claim one upkeep job, and report its actions at once ([the droid](server.md#the-droid)) |

A session start that names its `bounty` also gets a line for that
bounty's open upkeep proposals, and one for the signet-wide ones.

The 3.0 writes record no transport session, take a `request_id` and
return 2.x's receipts and error codes.

The server instructions are under 600 bytes: what Mandalore is, that
memory is evidence, the Creed's version and a pointer to `creed_get`
([the Creed](design/3.0/06-creed-and-armorer.md)). The Creed is compiled
into the server; an upgrade changes it.

## Binding and provenance

Selection is explicit `--binding`, then absolute `MANDALORE_BINDING`, then
`mandalore/binding.json` under Go's platform user-config directory. No cwd search
occurs. On macOS the default base is the user's Library/Application Support;
on Linux it is XDG_CONFIG_HOME or the user's .config directory. Keep environment
selection absolute so changing project directory cannot select a different bank.

A version-1 binding pins the canonical signet path/ID, enrolled device ID and
actor. It must be a regular bounded JSON file outside the signet, including through
symlink ancestors. Creation refuses existing destinations. Reads reject unknown
fields/versions and changed bank identity. Labels and actors are user-supplied;
hostnames are not discovered. CLI harness attribution comes from `--harness`
(default `cli`), not from automatic native-session detection; the server records
each client's kind instead.

Short-lived bound CLI callers can also pass `--binding-sha256 SHA256 --signet-id ID`
to pin a connection between invocations. Both nonempty values are required; the
digest is lowercase SHA-256 of the complete binding file. The runtime hashes the
same bounded bytes it decodes, checks the expected signet before opening it, and
retains normal root-identity validation. Replacing a binding with another valid
binding therefore cannot silently redirect a guarded call. Malformed or
inapplicable guards are `input.invalid`; mismatches are `binding.invalid`, before
reading mutation input or performing writes/network operations. Unbound setup
operations refuse these guards. Existing unguarded selection is unchanged.
Digests pin identity, not publisher trust or a sandbox against a hostile local user.

Create and bind are deliberately separate. Create writes a bootstrap device;
each new binding enrolls a fresh opaque device ID, including another binding on
the same machine. Thus a label is descriptive, not a global hardware identity.
Old authorship remains intact. Binding publication failure may leave an unused
device record; preserve it and inspect instead of deleting history. Creating a
signet does **not** initialize Git in this slice; its receipt says so explicitly.

## Failure and retry

| Code | CLI exit | Meaning |
| --- | --- | --- |
| `input.invalid`, `operation.unknown`, `operation.read_only` | 2 | Correct input/selection or honor the read-only boundary |
| `memory.stale_heads` | 1 | Nothing was written; reread history (or, for a topic name, `memory scopes`) and submit the current heads; for a move, both the content and move heads |
| `request.conflict` | 1 | Server only: the `request_id` was used with different input; nothing new was written |
| `item.stale` | 1 | Server only: a `puck_save` block change named an old `base_version`; the error carries the current block; nothing was written |
| `limit.exceeded` | 1 | Server only: a `puck_save` html block over its size, depth or formatting limits; nothing was written |
| `droid.not_leased` | 1 | Server only: `droid_report` on a job this droid doesn't hold, or whose lease ended; nothing was applied |
| `proposal.decided` | 1 | Server only: `proposal_decide` the other way on a proposal already decided; nothing was written |
| `upkeep.revert_failed` | 1 | `mandalore upkeep revert` couldn't revert the job, or no such job exists |
| `adopt.failed` | 1 | A `mandalore adopt` command failed: the input, the source's state or the configuration is wrong. It changed nothing, except where the message says what it did (`adopt remove` revokes a source's tokens before removing its items; run it again) |
| `chaincode.import_failed` | 1 | `mandalore chaincode import-bookmarks` wrote nothing: the file is over its limits, has no http or https bookmarks, or the bounty or signet is wrong |
| `save.incomplete` | 1 | Server only: a save may have been written; retry only identical input with the same `request_id` |
| `store.busy` | 3 | Another writer owns the lock; retry after it finishes. A server tool waits 1 s for it, the admin CLI 5 s; retry a tool with the same `request_id` |
| `operation.cancelled` | 130 | Cancelled before execution, or an interrupted read/server |
| `binding.invalid`, `store.invalid` | 1 | Inspect selected configuration/data; no automatic repair |
| `operation.io`, `output.invalid` | 1 | Inspect I/O/output failure and any possible partial write |
| `sync.failed` | 1 | Inspect the returned sync phase/head and local/remote history before retrying |
| `foundling.budget` | 1 | First remaining search item cannot fit; explicitly increase the result budget, preserving query/registration/offset; not evidence of absence |
| `foundling.changed`, `foundling.unavailable`, `foundling.connection`, `foundling.failed` | 1 | Inspect the selected source/registration/connection and any partial setup result; no automatic repair or promotion |

Errors include `retryable`, `write_may_have_occurred` and `inspect_before_retry`.
Stopped synchronization may also include `sync_status`; its wrapped cancellation
does not erase evidence of an earlier checkpoint or possible delivery.
Sensitive input values and raw filesystem errors are not reflected into error
messages. Conservative write ambiguity is intentional: publication followed by
an I/O or response failure is not a proven rollback. A lost process/transport
response may provide no envelope at all; inspect history/journal before retrying.

Successful CLI mutation receipts identify immutable records and say
`durable_locally: true`, `synchronization: "not-requested"`; the server's save
receipts say `durable` and `backup` (see [the server](server.md#backup)). They do not promise
remote delivery or exactly-once writes. Cancellation is checked at operation
boundaries; synchronous filesystem work already underway is not transactionally
rolled back or instantaneously interruptible. A published write retains its
receipt when available. SIGINT/SIGTERM stop the process.

## Verification boundary

Tests cover strict schemas, binding isolation/replacement, compiled executable
create/correction/history, unrelated cwd, explicit binding precedence, no-write
hashes, and the compiled server over Streamable HTTP with backup and a clean stop. Full race tests,
vet and four platform builds run in `bin/ci`. Cross-builds are not native runtime
acceptance. These tests use synthetic local data and an SDK client, not a model
conversation or installed native plugin. 1.x native Codex acceptance is recorded
in [v1.0.0](releases/1.0.0.md), and 1.x Pi engineering evidence in
[the Pi evidence](evidence/pi/README.md).

## Scoped report export

`export_preview` and `export_apply` are typed, CLI-only operations. They do not
appear in the server's tool catalog. Agents can discover their schemas with
`mandalore operations` and call them using JSON stdin. No menu, network operation,
checkpoint, journal or source mutation is part of export.

```sh
mandalore export preview < selection.json > preview.json
mandalore export apply < preview.json
```

Review the preview before apply; it is sensitive metadata, not the report itself.
The preview request has `binding_path`, `destination` and `selection`, for example:

```json
{
  "binding_path": "/tmp/synthetic/config/binding.json",
  "destination": "/tmp/synthetic/reports/selected-report",
  "selection": {
    "record_ids": ["record-example"],
    "omit_fields": ["authorship", "timestamps"]
  }
}
```

Use actual discovered IDs and an explicit binding; the example is not executable
setup. At least one `record_ids`, `scopes` or `journal_ids` selection is required.
Scopes are `{ "kind": "project", "id": "example" }` objects. Record/scope
selection is a union. A scope also selects its scoped journal entries and its
current labels (with `include_history`, every label revision), and can be
selected when it holds only labels or scoped entries; other journal entries
require exact IDs, which reach scoped and unscoped entries alike. A label is a
`scope_label` report item in the existing field categories: `identity` (label
ID and scope), `content` (name and description), `timestamps`, `authorship`
and `change_history`. A scoped entry's `classification` carries its scope.
A scope selects the records that are in it now, after any moves, and a
record item's `identity.scope` is that current scope (during a move conflict,
the scope it was saved in, with the conflict listed and its `move_scopes`).
With `include_history`, a selected record's moves are `record_move` items:
`identity` (move and record IDs), `content` (destination scope and reason),
`timestamps`, `authorship` and `change_history` (observed content heads and
parent moves). `include_history` and
`include_details` default false. `omit_record_ids`, `omit_journal_ids` and
`omit_fields` further restrict disclosure. See [privacy](privacy.md) for field
dependency rules. History labels future-effective and conflicting revisions;
current-only export never picks a conflict winner.

The wrapper accepts `--binding PATH` for preview only; a conflicting JSON binding
is refused. Typed `call export_preview` takes the complete request in JSON, not
the common `--binding` flag. Apply accepts the complete plan or a successful
preview envelope in the wrapper; typed `call export_apply` takes the plan itself.
`--read-only` refuses apply before reading input. Apply cannot override the binding,
selection or destination from the reviewed plan.

Preview pins source/binding/connection digests, canonical paths and directory
identities, exact selected IDs/conflicts, effective omissions, report size/hash
and filesystem effects. It never returns bodies, reasons or citation contents.
Limits: 128 record IDs, 16 scopes, 128 journal entries (scope-selected ones
included); 128 total report items;
128 MiB portable-source reads, 4 MiB per source file/report, 24 KiB plan.
Configured reference inspection allows 256 files of at most 16 KiB each.
Oversized input is refused, not silently truncated. Common API input remains
32 KiB. The report is written to disk, not returned inside the 64 KiB envelope.

Apply reconstructs the plan from fresh validated bytes, writes only the final
redacted report to a private sibling stage, and publishes the new directory
without replacing existing entries. Destination parent must already exist.
Bank, binding-directory and configured-reference overlap—including disconnected
references and aliases—is refused. Uninspectable reference metadata/roots fail
closed. Restrictive modes are 0700 for new directories and 0600 for `report.json`.
The output is a derived report, not a restorable bank or safe-publication promise.

## Canon reference operations

On a 3.0 server none of these tools are served: canon and legacy
foundlings are adoption sources, read with `search`, `get`,
`memory_context` and `signet_status`, and kept with `memory_save`'s
`derived_from` ([the server](server.md#foundlings)). This section describes 2.x.

`foundling_register` accepts `mode`, `branch` and `source_signet_id` for canon;
mode omission preserves legacy registration. `foundling_status` pages each
reference's refresh receipt (state, commit, observation time, age and last
error) without network effects. `foundling_canon_scopes`,
`foundling_canon_recall` and `foundling_canon_heads` consult semantic source
state at the latest verified snapshot. `foundling_canon_promote` verifies a
selected visible head and records explicit adapted knowledge with generated
provenance. `session_id` is optional and ignored on every canon operation.

Canon reads never refresh; the server refreshes on a schedule and through
`mandalore server canon refresh`. Status, scopes and visible-head results are
bounded and paged; use their `next_offset` values rather than treating
truncation as absence. Read the active operation catalog for bounds and continuation fields.
See [foundlings](foundlings.md) for content and compatibility semantics.
