<div align="center">

# bilge-pump

**Backup and disaster recovery for GitHub and Azure DevOps**

Complete, encrypted, verifiable backups of your source code *and everything
around it*, stored where you choose. Scheduled drills prove that you can
restore them.

[![CI](https://github.com/bogware/bilge-pump/actions/workflows/ci.yml/badge.svg)](https://github.com/bogware/bilge-pump/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/bogware/bilge-pump?sort=semver)](https://github.com/bogware/bilge-pump/releases)
[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/bogware/bilge-pump/badge)](https://scorecard.dev/viewer/?uri=github.com/bogware/bilge-pump)
[![Go Report Card](https://goreportcard.com/badge/github.com/bogware/bilge-pump)](https://goreportcard.com/report/github.com/bogware/bilge-pump)
[![License: Apache-2.0](https://img.shields.io/badge/license-Apache--2.0-blue)](LICENSE)

[Documentation](https://bogware.github.io/bilge-pump/) ·
[Quickstart](docs/quickstart.md) ·
[Restore runbook](docs/guides/restore.md) ·
[Releases](https://github.com/bogware/bilge-pump/releases)

</div>

---

Your repositories are more than git history. A platform outage, a deleted
organization, a compromised account or a bad migration takes the issues,
pull request reviews, wikis, pipelines, permissions and settings with it.
That is the institutional knowledge a `git clone` doesn't capture.

`bilge` backs all of it up into storage you control, encrypted before it
leaves the machine. Restores are tested on a schedule, so when you need one
you are following a procedure you have already run. It ships as one static
binary for laptops and cron jobs, and as a container with a web console and
REST API for teams.

## Why bilge

- **Complete.** All refs, LFS objects and wikis, plus the collaboration and
  configuration data around them: issues, pull requests and reviews,
  discussions, projects, releases, work items with history, pipelines,
  branch protection, teams and permissions.
- **Safe by design.** bilge **never writes to anything it backs up**. Its
  write guard refuses, before the request leaves the process, any change to
  a source organization, project or repository, and any change to a
  resource bilge didn't create. No flag overrides it. See
  [Safety](docs/guides/safety.md).
- **Encrypted and immutable.** Client-side [age](https://age-encryption.org)
  encryption, with keys wrapped by a passphrase, offline escrow keys, AWS
  KMS, Azure Key Vault, Google Cloud KMS or Vault Transit. Optional WORM
  storage: S3 Object Lock, Azure immutability policies, GCS retention,
  and legal holds.
- **Proven, not assumed.** Every run checks repositories with `git fsck`
  and stored data with checksums. Scheduled **restore drills** restore a
  sample of repositories, verify them, and publish JUnit, JSON and Markdown
  reports.
- **No lock-in.** Restore to a directory, to any git server, or to a
  provider: the same organization, a new one, or **across platforms**
  (Azure DevOps to GitHub and back). Every format can be restored without
  bilge, using `git`, `age`, `tar` and `zstd`, or `kopia`. The steps are
  documented.
- **Runs anywhere.** Linux, macOS and Windows on amd64 and arm64. A
  container image, a Helm chart and a Terraform module for AWS ECS Fargate.

## What gets backed up

| Platform | Git data | Collaboration | Automation and settings |
|---|---|---|---|
| **GitHub**<br><sub>github.com, Enterprise Cloud (incl. EMU and ghe.com), Enterprise Server</sub> | All refs, LFS, wiki | Issues, pull requests and reviews, discussions, projects, releases and assets, gists | Actions workflows, variables, secret names, environments, branch protection and rulesets, teams, permissions, webhooks, security settings |
| **Azure DevOps**<br><sub>Services and Server</sub> | All refs, LFS, wiki | Pull requests and threads, work items with history and attachments, boards, test plans | YAML and classic pipelines, variable groups, service connections (metadata), branch policies, teams, permissions, service hooks |
| **Any git server**<br><sub>HTTPS or SSH</sub> | All refs, LFS | n/a | n/a |

Packages and Artifacts feeds are supported and opt-in. No platform lets
anyone read secret values, so bilge records secret names. A restore creates
those secrets as clearly marked placeholders and lists each one for you.

GitLab and Bitbucket are on the [roadmap](#project-status).

## Storage and formats

**Storage:** local disk, NAS and SMB, Amazon S3 and any S3-compatible
service (MinIO, Wasabi, Cloudflare R2, Backblaze B2, Ceph), Azure Blob
Storage, Google Cloud Storage, SFTP, WebDAV, and more than 70 services
through rclone. One policy can write to several destinations, for a 3-2-1
setup.

| Format | Best for |
|---|---|
| `kopia` *(default)* | Deduplicated, incremental, compressed snapshots. Smallest footprint for frequent backups. |
| `bundle` | Plain git bundles that any `git clone` can read. |
| `archive` | Self-contained `tar.zst` per repository, with metadata. |
| `mirror` | Browsable bare repositories. |
| `git-remote` | A hot-standby replica on another git server or platform. |

## Quick start

**1. Install.** Download a release archive for your platform. The
[install guide](docs/install.md) shows how to verify its signature.

```sh
VERSION=0.1.0
curl -LO https://github.com/bogware/bilge-pump/releases/download/v${VERSION}/bilge_${VERSION}_linux_amd64.tar.gz
tar -xzf bilge_${VERSION}_linux_amd64.tar.gz bilge
sudo install -m 0755 bilge /usr/local/bin/bilge
```

Or build it from source with Go 1.26+:
`go install github.com/bogware/bilge-pump/cmd/bilge@latest`.

**2. Configure.** The guided wizard writes a `bilge.yaml` that holds only
secret *references*, never secret values, and then runs `bilge doctor`.

```sh
export GITHUB_TOKEN=github_pat_...   # a read-only token is enough
bilge init
```

**3. Back up, inspect, restore, prove.**

```sh
bilge backup
bilge snapshots list
bilge restore --unit github/github.com/example-org/repo/widgets --to local:./widgets
bilge drill
```

Restore a repository as it was on a given day, into a new GitHub repository,
with its issues, pull requests, releases and settings:

```sh
bilge restore --unit github/github.com/example-org/repo/widgets --at 2026-12-01 \
  --to provider:github/example-org-restore/widgets --create
```

### Run the server

```sh
docker run -d -p 8080:8080 -v bilge-data:/data ghcr.io/bogware/bilge:latest
docker logs <container>   # prints the one-time admin password
```

The server runs the scheduler, job workers, the web console and the REST
API. With no configuration file it starts in database mode, and you set up
sources, destinations and policies in the console. For production, add
OIDC single sign-on (Microsoft Entra ID, Okta, Amazon Cognito, Google,
Keycloak) and PostgreSQL. See the [server guide](docs/guides/server.md) and
the [deployment guides](docs/deployment/docker.md).

## How it works

```mermaid
flowchart LR
    subgraph Sources["Sources (read-only)"]
        GH[GitHub]
        ADO[Azure DevOps]
        GIT[Any git server]
    end
    subgraph bilge
        direction TB
        M[Mirror cache<br/>incremental fetch]
        X[Metadata export]
        V[fsck and checksums]
        E[age encryption]
    end
    subgraph Storage["Your storage"]
        S3[(S3 / Blob / GCS<br/>WORM optional)]
        FS[(Disk / NAS / SFTP)]
    end
    GH & ADO & GIT --> M & X
    M & X --> V --> E --> S3 & FS
    S3 & FS -. restore and drills .-> WG{{"Write guard:<br/>new or bilge-owned<br/>targets only"}}
    WG -.-> T[New repos, any platform,<br/>or a local directory]
```

1. **Discover.** bilge lists the repositories in scope: organizations,
   projects, users or explicit lists, with include and exclude patterns.
2. **Fetch.** Each repository goes into a persistent bare mirror, so later
   runs only fetch what changed. LFS objects and wikis come along with it.
3. **Export.** Metadata is exported through the platform APIs as
   versioned JSON Lines, within the platforms' rate limits.
4. **Verify and store.** Data is checked, encrypted, written to every
   destination, and recorded in a snapshot manifest.
5. **Retain.** Grandfather-father-son retention, with an explanation for
   every keep or delete decision. Immutable storage is honored.

Read more in the [architecture overview](docs/architecture/overview.md) and
the [design decisions](docs/architecture/decisions/).

## Documentation

| Get started | Operate | Reference |
|---|---|---|
| [Install](docs/install.md) | [Backup](docs/guides/backup.md) | [CLI](docs/reference/cli.md) |
| [Quickstart](docs/quickstart.md) | [Restore and disaster recovery](docs/guides/restore.md) | [Configuration](docs/reference/configuration.md) |
| [Concepts](docs/concepts.md) | [Verification and drills](docs/guides/verify-and-drills.md) | [Secret references](docs/reference/secret-references.md) |
| [GitHub](docs/guides/github.md) | [Safety: never touching sources](docs/guides/safety.md) | [REST API](docs/reference/api.md) |
| [Azure DevOps](docs/guides/azure-devops.md) | [Storage](docs/guides/storage.md) and [Encryption](docs/guides/encryption.md) | [Metrics](docs/reference/metrics.md) |
| [Plain git](docs/guides/plain-git.md) | [Retention and immutability](docs/guides/retention.md) | [Example configurations](examples/) |
| [Server and web console](docs/guides/server.md) | [Monitoring](docs/operations/monitoring.md) and [Troubleshooting](docs/operations/troubleshooting.md) | [Architecture](docs/architecture/overview.md) |
| [Docker](docs/deployment/docker.md) · [Kubernetes](docs/deployment/kubernetes.md) | [Security hardening](docs/operations/security.md) | [Upgrades](docs/operations/upgrades.md) |
| [AWS ECS](docs/deployment/aws-ecs.md) · [Azure](docs/deployment/azure.md) | [Notifications](docs/guides/notifications.md) | [Changelog](CHANGELOG.md) |

## Security

- **Supply chain.** Releases are built in GitHub Actions and signed with
  Sigstore cosign (keyless). They ship with SBOMs, SLSA provenance and
  GitHub artifact attestations. Container images are signed too.
  Dependencies are updated by hand and reviewed.
- **Least privilege.** Backups need only read access. `bilge doctor` warns
  when a source credential could write. Tokens are redacted from logs,
  errors and reports.
- **Reporting.** Please report vulnerabilities privately through
  [GitHub security advisories](https://github.com/bogware/bilge-pump/security/advisories/new).
  See [SECURITY.md](SECURITY.md).

## Project status

bilge-pump is in its **0.x** series. The CLI, configuration schema and API
may still change between minor versions, and every change is described in
the [changelog](CHANGELOG.md). Backup data formats are versioned, and from
v0.1.0 on every release can restore backups written by any earlier release.

Planned: GitLab and Bitbucket sources, plus packages for Homebrew, Scoop
and winget.

## Contributing

Contributions are welcome: bug reports, documentation, providers and
features. Start with [CONTRIBUTING.md](CONTRIBUTING.md). The project uses
the [DCO](https://developercertificate.org/) (`git commit -s`),
[Conventional Commits](https://www.conventionalcommits.org/) and a CI you
can run locally with one command:

```sh
go run ./tools/ci all
```

Participation is governed by the [Code of Conduct](CODE_OF_CONDUCT.md). For
questions, see [SUPPORT.md](SUPPORT.md).

## License

Licensed under the [Apache License, Version 2.0](LICENSE). See
[NOTICE](NOTICE) for third-party attributions.

Copyright 2026 bogware.
