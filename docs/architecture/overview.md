# Architecture overview

This document is the reference design for bilge-pump. It describes the moving
parts, the contracts between them and the guarantees each one gives. It is
written for contributors; operators should start with the
[user guides](../index.md).

## Goals

1. **Complete backups.** Everything needed to rebuild a VCS organization:
   git data (all refs, LFS, wikis), collaboration data (issues, pull requests,
   reviews, discussions, work items, boards), automation (pipeline
   definitions, variables, secret *names*), and configuration (branch
   protection, rulesets, policies, teams, permissions, webhooks).
2. **Restorable without bilge-pump.** Every format can be decrypted and read
   with standard tools (`git`, `tar`, `zstd`, `age`, `kopia`). Formats are
   documented and versioned, and readers for old versions are never removed.
3. **Safe by default.** Client-side encryption, least-privilege credentials,
   immutable storage support, integrity checks on every run, and scheduled
   restore drills.
4. **One engine, two front ends.** The `bilge-pump` CLI (including the guided
   wizard) and `bilge-pump server` (REST API and web console) both use the same
   engine packages.
5. **Pluggable.** Providers, storage backends, formats, KMS providers, secret
   resolvers and notifiers are registered behind small interfaces.

## Component map

```
                        ┌──────────────────────────────────────────────┐
  bilge-pump CLI ───────────►│                  engine                      │◄──── bilge-pump server
  (cobra + wizard)      │  backup · restore · verify/drill · prune     │      (API, web, scheduler,
                        └───┬───────────┬──────────────┬───────────────┘       job queue, auth, audit)
                            │           │              │
               ┌────────────▼──┐  ┌─────▼──────┐  ┌────▼─────────────┐
               │   provider    │  │    gitx    │  │      format      │
               │ github, ado,  │  │ system git │  │ kopia · bundle · │
               │ gitlab*, bb*, │  │ or go-git  │  │ archive · mirror │
               │ plaingit      │  └────────────┘  │ · git-remote     │
               └───────────────┘                  └────┬─────────────┘
                                                       │
                               ┌───────────────────────▼───────────┐
                               │ storage: filesystem · s3 · azure  │
                               │ · gcs · sftp · webdav · rclone    │
                               └───────────────────────────────────┘
   cross-cutting: config · secret · crypto/keyring · crypto/kms · retention ·
                  catalog · notify · telemetry · redact · lock
```

`*` = registered stubs that report "not yet supported".

## Package layout

| Package | Responsibility |
|---------|----------------|
| `cmd/bilge-pump` | Entry point. Also acts as the git askpass helper. |
| `internal/cli` | Cobra commands. Thin, delegates to `engine`. |
| `internal/wizard` | Interactive TUI flows (init, restore, verify) built with `huh`. |
| `internal/config` | Config model, YAML/TOML/JSON loading, defaults, validation, JSON Schema. |
| `internal/secret` | Secret reference resolution (`env:`, `file:`, `keyring:`, `vault:`, `aws-sm:`, `aws-ssm:`, `azure-kv:`, `gcp-sm:`). |
| `internal/crypto/keyring` | Envelope encryption. Each destination has an age identity wrapped by one or more key wrappers. |
| `internal/crypto/kms` | Key wrappers: AWS KMS, Azure Key Vault, GCP KMS, HashiCorp Vault Transit. |
| `internal/model` | Shared data types: units, manifests, snapshot info, artifact kinds. |
| `internal/provider` | Provider interface, registry and scope filtering. Each provider has its own sub-package. |
| `internal/gitx` | Git engine abstraction. System git (full features) and go-git (pure Go fallback). |
| `internal/storage` | Object storage interface and backends. |
| `internal/format` | Backup repository formats on top of storage. |
| `internal/retention` | Retention policy engine (pure functions). |
| `internal/catalog` | Local index of snapshots across destinations; rebuildable from the destinations. |
| `internal/engine` | Orchestration of backup, restore, verify, drill and prune. |
| `internal/notify` | Notifications: Slack, Microsoft Teams, email, generic webhook, PagerDuty. |
| `internal/telemetry` | slog setup, Prometheus metrics, OpenTelemetry tracing. |
| `internal/scheduler` | Cron scheduling with jitter, overlap prevention and missed-run handling. |
| `internal/server` | HTTP server: REST API, web console, auth (OIDC/local/tokens), RBAC, audit log, job queue, store. |
| `internal/redact` | Redaction of secrets in strings, URLs and errors. |
| `internal/lock` | Local file locks and distributed (storage-backed) leases. |
| `tools/ci` | Local CI driver (`go run ./tools/ci all`). |

