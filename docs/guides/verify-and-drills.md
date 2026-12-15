# Verification and restore drills

A backup you haven't restored is just a hope. bilge-pump checks your backups at
three levels.

## 1. On every run

Each of these checks is on by default:

| Check | Setting | Fails the unit when |
|-------|---------|---------------------|
| `git fsck` on the workspace before writing | `verify.fsck` | the repository is corrupt |
| Manifest checksums (SHA-256 of every metadata file) | always | a file changed during capture |
| Read-back after write: stored refs match the manifest | `verify.afterWrite` | the destination didn't store what was sent |

## 2. Verify

```sh
bilge-pump verify                                 # all destinations
bilge-pump verify --destination s3-primary --read-data 25
bilge-pump verify --deep                          # materialize + fsck the latest snapshot of every unit
```

- **Structural verification**, per format: kopia checks its indexes and
  manifests and reads back content blobs; the other formats check object
  presence, sizes and checksums.
- `--read-data N` downloads and verifies N % of the content, chosen at
  random so repeated runs cover everything over time. The default comes
  from `verify.readDataPercent` (10).
- `--deep` materializes the latest snapshot of each unit into scratch
  space, runs `git fsck`, compares refs with the manifest and validates the
  metadata files.

Schedule it in the policy:

```yaml
verify:
  schedule: "0 6 * * 0"    # weekly
  readDataPercent: 10
```

Failures emit the `verify-failure` notification event and increment
`bilge_pump_verify_errors_total`.

## 3. Drills

A drill is an automated **test restore** of a random sample of units:

```yaml
drill:
  enabled: true
  schedule: "0 8 * * 1"   # Mondays
  sampleSize: 10          # or samplePercent: 2
  maxAge: 36h             # fail if the newest snapshot is older (stale backups)
                          # and no run has found the repository unchanged since
  target: local           # or provider (restore into a sandbox org)
  targetSource: github-sandbox
  targetOwner: example-org-drills
  cleanup: true
  reportDir: /var/lib/bilge-pump/drills
```

```sh
bilge-pump drill --policy nightly
bilge-pump drill --policy nightly --sample 25
```

For each sampled unit, the drill:

1. selects the newest snapshot and checks its age against `maxAge`;
2. materializes it into scratch space;
3. runs `git fsck`, checks that the refs match and validates the metadata;
4. *(provider drills)* restores it into the sandbox organization and checks
   the result;
5. cleans up.

### Reports

The drill writes reports to `reportDir` in three formats:

- `drill-<run>.json`: machine readable.
- `drill-<run>.xml`: JUnit, so CI dashboards and test reporting tools can
  show drill history.
- `drill-<run>.md`: for humans, auditors and change tickets.

Drills emit `drill-success` / `drill-failure` events and update
`bilge_pump_drill_checks_total` and `bilge_pump_last_drill_success_timestamp_seconds`.
Alert when the last success is older than your drill interval (see
[Metrics](../reference/metrics.md)).

!!! tip "Compliance evidence"
    Keep drill reports, together with the audit log export from the server,
    as evidence of tested recoverability for SOC 2, ISO 27001 and similar
    frameworks.
