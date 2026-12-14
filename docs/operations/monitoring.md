# Monitoring

## What to watch

1. **Freshness.** `time() - bilge_pump_last_success_timestamp_seconds` per policy.
   This is the single most important signal.
2. **Failures.** `bilge_pump_runs_total{status=~"failed|partial"}`.
3. **Recoverability.** `bilge_pump_last_drill_success_timestamp_seconds` and
   `bilge_pump_drill_checks_total{status="failed"}`.
4. **Integrity.** `bilge_pump_verify_errors_total`.
5. **Capacity.** Cache volume free space (node or EFS metrics), and storage
   bucket size.

Ready-made alert rules are in [Metrics](../reference/metrics.md#example-alert-rules).

## Logs

Set `telemetry.log.format: json` for log pipelines. Every entry carries
`run`, `policy`, `unit` and `destination` attributes where relevant, and
secrets are redacted before output.

## Tracing

```yaml
telemetry:
  tracing:
    enabled: true
    endpoint: otel-collector:4317
    protocol: grpc
    sampleRatio: 0.1
```

Runs, units and phases (fetch, metadata, write) become spans. This makes it
easy to see which repositories or API calls dominate run time.

## One-shot CLI runs

Short-lived runs can't be scraped. Use `telemetry.metrics.pushGateway`, or
`telemetry.metrics.textfileDir` with node_exporter's textfile collector.

## Notifications

Pair metrics-based alerting with [notifications](../guides/notifications.md)
for context-rich messages, including the failed units and a console link.
