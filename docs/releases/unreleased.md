# Unreleased

Changes merged since 4.1.0, for the next release's notes. That release's PR
moves this text into its own notes and deletes this file.

Not complete: #473, #474 and #483 are also merged since 4.1.0 and still need
their notes here.

## Refit each harness to Creed version 16

An already fitted harness changes its `pre-compact` call to send the same
session ID as on `prompt`, as `session`, and reports `creed_version` 16.
Without a session ID it sends the call as before
([#489](https://github.com/acoz-labs/mandalore/issues/489)).
