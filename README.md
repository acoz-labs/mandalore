# Mandalore

Your lore, across time and space. This is the way.

Automatic, durable memory across agents and tools. Bring your own agent;
Mandalore supplies structured, backed-up memory through a shared engine, a
single-writer MCP server, an admin CLI and a thin Claude plugin.

## Status

This is the memory-only successor to [My Friday](https://github.com/acoz-labs/my-friday).
`main` is 3.0 development, not released: the [Mandalore server](docs/server.md)
(`mandalore serve`) keeps each signet in one SQLite database, `signet.db`, is
its only writer, and backs it up continuously, encrypted, to the destinations
its configuration names. 2.x releases, from the `2.x` branch, keep each signet
in a Git checkout and push it to a remote; a 2.x server moves to 3.0 with
`mandalore migrate from-2x`. Agents read and write through it over MCP: the
[Claude plugin](plugins/claude/README.md) in Claude Code, or a connector in the
Claude app. If the server is unreachable, agents carry on without memory (fail
open). The repository also contains the memory engine, the admin CLI and guided
menu, the [1.x cutover](docs/migration-2.0.md), explicit memory-only migration,
foundling consultation/selective promotion, retrieval evaluation, versioned
candidate builds with guarded same-byte release tooling, and synthetic
regression tests.

The latest release is [2.5.1](docs/releases/2.5.1.md).
In 1.x each device synchronized its own Git clone around agent sessions,
through a stdio MCP server, lifecycle hooks and native Claude Code, Codex, Pi
and Hermes plugins; the [release records](docs/releases/) keep that history.
2.0 removes them, along with Razor Crest. Codex, Pi and Hermes plugins are
paused until they're ported to the server model.

## A small vocabulary

- **Mandalore**: the application, CLI (`mandalore`) and native plugin name.
- **Signet**: your private memory bank: a `signet.db` from 3.0, a Git checkout
  in 2.x. `signet` is a suggested name, not a required name or a public
  repository.
- **This is the way**: the memory skill (`this-is-the-way`) and an optional explicit
  cue to remember confirmed knowledge from the current conversation.
- **Foundlings**: linked historical references, kept separate from current memory.
- **The Armorer**: the skill (`the-armorer`) that diagnoses a client's connection
  to the server.
- **Server**: `mandalore serve`, the [single-writer MCP server](docs/server.md)
  that replaced the Razor Crest candidate in 2.0.

Learning should work without the cue. Memory is revisable evidence, not rules
that override current user direction. Journals are semantic summaries, not a
promise to preserve every word.

## Boundaries

Remember decisions, preferences, facts, lessons and procedures with scope,
source, time, device/harness provenance and explicit supersession. Keep native
tools, skills, model access, authentication and working directories intact.

This is not an assistant builder, credential vault, capability marketplace,
account-role framework, scheduler or computer-control system. Native thread
portability is not included.

## Documentation

- [Product contract](docs/product.md)
- [Architecture and implementation status](docs/architecture.md)
- [Signet data format](docs/signet-format.md) and [source extraction](docs/memory-extraction.md)
- [Admin CLI, operation catalog and machine bindings](docs/interface.md)
- [Git synchronization, offline work and freshness](docs/synchronization.md)
- [Mandalore server](docs/server.md), its [2.0](docs/design/2.0.md) and [3.0](docs/design/3.0/README.md) designs and the [cutover from 1.x](docs/migration-2.0.md)
- Deploying the server: [work laptop on loopback](docs/deploy/local.md) and [Cloudflare Tunnel](docs/deploy/cloudflare-tunnel.md)
- [Privacy, retention and the limits of forgetting](docs/privacy.md)
- [Guided setup and CLI installation](docs/setup.md) and [historical foundlings](docs/foundlings.md)
- [Claude plugin](plugins/claude/README.md) and its [native evidence](docs/evidence/2.0/claude-plugin.md)
- [Migration and predecessor disposition](docs/migration.md)
- [Roadmap](docs/roadmap.md) and [issues](https://github.com/acoz-labs/mandalore/issues)
- [Development](docs/development.md), [releases](docs/deployment.md), [runbook](docs/runbook.md)
- [Contributing](CONTRIBUTING.md) and [security/privacy](SECURITY.md)

Run `mise exec go@1.26.11 -- bin/ci`, or `bin/container bin/ci` with Docker.
The managed workflow uses issues, design/implementation PRs, recorded engineering
review, exact-candidate acceptance and GitHub Releases. The current MVP permits
[engineering self-review](docs/decisions/0001-mvp-self-review.md), not fabricated
independent acceptance. See [SDLC](docs/operations/sdlc.md).

## Install

The latest release is [2.5.1](docs/releases/2.5.1.md); the
[release records](docs/releases/) describe the 1.x installation. In 2.0 one [server](docs/server.md) owns each signet and agents
connect to it over MCP:

1. **Get `mandalore`.** Install it with the release's bootstrap
   ([Installing 2.0](docs/releases/2.0.0.md#installing-20); for an existing
   server, see [Upgrading to 2.5.1](docs/releases/2.5.1.md#upgrading)):

   ```sh
   curl -fsSLO https://github.com/acoz-labs/mandalore/releases/download/v2.5.1/install.sh
   sh install.sh 2.5.1
   ```

   Or build the server image locally from packaging/server on the `2.x`
   branch ([Docker](https://github.com/acoz-labs/mandalore/blob/2.x/docs/server.md#docker)).
   A published image will follow
   ([#188](https://github.com/acoz-labs/mandalore/issues/188)).
2. **Prepare the signet.** A 2.5.1 server needs its own checkout, as the
   [server guide on the `2.x` branch](https://github.com/acoz-labs/mandalore/blob/2.x/docs/server.md) describes; coming from 1.x, follow
   [the cutover](docs/migration-2.0.md). On `main` (3.0, not
   released) a new signet is a `signet.db`
   ([A new signet](docs/server.md#a-new-signet)), and a 2.x server moves over
   with `mandalore migrate from-2x`
   ([Moving from 2.x](docs/server.md#moving-from-2x)).
3. **Configure and run the server.** Write its 2.5.1
   [configuration](https://github.com/acoz-labs/mandalore/blob/2.x/docs/server.md#configuration), then run it as a
   service: `mandalore server install-launchd --config FILE` on macOS, or the
   [Docker image](https://github.com/acoz-labs/mandalore/blob/2.x/docs/server.md#docker). `main`'s guides describe the
   unreleased 3.0 configuration, which 2.5.1 rejects.
4. **Choose where it listens.** A [work laptop](https://github.com/acoz-labs/mandalore/blob/2.x/docs/deploy/local.md) keeps it
   on loopback; a [home server](https://github.com/acoz-labs/mandalore/blob/2.x/docs/deploy/cloudflare-tunnel.md) puts it behind
   Cloudflare Tunnel for Claude on every device.
5. **Connect Claude.** Install the [Claude plugin](plugins/claude/README.md) with
   `/plugin install mandalore --marketplace acoz-labs/mandalore`, or add a
   connector in the Claude app, and give it the server's MCP URL,
   such as `http://127.0.0.1:8730/mcp` locally or `https://memory.example.com/mcp`
   through a tunnel. With OAuth, approve the client with your owner passkey.
   Using both? A connector with the plugin's URL replaces the plugin's server in
   Claude Code and stops its recall hook; deny it there as the
   [plugin guide](plugins/claude/README.md#plugin-and-connector-together) shows.

Independent community project; not affiliated with or endorsed by Lucasfilm or
Disney. The theme is naming and prose; no official artwork is bundled.
