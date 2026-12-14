# ADR 0004: System git by default, pure-Go engine as fallback

- **Status:** Accepted
- **Date:** 2026-12-10

## Context

Backups must reproduce repositories exactly: every ref type, SHA-256
repositories, partial clones, LFS, bundles and `fsck --full`. They must also
cope with very large monorepos. The pure-Go git implementation (go-git) is
convenient but lacks bundles, LFS and full fsck, and is slower on very large
repositories. The system git binary is the reference implementation.

## Decision

`git.engine: auto` (the default) uses the system `git` (and `git-lfs`) when
available. Otherwise it falls back to the built-in go-git engine. Operators
can force either engine with `system` or `builtin`. Both implement the same
`gitx.Engine` interface, and features the builtin engine lacks are reported
as unsupported, not silently skipped. Credentials reach the system git
through bilge-pump's own binary acting as `GIT_ASKPASS`, with values passed in
environment variables only.

## Consequences

- Maximum fidelity and performance in the common case. The container image
  includes git and git-lfs.
- Hosts without git still get basic backups through the builtin engine.
- `bilge-pump doctor` reports the active engine and its capabilities.
