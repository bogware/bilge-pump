# Server and web console

`bilge-pump server` runs everything an organization needs from one process:

- the **scheduler** for policy schedules, verify and drills;
- **job workers** for backups, restores, verifications and drills, queued
  and leased from the store;
- a **REST API** at `/api/v1`, with the OpenAPI document at
  `/api/v1/openapi.json`;
- the **web console**: dashboards, configuration, runs with live logs,
  snapshot browser, restore wizard, drill reports, audit log, users and
  tokens;
- `/healthz` (liveness), `/readyz` (readiness) and `/metrics` (Prometheus).

```sh
bilge-pump server -c bilge-pump.yaml
```

## State store

| Driver | Use |
|--------|-----|
| `sqlite` *(default)* | A single instance. The file lives in the cache directory, so put it on persistent storage. |
| `postgres` | Production and HA. Required for multiple replicas: jobs are leased with `FOR UPDATE SKIP LOCKED`. |

```yaml
server:
  store:
    driver: postgres
    dsn: env:BILGE_PUMP_DATABASE_URL
```

## Configuration modes

- `database` *(default)*: sources, destinations, policies and notifications
  are edited in the console. Every change is versioned, with history and
  diff, and recorded in the audit log. You can export the result as YAML.
- `file`: the configuration file is the source of truth (GitOps), and the
  console shows it read-only. Reload with `SIGHUP` or by restarting.

The console and API show the configuration to every role with inline
secrets masked as `[REDACTED]`: `plain:` values, literal values in secret
fields, and credentials in URLs (`https://user:password@host`). Secret
references such as `env:GITHUB_TOKEN` or `aws-sm:...` are shown as written.
When you save a document or section that still contains a masked value,
bilge-pump keeps the stored secret it stands for; a masked value that no longer
matches its stored value (for example, a URL whose host changed) is refused,
so enter the secret again. Saving a document with masked values rewrites it
without comments.

In database mode, settings that choose a program the server runs, or that
can make one run another, cannot be changed through the console or API:
`git.binary`, `git.sshCommand`, `git.extraConfig`, and an rclone
destination's `binary`, `configFile`, `extraArgs` and any `remote` that is a
connection string (`remote,option=value:path`) or starts with `-`. Set them
in the bootstrap configuration file, which needs access to the host. A saved
or activated version may leave them at their defaults or repeat the file's
values (for an rclone destination, the file's destination with the same
name); anything else is refused with a validation error naming the setting.

`${VAR}` references are stored as written and expanded only when the server
builds its running configuration. The validate endpoint and the console's
*Validate* button check the document as written, without expanding them,
and no response ever quotes an expanded value.

## Authentication

- **OIDC single sign-on** with any compliant issuer (Microsoft Entra ID,
  Okta, Amazon Cognito, Google, Keycloak). Groups map to roles:
  ```yaml
  server:
    publicUrl: https://bilge-pump.example.com
    auth:
      oidc:
        issuer: https://login.microsoftonline.com/<tenant>/v2.0
        clientId: <app-id>
        clientSecret: aws-sm:bilge-pump/oidc-client-secret
        adminGroups: [<group-id>]
        operatorGroups: [<group-id>]
        viewerGroups: [<group-id>]
        defaultRole: ""          # deny users in no mapped group
  ```
  `publicUrl` is required with OIDC: the redirect URI is
  `<publicUrl>/api/v1/auth/oidc/callback`, and it is never taken from the
  request's `Host` header. The server refuses to start without it.
- **Local accounts.** Passwords are hashed with argon2id. A bootstrap admin
  is created on the first start, from `bootstrapAdmin` and
  `bootstrapAdminPassword`. Keep one local break-glass admin, protected by a
  strong secret.
- **API tokens** are created per user in the console, stored only as hashes,
  carry the user's role, and are sent as `Authorization: Bearer <token>`.
  A token expires after 90 days unless you set `expiresInDays` when you
  create it (`0` means it never expires; not recommended).

SSO roles are recomputed from the user's groups at every sign-in. When a
user no longer maps to any role (and `defaultRole` is empty), the sign-in is
denied and their sessions and API tokens are revoked.

Sessions use signed, `HttpOnly`, `Secure`, `SameSite=Lax` cookies.
`sessionTtl` defaults to 12h. Changing your password signs out your other
sessions.

## Roles

| Capability | viewer | operator | admin |
|------------|:------:|:--------:|:-----:|
| View dashboards, runs, snapshots, reports | ✅ | ✅ | ✅ |
| Run backups, verify, drills | | ✅ | ✅ |
| Restore to local or sandbox targets | | ✅ | ✅ |
| Restore to production targets, legal holds, forget snapshots | | | ✅ |
| Edit configuration, users, tokens; export keys | | | ✅ |

## Audit log

Every login, configuration change, backup, restore, hold, forget and key
export is appended to a **hash-chained** audit log. Each entry includes the
hash of the previous one, so tampering is detectable. Export it from the
console or the API for your SIEM.

## Security headers

The console is server-rendered with a strict Content Security Policy (no
inline scripts) and no third-party assets. It also sends HSTS (when served
over TLS), `X-Content-Type-Options: nosniff` and `frame-ancestors 'none'`,
and applies cross-origin protection to every state-changing request. Behind
a proxy, set `trustedProxies` so client IPs are recorded correctly.

## Running more than one instance

Use PostgreSQL. Every instance serves the API and console. Set
`scheduler: false` on API-only replicas if you want exactly one scheduler,
or leave it on everywhere: schedule firings are deduplicated through the
job queue.
