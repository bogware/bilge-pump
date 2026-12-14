# Notifications

```yaml
notifications:
  - name: ops-slack
    type: slack
    events: [failure, partial, drill-failure, verify-failure]
    slack:
      webhookUrl: env:SLACK_WEBHOOK_URL
  - name: teams
    type: teams
    teams:
      webhookUrl: azure-kv:example-kv/teams-webhook
  - name: mail
    type: email
    email:
      host: smtp.example.com
      port: 587
      tls: starttls          # starttls | tls | none
      username: bilge-pump
      password: env:SMTP_PASSWORD
      from: bilge-pump@example.com
      to: [scm-admins@example.com]
  - name: siem
    type: webhook
    webhook:
      url: https://events.example.com/bilge-pump
      secret: env:WEBHOOK_HMAC_SECRET     # signs the body: X-Bilge-Pump-Signature: sha256=<hex>
      headers:
        Authorization: env:EVENTS_AUTH_HEADER
  - name: oncall
    type: pagerduty
    events: [failure, drill-failure]
    pagerduty:
      routingKey: env:PAGERDUTY_ROUTING_KEY
      severity: error

policies:
  - name: nightly
    notifications: [ops-slack, oncall]
```

!!! note "`events:` and the older `on:` key"
    Notifiers list their events under `events:`. The older spelling `on:` is
    still accepted as an alias, quoted or not (a bare `on:` is read as a
    boolean by YAML 1.1 parsers; bilge-pump handles that case). Use only one of the
    two keys on a notifier; setting both is a configuration error.

## Events

| Event | When |
|-------|------|
| `success` | a run finished with every unit successful |
| `partial` | some units failed |
| `failure` | the run failed |
| `warning` | the run succeeded with warnings (for example, skipped artifacts) |
| `drill-success` / `drill-failure` | drill outcome |
| `verify-failure` | verification found errors |
| `restore-success` / `restore-failure` | restore outcome |

The default subscription is `failure`, `partial`, `drill-failure` and
`verify-failure`.

Messages include the policy, run ID, unit counts, bytes, duration, failed
units (truncated) and a console link when `server.publicUrl` is set. They
never include secrets.

## Webhook payload

```json
{
  "type": "partial",
  "time": "2026-12-10T02:14:09Z",
  "policy": "nightly",
  "runId": "20261210T020000Z-1a2b3c4d",
  "title": "bilge-pump backup partially failed: nightly",
  "summary": "118 of 120 units succeeded",
  "facts": [{"name": "Units", "value": "120"}, {"name": "Duration", "value": "14m09s"}],
  "failures": ["example-org/widgets: git fetch: remote hung up"],
  "url": "https://bilge-pump.example.com/runs/20261210T020000Z-1a2b3c4d",
  "severity": "error"
}
```

Verify the signature by computing HMAC-SHA256 of the raw body with the
shared secret, and comparing it with the `X-Bilge-Pump-Signature` header in
constant time.
