# bilge-pump

**Backup and disaster recovery for your version control systems.**

<!-- Badges are added at public release (CI is manual-only until then). -->
![status: pre-release](https://img.shields.io/badge/status-pre--release-orange)
![license: Apache-2.0](https://img.shields.io/badge/license-Apache--2.0-blue)

`bilge` takes **complete**, **encrypted**, **verifiable** backups of GitHub
and Azure DevOps. A backup covers git data and everything around it: issues,
pull requests, wikis, pipelines, settings and more. It goes to the storage
you choose, under your retention and immutability rules, and scheduled
restore drills prove you can get it back.

It ships as a single static binary with a guided wizard, and as a container
with a web console and REST API for cloud-native deployments on AWS ECS,
Kubernetes or Azure Container Apps.

> **Status:** pre-release, under active development. Backup data formats
> are versioned, and compatibility is guaranteed from the first release on.

## Features

**Providers**

| | Git (all refs, LFS, wiki) | Collaboration data | Automation and settings |
|---|---|---|---|
| **GitHub** (github.com, Enterprise Cloud incl. EMU and ghe.com, Enterprise Server) | ✅ | issues, PRs and reviews, discussions, projects, releases and assets, gists | Actions, variables, secret names, environments, branch protection and rulesets, teams, permissions, webhooks, security settings |
| **Azure DevOps** (Services and Server) | ✅ | PRs and threads, work items with history and attachments, boards, test plans | pipelines (YAML and classic), variable groups, service connections (metadata), branch policies, teams, permissions, service hooks |
| **Plain git** (any HTTPS/SSH remote) | ✅ | — | — |
| GitLab, Bitbucket | planned (registered stubs) | | |

Packages and Artifacts are supported but opt-in. Secrets can't be read from
any platform, so bilge records their names and restores them as clearly
marked placeholders.

**Storage:** local disk / NAS / SMB · Amazon S3 and S3-compatible (MinIO,
Wasabi, Cloudflare R2, Backblaze B2, Ceph) · Azure Blob · Google Cloud
Storage · SFTP · WebDAV · rclone (70+ services).

**Formats:** `kopia` (deduplicated, the default) · `bundle` (plain
`git clone`-able bundles) · `archive` (self-contained `tar.zst`) · `mirror`
(browsable bare repositories) · `git-remote` (hot-standby replica on another
platform).

**Protection**

- Client-side age encryption, with keys wrapped by a passphrase, age escrow
  keys, AWS KMS, Azure Key Vault, GCP KMS or Vault Transit.
- WORM immutability (S3 Object Lock, Azure immutability, GCS retention) and
  legal holds.
- Grandfather-father-son retention with explainable decisions.

**Verification:** `git fsck` and checksums on every run, storage
verification, and scheduled **restore drills** with JUnit, JSON and
Markdown reports.

**Restore:** point in time, to a local directory, to any git URL, or to a
provider (same organization, a new one, or **across platforms**), with
metadata import and a detailed report. You can also restore a single file,
or restore **without bilge** using `git`, `age`, `tar` or `kopia`.

**Operations**

- Web console with OIDC SSO (Entra ID, Okta, Cognito and others), roles,
  API tokens and a hash-chained audit log.
- Scheduler, Prometheus metrics, OpenTelemetry tracing.
- Notifications through Slack, Teams, email, webhooks and PagerDuty.

**Deployment:** binaries for Linux, macOS and Windows (amd64 and arm64), a
container image, a Helm chart (server or CronJob mode), and a Terraform
module for AWS ECS Fargate.

## Quick start

```sh
# 1. Install (see docs/install.md for checksums and signature verification)
curl -LO https://github.com/bogware/bilge-pump/releases/latest/download/bilge_<version>_linux_amd64.tar.gz
tar -xzf bilge_*_linux_amd64.tar.gz bilge && sudo install bilge /usr/local/bin/

# 2. Create a configuration with the wizard
export GITHUB_TOKEN=github_pat_...
bilge init

# 3. Back up, inspect, restore
bilge backup
bilge snapshots list
bilge restore --unit github/github.com/example-org/repo/widgets --to local:./widgets

# 4. Prove it
bilge drill
```

Or run the server:

```sh
docker run -p 8080:8080 -v bilge-data:/data ghcr.io/bogware/bilge:latest
```

## Documentation

- [Install](docs/install.md) · [Quickstart](docs/quickstart.md) · [Concepts](docs/concepts.md)
- [Restore and disaster recovery runbook](docs/guides/restore.md)
- [GitHub](docs/guides/github.md) · [Azure DevOps](docs/guides/azure-devops.md) · [Storage](docs/guides/storage.md) · [Encryption](docs/guides/encryption.md) · [Retention](docs/guides/retention.md)
- [Server and web console](docs/guides/server.md) · [Docker](docs/deployment/docker.md) · [Kubernetes](docs/deployment/kubernetes.md) · [AWS ECS](docs/deployment/aws-ecs.md) · [Azure](docs/deployment/azure.md)
- [CLI reference](docs/reference/cli.md) · [Configuration reference](docs/reference/configuration.md) · [Metrics](docs/reference/metrics.md)
- [Security hardening](docs/operations/security.md) · [Architecture](docs/architecture/overview.md)
- [Example configurations](examples/)

## Security

Please report vulnerabilities privately. See [SECURITY.md](SECURITY.md).
Releases are signed with Sigstore cosign and ship with SBOMs and SLSA
provenance.

## Contributing

Contributions are welcome! Read [CONTRIBUTING.md](CONTRIBUTING.md). We use
the DCO (`git commit -s`), Conventional Commits and a local-first CI
(`go run ./tools/ci all`). Participation is governed by the
[Code of Conduct](CODE_OF_CONDUCT.md).

## License

[Apache License 2.0](LICENSE). Copyright 2026 bogware.
