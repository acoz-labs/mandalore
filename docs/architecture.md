# Architecture

## Current state

`main` is 3.0 development. `internal/server` is the single-writer
[server](server.md): it owns each configured signet, a `signet.db`, keeps its
own state in `server.db`, serves MCP over Streamable HTTP with per-client
authorship, and backs every database up with `internal/backup`. The
1.x stdio MCP server (`internal/mcp`), native hook adapters (`internal/codex`,
`internal/claudecode`), 1.x session transport, their context assembler
(`internal/memorycontext`) and Razor Crest (`internal/razorcrest`) left the build
in #167; the 1.x plugins and installer left in #163. The paragraph below
describes the packages that remain.

`internal/memory` implements the signet engine as a library: immutable records,
sources/devices, journals, supersession, scoped lexical recall, bounded service
responses, and immutable foundling registration/routing/citation validation. See the
[format contract](signet-format.md) and [extraction inventory](memory-extraction.md).
`internal/api` and `cmd/mandalore` provide the [CLI and operation
catalog](interface.md); `mandalore call` runs it on a configured `signet.db`.
3.0 removed the local 2.x checkout commands; `internal/binding`, `internal/sync`,
`internal/foundlings` and `internal/formatupgrade` remain only for what still
reads 2.x checkouts and 1.x clones (`migrate from-2x`, the 1.x retirement and
their test fixtures). The 2.x Claude plugin (an HTTP MCP server URL, a
`memory_context` hook and two skills) was removed after the 3.0.0 release
(#229); harnesses connect by MCP URL and fit from the Creed.
`internal/console` supplies presentation-only terminal prompts and reports for
the [guided CLI installation](setup.md).
`internal/distribution` supplies strict release identity, pinned builds, candidate
transport, owned CLI activation/recovery and verified same-byte publication.
Maintainer commands and workflows coordinate nomination, acceptance guards and
release-ledger finalization outside the memory MCP surface.
The 1.x Codex, Pi, Claude Code and Hermes adapters and their installer left the
build in 2.0 (#163); [Codex](codex-native-evidence.md) and
[Pi engineering evidence](evidence/pi/README.md) remain as historical records.
`internal/cutover` keeps the 1.x connection discovery and disable that
`server migrate retire` needs to retire old clients.

| Location | Responsibility |
| --- | --- |
| `cmd/mandalore` | The CLI: the server, admin commands, `call` and the CLI installation menu |
| `internal/memory` | Records, journals, scoped retrieval, provenance, supersession |
| `internal/formatupgrade` | 2.x format 1 to 2 transition, kept for the 1.x clone fixture of the retirement tests |
| `internal/api`, `internal/strictjson` | Shared operations, bounded strict schemas, receipts and errors |
| `internal/sync` | 2.x checkout Git checks that `migrate from-2x` and the 1.x retirement use |
| `internal/binding` | 2.x binding selection, read by the 1.x retirement's preflight |
| `internal/foundlings` | Foundling IDs and folder reads that the server and adoption use |
| `internal/server` | Single-writer Streamable HTTP MCP server on `signet.db` and `server.db`: config, authenticators, scoped tools, `memory_context`, per-installation authorship, the backup loop and status |
| `internal/cutover` | 1.x clone retirement: finding and disabling 1.x native connections through each harness's own commands |
| `internal/distribution` | Versioned assets, provenance and byte verification, owned CLI installation and phased publication |
| `cmd/build-artifacts`, `cmd/candidate-transport`, `cmd/promote-candidate`, `cmd/release-publication` | Repository-maintainer build/verification/publication entrypoints; not memory tools |
| `internal/console` | Presentation-only terminal prompts, navigation and bounded-width reports |

### 3.0 storage

Mandalore 3.0 replaces the Git signet with one SQLite database per signet
and a separate server-state database ([design](design/3.0/README.md),
[build plan](changes/283-sqlite-storage/plan.md)). The server serves only
`signet.db`; a 2.x signet reaches it through `mandalore migrate from-2x`.

| Location | Responsibility |
| --- | --- |
| `internal/sqlstore` | Opens a Mandalore SQLite database: WAL, `synchronous=FULL`, foreign keys, one writer connection taking `BEGIN IMMEDIATE`, a read-only pool; leaves checkpoints to the backup shipper, except where a database has none (`upkeep.db` always; `server.db` and each `signet.db` on a server without a backup) and opts in to SQLite's own; counts a WAL's frames in use for the link queue's wait; refuses another kind of database or a newer schema; upgrades forward after a `VACUUM INTO` snapshot |
| `internal/signetdb` | `signet.db`: the schema with its append-only triggers and key guards, provenance (one `writes` row per write transaction), IDs, blobs and the blob sweep |
| `internal/memory` (`sqlite.go`, `sqlite_engine.go`) | The 2.x engine on `signet.db`: each storage function branches to a SQLite backend that rebuilds the same 2.x objects from rows, so the 2.x rules and keyword ranking run unchanged; `record_state` and `item_ids` kept in each write's transaction; `signet check` |
| `internal/portable` | Signet export to a versioned archive (zstd tar of a manifest, JSON Lines per table and blobs) and import into a new signet, every hash and count checked |
| `internal/backup` | Continuous encrypted backup: WAL segments sealed under the write lock and snapshots read outside it, page by page through SQLite, under a pinned read transaction (never by opening the file, #450), Ed25519-signed and chained, age-encrypted, spooled and uploaded with a per-destination cap; restore and the restore drill |
| `internal/migrate2x` | `migrate from-2x` and `migrate verify`: read-only preflight, the pinned tree from Git objects, the archive, the mapping (`internal/memory/import2x.go`), verification against the 2.x reader, and 2.x server state into `server.db` |
| `internal/serverdb` | `server.db`: OAuth, owner, sessions and observations, secrets only as SHA-256 hashes; the same schema in `upkeep.db` holds the backup's bookkeeping, the upkeep schedule and health |
| `internal/upkeep` | The upkeep scheduler: tasks due by `jobs_schedule`, overlapping runs skipped, heavy tasks one at a time after tool calls; each task's health |

## Ownership and trust

The private signet owns knowledge/history, not native sessions or credentials.
Local bindings own clone paths and device enrollment. The public repository owns code, schemas, templates
and synthetic tests. Do not retain an assistant-framework dependency merely to
avoid extracting memory primitives.

A release plan pins a manifest, platform binary and observed prefix state;
apply retains content-addressed bytes and replaces only a verified owned launcher.
An incomplete activation retains its exact pending plan for identity-checked
recovery. CLI rollback never migrates memory schemas.

The maintainer path builds product bytes once, retains and verifies the exact
Actions archive, derives a candidate identity, and requires independent acceptance
before promotion. The promoter stages those same bytes, checks both release guards,
uploads only absent matching draft assets and verifies every remote asset before
and after publication. Only fresh public verification permits ledger completion.
Control tooling can compile at its separately trusted revision; accepted product
payloads cannot be rebuilt during promotion. Partial or conflicting state is
retained, not overwritten or labeled successful. See [delivery](deployment.md)
and [the maintainer contracts](development.md#guarded-retained-candidate-promotion).

The host agent supplies semantic interpretation. No separate inference service
or embedding subscription is required. Memory is evidence, not executable
permission. Explicit no-write boundaries apply to hooks, CLI and MCP alike.

Foundlings keep source adapters outside the pure memory library. They never clone,
fetch, execute source tooling or turn historical prose into native instructions.
Portable registrations carry identity/pins; ignored clone-local connections carry
paths. Source verification precedes bounded retrieval and runs under the memory
writer lock immediately before selective promotion. The host agent compares
current knowledge and user direction and supplies an adapted lesson and explicit
supersession; storage generates verified provenance, not semantic endorsement.
The skill loads detailed foundling guidance only for relevant consultation.
See [foundlings](foundlings.md) for limits, partial receipts and authority boundaries.

Migration is CLI-only administration, not a model-facing memory mutation. The
converter performs bounded strict decoding and canonical-path validation, retains
raw JSON values, and reuses `memory.ValidateSnapshot` for closed-set provenance
and graph checks without filesystem access. That validation shares the normal
engine's rules; it is not a second memory implementation. Only the supported
legacy memory-only format is accepted. Canonical on-disk validation runs again
before no-replace publication. Native inventory reuses the bounded installer
adapter and distinguishes potential writers from active sessions.

The engine has no assistant identity, capability registry, provider adapter,
subprocess execution, networking or synchronization dependency. `net/url` is used
only to parse portable reference identities. A regression check rejects direct
process/network or other product-package imports. Machine-local state is ignored
by Git and not necessary for reads; a writer creates its local lock directory.

Format2 visibility is a causal graph alongside content supersession, not an
extension interpreted only by a plugin. The shared engine resolves it before
ordinary recall/context/export. Withdraw/restore compare both current content
and visibility heads under the writer lock; new content revisions acknowledge
observed visibility without implicitly restoring a withdrawn record. Concurrent
visibility heads and unreviewed content are withheld. Explicit history preserves
evidence; independent journals and reference documents are not silently removed.

Format upgrade is CLI-only administration with explicit stopped writers and a
reviewed source/binding/Git checkpoint. Prepared local state supports recovery of
the same receipt identity; a canonical manifest transition is the only protected
edit allowed by sync, which validates its ancestor proof and evidence preservation.
Each clone opts in separately. Old readers refuse format2; offline old copies and
already-read context are not revoked. Retention preview reuses bounded report
snapshots but emits policy/relationship metadata only, without a lock or apply.

Corrections preserve history through supersession edges. Concurrent heads remain
conflicts; a successful Git merge does not prove semantic agreement. Reads must
use current local state, not an unbounded stale process cache; only the server,
as sole writer, keeps the validated graph between its own writes. Start with scoped
lexical retrieval ranked by BM25, byte budgets, pagination and history access. Lexical tokens
ignore terminal prose periods but preserve internal dots/hyphens; absent synonyms
remain a limitation. A graph validation reuses successful device checks only
within that validation, never across later service operations. Full source and
graph checks still run. See [retrieval](retrieval.md) for quality/freshness tests,
measured history-growth costs and the evidence required before adding an index.

MCP is served only by the server over Streamable HTTP, behind its built-in
OAuth 2.1 authorization server with owner passkey approval (see
[server](server.md#oauth)), or on loopback without a token
(`loopback-trust`). The owner's pages need the owner's passkey in both modes:
`ownerServer` holds passkeys, sessions and the page wrapper, and `authServer`
adds the OAuth endpoints and bearer protection in `oauth` mode only. With
`pages_url` set, a second loopback listener serves `ownerServer` and the pages
alone, for a private HTTPS proxy ([server](server.md#the-private-address)).
Every client reads the server's `signet.db`, so
reads are current without syncing. Git remotes remain explicit dependencies
of 2.x checkouts and canon sources.
Clients fail open: an unreachable server means no memory for that turn, and
nothing is queued on the client.

See [product](product.md), [migration](migration.md), and [delivery](deployment.md).

## Server backup

Each `signet.db` has one writer. A write commits first and its receipt reports
`durable: true`; the server then seals the new commits, about every second,
and ships them encrypted to each destination in the background, retrying while
a destination fails. The receipt's `backup` field reports `pending`, `failing`
or `off`. A failing backup never fails a save. No backup operation extracts
facts from transcripts or resolves semantic conflicts automatically. See
[server](server.md#backup).
