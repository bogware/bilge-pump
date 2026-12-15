# Changelog

All notable changes to this project are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project uses
[Semantic Versioning](https://semver.org/). Release notes on GitHub are
generated from [Conventional Commits](https://www.conventionalcommits.org/);
this file summarizes what matters to operators.

## [Unreleased]

## [0.6.2] - 2026-12-15

### Security

- Release archives are reproducible: building a tag again gives identical
  files. Every release is rebuilt on a second machine and is only signed if
  the archives match.
- The container image and the Helm chart have SLSA Build Level 3 provenance,
  like the archives. Provenance comes from GitHub artifact attestations and
  is signed by a separate workflow that never runs build code; check it with
  `gh attestation verify`. The archived `slsa-github-generator` is no longer
  used, so `slsa-verifier` no longer applies, and the provenance file in the
  release is now `bilge-pump.intoto.jsonl`.
- Release builds use no shared caches, can only reach listed network hosts
  and have no access to the Homebrew and Scoop keys.

## [0.6.1] - 2026-12-15

### Fixed

- Filesystem storage: when several processes used a destination at the same
  time, writing a lock file could fail because another process had just
  removed the empty directory. On Windows, a lock that was being read could
  not be released, and the others waited until it expired.

## [0.6.0] - 2026-12-15

### Added

- Repositories that have not changed since their newest snapshot keep it
  instead of being exported again, which saves most of the API calls and
  time in large organizations. Every repository is still captured in full at
  least every 7 days (`policies[].incremental`). `backup --full` captures
  everything.
- In a repository or project that did change, reviews, comments, revisions,
  threads, release assets and attachments are fetched only for the items
  that changed.
- Source alerts: runs compare branches and tags with the previous snapshot
  and warn about rewritten default branches, moved or deleted tags, mass
  deletion, and repositories that disappeared. The new `source-alert` event is
  part of the default notification subscription.
- Amazon SNS notifications (`type: sns`).
- AWS module: `mode = "scheduled"` runs backups, verification and restore
  drills as Fargate tasks started by EventBridge Scheduler, with nothing
  running in between. The module can generate the whole configuration from a
  list of `sources`, and adds an SNS topic with alarms for missed backups and
  failed tasks, copies in other regions or accounts, and a `bucket` module for
  them.
- `backup --shard 2/4` backs up one part of a policy, so that several tasks
  can share a large one. The AWS module does this with `shards`.
- A run of a policy that is still in progress makes the next one end as
  `skipped` (exit code 4) instead of competing with it.
- The server logs a `job finished` line for every job.
- `sources check` and backups warn when a GitHub credential can't see all
  repositories of an organization. GitHub leaves those out silently, so the
  backup looked complete.

### Fixed

- Destinations with `governance` or `compliance` immutability locked the
  backups, but not the keyring that decrypts them. A copy of it is now locked
  as well.
- Kopia format: applying retention took seconds for every single snapshot,
  hours for thousands of repositories. Deletions and lock renewals are now
  written together, and locks are renewed about once a day instead of in
  every run.
- AWS module: tasks stopped right after they started because `/tmp` was not
  writable on Fargate; the first console tasks failed until the database was
  ready; every `terraform apply` replaced task definitions that had not
  changed; and a database could not be deleted when the final snapshot of an
  earlier deployment with the same name still existed.
- Space of deleted snapshots was never freed, and with the kopia format the
  object locks of data shared with older snapshots ran out while newer
  snapshots still used it. Full maintenance now runs once a day and renews
  the locks of all stored data on destinations with `governance` or
  `compliance` immutability, with or without `extendOnRetain`.
- Two processes that used a new kopia destination for the first time at the
  same moment could leave it unreadable.
- Mirror format: maintenance could delete a file that a backup running at the
  same time had just decided to reuse.
- GitHub: an exhausted rate limit held up every organization and API of a
  source. Limits are now tracked per App installation and API, and long
  waits are logged.
- Azure DevOps: throttling in one organization held up the others of the same
  source. Long waits are logged.
- Git remotes over HTTPS that need credentials: verifying a replica and the
  first write to a new remote failed with an authentication error when using
  system git.
- Commands started inside a damaged git repository could not list the refs of
  remotes.
- A download that fails halfway no longer leaves a partial file in the
  snapshot.
- Azure DevOps: a long-running daemon or server kept backing up the branch
  policies and service hooks it had read in its first run.
- AWS module: `create_rds = true` failed because RDS for PostgreSQL doesn't
  accept a hyphen in the database and user name.
- Builds installed with `go install` report their version.

### Security

- Container images have a GitHub build provenance attestation, in addition to
  their signature.

## [0.5.0] - 2026-12-14

The first public release.

### Sources

- **GitHub:** github.com, GitHub Enterprise Cloud (including Enterprise
  Managed Users and ghe.com data residency) and GitHub Enterprise Server.
  Authentication with fine-grained or classic personal access tokens, GitHub
  Apps or a browser device login.
- **Azure DevOps:** Services and Server, with personal access tokens or
  Microsoft Entra ID (service principal, workload identity, managed
  identity).
- **Plain git:** any HTTPS or SSH remote.
- Scope by organization, user, project or repository list, with include and
  exclude patterns, forks and archived repositories.
- `restoreOnly` sources that are never backed up and only provide
  credentials for restores, such as a GitHub App or a dedicated restore
  account.

### Backup

- All refs, Git LFS objects and wikis, kept in a persistent mirror cache so
  later runs fetch only what changed.
- GitHub metadata: issues, pull requests and reviews, discussions, projects,
  releases and assets, gists, labels, milestones, Actions workflows and
  variables, environments, branch protection and rulesets, teams,
  permissions, webhooks and security settings. Packages are opt-in.
- Azure DevOps metadata: pull requests and threads, work items with history
  and attachments, boards, test plans, YAML and classic pipelines, variable
  groups, service connections (metadata only), branch policies, teams,
  permissions and service hooks. Artifacts feeds are opt-in.
- Secret names are recorded. Secret values can't be read from any
  platform.
- Five storage formats: `kopia` (deduplicated, the default), `bundle`,
  `archive`, `mirror` and `git-remote` (a hot-standby replica).
- Storage on local disk, Amazon S3 and S3-compatible services, Azure Blob
  Storage, Google Cloud Storage, SFTP, WebDAV and rclone. One policy can
  write to several destinations.

### Protection

- Client-side age encryption. Keys can be wrapped by a passphrase, age
  escrow keys, AWS KMS, Azure Key Vault, Google Cloud KMS or Vault Transit.
  `bilge-pump keys` rotates and re-wraps them.
- Encrypted destinations are authenticated:
  - Each snapshot document carries an HMAC that covers the hash of every
    object it references.
  - Each keyring identity is endorsed by the one before it.
  - Each host pins the keyring it trusts.
  - Tampered, downgraded or forged data fails closed on restore and verify.
- Immutability through S3 Object Lock, Azure immutability policies and
  Google Cloud Storage retention, plus legal holds on snapshots.
- Grandfather-father-son retention, with an explanation for every keep or
  delete decision.
- Repository content and configuration are not trusted. Restores never
  take git config, hooks or links from storage. Every git command runs with
  hooks and command-running transports disabled, and LFS endpoints are
  pinned to the remote.
- **Write guard:** bilge-pump never writes to anything it backs up. It writes
  only to resources it created or that you explicitly adopt. Every API
  request and git push is checked against a ledger of owned and protected
  resources, and anything not allowed is refused before it leaves the
  process.

### Verification and restore

- `git fsck` and checksums on every run, `bilge-pump verify` for stored data, and
  scheduled restore drills with JUnit, JSON and Markdown reports.
- Point-in-time restore to a local directory, to any git URL, or to a
  provider: the same platform or across platforms. Issues, pull requests,
  work items, releases, wikis and settings are imported, and a restore
  report lists every manual step.
- Restore plans (`--dry-run`) that flag problems before anything is
  created. Examples: commit messages that would link to or close issues on
  the target server, and GitHub's push protection for private email
  addresses.
- Single-file restore (`bilge-pump restore file`), and documented recovery
  without bilge-pump, using standard tools.

### Operations

- A guided setup wizard (`bilge-pump init`), `bilge-pump doctor` diagnostics, and a
  terminal restore wizard.
- `bilge-pump daemon` for schedules on a single host.
- `bilge-pump server`: a web console, REST API with OpenAPI, scheduler and job
  workers. It supports SQLite or PostgreSQL, OIDC single sign-on, local
  accounts, roles, API tokens and a hash-chained audit log. With no
  configuration file it starts in database mode.
- Prometheus metrics, OpenTelemetry tracing, and structured logs with
  secrets redacted.
- Notifications through Slack, Microsoft Teams, email, webhooks and
  PagerDuty.
- Binaries for Linux, macOS and Windows (amd64 and arm64), a multi-arch
  container image, a Helm chart (server or CronJob mode) and a Terraform
  module for AWS ECS Fargate.
- Signed releases: cosign signatures, SBOMs, SLSA provenance and GitHub
  artifact attestations.

### Known limitations

- A destination whose keyring was deliberately re-created is refused on
  hosts that trusted the old one, until `keyring-trust.json` for that
  destination is removed from the host's cache directory.

- GitLab and Bitbucket sources are not implemented yet.
- A restore never writes into an existing source repository. To roll a
  repository back, restore it to a new name, check it, then swap the names.
  See the [restore runbook](docs/guides/restore.md).
- On Windows hosts, repositories whose names are reserved device names
  (such as `con` or `aux`) can't be stored by the file-based formats.

[Unreleased]: https://github.com/bogware/bilge-pump/compare/v0.6.2...HEAD
[0.6.2]: https://github.com/bogware/bilge-pump/compare/v0.6.1...v0.6.2
[0.6.1]: https://github.com/bogware/bilge-pump/compare/v0.6.0...v0.6.1
[0.6.0]: https://github.com/bogware/bilge-pump/compare/v0.5.0...v0.6.0
[0.5.0]: https://github.com/bogware/bilge-pump/releases/tag/v0.5.0
