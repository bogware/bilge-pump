# Metrics

Prometheus metrics are exposed at `/metrics`:

- in server mode, on the server port;
- in daemon mode, on `telemetry.metrics.listen`;
- for one-shot CLI runs, pushed to `telemetry.metrics.pushGateway` or
  written to the node_exporter textfile directory
  (`telemetry.metrics.textfileDir`).

| Metric | Type | Labels | Description |
|--------|------|--------|-------------|
| `bilge_pump_runs_total` | counter | `policy`, `status` | Backup runs by outcome (`success`, `partial`, `failed`, `cancelled`) |
| `bilge_pump_run_duration_seconds` | histogram | `policy` | Duration of backup runs |
| `bilge_pump_units_total` | counter | `policy`, `status` | Units processed by outcome (`success`, `unchanged`, `failed`) |
| `bilge_pump_unit_duration_seconds` | histogram | `policy` | Duration per unit |
| `bilge_pump_bytes_uploaded_total` | counter | `policy`, `destination` | Bytes written to destinations |
| `bilge_pump_snapshots_total` | counter | `destination` | Snapshots written |
| `bilge_pump_last_success_timestamp_seconds` | gauge | `policy` | Unix time of the last fully successful run |
| `bilge_pump_last_run_timestamp_seconds` | gauge | `policy`, `status` | Unix time of the last run per status |
| `bilge_pump_drill_checks_total` | counter | `policy`, `status` | Drill checks by outcome |
| `bilge_pump_last_drill_success_timestamp_seconds` | gauge | `policy` | Unix time of the last fully successful drill |
| `bilge_pump_verify_errors_total` | counter | `destination` | Errors found by verification |
| `bilge_pump_restores_total` | counter | `status` | Restores by outcome |
| `bilge_pump_build_info` | gauge | `version`, `commit`, `goversion` | Always 1. Build information. |

Standard Go runtime and process metrics are also exported.

## Example alert rules

```yaml
groups:
  - name: bilge-pump
    rules:
      - alert: BilgePumpBackupStale
        expr: time() - bilge_pump_last_success_timestamp_seconds > 26 * 3600
        for: 15m
        labels: {severity: critical}
        annotations:
          summary: "No successful bilge-pump backup for policy {{ $labels.policy }} in 26h"

      - alert: BilgePumpBackupFailed
        expr: increase(bilge_pump_runs_total{status=~"failed|partial"}[1h]) > 0
        labels: {severity: warning}
        annotations:
          summary: "bilge-pump policy {{ $labels.policy }} had a {{ $labels.status }} run"

      - alert: BilgePumpDrillStale
        expr: time() - bilge_pump_last_drill_success_timestamp_seconds > 8 * 86400
        labels: {severity: warning}
        annotations:
          summary: "No successful restore drill for {{ $labels.policy }} in 8 days"

      - alert: BilgePumpVerifyErrors
        expr: increase(bilge_pump_verify_errors_total[1d]) > 0
        labels: {severity: critical}
        annotations:
          summary: "Backup verification found errors on {{ $labels.destination }}"

      - alert: BilgePumpNotRunning
        expr: absent(bilge_pump_build_info)
        for: 30m
        labels: {severity: warning}
        annotations:
          summary: "bilge-pump metrics are missing"
```
