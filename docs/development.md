# Development

Run `mise exec -- bin/ci` from the repository root. It checks the managed
solution-plan contract, shell syntax, documentation, public fixture hygiene,
workflow runner configuration, formatting, module integrity, race-enabled tests,
vet, and engine/CLI builds for macOS/Linux on amd64/arm64. Native execution is only
established on the host running tests; a cross-build is not runtime acceptance.

`bin/container bin/ci` is the container entrypoint. It needs a terminal: without
one it stops with "cannot attach stdin to a TTY-enabled container". If Docker or
a terminal is unavailable, use the supported host fallback `bin/ci` and report
the route actually verified.

Adoption's SSH tests that need the real home directory's and the system's SSH
files (OpenSSH reads `~/.ssh` from the password database's home, not `$HOME`)
run only in the development container, which sets `MANDALORE_DISPOSABLE_HOME=1`;
they also check for root, home `/root` and `/.dockerenv`, and skip elsewhere.
Without a terminal, run them with:

```sh
docker build -f Dockerfile.dev -t mandalore-dev . &&
  docker run --rm -v "$PWD:/workspace" -w /workspace mandalore-dev \
  go test -count=1 -run 'SSH|StoredOptionLocator' -v ./internal/adoption/
```

`bin/ci` on the host runs every other SSH row, including the trace row that
checks the same guards through `ssh -vvv`.

Go is pinned to 1.26.12 in mise, the module toolchain, CI and the development
container. The module language baseline is Go 1.26.0. CI rejects a different
active toolchain; do not install or use an unrecorded latest runtime.

The 2.x Claude plugin and its marketplace entry were removed after 3.0.0
(#229), with `bin/ci`'s checks of them; `bin/ci` now fails if `plugins/` or
`.claude-plugin/` comes back. The plugin's native evidence scripts stay under
[`docs/evidence/2.0/`](evidence/2.0/claude-plugin.md) as dated records.

Use synthetic banks and disposable project workspaces. Native integration tests
may inherit existing native resources and authentication with explicit local
runtime/binding selection; do not replace CODEX_HOME or copy authentication,
private transcripts or real memory into acceptance fixtures.

## Plain-menu input cancellation

Plain numbered choices, text fields and confirmation waits return on context
cancellation without requiring another newline or EOF. Cancellation never
accepts a default choice or partially entered approval. Input remains bounded,
and complete newline-terminated answers are still required.

The menu races its single buffered read against cancellation. Closing stdin is
not assumed to unblock an in-flight terminal read on every OS. An outstanding
worker can finish into its buffered result after cancellation; no further menu
read begins, and CLI exit releases a terminal read that cannot otherwise finish.
Tests deliberately hold the underlying reader open until after the menu returns.
Run `mise exec -- go test -race ./cmd/mandalore -run TestPlainMenu -count=1` and
verify Ctrl+C in a real terminal separately; pipe/EOF tests do not establish that
native behavior. The retained failing observation is tracked in #99.

## Public CI

Every job uses the explicit `CI_RUNNER=ubuntu-latest` repository variable,
following the public predecessor's pattern. No public fork code goes to private
runners. This is an intentional configuration, not an automatic fallback.
Release/acceptance workflows retain their separate permissions and checks.

Local validation is not independent product acceptance. Record exact source and
artifact identities, actual native results and pending checks in the issue/PR.

After squashing a planning PR, merge the resulting main branch into any stacked
implementation branch before final reconciliation. A deletion relative to the
implementation working tree need not delete a separately introduced file under
the merge base GitHub uses. Verify temporary-plan removal in the merged main
tree as well as the reviewed source tree; branch cleanliness alone is not proof.

Build the development executable with `go build -o ./mandalore ./cmd/mandalore`
under the pinned toolchain. See [interface](interface.md) for synthetic examples.
The compiled-process regression builds its own temporary executable and exercises
actual stdio without a model, authentication, native settings or global install.

### Cancellation regression tests

Observe the intended subprocess phase before cancelling a phase-specific test;
do not infer it from a short whole-operation timeout. The Git toolkit regression
uses a PATH-local synthetic Git wrapper that writes a phase marker, then cancels
the parent and checks that the stopped receipt names that phase and no merge
state is left. Run
`mise exec go@1.26.12 -- go test -race -count=10 -run '^TestCancellationAtCheckpointIntegrationAndPush$' ./internal/sync`
for repeated focused verification, then the complete `bin/ci`. Keep original
failures and controlled reproductions in review evidence; a passing retry alone
is not a root-cause analysis or independent acceptance of a candidate.

The 1.x `memory_sync` and save-and-sync cancellation tests left the build with
those tools in 2.0; Git history keeps them.

## Local distribution candidates

From a clean committed repository, run:

```sh
mise exec go@1.26.12 -- bin/build-artifacts --output ../mandalore-candidate
```

The output must not exist, its parent must exist, and it must not overlap the
source repository. This builds local engineering artifacts only: no release,
tag, native connection or signet is created. `VERSION` declares the intended
release version; unstamped development binaries continue to report `0.0.0-dev`.

The builder exports the exact commit, refuses unsafe archive entries and
compiles all four supported targets. A release publishes seven files: the four
binaries, the bootstrap, the manifest and its checksums.
Go 1.26.12, disabled CGO, trimpath, isolated build/module caches, readonly module
resolution and the public Go module proxy/checksum database are explicit. Ambient
Go workspace/configuration and provider tokens are not passed to those children.
No home-directory or shell configuration is changed. Each tool process has a
bounded output and five-minute deadline; the build has a twenty-minute deadline.
Cancellation cleans its process group and the invocation's private export/cache.

The candidate contains four raw executables, the reviewed bootstrap, manifest
and checksums. Every payload digest is verified before a no-replace directory
publication. Retrying
an existing destination is deliberately refused; select a new output directory.
Candidate integrity is not native behavior, independent provenance or acceptance.

Repeat with another absent output directory and compare all seven files to measure
reproducibility. [Recorded engineering evidence](evidence/distribution/README.md)
includes two actual isolated builds and native metadata verification. This does
not establish cross-host reproducibility or native Linux support by itself.

## Retained Actions candidates

The manually dispatched **Build retained candidate** workflow checks out its exact
default-branch event commit, runs CI and builds one complete payload. The SHA-pinned
upload action retains all seven files as one archive for up to 90 days, subject to
repository policy. Each run attempt has its own name; overwrite is disabled. The
summary records source, run/artifact IDs and archive digest. Building/retaining is
not nomination, independent acceptance or publication.

**Nominate artifact candidate** now accepts source SHA plus run/artifact IDs, not a
free-form accepted artifact string. It checks out trusted default-branch verification
tooling (not arbitrary input source), inspects official metadata, downloads the exact
raw archive with extraction disabled, verifies it independently, retains the JSON
verification receipt, then runs the existing release and issue-nomination gates.
It derives `mandalore:SOURCE_SHA:sha256:MANIFEST_DIGEST` from verified payload bytes.
The artifact archive digest is a separate transport identity, not the manifest digest.

The maintainer helper can be invoked with the pinned Go toolchain:

```sh
bin/candidate-transport inspect --source FULL_SHA --run-id RUN_ID --artifact-id ARTIFACT_ID > transport.json
bin/candidate-transport verify --receipt transport.json --archive downloaded.zip > verified.json
```

For promotion, `verify --expected-identity ACCEPTED_IDENTITY` additionally requires
the independently accepted identity. Verification refreshes metadata before and
after inspecting the archive; a saved local receipt alone is not provenance. The
helper never extracts or executes payloads, installs software, writes memory or
nominates an issue by itself. It is repository-maintenance tooling, not a memory
MCP operation or personal capability.

An explicitly supplied `GH_TOKEN` is used only for fixed same-repository metadata
GETs; redirects and unrelated endpoints are refused, and raw provider errors and
credentials are not printed. The separate pinned download action handles artifact
transport with its scoped workflow token. Ordinary public release inspection remains
anonymous and does not borrow this credential.

Checks bind repository IDs, default branch, workflow identity/path, successful run,
source, attempt, archive ID/name/size/digest and expiry. JSON sizes, ZIP size and
central-directory parsing are bounded. Every archive member must belong to the
fixed regular-file inventory; source/toolchain, checksums, payload hashes and plugin
content identity must agree. ZIP64/multi-disk, nested paths, links, duplicates,
corruption and changed receipts are rejected. This format's seven bounded payloads
do not require ZIP64. Expired/deleted/replaced artifacts require new inspection and,
where identity changes, fresh nomination—not pretending a rebuild is accepted.

The Actions pipeline requires a real default-branch candidate run and its own
hosted verification after merge. Local HTTP/ZIP fixtures and negative provenance
checks are not successful hosted retention or nomination. The subsequent
[v1.0.0 record](releases/1.0.0.md) links actual retention, nomination, owner
acceptance and same-byte publication evidence.

Primary contracts: [GitHub artifact metadata](https://docs.github.com/en/rest/actions/artifacts?apiVersion=2026-03-10),
[workflow-run metadata](https://docs.github.com/en/rest/actions/workflow-runs?apiVersion=2026-03-10),
[pinned upload action](https://github.com/actions/upload-artifact/blob/043fb46d1a93c77aae656e7c1c64a875d1fc6a0a/action.yml)
and [pinned download action](https://github.com/actions/download-artifact/blob/3e5f45b2cfb9172054b4087a40e8e0b5a5461e7c/action.yml).

## Same-byte publisher implementation

`internal/distribution.Publisher` is a maintainer-only publication component used
by the guarded promotion command below. The caller must prove
transport provenance, exact independent acceptance and publication authority before
invoking it; its expected-identity argument alone does not prove those prerequisites.
It does not nominate candidates, close issues or execute/build candidate code.

The component verifies the complete selected local payload and uses bounded,
authenticated discovery to find a matching release, including drafts. Source/tag,
deterministic ownership body, prerelease state and existing asset identities must
agree. It creates a draft only when absent, reuses verified matching assets, uploads
only missing assets and checks all remote bytes before publishing. Each upload uses
an owned bounded byte buffer whose hash has already been checked, rather than a
mutable file stream. After publication, anonymous inspection/downloads verify the
tag, immutable release, manifest/checksums and every payload again.

Its receipt records identity/source, release ID/URL, asset IDs/digests, the last
verified phase and any uncertain operation. Provider timeouts and failed writes
retain possible remote effects. Retry re-inspects the same identity rather than
replacing assets or publishing twice. Unexpected assets, `starter` uploads, foreign
release bodies, broken/existing wrong-source tags and changed state are preserved
for inspection. There are no DELETE, asset-overwrite or policy-write endpoints.
Discovery is bounded to ten pages of 20 releases, 1 MiB per page and 4 MiB in
all; other metadata responses are limited to 128 KiB, and requests share a
ten-minute context deadline. A limit refusal does not permit
creating another release without resolving the incomplete discovery.

The release credential is scoped to fixed repository release/tag operations and
the upload host. A separate explicit policy-read credential, when supplied, is
used only for the immutable-release settings GET. Without one, the release
credential must itself have that read permission. Metadata/write redirects are
refused; binary redirects to supported asset CDNs receive no credentials. Raw
provider response/error content is not included in failure messages or receipts.

Simulated-provider tests cover exact bytes and pre/post-publication downloads,
matching published retries, uncertain create/upload/publish responses, partial conflicts,
corruption, cancellation, changed local files/links and remote tags/assets, policy
changes, bounded malformed discovery and credential/redirect isolation. Payloads
are inert fixtures, not native candidate acceptance or a successful hosted release.
The read-only verifier, guarded transport-to-publisher command and artifact ledger
integration are implemented. [v1.0.0](releases/1.0.0.md) records subsequent actual
publication; no credential or repository policy is configured by these tests.

## Guarded retained-candidate promotion

`bin/promote-candidate` is explicit maintainer publication tooling, not a memory
operation or a personal-agent capability. It runs only inside the `Release
artifact` Actions workflow; elsewhere it refuses and points to
`bin/promote-local-candidate`, the [local release path](delivery.md#publication-and-recovery):

```sh
bin/promote-candidate --receipt transport.json --archive downloaded.zip \
  --identity ACCEPTED_IDENTITY --staging-parent EXISTING_SCRATCH_DIRECTORY
```

This command can publish a release. It requires an explicitly supplied `GH_TOKEN`,
the official repository context, existing release-check configuration, and the
explicit `RELEASE_ISSUES`/`RELEASE_SUMMARY` for issue authority. It refreshes official
transport metadata, verifies the entire archive against the expected identity,
and stages exact bytes in a new private directory. Members are created exclusively
as non-executable regular files; nothing is overwritten or executed. Failed
extraction retains the partial directory and does not return a verified payload.

The command refreshes transport again, invokes both `bin/release-gate
--require-acceptance` and `bin/finalize-release artifact --preflight`, and refreshes
transport once more before calling the publisher. Source, version and identity
for those guards come from verified payload data, not ambient overrides. No flag
skips a guard. Child process groups have cancellation/deadline handling; their
output is discarded rather than placed in receipts. A refusal names the read-only
guard to run directly for diagnostics. The optional policy-read credential is not
passed to those child processes.

The command returns phased JSON and a nonzero exit on failure. Its local receipt
includes the retained staging directory and any publisher receipt, including an
uncertain operation. A partially completed command must not be interpreted as a
published or ledger-complete release. Retrying creates fresh local staging but
reuses only the same matching remote release/assets.

The `Release artifact` workflow now accepts source SHA, accepted candidate identity,
and retained run/artifact IDs. It performs the initial acceptance check, inspects
provenance, downloads the exact raw ZIP through the pinned action, verifies it,
and invokes the guarded promoter. Only successful publication continues to the
finalizer, which independently verifies the public release again. The product
version is derived from the verified manifest, not a separate input. Serialized
runs, trusted control checkout, pinned helpers/actions and all existing acceptance
checks remain in place.

After a promotion attempt, the workflow retains transport, byte-verification and
publication/ledger evidence for 90 days without overwriting previous receipts.
Machine-local staging paths are removed. Missing/truncated process output produces
an explicitly unconfirmed recovery record, not a fabricated successful publication.
Only a successful finalizer sets `ledger-complete`. Fixtures and source-level
workflow checks do not establish real Actions promotion or product acceptance.
See the [v1.0.0 record](releases/1.0.0.md) for the actual accepted candidate and
publication path; a local promotion is not a hosted-workflow execution.

## Published verification and artifact finalization

The maintainer helper shares the publisher's anonymous post-publication verifier:

```sh
bin/release-publication selection --version VERSION --identity ACCEPTED_IDENTITY
bin/release-publication verify --version VERSION --identity ACCEPTED_IDENTITY
```

`selection` validates explicit coordinates locally; it does not prove existence,
provenance or acceptance. `verify` inspects the immutable published release,
source tag, exact manifest/checksums, ownership body and every asset's bytes,
then refreshes metadata. It emits success JSON only after complete verification;
a failed check does not emit a partial receipt as success. Neither command
reads GitHub CLI authentication or changes remote/local product state.

Current-source release operations retain bounded original manifest/checksum
bytes privately within one inspection. Apply's fresh preflight supplies staging
with original bytes; the public serialized plan supplies no reusable trust.
Standalone `DownloadAsset` still refreshes the pinned release ID. Post-probe
byte verification and the final full source/destination comparison remain.
Full publication verification reuses its own already-hashed metadata bytes,
checks the other six assets, and retains ledger/final release/tag checks.

Synthetic simple-tag/no-redirect request counts are now: inspect/plan 4;
fresh or different-retained-digest update plan+apply 13 (formerly 22); exact
completed-plan replay 0; full verifier 12, covering all seven 2.0 assets once
(13 for the eight 1.x assets, formerly 15). The menu directly plans/applies without extra inspection. Bootstrap
adds two asset downloads; fetching its script, redirects and annotated tags are
outside these counts. These are HTTP fixture counts, not live quota debits.
See `release_efficiency_test.go` and `release_retry_test.go` for count, identity,
source-change, refusal, timing and explicit-retry regressions. This optimization
and typed quota guidance are post-v1.0.0 engineering work, not yet release acceptance.

`bin/finalize-release artifact` runs only in the `Release artifact` Actions
workflow (`GITHUB_ACTIONS=true`). It authenticates that workflow's bot markers,
so outside Actions it refuses with exit 64 and names the local release steps;
don't run it, `--preflight` included, on the [local path](delivery.md#publication-and-recovery).
`production` mode is unchanged. Artifact mode requires `RELEASE_VERSION` as well as the
existing accepted SHA/identity and explicit issue set. After the existing
issue-specific workflow-authored nomination/acceptance checks, it calls the live
read-only verifier before any label/comment/body/closure mutation. It never creates
an empty calendar release. Existing release comments must match the canonical
product tag/URL and exact artifact. Partial/closed retries reverify the published
product; a local tag or saved publisher receipt cannot replace that check. Accepted
open-issue `--preflight` remains usable before publication; a preflight that relies
on already-released issue evidence additionally verifies the published product.

The release workflow checks out trusted default-branch control tooling, serializes
release runs, and uses pinned Go for the helpers. It promotes the exact retained
candidate and then verifies/finalizes the published accepted product. These wrappers
compile trusted **control tooling**, not the accepted
product. This qualifies the plan's literal no-compiler wording: promotion must never
rebuild or replace accepted product payloads, but verification tooling may be built
from its separately pinned trusted control revision.

`internal/releaseworkflow` runs the actual finalizer script in disposable Git
repositories with fake GitHub/verifier commands and no provider credentials. It
tests closure ordering, unaccepted/unlinked/foreign-status denials, wrong/incomplete
published identities, omitted issues, partial-ledger recovery, closed retries and
preservation of the production deployment/calendar-release path. HTTP tests exercise
the real verifier separately; fake script receipts alone do not prove remote bytes.

## Bootstrap prerequisites

The packaged POSIX bootstrap currently requires curl 8.4+ plus `sha256sum` or
`shasum`, and invokes the release-install journey after checking the platform
binary against official-release checksums. Curl 8.4+ is required because earlier
versions do not enforce the size limit during unknown-length transfers.
See [curl's size-limit contract](https://curl.se/docs/manpage.html#--max-filesize).
The manual alternative is downloading and verifying the platform binary yourself.
Release discovery, planning, explicit plan/apply and the interactive install
journey are implemented. [v1.0.0](releases/1.0.0.md) is the
first published, owner-accepted installer. Other engineering candidates must not
be presented as accepted releases merely because their version label matches.

Synthetic bootstrap tests substitute download/host commands and never contact a
provider. Run `go test ./internal/distribution ./cmd/mandalore`
under the pinned toolchain for package/build and process-bound regressions.
The real subprocess output tests are important: directly testing a writer's `Write`
method alone would miss an `io.Copy`/promoted `ReadFrom` limit bypass.

## The puck page in a real browser

`bin/holotable-browser-test` opens the puck page's boards with the real
Excalidraw, and the chain-code page's hostile text, in the locally
installed Chrome, signed in as the owner. It isn't part of `bin/ci`; run
it when the page policy, the page script, the board module or the
vendored Excalidraw changes, and post its output in the PR.

- It needs Node (pinned in `mise.toml`) and Chrome (`CHROME_PATH`, by
  default the macOS install). It installs `puppeteer-core` from
  `web/holotable`'s lockfile with `npm ci --ignore-scripts`, so no
  dependency's install script runs, and downloads no browser.
- It starts the Go harness `TestServeForBrowser` (`internal/server`), which
  runs only with `MANDALORE_BROWSER_HARNESS=1`, serves the pages from a TLS
  test server on loopback, and ends when the browser test is done.
- `bin/holotable-browser-test loopback` tests the owner's pages under
  `auth: loopback-trust` instead. It builds the binary, serves a throwaway
  signet on a free port, and enrolls through a virtual authenticator, which
  stands in for a real passkey. It checks sign-in, edits both ways, images,
  fonts and export, and that page script can't reach `/mcp`, with a control
  for each route. `--screenshot=FILE` keeps a picture of the board. With
  `--proxy` it tests `pages_url` behind a TLS proxy of its own (simulated, not
  Tailscale Serve; it needs `openssl`), and with `--address=https://NAME` at a
  real proxy, which you aim at the `pages_listen` it prints.
- `bin/holotable-browser-test both --only=NAME` runs one of the board
  pages (`board`, `edits`, `labels`, `snapshot`, `preview`, the record
  preview, or `page`, the full-window page's export and library) and the chain-code page, for development; the PR posts a full
  run.
- The chain-code page's text carries canaries: `/canary/c/<n>`, which only
  running script or a loaded resource can request. It runs four times:
  with both layers off (the calibration, which must fire a canary, or the
  canaries prove nothing), as shipped (no canary, no policy violation),
  with the page policy alone (the text unescaped by a hook set only in
  test files) and with the escaping alone (no policy header): no canary
  in either. No run but the calibration may load anything from another
  origin. Puck pages hold no HTML since 3.5 (#419), so the hostile-HTML
  table they were tested with is gone.
- In the shipped run it then opens a board holding an agent's rectangle,
  a text element with script-like text (which must draw as text and run
  nothing), and an image. It draws a
  freehand stroke and each other kind of element with Excalidraw's own
  tools, drops a small image and a 3,600 × 2,400 one (which Excalidraw
  resizes) on the board, both of which must save, and an SVG, which the
  page must hold aside while later edits still save, and runs five rounds
  of a page
  rectangle beside an agent save over MCP (the harness's
  `POST /canary/mcp/<tool>`), and draws two elements with input the
  server rewrites (an upper-case link host and hex colour), deleting one
  and moving the other at once with a nonce that loses the tie: the
  owner's change must win. The page and the server must end with the
  same elements, versions and nonces. It fails on any request off the
  server (`data:` and the page's own `blob:` URLs are local), any policy
  violation, any worker the page constructs (a tripwire on `Worker` and
  `SharedWorker`, whether or not the policy would block it), and no font
  loaded from `/h/`. It also opens
  Excalidraw's colour popover, main menu, help and library sidebar, which
  inject styles.
- `--record` writes what the page sent for each element, as
  Excalidraw made it, to
  `internal/holotable/board/testdata/excalidraw-elements.json`: the board
  package checks the allowlist keeps each one unchanged, and the renderer
  draws its freehand stroke. Record again after updating Excalidraw.
- Draw right of x 280 on the canvas: a drawing tool opens Excalidraw's
  properties panel over its left side, and a stroke started there never
  reaches the canvas. Excalidraw's image tool opens the File System Access
  picker, which puppeteer can't drive, so the test drops the image instead.
- It prints one line per run and `holotable browser test passed` or
  `FAILED`.

## The vendored Excalidraw

The board on the puck page is Excalidraw 0.18.1 with React and React DOM
18.3.1, bundled with the page's board module (`web/holotable/board.jsx`)
into one script, `internal/holotable/assets/excalidraw/board.js`, beside
Excalidraw's stylesheet and fonts. The assets are committed and embedded;
`internal/holotable/assets/SHA256SUMS` lists every served file.

- `bin/vendor-holotable` rebuilds them: it checks Node is `mise.toml`'s
  version, installs `web/holotable`'s lockfile with `npm ci
  --ignore-scripts` (every package pinned by its registry integrity hash;
  no install script runs), bundles with the lockfile's `esbuild`
  (`web/holotable/build.mjs`) and rewrites the sums. Two runs give the
  same sums; a reviewer reruns it and compares. It prints the bundled
  packages with their licences (`NOTICE`) and stops on a licence outside
  its reviewed list.
- `bin/vendor-holotable --sums` rewrites only the sums, after editing the
  page's own `page.js` or `page.css`.
- `bin/check-holotable-assets` runs in `bin/ci` with no network: every
  file matches its sum, the folder holds exactly the listed files, and
  every `http(s)` URL in the assets is in `web/holotable/allowed-urls.txt`
  (each group with its reason). The server also refuses to start with a
  missing, changed or unlisted asset.
- The build changes Excalidraw and pica in five places, each checked to
  apply once (a new version that moves them fails the build): no public
  font CDN after `EXCALIDRAW_ASSET_PATH`; no font-subsetting worker; the
  image resizer asked for plain script only, in Excalidraw's call and in
  both bundled copies of pica's defaults (no WebAssembly, no worker). It leaves out Mermaid import and every
  language but English.
- Updating Excalidraw is its own PR: bump `web/holotable/package.json`,
  rerun `bin/vendor-holotable`, review the patches, the bundled-package
  list and every new URL, rerun the browser test with `--record`, and post
  the binary size. Recheck the five defaults the board tests' page model
  copies from Excalidraw's `restoreElements` (`x`, `y`, `width` and
  `height` 0, `strokeColor` `#1e1e1e`; `excalidrawRestored` in
  `internal/server/board_test.go`) against the new version's
  `restoreElementWithProperties`, and update them and the version that
  helper's comment names.

## The vendored PDFium

The extractor (`internal/extract`) reads PDF text with PDFium compiled to
WebAssembly, `internal/extract/pdfium/pdfium.wasm`, copied unchanged from
the go-pdfium version `go.mod` pins. `SHA256SUMS` beside it and the
`pdfiumSHA256` constant in `internal/extract/pdf.go` pin it: `bin/ci`
checks the file, and the extraction child refuses a module whose hash
differs. Nothing is fetched at build or run time.

- `bin/vendor-pdfium` copies the module from the pinned go-pdfium and
  rewrites `SHA256SUMS`. After raising go-pdfium, rerun it, update
  `pdfiumSHA256`, rerun `bin/ci` (the page set and the hostile-input
  table must still pass) and post the binary size in the PR.
- `internal/extract/testdata/pages/` is the synthetic page set the
  extractors were chosen on; its README says how each PDF was produced.

## Other development checks

Menu presentation uses pinned Bubble Tea 2.0.9 and small terminal/ANSI/Unicode
helpers declared in go.mod/go.sum. It remains optional at invocation time: pipes,
`--plain`, `MANDALORE_PLAIN=1` and dumb terminals use line-oriented prompts.
The shared API remains the automation interface, not terminal key simulation.
Tests cover incomplete EOF, default-No, output failure, partial durable setup,
navigation, normal text entry, literal paths and narrow output. Native menu tests
also compare terminal settings before/after cancellation. See
[menu engineering evidence](menu-engineering-evidence.md) for actual coverage and
limits; no-color/text checks do not establish screen-reader acceptance.

Synchronization tests additionally require native Git with merge-tree --write-tree,
commit-tree and standalone repository support. CI logs the actual Git version;
unsupported features fail the real two-clone tests rather than being silently
replaced with an in-place merge. The fixtures use local bare remotes and controlled
failure wrappers, not external provider authentication. See [synchronization](synchronization.md).

Migration tests use synthetic legacy fixtures under
`internal/migration/testdata/bank-v1`, not a user's bank or the old executable.
The converter's preflight shares the memory engine's pure snapshot validation;
changes to this seam require the existing graph, integrity and synchronization
regressions. Tests cover raw extension precision, authorship/history, conflicting
heads, original snapshot bytes/empty directories, lock observations, stale inputs,
typed/CLI parity and retained staging/publication failures. Cross-builds still
do not establish native Linux filesystem/locking acceptance.

Structural checks do not establish model behavior: in 1.x a native forward
test caught an ambiguous no-save orientation sentence that the unit tests
could not. Repeat relevant fresh-session scenarios after Creed or server
instruction changes and record the exact tested binary identity.

Foundling fixtures exercise bounded local files and standalone Git sources without
executing source configuration. Their creation commands disable automatic Git
maintenance so background fixture writes cannot race source-preservation snapshots;
a trace regression guards that boundary and failures report changed paths without
dumping contents. Keep the full source-tree assertion, including Git metadata.
The native foundling pilot caught a nonempty-query discoverability/error problem
that deterministic storage tests did not expose; the resulting strict API test,
skill correction and actual fresh-session retest are documented in
[native foundling evidence](evidence/foundlings-native/README.md).

Opt-in [retrieval evaluations](retrieval.md) measure filesystem-backed memory,
scope routing, prompt hooks, foundlings and a compiled CLI using validated synthetic
fixtures. Corpus construction is outside timed sections. Report at least 20
samples for p95 and distinguish returned bytes, allocations, native counters and
fresh processes from OS-cold storage. Expensive scale measurements are not noisy
wall-time gates in CI; deterministic quality, freshness, corruption and budget
regressions remain required. The shared fixture generator is test-only, not a
second supported memory writer.

## Retrieval evaluation reports

`mandalore eval` runs an evaluation set through the server's retrieval and
writes two files to a new directory: `summary.json` (per set: questions,
hook and search top-1 and top-3, false injections, injected bytes, p95
latency; the hit-against-false-injection curve; model and gate versions;
the corrections it listed) and `questions.jsonl` (one line per question: its
ID, set, expected record, the ranked IDs search and the per-prompt context
returned, whether it injected, bytes and latency). Neither file holds prompt
text.

```sh
mandalore eval --set internal/server/testdata/context-eval.json --out ~/eval/3.0-dev
mandalore eval --set PRIVATE-SET --out DIR --corrections DIR/corrections.jsonl
```

- **Where results go.** The command refuses an output directory inside any
  Git worktree or repository, whatever its remotes, after resolving
  symlinks, and refuses an existing non-empty directory. Results from a
  private set never enter this repository; keep them, and the corrections
  log, beside each other outside any repository.
- **Corrections log.** One JSON object per line:
  `{"date":"YYYY-MM-DD","question_id":"short/3","release":"3.0.0","kind":"label","note":"…","expect":"record-…"}`.
  A `label` correction sets the question's expected record (`""` for "no
  record answers") before scoring; other kinds are kept as notes. A
  question ID is a position in one set file, and `summary.json` records
  that file's `set_sha256`; add the same `"set_sha256"` to a correction to
  have it refused if the set file changes. A malformed line, or a
  question or record the set doesn't have, refuses the run; a correction
  for a held-out question is listed, not applied, on a tuning run. The
  summary lists every correction and whether it was applied; stdout says
  only where the report went.
- **What it doesn't catch.** A work tree whose Git directory lives
  elsewhere with no `.git` inside it (a dotfiles repository with
  `core.worktree` set to your home, for example) isn't detected; keep
  results out of such a tree yourself.
- **Held-out split.** `--held-out` adds it. Compute it once per release on
  frozen code and never tune on it. A new tuning prompt must not reword a
  held-out question about the same record:
  `TestTuningPromptsStayAwayFromHeldOut` fails above a content-word
  overlap of 0.40. Reword the prompt by its overlap alone; don't run the
  held-out split to choose wording.
- **Hybrid.** `--embedder FILE` ranks with meaning search: FILE holds a
  server configuration's `embedder` object (the one `bin/fetch-embedder`
  prints). The command starts the embedder in its temporary directory,
  embeds the set's records, runs the questions and stops it; the summary's
  `model_version` names the model. Without it the run is keyword-only,
  which is 2.x's ranking.
- **The v2.5.1 baseline.** `internal/evaluation/testdata/baseline-2.5.1.json`
  holds v2.5.1's results on the public set, per set and per question.
  `bin/ci` fails when any tuning set does worse
  (`TestEvaluationMeetsTheBaseline`). After any change to the public set,
  run `bin/eval-baseline` (about a minute; it checks v2.5.1 out in a
  temporary worktree, adds the harness, edits no v2.5.1 file, and runs
  v2.5.1's own ranking) and commit the regenerated file. It is
  byte-identical on rerun.

## A 3.0 server and its embedder, locally

The private evaluation and any hands-on check of meaning search need the
real model on a development machine. Nothing here touches a live server or
signet; use synthetic or copied signets only.

```sh
bin/fetch-embedder ~/mandalore-embedder        # outside any repository; prints the "embedder" object
go build -o ~/mandalore-dev/mandalore ./cmd/mandalore
~/mandalore-dev/mandalore signet create --to ~/mandalore-dev/signets/dev/signet.db --name Dev --device-label "Dev server"
# Write ~/mandalore-dev/server.json (docs/server.md, Configuration) with the
# signet and the "embedder" object, and a short state_dir such as ~/mandalore-dev/state.
~/mandalore-dev/mandalore server status --config ~/mandalore-dev/server.json
~/mandalore-dev/mandalore serve --config ~/mandalore-dev/server.json
```

- `bin/fetch-embedder` downloads llama.cpp build b12909's release asset
  for this platform and Qwen3-Embedding-0.6B Q8_0 from a pinned revision,
  refusing either unless its SHA-256 matches. It refuses a directory
  inside a Git repository. `bin/ci` never runs it, and no test needs it:
  tests use a fake `llama-server` (`internal/embedder/fakeembed`) or a
  loopback test endpoint.
- The server's health (`server status`) shows `embedder` as `ok` once the
  model is up; it warns if the embedder has been down 5 minutes.
- The opt-in smoke test runs the real model under supervision:

  ```sh
  MANDALORE_EMBEDDER_BINARY=… MANDALORE_EMBEDDER_MODEL=… MANDALORE_EMBEDDER_SHA256=… \
    go test -count=1 -run TestRealModelSmoke -v ./internal/embedder
  ```

- `mandalore eval --embedder FILE --gate fitted` measures the fitted gate
  (on the model its fit was made for only), and `--second-stage FILE`
  adds a second stage from a file holding its object. The report's
  `gate_version` names the gate. Its second-stage deadline is 30 s, like
  its embedding deadline, so a slow machine measures the same gate.
- The opt-in fitting run refits the gate on the public tuning split with
  the real model; `bin/ci` never runs it. Save the object
  `bin/fetch-embedder` printed as a file, outside any repository:

  ```sh
  MANDALORE_FIT_GATE_EMBEDDER=~/mandalore-embedder/embedder.json \
  MANDALORE_FIT_GATE_OUT=$PWD/internal/retrieval/fitted-gate.json \
    go test -count=1 -run 'TestFitGate$' -v ./internal/server
  ```

  It logs the prompt counts, the hit-against-false-injection curve and the
  parameters; a changed model or tuning split needs a refit.