## Core concepts

### Source, destination, policy

- A **source** is a configured provider instance with credentials and a
  scope, for example "GitHub enterprise `contoso`, all orgs, exclude
  archived".
- A **destination** is a storage backend plus a **format**, an encryption
  setup, compression and immutability settings.
- A **policy** connects sources to destinations. It also sets the schedule,
  the retention rules, the artifacts to back up, the verification settings
  and the notifications.

### Unit

The **unit** is the smallest thing that gets snapshotted:

- `repo`: one repository, with its git data, LFS objects, wiki and
  per-repository metadata.
- `org`: organization- or project-level metadata, such as teams, org
  secrets (names), rulesets, ADO work items, boards and variable groups.
- `gist`: one GitHub gist.

Each unit has a stable **unit key**, for example
`github/github.com/example-org/repo/widgets`. Snapshots, retention and
restores all work per unit, which keeps them parallel and granular. A
**run** is one execution of a policy and groups the snapshots it produced
through a `run` tag.

### Unit workspace (persistent cache)

Each unit has a persistent workspace under `<cacheDir>/units/<unit-key>/`:

```
repo.git/              bare mirror (git clone --mirror; later runs: fetch --prune)
wiki.git/              bare mirror of the wiki, if any
lfs/objects/…          LFS objects (git lfs fetch --all)
metadata/
  issues.jsonl         one JSON record per line
  pull_requests.jsonl
  …
  attachments/…        binary attachments referenced from metadata
manifest.json          unit manifest (refs, artifact list, checksums, counts)
```

Formats read the workspace directly. Because git fetches are incremental, the
workspace makes runs cheap. It is a cache: deleting it only costs time.

### Artifacts

Artifact kinds are enumerated in `internal/model/artifact.go`. Each provider
declares which kinds it supports through `Capabilities()`. Policies select
kinds with `artifacts:`. Defaults are everything except `packages`.

**Secrets** are never readable through provider APIs. bilge-pump records secret
names, scopes and metadata. On restore it creates every secret with the
placeholder value `BILGE_PUMP_PLACEHOLDER_<NAME>` and lists them in the restore
report so an operator can fill in the real values.

### Formats

| Format | Layout | Incremental | Dedup | Point-in-time | Best for |
|--------|--------|-------------|-------|---------------|----------|
| `kopia` (default) | Kopia repository | yes | content-defined chunks across all units | yes | general purpose, large estates |
| `bundle` | `git bundle` full + incremental chain per unit, plus `metadata.tar.zst` | yes | per unit | yes | portability (plain `git clone x.bundle`) |
| `archive` | one self-contained `tar.zst` per unit snapshot | no | no | yes | cold storage, tape, legal export |
| `mirror` | latest bare repo stored as browsable files, plus a snapshot ref log | objects only | git-level | yes, while objects are retained | browsable replica |
| `git-remote` | `git push --mirror` to another git server | yes | n/a | latest only | hot standby or cross-provider replica |

Every format implements the `format.Format` interface:

- `Write`: snapshot a unit workspace.
- `List`: list snapshots.
- `Materialize`: rebuild a unit workspace from a snapshot.
- `Delete`: delete a snapshot, honoring immutability.
- `Verify`: check integrity.
- `Maintenance`: housekeeping such as compaction.

Restore always goes **snapshot → materialized workspace → target**, so every
format supports every restore target.

### Storage

`storage.Backend` is a minimal object-store interface (put, get, stat, list,
delete) with an optional `Immutable` extension for WORM retention and legal
hold. The backends are filesystem (local, NAS and SMB paths), S3 and
S3-compatible stores (AWS, MinIO, Wasabi, Cloudflare R2, Backblaze B2,
Ceph), Azure Blob, Google Cloud Storage, SFTP, WebDAV and rclone (70+
services through `rclone serve`/`rcat`). The kopia format maps the same
configuration onto kopia's own blob storage drivers.

### Encryption

Each encrypted destination stores a **keyring** at `bilge-pump/keyring.json`:

- One or more **identities** (age X25519). The newest identity encrypts new
  data; older ones are kept for reading old data.
- Each identity is **wrapped** by one or more key wrappers: a passphrase
  (age scrypt), age recipients (escrow or break-glass keys), AWS KMS, Azure
  Key Vault, GCP KMS or Vault Transit. Any single wrapper can unlock it.
