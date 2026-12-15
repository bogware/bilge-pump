# Backup

## Running a backup

```sh
bilge-pump backup --policy nightly                      # everything in the policy
bilge-pump backup --policy nightly --source github      # one source only
bilge-pump backup --policy nightly --destination s3     # one destination only
bilge-pump backup --policy nightly --unit 'example-org/api-*'   # matching repositories
bilge-pump backup --policy nightly --dry-run            # discover and plan only
bilge-pump backup --policy nightly --full               # include unchanged repositories
bilge-pump backup --policy nightly --tag reason=pre-migration   # add snapshot tags
```

If the configuration has only one policy, `--policy` can be omitted.
`bilge-pump discover --policy nightly` lists the units in scope without backing
anything up, and explains why any units were filtered out.

## What happens in a run

1. Resolve the policy, its sources and destinations, and the referenced
   secrets.
2. Discover units for each source and apply the scope filters.
3. Find repositories that have [not changed](#unchanged-repositories) since
   their newest snapshot, and leave them as they are.
4. For each other unit, in parallel (`concurrency`, default 4):
    1. Lock the unit workspace.
    2. Fetch git: `clone --mirror` the first time, `fetch --prune` after
       that. Then fetch LFS objects and the wiki.
    3. Export metadata as JSONL documents plus attachments.
    4. Write `manifest.json`: refs, artifacts, counts, SHA-256 checksums
       and skipped kinds.
    5. Run `git fsck`.
    6. Write a snapshot to every destination, then read it back.
5. Apply retention (prune) on each destination and run maintenance.
6. Emit metrics, audit events and notifications.

A failing unit never fails the others. After transient errors a unit is
retried (`retries`, default 2). The run ends with one of these statuses:

| Status | Meaning | CLI exit code |
|--------|---------|---------------|
| `success` | all units succeeded or were unchanged | 0 |
| `partial` | some units failed | 3 |
| `failed` | run-level failure (configuration, discovery, destination init) | 1 |
| `skipped` | the previous run of the policy is still going | 4 |

## Unchanged repositories

A run writes no new snapshot for a repository that is the same as in its
newest one. It compares branches, tags and the wiki, plus the platform's own
signs of activity: issues, pull requests, discussions, releases and
repository settings on GitHub; pull requests, branch policies, service hooks
and pipelines on Azure DevOps. Such a repository is reported as `unchanged`,
and its existing snapshot remains the one to restore from.

```yaml
policies:
  - name: nightly
    incremental:
      skipUnchanged: true   # default
      fullEvery: 7d         # default
```

In a repository or project that did change, details are fetched again only
for the issues, pull requests and work items that changed. This uses the
previous capture in the cache directory, so keep that on a persistent disk.

Some changes are not signalled by the platforms, such as webhooks, rulesets
and permissions on GitHub, or comments on a closed pull request and edits to
an existing work item comment in Azure DevOps. To pick those up, every
repository is captured in full at least once per `fullEvery`, spread evenly
over the period. Set
`skipUnchanged: false` to capture everything in every run.

bilge-pump captures a repository whenever it is unsure: if its state could
not be read, if the last capture was incomplete, if a destination lacks the
snapshot, or after an upgrade. Organization, project and gist units are
always captured. Runs with `--full` or `--tag` capture everything.

Run once with `--full` after you change a destination's immutability
settings, so that quiet repositories get a snapshot with the new lock, and
after you give a source credential more permissions.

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
the next one is skipped and a warning is logged. This also covers runs
started by hand or by another scheduler, as long as they use the same cache
directory. Runs limited to some repositories, sources or destinations always
go ahead.

You can also use an external scheduler (cron, systemd timers, Windows Task
Scheduler, Kubernetes CronJob, CI pipelines) to run `bilge-pump backup`. Exit
codes make failures visible to the scheduler.

## Performance tuning

| Setting | Default | Notes |
|---------|---------|-------|
| `policies[].concurrency` | 4 | Units processed in parallel. Raise this for many small repositories. |
| `sources[].http.requestsPerSecond` | provider default | Stay under API rate limits. A GitHub App gets higher limits than a PAT. |
| `policies[].incremental.fullEvery` | 7d | Lower means fresher webhooks and permissions, and more API calls. |
| `policies[].unitTimeout` | 6h | Allow more for monorepos. |
| `git.timeout` | 6h | Applies to each git operation. |
| `destinations[].uploadLimitMBps` | unlimited | Bandwidth cap. |
| `sources[].scope.maxSizeMB` | unlimited | Skip giant repositories, or move them to their own policy. |

Keep the cache directory on fast local disk (or EFS/PVC in containers) and
make sure it persists between runs.

## Large estates

- Split a policy across several processes or machines with `--shard`:

    ```sh
    bilge-pump backup --policy nightly --shard 1/4   # and 2/4, 3/4, 4/4
    ```

    Every repository belongs to exactly one shard. Run all of them, at the
    same time or one after the other, to cover the policy. They can share a
    cache directory or have one each. New and missing repositories are
    reported by shard 1. The API rate limit of a credential is shared by all
    shards, so more of them only help while that isn't the bottleneck.
- Use a GitHub App: it gets a separate, larger rate-limit budget per
  installation.
- Prefer the kopia format: content-defined deduplication across all
  repositories keeps incrementals small.
- Run the server with PostgreSQL and more `workers`, or several replicas.
