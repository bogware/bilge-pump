# Notifications

```yaml
notifications:
  - name: ops-slack
    type: slack
    events: [failure, partial, drill-failure, verify-failure, source-alert]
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
  - name: aws-mail
    type: sns                # Amazon SNS: email, SMS, Lambda, SQS, ...
    sns:
      topicArn: arn:aws:sns:us-east-1:111111111111:bilge-pump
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
| `source-alert` | a source changed in a way that can mean [damage or tampering](#source-alerts) |

The default subscription is `failure`, `partial`, `drill-failure`,
`verify-failure` and `source-alert`.

## Source alerts

Every run compares branches and tags with the previous snapshot. The run
result lists what changed. A `source-alert` is sent when:

- the history of a default branch was rewritten (force-pushed), or the
  branch was deleted;
- a tag was moved or deleted;
- at least five branches and tags, and half of all of them, were deleted;
- a repository, project or organization that was backed up before is no
  longer found. This is reported once. It can also mean that it was renamed,
  moved out of the policy's scope, or that the credential lost access.

Force-pushes to other branches and single deleted branches are normal work,
so they appear in the run result only. Earlier snapshots still hold the
previous state of everything reported here. Snapshots of missing repositories
are never pruned below the newest one.

## Amazon SNS

bilge-pump publishes with its own AWS credentials, for example the ECS task
role, which needs `sns:Publish` on the topic. Messages are plain text, so
email subscriptions are readable as they are. Subscriptions can filter on the
message attributes `event`, `severity` and `policy`.

Messages include the policy, run ID, unit counts, bytes, duration, failed
units (truncated) and a console link when `server.publicUrl` is set. They
never include secrets.

## Webhook payload

```json
{
  "version": 1,
  "source": "bilge-pump",
  "tool": "0.6.0",
  "event": {
    "type": "partial",
    "time": "2026-12-10T02:14:09Z",
    "policy": "nightly",
    "runId": "20261210T020000Z-1a2b3c4d",
    "title": "bilge-pump: backup nightly partially failed",
    "summary": "Run 20261210T020000Z-1a2b3c4d finished with status partial.",
    "facts": [{"name": "Units", "value": "12 backed up / 106 unchanged / 2 failed / 120 total"}],
    "failures": ["github/github.com/example-org/repo/widgets: git fetch: remote hung up"],
    "url": "https://bilge-pump.example.com/runs/20261210T020000Z-1a2b3c4d",
    "severity": "warning"
  }
}
```

Verify the signature by computing HMAC-SHA256 of the raw body with the
shared secret, and comparing it with the `X-Bilge-Pump-Signature` header in
constant time.
