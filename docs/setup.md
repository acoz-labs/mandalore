# CLI installation

Run `mandalore menu` to install, update or roll back the `mandalore` CLI. In
3.0 that is all it does: signets are created with `mandalore signet create`
and served by the [server](server.md), and the 2.x menu's signet,
synchronization and foundling journeys were removed with the checkout
commands ([3.0.0](releases/3.0.0.md#removed-and-renamed-commands)). An interactive terminal supports arrows or j/k, Enter/l
to select, Esc/h to go back, and gg/G for first/last. Text fields use ordinary
typing, not Vim command mode; Tab inserts the displayed default for editing.
Opening the menu changes nothing. Mutation confirmations default to No.

Use `--plain` for numbered prompts, pipes or assistive tooling. Non-terminal
and dumb-terminal streams select plain mode automatically; `MANDALORE_PLAIN=1`
also selects it. `NO_COLOR` removes color without disabling navigation. Status
labels remain explicit. In plain mode answers must end with a newline: EOF,
including an unfinished confirmation, never approves changes. `:back` cancels
a journey. Oversized input stops without interpreting subsequent bytes as choices.

## CLI installation and updates

**CLI · Install, update or select a retained runtime** offers the latest published
stable release, a specific version, an explicit local candidate, or a retained
manifest SHA-256. An unavailable release is reported without changing the machine.
The latest published version is [3.6.0](releases/3.6.0.md). This journey is also available directly
as `mandalore release install`, including `--plain` and optional `--prefix DIR`.

The preview shows source and content identities, compatibility, destination,
previous runtime and effects. Confirmation defaults to No. Applying activates only
an owned CLI launcher and retains older runtimes; it changes no memory. A launcher outside PATH is shown as a full command, not silently added
to shell settings. Missing receipt fields are displayed as None.

If activation was interrupted, inspect the retained phase and pending record and
reapply its exact reviewed plan through the [CLI recovery interface](interface.md#apply-a-reviewed-cli-installation).
The menu does not guess a replacement recovery plan or delete ambiguous state.
The guarded publication workflow is implemented under #11; it is not permission
to publish. Retained-candidate nomination, independent acceptance and explicit
release prerequisites remain separate from local installation.

## Agent-ready equivalents

Agents connect to memory through the server, not this menu: give the agent the
server's MCP URL and fit it from the Creed ([the server](server.md)).

Use `mandalore operations` for schemas and [the interface](interface.md) for
the `signet`, `release` and `call` commands. Agents should use structured
operations rather than menu keys. Installation operations remain CLI-only.
Complete JSON receipts are available there while the menu shows human
summaries.

Exit status is 0 on ordinary exit, 1 if an operation/output failed during the
invocation, 2 for invalid flags and 130 for process-context cancellation.
Exiting or cancelling never undoes an earlier completed step.
