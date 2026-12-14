# bilge-pump

**Backup and disaster recovery for GitHub, Azure DevOps and any git server.**

`bilge-pump` takes complete, encrypted, verifiable backups of your repositories
and everything around them: issues, pull requests, work items, wikis,
pipelines and settings. It restores them to a new organization or project on
the same platform, to a different platform, or to plain git, and it proves
that restores work by running scheduled drills. It never writes to anything
it backs up. GitLab and Bitbucket are on the roadmap.

![bilge-pump running a nightly backup, verifying it, running a restore drill, restoring a repository, and refusing to restore over the source it backed up](assets/demo.svg)

<div class="grid cards" markdown>

- **[Install](install.md)**: binaries, container image or Helm chart.
- **[Quickstart](quickstart.md)**: a first backup and restore in about ten minutes.
- **[Restore runbook](guides/restore.md)**: what to do when things go wrong.
- **[Configuration reference](reference/configuration.md)**: every option.

</div>

## What gets backed up

| Area | GitHub | Azure DevOps | Plain git |
|------|--------|--------------|-----------|
| Git data: all refs, tags, notes, PR refs | ✅ | ✅ | ✅ |
| Git LFS objects | ✅ | ✅ | ✅ |
| Wikis | ✅ | ✅ (project and code wikis) | ✅ (if a URL is given) |
| Issues, comments, labels, milestones | ✅ | — | — |
| Pull requests, reviews and threads | ✅ | ✅ | — |
| Discussions, Projects | ✅ | — | — |
| Work items, boards, iterations and areas | — | ✅ | — |
| Releases and assets | ✅ | — | — |
| Pipelines and Actions, variables | ✅ | ✅ | — |
| Secret **names**, restored as placeholders | ✅ | ✅ | — |
| Branch protection, rulesets, policies | ✅ | ✅ | — |
| Teams, permissions, webhooks, settings | ✅ | ✅ | — |
| Packages / Artifacts (opt-in) | ✅ | ✅ | — |

## Where backups go

Local disks and NAS, S3 and S3-compatible stores (MinIO, Wasabi, Cloudflare
R2, Backblaze B2, Ceph), Azure Blob, Google Cloud Storage, SFTP, WebDAV and
any of the 70+ services rclone supports. You choose the format: deduplicated
**kopia** snapshots, portable **git bundles**, self-contained **archives**,
browsable **mirrors**, or a live **git-remote** replica.

## How it is protected

- Client-side encryption (age), with keys wrapped by a passphrase, age
  recipients, AWS KMS, Azure Key Vault, GCP KMS or Vault Transit.
- WORM immutability (S3 Object Lock, Azure immutability policies, GCS
  retention) and legal holds.
- Explainable retention: keep-last plus grandfather-father-son, keep-within
  and keep-tagged rules.
- `git fsck` on every run, storage verification, and scheduled restore drills
  with JUnit, JSON and Markdown reports.

## Two ways to run it

- **CLI.** A single static binary with a guided wizard (`bilge-pump init`). Run it
  from cron, Task Scheduler, CI or Kubernetes CronJobs, or use the built-in
  daemon.
- **Server.** A container with a web console, REST API, scheduler and job
  queue. It is cloud native: run it on AWS ECS, Kubernetes or Azure Container
  Apps, with SQLite or PostgreSQL.
