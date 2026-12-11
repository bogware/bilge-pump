# Metrics

Prometheus metrics are exposed at `/metrics`:

- in server mode, on the server port;
- in daemon mode, on `telemetry.metrics.listen`;
- for one-shot CLI runs, pushed to `telemetry.metrics.pushGateway` or
  written to the node_exporter textfile directory
  (`telemetry.metrics.textfileDir`).

| Metric | Type | Labels | Description |
|--------|------|--------|-------------|
| `bilge_runs_total` | counter | `policy`, `status` | Backup runs by outcome (`success`, `partial`, `failed`, `cancelled`) |
| `bilge_run_duration_seconds` | histogram | `policy` | Duration of backup runs |
| `bilge_units_total` | counter | `policy`, `status` | Units processed by outcome |
| `bilge_unit_duration_seconds` | histogram | `policy` | Duration per unit |
| `bilge_bytes_uploaded_total` | counter | `policy`, `destination` | Bytes written to destinations |
| `bilge_snapshots_total` | counter | `destination` | Snapshots written |
| `bilge_last_success_timestamp_seconds` | gauge | `policy` | Unix time of the last fully successful run |
| `bilge_last_run_timestamp_seconds` | gauge | `policy`, `status` | Unix time of the last run per status |
| `bilge_drill_checks_total` | counter | `policy`, `status` | Drill checks by outcome |
| `bilge_last_drill_success_timestamp_seconds` | gauge | `policy` | Unix time of the last fully successful drill |
| `bilge_verify_errors_total` | counter | `destination` | Errors found by verification |
| `bilge_restores_total` | counter | `status` | Restores by outcome |
| `bilge_build_info` | gauge | `version`, `commit`, `goversion` | Always 1. Build information. |

Standard Go runtime and process metrics are also exported.

## Example alert rules

```yaml
groups:
  - name: bilge
    rules:
      - alert: BilgeBackupStale
        expr: time() - bilge_last_success_timestamp_seconds > 26 * 3600
        for: 15m
        labels: {severity: critical}
        annotations:
          summary: "No successful bilge backup for policy {{ $labels.policy }} in 26h"

      - alert: BilgeBackupFailed
        expr: increase(bilge_runs_total{status=~"failed|partial"}[1h]) > 0
        labels: {severity: warning}
        annotations:
          summary: "bilge policy {{ $labels.policy }} had a {{ $labels.status }} run"

      - alert: BilgeDrillStale
        expr: time() - bilge_last_drill_success_timestamp_seconds > 8 * 86400
        labels: {severity: warning}
        annotations:
          summary: "No successful restore drill for {{ $labels.policy }} in 8 days"

      - alert: BilgeVerifyErrors
        expr: increase(bilge_verify_errors_total[1d]) > 0
        labels: {severity: critical}
        annotations:
          summary: "Backup verification found errors on {{ $labels.destination }}"

      - alert: BilgeNotRunning
        expr: absent(bilge_build_info)
        for: 30m
        labels: {severity: warning}
        annotations:
          summary: "bilge metrics are missing"
```
