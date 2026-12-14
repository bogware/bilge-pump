# ADR 0001: Kopia as the default backup format

- **Status:** Accepted
- **Date:** 2026-12-10

## Context

bilge-pump needs a default on-storage format that scales to tens of thousands of
repositories with frequent runs. It must be incremental, deduplicated,
encrypted, compressed and resilient, and it must work across every major
object store with immutability. Writing our own content-addressed
repository format would take years of hardening and would add to the risk
of data loss.

[Kopia](https://kopia.io) is a mature, Apache-2.0 licensed backup engine
written in Go and usable as a library (Velero uses it this way). It
provides content-defined chunking with deduplication across sources,
authenticated encryption, compression, error correction, and backends for
S3, Azure, GCS, B2, SFTP, WebDAV, rclone and filesystems, including S3
Object Lock and Azure immutability.

## Decision

Make `kopia` the default format, embedded as a library. Each unit is a kopia
snapshot source (`bilge-pump@bilge-pump:/<unit key>`). Kopia blobs live under
`<prefix>/kopia/`, next to bilge-pump's keyring. The repository password is
derived from the bilge-pump keyring, so one key-management model covers every
format.

We also ship simpler formats (`bundle`, `archive`, `mirror`, `git-remote`)
for portability and for users who want to restore with plain git or tar.

## Consequences

- Repeated runs over many similar repositories are very efficient.
- Repositories remain readable with the stock `kopia` CLI (documented in the
  restore runbook), which meets the "restorable without bilge-pump" goal.
- We depend on kopia's library API stability. Upgrades are manual and
  covered by format compatibility tests.
- The binary is larger because of kopia's storage SDK dependencies.
