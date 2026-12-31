> Current delivery authority: [local candidate delivery](delivery.md).
> The specialized commands and historical evidence below remain reference;
> Actions-only, numeric-run-ID, owner-exception and mandatory persistent-staging
> instructions are superseded for new work. Preserve product-specific safety,
> privacy, immutable-artifact and recovery checks.

# Delivery and releases

## Current state

Delivery profile: **artifact**. There is no staging service or hosted production
application. A GitHub Release publishes the candidate's seven files: four CLI
binaries, the bootstrap, the manifest and its checksums. No release publishes a
container image yet: operators build it from `packaging/server`, and a published
[server image](delivery.md#server-image) will follow in #188. The 2.x Claude
plugin was never a release asset; it installed from the repository's
marketplace and was removed after 3.0.0 (#229). The latest release is
[4.1.0](releases/4.1.0.md), and the [release records](releases/) keep the
1.x and 2.x history, when 1.x releases also shipped native plugin packages. Publication does
not automatically update an existing installation.

The product now has a pinned [local candidate builder](development.md#local-distribution-candidates),
checksummed platform assets, a compatibility manifest and read-only release
inspection and [CLI installation planning](interface.md#read-only-cli-installation-planning).
[Engineering evidence](evidence/distribution/README.md) records the
actual scope tested. Explicit plan/apply now supports owned CLI activation,
identity-checked recovery and retained rollback. The interactive installer/update
journey uses those same operations. A separate candidate
build/retention workflow and provenance/payload-verified nomination path are now
implemented; [their contracts and current verification limits](development.md#retained-actions-candidates)
are explicit. The [same-byte publisher component](development.md#same-byte-publisher-implementation)
now has simulated-provider staging, byte verification and retry coverage. The
artifact finalizer verifies the published product before updating its ledger.
The retained-candidate promotion workflow is integrated. Actual
[installer/recovery recordings](evidence/distribution/recovery/README.md) and
[fresh native candidate sessions](evidence/distribution/native-candidate.md) provide
source-bound contributor evidence. The release record distinguishes subsequent
hosted retention/nomination, scoped owner acceptance, actual publication and
post-publication verification from those earlier local engineering results.

The repository-specific publisher extends the template's nomination, acceptance
and ledger workflows; the shared template is unchanged. Workflow YAML and local
engineering artifacts alone do not establish a successful hosted release.

## Release contract

1. Merge reviewed and validated release-bearing work. Engineering self-review
   for the current MVP follows [the owner-authorized deviation](decisions/0001-mvp-self-review.md);
   it does not substitute for independent product acceptance below.
2. Build and retain one immutable candidate from the exact nominated source.
3. Record OS/architecture, runtime/plugin versions, digests, checks, known limits,
   supported schema/protocol versions and linked issues.
4. Obtain independent authorized acceptance of the actual artifact. Distinguish
   native macOS/Linux tests from compilation and model-free protocol checks.
5. Publish the same accepted bytes through a Git tag and GitHub Release; never
   rebuild mutable source during promotion.
6. Verify downloadable assets, checksums/manifests, fresh install, update and
   recovery before completing the issue/project release ledger.
7. Complete the [product-page closeout](product-page-closeout.md): publish the
   page and record that the live page shows the release, which can't be finalized
   before. If pending, say **product published; product page pending**. This does
   not undo artifact publication or change its acceptance.

Repository creation does not authorize a release. `VERSION` declares the intended
SemVer release, initially 1.0.0, with tag `vVERSION`. Candidate identity additionally
binds the exact commit and manifest digest; a shared version label is insufficient.
Current asset names and compatibility fields are defined by the v1 manifest.
The first same-byte publication used the guarded local promoter after explicit
owner authorization; no Actions credential was provisioned. Never treat old
My Friday releases as compatible Mandalore updates just because they contain Go.

## Product page

`bin/product-page` serves <https://mandalore.acoz.dev> as static files from a
Cloudflare Worker of its own, with no script, storage or paid feature
([closeout](product-page-closeout.md) has the procedure). The commands that change
Cloudflare read two environment variables, and fail naming the one that is missing:

- `CLOUDFLARE_API_TOKEN`: a token with Workers Scripts: Edit on that account.
  Attaching the address for the first time may also need Workers Routes: Edit on
  the zone.
- `CLOUDFLARE_ACCOUNT_ID`: the account's ID.

`build` and `verify` need neither. The token goes to Cloudflare's API only, and
never into output or a receipt.

## Configuration and recovery

### 3.0 backup secrets

The 3.0 server's backup (`internal/backup`, shipped in 3.0.0) reads two
secrets from the environment the operator gives the process. The `backup`
section of the server configuration names the variables in `identity_env` and
`signing_key_env` ([Backup](server.md#backup)); suggested names:

- `MANDALORE_BACKUP_IDENTITY`: the server's age X25519 identity
  (`AGE-SECRET-KEY-…`). Needed by the backup, the drill and
  `mandalore backup restore`.
- `MANDALORE_BACKUP_SIGNING_KEY`: the base64 Ed25519 seed that signs every
  backup object. Needed by the server only; restore and the drill verify
  with the public keys in the configuration.

A remote destination adds its own: for `s3`, the variables
`access_key_env` and `secret_key_env` name (and `session_token_env`, if
used), for example `MANDALORE_S3_ACCESS_KEY` and `MANDALORE_S3_SECRET_KEY`;
for `sftp`, the private key `private_key_env` names, for example
`MANDALORE_SFTP_KEY`. The server and `mandalore backup restore` and `drill`
need them. The server reads every one of these variables once at start and
then removes them from its environment, so no child process (canon
refresh's `git` and `ssh`) inherits them; restarting the server picks up
new values.

Give them all to the server's process environment from a secret store; never
write them to a file in the repository or the configuration. Neither is
ever written to a database, a log, a receipt or a destination. The owner also keeps an
offline age identity, whose recipient the configuration lists, for a
restore after losing the server. The server refuses to start with a
`backup` section whose secrets are missing or invalid.

Only Mandalore may open a live `signet.db` for writing. Another tool's
checkpoint can't drop backed-up data while the server runs, but it may
start a new backup generation.

Current variables: `CI_RUNNER=ubuntu-latest`, `DELIVERY_PROFILE=artifact`,
`STAGING_REQUIRED=false`, `ACCEPTANCE_COMPLETES_DELIVERY=false`,
`ACCEPTANCE_REQUIRED_CHECKS=ci`. Deliberately configure `ACCEPTANCE_ACTORS` for
independent acceptance before release; do not copy private account policies.
No provider service-account credentials are bundled or required.

Real publication also requires immutable releases to be explicitly enabled.
GitHub's [immutable-release settings endpoint](https://docs.github.com/en/rest/repos/repos?apiVersion=2026-03-10#check-if-immutable-releases-are-enabled-for-a-repository)
requires repository Administration:read. The publisher refuses before creating a
draft if that setting is disabled, missing or inaccessible, and rechecks it before
publishing. The planned scoped workflow token alone must not be assumed to provide
this administration read. The workflow now defines an optional
`RELEASE_POLICY_READ_TOKEN` secret binding for a deliberately authorized credential
with repository Administration:read. The command supports the same explicit
environment variable. It is used only for the policy GET, not release/upload APIs
or child authority-check processes. If absent, the publisher tries the explicit
release token and refuses if the setting cannot be read. The publisher itself
does not configure secrets, actors or repository policy. For v1.0.0, the owner
explicitly authorized enabling immutability and local publication. Acceptance
actors were deliberately configured through the recorded MVP acceptance policy.

This additional optional binding is a documented deviation from the earlier
no-new-secret assumption, required by GitHub's policy-read permission contract.
Provisioning remains a deliberate release prerequisite, not permission to copy
a maintainer's personal credential into Actions. The scoped workflow token remains
the release/ledger credential; the separate policy credential needs no write access.

Retain old immutable binaries and the CLI installer's retained runtimes. Preview
update/repair paths, reject unknown ownership, and preserve memory, server state,
auth and native settings. A binary rollback is not a safe data-schema downgrade by itself.
Retries reuse matching artifacts/tags and reject mismatches. Partial publication
is visibly incomplete. See [runbook](runbook.md).
