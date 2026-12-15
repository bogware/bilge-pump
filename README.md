<p align="center">
  <img src="docs/assets/wordmark.svg" alt="bilge-pump" width="380">
</p>

<h3 align="center">Backup and disaster recovery for GitHub, Azure DevOps and any git server</h3>

<p align="center">
  Complete, encrypted, verifiable backups of your repositories <em>and everything around them</em>,<br>
  in storage you control, with restore drills that prove you can get them back.
</p>

<p align="center">
  <a href="https://github.com/bogware/bilge-pump/releases"><img alt="Release" src="https://img.shields.io/github/v/release/bogware/bilge-pump?sort=semver&display_name=tag&color=1f6feb"></a>
  <a href="https://github.com/bogware/bilge-pump/actions/workflows/ci.yml"><img alt="CI" src="https://github.com/bogware/bilge-pump/actions/workflows/ci.yml/badge.svg"></a>
  <a href="https://scorecard.dev/viewer/?uri=github.com/bogware/bilge-pump"><img alt="OpenSSF Scorecard" src="https://api.scorecard.dev/projects/github.com/bogware/bilge-pump/badge"></a>
  <a href="docs/operations/supply-chain.md"><img alt="SLSA Build Level 3" src="https://slsa.dev/images/gh-badge-level3.svg"></a>
  <a href="go.mod"><img alt="Go version" src="https://img.shields.io/github/go-mod/go-version/bogware/bilge-pump?color=00add8"></a>
  <a href="LICENSE"><img alt="License: Apache-2.0" src="https://img.shields.io/badge/license-Apache--2.0-blue"></a>
</p>

<p align="center">
  <a href="https://bogware.github.io/bilge-pump/"><b>Documentation</b></a> ·
  <a href="docs/quickstart.md"><b>Quickstart</b></a> ·
  <a href="docs/install.md"><b>Install</b></a> ·
  <a href="docs/guides/restore.md"><b>Restore runbook</b></a> ·
  <a href="https://github.com/bogware/bilge-pump/releases"><b>Releases</b></a>
</p>

<p align="center">
  <img src="docs/assets/demo.svg" alt="bilge-pump running a nightly backup, verifying it, running a restore drill, restoring a repository, and refusing to restore over the source it backed up" width="100%">
</p>

## Why bilge-pump

A `git clone` saves your code. It doesn't save the issues, pull request
reviews, wikis, work items, pipelines, permissions and settings that took
years to build, and those are what you lose in a platform outage, a
deleted organization, a compromised account or a migration gone wrong.
bilge-pump backs up all of it, and makes restoring it a routine you have already
practiced.

<table>
<tr>
<td width="50%" valign="top">

**Complete**<br>
All refs, LFS objects and wikis, plus issues, pull requests and reviews,
discussions, projects, releases, work items with history, pipelines, branch
protection, teams and permissions.

</td>
<td width="50%" valign="top">

**Never touches what it backs up**<br>
A write guard refuses, before a request leaves the process, any change to a
source or to anything bilge-pump didn't create. No flag turns it off.
[How it works →](docs/guides/safety.md)

</td>
</tr>
<tr>
<td valign="top">

