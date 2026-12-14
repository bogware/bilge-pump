# GitHub

bilge-pump supports **github.com**, **GitHub Enterprise Cloud** (including
Enterprise Managed Users and **ghe.com** data residency) and **GitHub
Enterprise Server**.

## Configuration

```yaml
sources:
  - name: github
    type: github
    github:
      # apiUrl: https://ghe.example.com/api/v3           # GHES
      # apiUrl: https://api.example.ghe.com              # ghe.com data residency
      enterprises: [example-enterprise]   # every org in the enterprise
      organizations: [example-org]
      users: [octo-user]                  # user-owned repositories
      repositories: [example-org/widgets] # explicit repositories
      authenticatedUser: false
      gists: true
      auth:
        method: app                       # app | token | device
        appId: 123456
        privateKey: aws-sm:bilge-pump/github-app#privateKey
    scope:
      exclude: ["example-org/tmp-*"]
      includeForks: false
```

## Authentication

| Method | Use it for | Notes |
|--------|------------|-------|
| `app` (**recommended for organizations**) | Production | Each installation gets its own, larger rate limit and uses no user seat. Tokens are short-lived. Installations are discovered per organization unless `installationId` is set. |
| `token` | Personal accounts, small setups | Fine-grained PAT (preferred) or classic PAT. |
| `device` | Interactive wizard | `bilge-pump auth github-device --source github` signs in with the browser device flow and stores the token in the OS keychain. Needs an OAuth app `clientId`. |

## Permissions

Least privilege for each artifact. All of them are **read-only** for backup.
Restore needs the corresponding **write** permissions on the *target*.

| Artifact | GitHub App / fine-grained PAT permission | Classic PAT scope |
|----------|-------------------------------------------|-------------------|
| git, pull-refs, lfs | Contents: read, Metadata: read | `repo` (or `public_repo`) |
| wiki | Contents: read | `repo` |
| issues, labels, milestones, commit-comments | Issues: read | `repo` |
| pull-requests | Pull requests: read | `repo` |
| discussions | Discussions: read | `repo`, `read:discussion` |
| projects | Organization projects: read | `read:project` |
| releases, release-assets | Contents: read | `repo` |
| topics, settings, deploy-keys | Administration: read | `repo`, `admin:repo_hook` (read) |
| branch-policies (protection, rulesets) | Administration: read | `repo` |
| environments | Environments: read, Deployments: read | `repo` |
| pipelines (Actions workflows, runs metadata) | Actions: read | `repo`, `workflow` |
| variables | Variables: read (repo + org) | `repo`, `admin:org` (read) |
| secrets (names only) | Secrets: read (repo + org) | `repo`, `admin:org` (read) |
| webhooks | Webhooks: read (repo + org) | `admin:repo_hook`, `admin:org_hook` |
| teams, permissions | Members: read, Administration: read (org) | `read:org` |
| security | Code scanning alerts, Dependabot alerts, Secret scanning alerts: read | `security_events` |
| audit-log | Organization administration: read (Enterprise Cloud) | `read:audit_log` |
| packages *(opt-in)* | Packages: read | `read:packages` |
| gists | — (token owner's gists) | `gist` |
| *(restore plan only)* private email check | Email addresses: read (user) | `user:email` |

The private email check lets `restore --dry-run` warn before a push that
GitHub would refuse with GH007; see
[the restore guide](restore.md#github-refuses-the-push-gh007-your-push-would-publish-a-private-email-address).
Without the permission the check is skipped.

When a permission is missing, the artifact is recorded as **skipped** with
the reason in the manifest, and `bilge-pump sources check` warns about it ahead
of time:

```sh
bilge-pump sources check github
```

## Enterprise Managed Users (EMU)

EMU organizations work like any other organization. Use a GitHub App
installed on each organization, or a PAT from a managed user with the
needed roles. User namespaces of managed users can be backed up with
`users:`.

## GitHub Enterprise Server

- Set `apiUrl: https://HOST/api/v3`. `graphqlUrl` defaults to
  `https://HOST/api/graphql`.
- For private CAs, set `http.caBundle: /path/to/ca.pem`. Avoid
  `insecureSkipVerify`.
- Use `http.requestsPerSecond` if the instance has rate limiting turned
  off, to avoid overloading it.

## ghe.com (data residency)

Set `apiUrl: https://api.SUBDOMAIN.ghe.com`. Git URLs are derived from the
API responses.

## Rate limits

bilge-pump honours `Retry-After` and secondary rate limits with exponential
backoff (`http.maxRetries`, default 8). `bilge-pump sources check` reports the
remaining budget.