- Payload objects in the bundle, archive and mirror formats are standard
  [age](https://age-encryption.org) files. With the unwrapped identity, the
  `age` CLI can decrypt them without bilge-pump.
- For the kopia format, the repository password comes from the unwrapped
  identity, so kopia's own encryption is keyed through the same keyring.
- `encryption: none` is allowed. bilge-pump warns about it and records it in
  every manifest.

### Retention and immutability

`internal/retention` implements keep-last, keep-hourly/daily/weekly/monthly/
yearly (grandfather-father-son), keep-within a duration, keep-within per
bucket, keep-tagged and a minimum-keep floor. Decisions are pure and
explainable: every kept snapshot carries the reasons it was kept.

On destinations that support it, immutability is applied at write time:
S3 Object Lock in governance or compliance mode, Azure version-level
immutability policies, and GCS object retention. Legal holds can be placed
and released per snapshot. Prune never deletes a snapshot while its
retain-until date is in the future or a legal hold is set.

### Verification and drills

- **Per run:** `git fsck --full` on each workspace, manifest checksums, and a
  post-write check that the stored refs match the manifest.
- **Verify:** a storage-level integrity check for each format. Kopia reads
  back content blocks; the other formats compare object checksums and
  sizes.
- **Drill:** on a schedule, restore a random sample of units from the latest
  snapshot into a scratch area (optionally also to a sandbox provider org),
  fsck them, compare refs and metadata counts, and publish a report (JSON,
  JUnit, Markdown), metrics and notifications.

### Engine flow (backup)

1. Resolve the policy, its sources and destinations, and secrets.
2. Discover units for each source and apply the scope filters.
3. For each unit, in a bounded worker pool:
   1. Lock the workspace.
   2. Update the git mirror, LFS objects and wiki mirror.
   3. Export metadata.
   4. Write the manifest.
   5. Run fsck.
   6. Write a snapshot to each destination.
   7. Record the results.
4. Apply retention for each destination (prune), then run maintenance.
5. Update the catalog, emit metrics and audit events, and send
   notifications.

Unit failures are isolated: the run succeeds, partially succeeds or fails,
with a result per unit.

### Engine flow (restore)

1. Select a snapshot by destination, unit and time or ID. Point-in-time
   selection picks the newest snapshot at or before the given time.
2. Materialize it into a temporary workspace.
3. Restore to the target:
   - `local`: a bare repo or working tree.
   - `git`: any URL, pushed with `--mirror` after ref filtering.
   - `provider`: create the repository if needed, push git, LFS and wiki,
     then import metadata, mapping authors where possible and adding
     attribution notes otherwise.
4. Produce a restore report: what was restored, what was skipped, and which
   secrets are placeholders.

Granular restores can target a single ref, a path at a ref, or a single
artifact kind.

## Server

`bilge-pump server` runs the scheduler, the job workers, the REST API (`/api/v1`,
OpenAPI spec at `/api/v1/openapi.json`), the web console, `/metrics`,
`/healthz` and `/readyz`.

- **Store:** SQLite by default (pure Go, single node) or PostgreSQL. Use
  PostgreSQL for high availability, for example multiple ECS tasks. Jobs are
  leased with `FOR UPDATE SKIP LOCKED`.
- **Config:** either a file (GitOps, read-only in the console) or the
  database (editable in the console, versioned, with history). Either can be
  exported as YAML.
- **Auth:** OIDC (Entra ID, Okta, Cognito, Google, any compliant issuer) with
  group-to-role mapping, local users (argon2id), and hashed API tokens.
- **Roles:** `viewer`, `operator` (run backups, verify, restore to local or
  sandbox targets) and `admin` (configuration, users, restores to
  production). A `workspace` column is reserved for future multi-tenancy.
- **Audit:** an append-only, hash-chained audit log of every mutating action,
  backup, restore and login. It can be exported.
- **Web console:** server-rendered HTML with a small amount of vanilla JS
  (no Node toolchain or npm dependencies) and a strict CSP. Live job logs
  use Server-Sent Events.

## Security model

- Secrets live only in secret stores or the OS keychain. The config file
  holds references, never values.
- Git credentials reach `git` through an askpass helper (the `bilge-pump` binary
  itself) using process environment variables, never command-line
  arguments.
- All logs and errors pass through `internal/redact`.
- The server sets HSTS, a strict CSP, `X-Content-Type-Options` and frame
  denial, and enforces cross-origin protection on state-changing requests.
- Releases are reproducible and signed (cosign), with SBOMs and SLSA
  provenance. See [supply chain security](../operations/supply-chain.md).

## Compatibility

Every manifest and on-storage object carries a `formatVersion`. Readers
support every version ever released. Changes to formats require an ADR in
`docs/architecture/decisions/`.
