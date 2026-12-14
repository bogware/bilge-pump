# Concepts

```mermaid
flowchart LR
  subgraph Sources
    GH[GitHub]
    ADO[Azure DevOps]
    PG[Plain git]
  end
  subgraph Policy
    S[schedule · artifacts · retention · verify · drill · notify]
  end
  subgraph Destinations
    D1[(S3 · kopia)]
    D2[(Azure Blob · kopia)]
    D3[(NAS · bundle)]
  end
  GH --> S
  ADO --> S
  PG --> S
  S --> D1
  S --> D2
  S --> D3
```

## Sources

A **source** is a configured provider instance: its type (`github`,
`azuredevops`, `plaingit`; `gitlab` and `bitbucket` are reserved), its
credentials and its **scope**. The scope is structural (which enterprises,
organizations, projects, users or repositories) and can be filtered further
with include/exclude globs or regexes, topics, visibility, forks, archived
status, size limits and recent activity.

## Destinations

A **destination** is where snapshots are stored. It combines:

- **storage**: filesystem, s3, azure, gcs, sftp, webdav or rclone,
  optionally under a prefix;
- **format**: kopia, bundle, archive, mirror or git-remote (see below);
- **encryption**: `age` (default) with one or more key wrappers, or `none`;
- **compression**: zstd (default), gzip, s2 or none;
- **immutability**: none, governance or compliance, with a lock period and
  optional legal hold.

## Policies

A **policy** connects sources to destinations and decides *when*
(schedule), *what* (artifact kinds), *how long* (retention), and *how it is
checked* (verify and drill). It also sets who gets notified.

## Units

Everything is snapshotted per **unit**:

| Unit | Contents |
|------|----------|
| `repo` | One repository: git data, LFS, wiki and per-repository metadata (issues, PRs, releases, settings, ...) |
| `org` | Organization- or project-level metadata: teams, org secrets (names), rulesets, ADO work items, boards, variable groups, ... |
| `gist` | One GitHub gist |

Every unit has a stable **unit key**, for example
`github/github.com/example-org/repo/widgets` or
`azuredevops/dev.azure.com/contoso/Platform/repo/api`. Snapshots,
retention, restore and drills all work per unit. A **run** is one execution
of a policy, and its ID is recorded as the `run` tag on every snapshot it
writes.

## Artifacts

Artifact kinds are the building blocks of a backup: `git`, `pull-refs`,
`lfs`, `wiki`, `issues`, `pull-requests`, `discussions`, `projects`,
`work-items`, `boards`, `labels`, `releases`, `release-assets`,
`attachments`, `gists`, `test-plans`, `commit-comments`, `topics`,
`deploy-keys`, `environments`, `pipelines`, `variables`, `secrets`,
`service-connections`, `settings`, `branch-policies`, `webhooks`, `teams`,
`permissions`, `packages`, `security` and `audit-log`.

Policies back up **everything except `packages`** by default. Use
`artifacts.include` / `artifacts.exclude` to change that (the include list
also accepts `all` and `default`). If a provider cannot capture a kind,
because of permissions or plan limits, it is recorded as *skipped* with a
reason in the snapshot manifest rather than silently missing.

!!! info "Secrets"
    Platform APIs never reveal secret values. bilge-pump records secret **names**
    and their scopes. On restore it recreates each one with the value
    `BILGE_PUMP_PLACEHOLDER_<NAME>` and lists them in the restore report so you
    can set the real values.

## Formats

| Format | What is stored | Point in time | Restorable without bilge-pump using |
|--------|----------------|---------------|--------------------------------|
| `kopia` *(default)* | Deduplicated, compressed, encrypted kopia repository | ✅ | `kopia` CLI |
| `bundle` | Full plus incremental `git bundle` chain per unit, and a `metadata.tar.zst` | ✅ | `age`, `zstd`, `git` |
| `archive` | One self-contained `tar.zst` per unit snapshot | ✅ | `age`, `zstd`, `tar` |
| `mirror` | The latest bare repository as browsable files, plus a ref log | ✅ while objects are retained | `git` |
| `git-remote` | `git push --mirror` to another git server | latest only | `git` |

## The workspace cache

bilge-pump keeps a persistent **workspace** per unit under the cache directory.
It contains a bare git mirror, the wiki mirror, LFS objects, exported
metadata and a `manifest.json`. Later runs only fetch what changed, and the
formats read the workspace directly. The workspace is only a cache:
deleting it costs time, not data.

## Restore pipeline

Every restore goes **snapshot → materialized workspace → target**, so every
format supports every target:

- `local:PATH`: a working tree, or a bare mirror with `--bare`, plus the
  metadata files;
- `git:URL`: push to any git server;
- `provider:SOURCE/OWNER/NAME`: create the repository if needed, push git,
  LFS and wiki, then import metadata.

## Verification

- **Every run:** `git fsck` on the workspace, manifest checksums, and a
  read-back of the written snapshot.
- **Verify:** storage-level integrity, optionally reading back a percentage
  of the data or doing a deep check of every unit.
- **Drill:** scheduled test restores of a random sample, with reports and
  alerts.
