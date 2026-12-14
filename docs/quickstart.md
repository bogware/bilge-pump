# Quickstart

In about ten minutes you will back up a GitHub organization to a local
directory, look at the snapshots, and restore a repository. Azure DevOps
works the same way; choose it in the wizard instead.

## 1. Create a token

Create a **fine-grained personal access token** with read-only access to
the organization's repositories. The minimum permissions are *Contents:
read* and *Metadata: read*; add *Issues*, *Pull requests*, *Administration*
and others for metadata (see [GitHub permissions](guides/github.md#permissions)).
Export it:

```sh
export GITHUB_TOKEN=github_pat_...
```

## 2. Run the wizard

```sh
bilge-pump init
```

The wizard walks you through:

1. **Source.** Provider (GitHub), authentication (token from `env:GITHUB_TOKEN`,
   a GitHub App, or a browser device login), and scope (organizations,
   include/exclude patterns, forks, archived repositories).
2. **Destination.** Storage (choose *filesystem* and a directory), format
   (*kopia* is the default), and encryption (a passphrase stored in your OS
   keychain or referenced from an environment variable).
3. **Policy.** What to back up (everything except packages by default), a
   schedule, retention (for example 14 daily, 8 weekly, 12 monthly), drills
   and notifications.
4. **Review.** The wizard writes `bilge-pump.yaml`, which contains secret
   *references* only, never secret values. It then runs `bilge-pump doctor` and
   offers to start the first backup.

!!! warning "Keep your passphrase safe"
    Without the passphrase (or another configured key wrapper), encrypted
    backups cannot be restored. Add a second wrapper, such as an offline age
    recipient or a KMS key, for break-glass recovery. See
    [Encryption](guides/encryption.md).

## 3. Back up

```sh
bilge-pump backup --policy daily
```

You will see per-repository progress through each phase (fetch, LFS, wiki,
metadata, fsck, write), followed by a summary. Run it again: thanks to the
persistent mirror cache and deduplication, the second run takes seconds.

## 4. Inspect

```sh
bilge-pump snapshots list
bilge-pump snapshots list --unit github/github.com/example-org/repo/widgets
bilge-pump snapshots show <snapshot-id>
```

## 5. Restore

Restore the latest snapshot of a repository into a working tree:

```sh
bilge-pump restore --unit github/github.com/example-org/repo/widgets --to local:./widgets
```

Restore it as it was last Tuesday, into a new GitHub repository, with its
issues, pull requests, releases and settings:

```sh
bilge-pump restore --unit github/github.com/example-org/repo/widgets \
  --at 2026-12-01 \
  --to provider:github/example-org-restore/widgets --create
```

Extract a single file:

```sh
bilge-pump restore file --snapshot <snapshot-id> --ref main --path README.md > README.md
```

## 6. Prove it works

```sh
bilge-pump verify --deep
bilge-pump drill --policy daily
```

## 7. Automate

Choose one of these:

- `bilge-pump daemon` runs the policy schedules in the foreground. Use it with
  systemd, a Windows service or a container.
- cron or Task Scheduler running `bilge-pump backup --policy daily`.
- `bilge-pump server` adds a web console, API and scheduler. See
  [Server](guides/server.md).

Next: [Concepts](concepts.md) · [Restore runbook](guides/restore.md)
