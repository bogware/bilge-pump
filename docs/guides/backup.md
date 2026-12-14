# Backup

## Running a backup

```sh
bilge-pump backup --policy nightly                      # everything in the policy
bilge-pump backup --policy nightly --source github      # one source only
bilge-pump backup --policy nightly --destination s3     # one destination only
bilge-pump backup --policy nightly --unit 'example-org/api-*'   # matching repositories
bilge-pump backup --policy nightly --dry-run            # discover and plan only
bilge-pump backup --policy nightly --tag reason=pre-migration   # add snapshot tags
```

If the configuration has only one policy, `--policy` can be omitted.
`bilge-pump discover --policy nightly` lists the units in scope without backing
anything up, and explains why any units were filtered out.

## What happens in a run

1. Resolve the policy, its sources and destinations, and the referenced
   secrets.
2. Discover units for each source and apply the scope filters.
3. For each unit, in parallel (`concurrency`, default 4):
    1. Lock the unit workspace.
    2. Fetch git: `clone --mirror` the first time, `fetch --prune` after
       that. Then fetch LFS objects and the wiki.
    3. Export metadata as JSONL documents plus attachments.
    4. Write `manifest.json`: refs, artifacts, counts, SHA-256 checksums
       and skipped kinds.
    5. Run `git fsck`.
    6. Write a snapshot to every destination, then read it back.
4. Apply retention (prune) on each destination and run maintenance.
5. Emit metrics, audit events and notifications.

A failing unit never fails the others. After transient errors a unit is
retried (`retries`, default 2). The run ends with one of these statuses:

| Status | Meaning | CLI exit code |
|--------|---------|---------------|
| `success` | all units succeeded | 0 |
| `partial` | some units failed | 3 |
| `failed` | run-level failure (configuration, discovery, destination init) | 1 |

## Choosing artifacts

```yaml
policies:
  - name: nightly
    artifacts:
      include: [default]          # everything except packages (the default)
      exclude: [audit-log]
  - name: code-only
    artifacts:
      include: [git, lfs, wiki]
  - name: everything
    artifacts:
      include: [all]              # includes packages
```

Dependent kinds are removed automatically. For example, `lfs` and
`pull-refs` need `git`, and `release-assets` needs `releases`.

## Scheduling

Policies with `schedule.cron` run automatically under `bilge-pump daemon` or
`bilge-pump server`:

```yaml
schedule:
  cron: "30 1 * * *"          # 5 or 6 fields, or @daily / "@every 6h"
  timezone: America/New_York  # IANA zone, default UTC
  jitter: 15m                 # spread load across instances
  missedRuns: run-once        # after downtime, run once (default: skip)
```

A policy never overlaps with itself: if the previous run is still going,
the next one is skipped and a warning is logged.

You can also use an external scheduler (cron, systemd timers, Windows Task
Scheduler, Kubernetes CronJob, CI pipelines) to run `bilge-pump backup`. Exit
codes make failures visible to the scheduler.

## Performance tuning

| Setting | Default | Notes |
|---------|---------|-------|
| `policies[].concurrency` | 4 | Units processed in parallel. Raise this for many small repositories. |
| `sources[].http.requestsPerSecond` | provider default | Stay under API rate limits. A GitHub App gets higher limits than a PAT. |
| `policies[].unitTimeout` | 6h | Allow more for monorepos. |
| `git.timeout` | 6h | Applies to each git operation. |
| `destinations[].uploadLimitMBps` | unlimited | Bandwidth cap. |
| `sources[].scope.maxSizeMB` | unlimited | Skip giant repositories, or move them to their own policy. |

Keep the cache directory on fast local disk (or EFS/PVC in containers) and
make sure it persists between runs.

## Large estates

- Split very large organizations into several policies (by include
  patterns) with staggered schedules.
- Use a GitHub App: it gets a separate, larger rate-limit budget per
  installation.
- Prefer the kopia format: content-defined deduplication across all
  repositories keeps incrementals small.
- Run the server with PostgreSQL and more `workers`, or several replicas.
