# Retention and immutability

Retention decides **which snapshots to keep**. Immutability decides **what
nobody, including bilge-pump and administrators, can delete early**.

## Rules

A snapshot is kept if **any** rule keeps it. Rules apply per unit.

| Rule | Keeps |
|------|-------|
| `keepLast: N` | the N most recent snapshots |
| `keepHourly/Daily/Weekly/Monthly/Yearly: N` | the newest snapshot in each of the last N hours, days, ISO weeks, months or years that have snapshots |
| `keepWithin: 7d` | every snapshot newer than the duration |
| `keepWithinHourly/Daily/...: 30d` | the newest snapshot per bucket, within the duration |
| `keepTags: [release, "reason=audit"]` | snapshots carrying the tag (or tag=value) |
| `minKeep: N` | a floor: never fewer than N snapshots per unit |

With no rules, nothing is deleted. With any rule, the **newest snapshot of
each unit is always kept** (an implicit `minKeep: 1`; the dry run lists it
as `newest snapshot (always kept)` when no rule kept it), so a policy such
as `keepTags` alone never deletes the backup that was just written.
Calendar buckets use `timezone` (default UTC). Durations accept `h`, `d`,
`w` and `y`.

```yaml
retention:
  keepLast: 3
  keepDaily: 30
  keepWeekly: 12
  keepMonthly: 24
  keepYearly: 7
  keepTags: [release]
  minKeep: 3
  prune: true           # apply after each run (default)
```

### Previewing

```sh
bilge-pump prune --policy nightly --dry-run
```

This lists every snapshot as **kept** (with the reasons, for example
`daily 2026-12-09`, `monthly 2026-11`), **deleted** or **locked** (would be
deleted, but is protected).

## Immutability

```yaml
immutability:
  mode: compliance        # none | governance | compliance
  period: 35d
  legalHold: false        # hold every new snapshot
  extendOnRetain: true    # extend locks while retention keeps a snapshot
```

- **governance**: privileged principals (with
  `s3:BypassGovernanceRetention` or the Azure equivalent) can shorten or
  remove the lock. Good for testing.
- **compliance**: no one can shorten the lock or delete the object until
  it expires, including the root account. Use it for ransomware resilience,
  and set the period carefully.

Supported on S3 (Object Lock), Azure Blob (version-level immutability) and
GCS (object retention). Filesystem storage gets best-effort read-only files.

### How retention and locks interact

- Prune never deletes a snapshot whose lock is still active. It is reported
  as **locked** and retried on the next prune.
- Choose `period` ≥ the interval at which you would notice an incident.
  30–90 days is typical.
- Repositories that [don't change](backup.md#unchanged-repositories) get a
  new snapshot at least every half `period`, so their newest snapshot is
  always locked.
- With `extendOnRetain`, snapshots that retention keeps (monthly, yearly)
  stay locked for as long as they are kept, not just for `period` after
  they were written.

## Legal holds

```sh
bilge-pump snapshots hold <id> --destination s3-primary
bilge-pump snapshots release <id> --destination s3-primary
```

A held snapshot is never deleted, whatever the retention or lock state.
Holds are recorded in the audit log.

## Deleting a single snapshot

```sh
bilge-pump snapshots forget <id> --destination s3-primary
```

This fails with *locked* while the snapshot is under retention lock or legal
hold.