**Encrypted and immutable**<br>
Client-side [age](https://age-encryption.org) encryption with passphrase,
escrow, AWS KMS, Azure Key Vault, Google Cloud KMS or Vault Transit keys.
WORM storage with S3 Object Lock, Azure immutability, GCS retention and
legal holds.

</td>
<td valign="top">

**Proven, not assumed**<br>
Every run checks repositories with `git fsck` and stored data with
checksums. Scheduled restore drills restore a sample, verify it, and
publish JUnit, JSON and Markdown reports.

</td>
</tr>
<tr>
<td valign="top">

**No lock-in**<br>
Restore to a directory, to any git server, or into a new organization or
project, including across platforms (Azure DevOps ⇄ GitHub). Every format
can be read without bilge-pump, using `git`, `age`, `tar`, `zstd` or `kopia`.

</td>
<td valign="top">

**Runs anywhere**<br>
One static binary for Linux, macOS and Windows on amd64 and arm64, plus a
signed container image, a Helm chart and a Terraform module for AWS ECS.

</td>
</tr>
</table>

## What gets backed up

| Platform | Git data | Collaboration | Automation and settings |
|---|---|---|---|
| **GitHub**<br><sub>github.com, Enterprise Cloud (EMU, ghe.com), Enterprise Server</sub> | All refs, LFS, wiki | Issues, pull requests and reviews, discussions, projects, releases and assets, gists | Actions workflows and variables, secret names, environments, branch protection, rulesets, teams, permissions, webhooks, security settings |
| **Azure DevOps**<br><sub>Services and Server</sub> | All refs, LFS, wiki | Pull requests and threads, work items with history and attachments, boards, test plans | YAML and classic pipelines, variable groups, service connections, branch policies, teams, permissions, service hooks |
| **Any git server**<br><sub>HTTPS or SSH</sub> | All refs, LFS | — | — |

No platform lets anyone read secret values, so bilge-pump records secret
*names*; a restore creates clearly marked placeholders and lists each one
for you. Package feeds are opt-in. GitLab and Bitbucket are on the
[roadmap](#project-status).

## Install

**Homebrew** (macOS and Linux)

```sh
brew install --cask bogware/tap/bilge-pump
```

**Scoop** (Windows)

```powershell
scoop bucket add bogware https://github.com/bogware/scoop-bucket
scoop install bogware/bilge-pump
```

**Linux and macOS**

```sh
VERSION=0.6.1
OS=$(uname -s | tr '[:upper:]' '[:lower:]')
ARCH=$(uname -m | sed 's/x86_64/amd64/; s/aarch64/arm64/')
curl -fsSLO "https://github.com/bogware/bilge-pump/releases/download/v${VERSION}/bilge-pump_${VERSION}_${OS}_${ARCH}.tar.gz"
tar -xzf "bilge-pump_${VERSION}_${OS}_${ARCH}.tar.gz" bilge-pump
sudo install -m 0755 bilge-pump /usr/local/bin/bilge-pump
```

**Windows** (PowerShell)

```powershell
$v = "0.6.1"
Invoke-WebRequest "https://github.com/bogware/bilge-pump/releases/download/v$v/bilge-pump_${v}_windows_amd64.zip" -OutFile bilge-pump.zip
Expand-Archive bilge-pump.zip -DestinationPath "$env:LOCALAPPDATA\Programs\bilge-pump"
# then add $env:LOCALAPPDATA\Programs\bilge-pump to your PATH
```

**Container and Kubernetes**

```sh
docker run -d -p 8080:8080 -v bilge-pump-data:/data ghcr.io/bogware/bilge-pump:latest
helm install bilge-pump oci://ghcr.io/bogware/charts/bilge-pump --version 0.6.1 -n bilge-pump --create-namespace
```

**From source** (Go 1.26+): `go install github.com/bogware/bilge-pump/cmd/bilge-pump@latest`

Every archive, image and chart is signed. See
[verifying a release](#security-and-supply-chain) and the
[install guide](docs/install.md).

## Quick start

```sh
export GITHUB_TOKEN=github_pat_...  # a read-only token is enough
bilge-pump init                     # guided setup: writes bilge-pump.yaml, runs doctor
bilge-pump backup                   # back up everything the policy covers
bilge-pump drill                    # restore a sample and prove it's intact
```

Restore a repository as it was on a given day, with its issues, pull
requests, releases and settings, into a new organization:

```sh
bilge-pump restore --unit github/github.com/example-org/repo/widgets --at 2026-12-01 \
  --to provider:github/example-org-restore/widgets --create
```

`bilge-pump.yaml` holds only secret *references* (`env:`, `file:`, cloud secret
managers), never secret values. The [quickstart](docs/quickstart.md) walks
through a first backup end to end.

## Web console and API

For teams, `bilge-pump server` adds a web console, a REST API, a scheduler and
job workers, with OIDC single sign-on (Microsoft Entra ID, Okta, Amazon
Cognito, Google, Keycloak), role-based access and an audit log. It runs
from a single container with SQLite, or highly available on PostgreSQL.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/console-dashboard-dark.png">
    <img src="docs/assets/console-dashboard-light.png" alt="The bilge-pump web console dashboard: policy health, storage per destination, recent jobs and upcoming schedules" width="100%">
  </picture>
</p>

<details>
<summary><b>More: restore drill results</b></summary>
<br>
<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/console-drill-dark.png">
    <img src="docs/assets/console-drill-light.png" alt="A restore drill run in the web console: each sampled repository restored, fsck-checked and compared ref by ref" width="100%">
  </picture>
</p>
</details>

```sh
docker run -d --name bilge-pump -p 8080:8080 -v bilge-pump-data:/data ghcr.io/bogware/bilge-pump:latest
docker logs bilge-pump   # prints a one-time admin password
```

See the [server guide](docs/guides/server.md) and the deployment guides for
[Docker](docs/deployment/docker.md), [Kubernetes](docs/deployment/kubernetes.md),
[AWS ECS](docs/deployment/aws-ecs.md) and [Azure](docs/deployment/azure.md).

## How it works

```mermaid
flowchart LR
    subgraph Sources["Sources (read-only)"]
        GH[GitHub]
        ADO[Azure DevOps]
        GIT[Any git server]
    end
    subgraph BP["bilge-pump"]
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
    S3 & FS -. restore and drills .-> WG{{"Write guard:<br/>new or bilge-pump-owned<br/>targets only"}}
    WG -.-> T[New repos, any platform,<br/>or a local directory]
```

1. **Discover** the repositories in scope: organizations, projects, users
   or explicit lists, with include and exclude patterns.
2. **Fetch** each one into a persistent bare mirror, so later runs only
   transfer what changed, including LFS objects and wikis.
3. **Export** metadata through the platform APIs as versioned JSON Lines,
   within the platforms' rate limits.
4. **Verify, encrypt and store** to every destination, and record a
   snapshot manifest.
5. **Retain** with grandfather-father-son rules, explaining every keep or
   delete decision and honoring immutable storage.

### Storage and formats

**Storage:** local disk, NAS and SMB, Amazon S3 and S3-compatible services
(MinIO, Wasabi, Cloudflare R2, Backblaze B2, Ceph), Azure Blob Storage,
Google Cloud Storage, SFTP, WebDAV, and 70+ more services through rclone.
One policy can write to several destinations for a 3-2-1 setup.

| Format | Best for |
|---|---|
| `kopia` *(default)* | Deduplicated, incremental, compressed snapshots: the smallest footprint for frequent backups |
| `bundle` | Plain git bundles that any `git clone` can read |
| `archive` | One self-contained `tar.zst` per repository, metadata included |
| `mirror` | Browsable bare repositories |
| `git-remote` | A hot-standby replica on another git server or platform |

Read more in the [architecture overview](docs/architecture/overview.md) and
the [design decisions](docs/architecture/decisions/).

## Documentation

| Get started | Operate | Reference |
|---|---|---|
| [Install](docs/install.md) | [Backup](docs/guides/backup.md) | [CLI](docs/reference/cli.md) |
| [Quickstart](docs/quickstart.md) | [Restore and disaster recovery](docs/guides/restore.md) | [Configuration](docs/reference/configuration.md) |
| [Concepts](docs/concepts.md) | [Verification and drills](docs/guides/verify-and-drills.md) | [Secret references](docs/reference/secret-references.md) |
| [GitHub](docs/guides/github.md) | [Safety: never touching sources](docs/guides/safety.md) | [REST API](docs/reference/api.md) |
| [Azure DevOps](docs/guides/azure-devops.md) | [Storage](docs/guides/storage.md) and [encryption](docs/guides/encryption.md) | [Metrics](docs/reference/metrics.md) |
| [Plain git](docs/guides/plain-git.md) | [Retention and immutability](docs/guides/retention.md) | [Example configurations](examples/) |
| [Server and web console](docs/guides/server.md) | [Monitoring](docs/operations/monitoring.md) and [troubleshooting](docs/operations/troubleshooting.md) | [Upgrades](docs/operations/upgrades.md) |

## Security and supply chain

- **Least privilege.** Backups need read access only, and `bilge-pump doctor`
  warns when a source credential could write. Tokens are redacted from
  logs, errors and reports.
- **Signed releases.** Releases are built in GitHub Actions and ship with
  SBOMs. A second machine rebuilds the archives and must get identical files
  before anything is signed. Files, container image and Helm chart carry
  [SLSA](https://slsa.dev) Build Level 3 provenance and Sigstore cosign
  signatures; see [supply chain security](docs/operations/supply-chain.md):

  ```sh
  cosign verify-blob checksums.txt --bundle checksums.txt.sigstore.json \
    --certificate-identity-regexp '^https://github.com/bogware/bilge-pump/\.github/workflows/release\.yml@' \
    --certificate-oidc-issuer https://token.actions.githubusercontent.com
  sha256sum --ignore-missing -c checksums.txt
  ```

- **Reviewed dependencies.** Dependencies are pinned and updated by hand;
  CI actions are pinned by commit.
- **Reporting.** Please report vulnerabilities privately through
  [GitHub security advisories](https://github.com/bogware/bilge-pump/security/advisories/new).
  See [SECURITY.md](SECURITY.md).

## Project status

bilge-pump is in its **0.x** series. The CLI, configuration schema and API may
still change between minor versions, and every change is listed in the
[changelog](CHANGELOG.md). Backup formats are versioned: every release can
restore backups written by any earlier release from v0.5.0 on.

Next up: GitLab and Bitbucket sources, and a winget package.

## Contributing

Contributions are welcome: bug reports, documentation, providers and
features. Start with [CONTRIBUTING.md](CONTRIBUTING.md). The project uses
the [DCO](https://developercertificate.org/) (`git commit -s`),
[Conventional Commits](https://www.conventionalcommits.org/) and a CI you
can run locally with one command:

```sh
go run ./tools/ci all
```

Participation is governed by the [Code of Conduct](CODE_OF_CONDUCT.md).
For questions, see [SUPPORT.md](SUPPORT.md).

## License

[Apache License 2.0](LICENSE). See [NOTICE](NOTICE) for third-party
attributions.
