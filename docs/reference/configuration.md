# Configuration reference

bilge-pump reads one configuration document in **YAML** (`bilge-pump.yaml`), **TOML**
(`bilge-pump.toml`) or **JSON** (`bilge-pump.json`). All three use the same field
names. The file is located with `-c/--config`, then `$BILGE_PUMP_CONFIG`, then
`bilge-pump.{yaml,yml,toml,json}` in the working directory, the user
configuration directory (`~/.config/bilge-pump`, `%AppData%\bilge-pump`) and
`/etc/bilge-pump`.

```sh
bilge-pump config validate            # parse, apply defaults, validate
bilge-pump config show                # effective configuration with defaults
bilge-pump config schema --output-file bilge-pump.schema.json   # JSON Schema for editor completion
bilge-pump config export --format toml          # convert between formats
```

Unknown fields are rejected, which catches typos early.

!!! tip "Editor support"
    Add `# yaml-language-server: $schema=./bilge-pump.schema.json` at the top of
    `bilge-pump.yaml` for completion and validation in VS Code and JetBrains IDEs.

## Document structure

```yaml
version: 1
workspace: {...}      # cache and temp directories
git: {...}            # git engine
sources: [...]        # VCS platforms to back up
destinations: [...]   # where and how snapshots are stored
policies: [...]       # what, when, retention, verification, drills
notifications: [...]  # Slack, Teams, email, webhooks, PagerDuty
server: {...}         # bilge-pump server only
telemetry: {...}      # logs, metrics, tracing
```

See the [examples](https://github.com/bogware/bilge-pump/tree/main/examples)
for complete, validated configurations.

## Value types

**Names** (sources, destinations, policies, notifications) are lowercase
alphanumerics with `.`, `_` and `-`, at most 64 characters, and must be
unique within their list.

**Durations** accept Go units plus `d` (day), `w` (week) and `y` (365 days),
and combinations such as `36h`, `30d`, `1y6w` or `90m`. A bare number is
read as seconds.

**Secret references** (`SecretRef`) are `scheme:value` strings, for example
`env:GITHUB_TOKEN`, `aws-sm:bilge-pump/github#token`, `keyring:bilge-pump/s3`.
Literal secrets are rejected, except `plain:` (discouraged; it logs a
warning). See [Secret references](secret-references.md).

**Environment expansion.** Before parsing, `${VAR}` and `${VAR:-default}`
are replaced throughout the document, and `$$` produces a literal `$`. A
reference to an unset variable with no default is an error. A bare `$VAR`
(without braces) is left untouched.

!!! note "Notification events"
    Notifiers list their events under `events:`. The older spelling `on:` is
    accepted as an alias.

## Defaults

| Setting | Default |
|---------|---------|
| `workspace.cacheDir` | `$BILGE_PUMP_CACHE_DIR`, else the OS user cache dir + `/bilge-pump` |
| `workspace.tempDir` | `<cacheDir>/tmp` |
| `git.engine` | `auto` (system git if found, else builtin) |
| `git.lfs` | `true` |
| `git.timeout` | `6h` |
| `destinations[].format` | `kopia` |
| `destinations[].encryption.mode` | `age` (requires at least one wrapper) |
| `destinations[].compression.algorithm` | `zstd` |
| `destinations[].immutability.mode` | `none` |
| `destinations[].bundle.fullEvery` / `fullInterval` | `30` / `30d` |
| `policies[].artifacts` | everything except `packages` |
| `policies[].concurrency` | `4` |
| `policies[].retries` | `2` |
| `policies[].incremental.skipUnchanged` / `fullEvery` | `true` / `7d` |
| `policies[].unitTimeout` | `6h` |
| `policies[].schedule.timezone` / `missedRuns` | `UTC` / `skip` |
| `policies[].retention.prune` | `true` |
| `policies[].verify.fsck` / `afterWrite` | `true` / `true` |
| `policies[].verify.readDataPercent` | `10` |
| `policies[].drill.sampleSize` / `target` / `cleanup` / `maxAge` | `5` / `local` / `true` / `48h` |
| `sources[].scope.includeForks` / `includeArchived` / `includeEmpty` / `includeDisabled` | `true` |
| `notifications[].events` | `failure, partial, drill-failure, verify-failure, source-alert` |
| `notifications[].email.port` / `tls` | `587` / `starttls` |
| `server.listen` | `:8080` |
| `server.store.driver` / `path` | `sqlite` / `<cacheDir>/server.db` |
| `server.configMode` | `database` |
| `server.workers` | `2` |
| `server.auth.sessionTtl` | `12h` |
| `server.auth.oidc.groupsClaim` | `groups` |
| `telemetry.log.level` / `format` | `info` / `text` |

## Fields

Generated from `internal/config/config.go`. Optional booleans (`*bool` in
the source) appear as `bool`; leaving them unset applies the default above.

### Config

Config is the root configuration document.

| Field | Type | Description |
|-------|------|-------------|
| `version` | `int` | One of: `1`. |
| `workspace` | `Workspace` |  |
| `git` | `Git` |  |
| `sources` | `[]Source` |  |
| `destinations` | `[]Destination` |  |
| `policies` | `[]Policy` |  |
| `notifications` | `[]Notifier` |  |
| `server` | `Server` |  |
| `telemetry` | `Telemetry` |  |

### Workspace

Workspace configures local working directories.

| Field | Type | Description |
|-------|------|-------------|
| `cacheDir` | `string` | CacheDir holds persistent unit workspaces (git mirrors, metadata). Default: OS user cache dir + "/bilge-pump". |
| `tempDir` | `string` | TempDir is used for materializing snapshots during restore/verify. |
| `minFreeSpaceMB` | `int64` | MinFreeSpaceMB aborts runs when free space drops below this value. |
| `pruneUnusedAfter` | `Duration` | PruneUnusedAfter deletes workspaces for units not seen for this long. |

### Git

Git configures the git engine.

| Field | Type | Description |
|-------|------|-------------|
| `engine` | `string` | Engine: "auto" (system git if available, else builtin), "system", "builtin". One of: `auto`, `system`, `builtin`. |
| `binary` | `string` | Binary is the path to git (default: found on PATH). |
| `lfs` | `bool` | LFS enables Git LFS handling (requires git-lfs with the system engine). |
| `timeout` | `Duration` | Timeout per git operation (default 6h). |
| `extraConfig` | `map[string]string` | ExtraConfig is passed as -c key=value to every git invocation. |
| `sshCommand` | `string` | SSHCommand overrides GIT_SSH_COMMAND. |

### Source

Source is a configured VCS provider instance.

| Field | Type | Description |
|-------|------|-------------|
| `name` | `string` |  |
| `type` | `string` | Type: github \| azuredevops \| gitlab \| bitbucket \| plaingit One of: `github`, `azuredevops`, `gitlab`, `bitbucket`, `plaingit`. |
| `github` | `GitHubSource` |  |
| `azuredevops` | `AzureDevOpsSource` |  |
| `gitlab` | `GitLabSource` |  |
| `bitbucket` | `BitbucketSource` |  |
| `plaingit` | `PlainGitSource` |  |
| `scope` | `Scope` |  |
| `http` | `HTTPClient` |  |
| `restoreOnly` | `bool` | Never backed up: the source only supplies credentials for restores (`restore --to provider:NAME/...`), such as a GitHub App or a dedicated restore account. It lists no organizations, projects or repositories, and no policy may use it. github and azuredevops only. |

### HTTPClient

HTTPClient tunes API access for a source.

| Field | Type | Description |
|-------|------|-------------|
| `requestsPerSecond` | `float64` | RequestsPerSecond caps the request rate (0 = provider default). |
| `burst` | `int` |  |
| `maxRetries` | `int` | MaxRetries for transient errors and secondary rate limits (default 8). |
| `timeout` | `Duration` | Timeout per request (default 2m). |
| `proxy` | `string` | Proxy URL (default: environment HTTPS_PROXY). |
| `caBundle` | `string` | CABundle is a PEM file with extra trusted CAs (GHES / ADO Server). |
| `insecureSkipVerify` | `bool` | InsecureSkipVerify disables TLS verification. Never use in production. |

### GitHubSource

GitHubSource configures github.com, GitHub Enterprise Cloud (incl. EMU and ghe.com data residency) or GitHub Enterprise Server.

| Field | Type | Description |
|-------|------|-------------|
| `apiUrl` | `string` | APIURL defaults to https://api.github.com. GHES: https://HOST/api/v3. ghe.com: https://api.SUBDOMAIN.ghe.com. |
| `graphqlUrl` | `string` | GraphQLURL defaults from APIURL. |
| `auth` | `GitHubAuth` |  |
| `enterprises` | `[]string` |  |
| `organizations` | `[]string` |  |
| `users` | `[]string` |  |
| `repositories` | `[]string` | Repositories lists explicit "owner/name" entries. |
| `authenticatedUser` | `bool` | AuthenticatedUser includes repositories owned by the token's user. |
| `gists` | `bool` | Gists backs up gists of the listed users (and the authenticated user). |

### GitHubAuth

GitHubAuth selects GitHub credentials.

| Field | Type | Description |
|-------|------|-------------|
| `method` | `string` | Method: token \| app \| device One of: `token`, `app`, `device`. |
| `token` | `SecretRef` |  |
| `appId` | `int64` | GitHub App authentication. |
| `installationId` | `int64` | 0 = discover per org |
| `privateKey` | `SecretRef` | PEM |
| `clientId` | `string` | ClientID for the OAuth device flow (wizard login). |

### AzureDevOpsSource

AzureDevOpsSource configures Azure DevOps Services or Server.

| Field | Type | Description |
|-------|------|-------------|
| `url` | `string` | URL defaults to https://dev.azure.com. Server: https://HOST/tfs (collection appended). |
| `organizations` | `[]string` | or collections for Server |
| `projects` | `[]string` | Projects lists "organization/project". |
| `repositories` | `[]string` | Repositories lists "organization/project/repo". |
| `auth` | `AzureAuth` |  |
| `apiVersion` | `string` | APIVersion defaults to 7.1. |

### AzureAuth

AzureAuth selects Azure / Entra ID credentials. Shared by Azure DevOps, Azure Blob storage and Azure Key Vault.

| Field | Type | Description |
|-------|------|-------------|
| `method` | `string` | Method: pat \| service-principal \| certificate \| managed-identity \| workload-identity \| azure-cli \| default \| shared-key \| sas \| connection-string |
| `token` | `SecretRef` | PAT |
| `tenantId` | `string` |  |
| `clientId` | `string` |  |
| `clientSecret` | `SecretRef` |  |
| `certificate` | `SecretRef` | Certificate is a PEM/PFX containing the client certificate and key. |
| `certificatePassword` | `SecretRef` |  |
| `federatedTokenFile` | `string` |  |
| `accountKey` | `SecretRef` | Storage-specific methods. |
| `sasToken` | `SecretRef` |  |
| `connectionString` | `SecretRef` |  |
| `cloud` | `string` | Cloud: AzurePublic (default) \| AzureGovernment \| AzureChina |

### GitLabSource

GitLabSource is reserved for the GitLab provider (not yet implemented).

| Field | Type | Description |
|-------|------|-------------|
| `url` | `string` |  |
| `token` | `SecretRef` |  |
| `groups` | `[]string` |  |
| `users` | `[]string` |  |

### BitbucketSource

BitbucketSource is reserved for the Bitbucket provider (not yet implemented).

| Field | Type | Description |
|-------|------|-------------|
| `url` | `string` | Cloud default; Data Center URL otherwise |
| `username` | `string` |  |
| `appPassword` | `SecretRef` |  |
| `token` | `SecretRef` |  |
| `workspaces` | `[]string` |  |
| `projects` | `[]string` |  |

### PlainGitSource

PlainGitSource backs up arbitrary git remotes (git data only).

| Field | Type | Description |
|-------|------|-------------|
| `repositories` | `[]PlainGitRepo` |  |

### PlainGitRepo

PlainGitRepo is one git remote.

| Field | Type | Description |
|-------|------|-------------|
| `name` | `string` | Name is "owner/name" used for the unit key (default derived from URL). |
| `url` | `string` |  |
| `username` | `string` |  |
| `password` | `SecretRef` |  |
| `sshKey` | `SecretRef` | SSHKey is a private key for ssh:// or scp-like URLs. |
| `sshKeyPassphrase` | `SecretRef` |  |
| `knownHosts` | `string` | KnownHosts is a known_hosts file path; empty uses the user's default. |
| `wikiUrl` | `string` |  |

### Scope

Scope filters discovered repositories. Patterns are matched against "owner/name" (Azure DevOps: "organization/project/name") using path.Match-style globs with ** support.

| Field | Type | Description |
|-------|------|-------------|
| `include` | `[]string` |  |
| `exclude` | `[]string` |  |
| `includeRegex` | `[]string` |  |
| `excludeRegex` | `[]string` |  |
| `topics` | `[]string` | require any of these topics |
| `excludeTopics` | `[]string` | drop repos with any of these |
| `visibility` | `[]string` | Visibility filter: public, private, internal (empty = all). |
| `includeForks` | `bool` | default true |
| `includeArchived` | `bool` | default true |
| `includeEmpty` | `bool` | default true |
| `includeDisabled` | `bool` | default true |
| `maxSizeMB` | `int64` | MaxSizeMB skips repositories larger than this (0 = unlimited). |
| `pushedWithin` | `Duration` | PushedWithin only includes repositories pushed within this duration. |

### Destination

Destination is where and how snapshots are stored.

| Field | Type | Description |
|-------|------|-------------|
| `name` | `string` |  |
| `format` | `string` | Format: kopia (default) \| bundle \| archive \| mirror \| git-remote One of: `kopia`, `bundle`, `archive`, `mirror`, `git-remote`. |
| `storage` | `Storage` |  |
| `encryption` | `Encryption` |  |
| `compression` | `Compression` |  |
| `immutability` | `Immutability` |  |
| `bundle` | `BundleFormat` |  |
| `kopia` | `KopiaFormat` |  |
| `gitRemote` | `GitRemote` |  |
| `uploadLimitMBps` | `float64` | UploadLimitMBps throttles uploads (0 = unlimited). |

### Storage

Storage selects and configures a storage backend.

| Field | Type | Description |
|-------|------|-------------|
| `type` | `string` | Type: filesystem \| s3 \| azure \| gcs \| sftp \| webdav \| rclone One of: `filesystem`, `s3`, `azure`, `gcs`, `sftp`, `webdav`, `rclone`. |
| `prefix` | `string` | Prefix is prepended to every key (a "folder" inside the bucket/container). |
| `filesystem` | `FilesystemStorage` |  |
| `s3` | `S3Storage` |  |
| `azure` | `AzureStorage` |  |
| `gcs` | `GCSStorage` |  |
| `sftp` | `SFTPStorage` |  |
| `webdav` | `WebDAVStorage` |  |
| `rclone` | `RcloneStorage` |  |

### FilesystemStorage

FilesystemStorage stores objects as files (local disk, NAS, SMB/UNC paths).

| Field | Type | Description |
|-------|------|-------------|
| `path` | `string` |  |
| `fsync` | `bool` | Fsync forces durable writes (default true). |
| `readOnlyFiles` | `bool` | ReadOnlyFiles marks written files read-only (best-effort immutability). |

### S3Storage

S3Storage targets AWS S3 or any S3-compatible service.

| Field | Type | Description |
|-------|------|-------------|
| `bucket` | `string` |  |
| `region` | `string` |  |
| `endpoint` | `string` | MinIO, Wasabi, R2, B2, Ceph ... |
| `usePathStyle` | `bool` | UsePathStyle is needed by most S3-compatible services. |
| `accessKeyId` | `SecretRef` | Credentials: explicit keys, or (when empty) the default AWS chain (env, shared config/profile, web identity, ECS task role, IMDS). |
| `secretAccessKey` | `SecretRef` |  |
| `sessionToken` | `SecretRef` |  |
| `profile` | `string` |  |
| `roleArn` | `string` |  |
| `externalId` | `string` |  |
| `storageClass` | `string` |  |
| `sse` | `string` | SSE: "" \| AES256 \| aws:kms \| aws:kms:dsse |
| `kmsKeyId` | `string` |  |
| `insecure` | `bool` | Insecure allows plain HTTP endpoints (local emulators only). |

### AzureStorage

AzureStorage targets Azure Blob Storage (or Azurite).

| Field | Type | Description |
|-------|------|-------------|
| `accountName` | `string` |  |
| `container` | `string` |  |
| `endpoint` | `string` | default https://ACCOUNT.blob.core.windows.net |
| `auth` | `AzureAuth` |  |
| `accessTier` | `string` | AccessTier: Hot \| Cool \| Cold \| Archive |

### GCSStorage

GCSStorage targets Google Cloud Storage.

| Field | Type | Description |
|-------|------|-------------|
| `bucket` | `string` |  |
| `endpoint` | `string` | emulator |
| `credentials` | `SecretRef` | Credentials JSON (service account / external account). Empty = ADC. |
| `projectId` | `string` |  |
| `storageClass` | `string` |  |

### SFTPStorage

SFTPStorage stores objects over SFTP.

| Field | Type | Description |
|-------|------|-------------|
| `host` | `string` |  |
| `port` | `int` |  |
| `username` | `string` |  |
| `password` | `SecretRef` |  |
| `privateKey` | `SecretRef` |  |
| `privateKeyPassphrase` | `SecretRef` |  |
| `knownHosts` | `string` | KnownHosts is a known_hosts file path (required unless InsecureIgnoreHostKey). |
| `insecureIgnoreHostKey` | `bool` |  |
| `path` | `string` |  |

### WebDAVStorage

WebDAVStorage stores objects on a WebDAV server.

| Field | Type | Description |
|-------|------|-------------|
| `url` | `string` |  |
| `username` | `string` |  |
| `password` | `SecretRef` |  |

### RcloneStorage

RcloneStorage delegates to rclone for any of its 70+ backends.

| Field | Type | Description |
|-------|------|-------------|
| `remote` | `string` | Remote is an rclone path, e.g. "mydrive:backups/bilge-pump". |
| `binary` | `string` |  |
| `configFile` | `string` |  |
| `extraArgs` | `[]string` |  |

### Encryption

Encryption configures client-side encryption.

| Field | Type | Description |
|-------|------|-------------|
| `mode` | `string` | Mode: "age" (default) or "none". One of: `age`, `none`. |
| `wrappers` | `[]KeyWrapper` |  |

### KeyWrapper

KeyWrapper protects the destination's data identity. Any one configured wrapper can unlock the keyring.

| Field | Type | Description |
|-------|------|-------------|
| `type` | `string` | Type: passphrase \| age \| aws-kms \| azure-keyvault \| gcp-kms \| vault-transit One of: `passphrase`, `age`, `aws-kms`, `azure-keyvault`, `gcp-kms`, `vault-transit`. |
| `passphrase` | `SecretRef` | Passphrase for type=passphrase. |
| `recipients` | `[]string` | Recipients (age1... public keys) for type=age; Identity (AGE-SECRET-KEY-1...) is needed only to unlock with this wrapper. |
| `identity` | `SecretRef` |  |
| `keyId` | `string` | KeyID: AWS key ARN/alias, Azure key URL, GCP key resource name, Vault transit key name. |
| `region` | `string` |  |
| `azure` | `AzureAuth` | Azure Key Vault auth. |
| `gcpCredentials` | `SecretRef` | GCP credentials JSON (empty = ADC). |
| `vaultAddress` | `string` | Vault Transit. |
| `vaultToken` | `SecretRef` |  |
| `vaultMount` | `string` | default "transit" |
| `vaultNamespace` | `string` |  |

### Compression

Compression configures payload compression.

| Field | Type | Description |
|-------|------|-------------|
| `algorithm` | `string` | Algorithm: zstd (default) \| gzip \| s2 \| none One of: `zstd`, `gzip`, `s2`, `none`. |
| `level` | `int` | Level: algorithm specific; 0 = default. |

### Immutability

Immutability configures WORM protection of written objects.

| Field | Type | Description |
|-------|------|-------------|
| `mode` | `string` | Mode: none (default) \| governance \| compliance One of: `none`, `governance`, `compliance`. |
| `period` | `Duration` | Period each snapshot is locked for after it is written. |
| `legalHold` | `bool` | LegalHold places a legal hold on every new snapshot. |
| `extendOnRetain` | `bool` | ExtendOnRetain extends locks of snapshots retained by policy so they stay protected for as long as they are kept. The object locks of the kopia format are always renewed while its data is stored. |

### BundleFormat

BundleFormat tunes the bundle format.

| Field | Type | Description |
|-------|------|-------------|
| `fullEvery` | `int` | FullEvery forces a full bundle after this many incrementals (default 30). |
| `fullInterval` | `Duration` | FullInterval forces a full bundle when the last full is older (default 30d). |

### KopiaFormat

KopiaFormat tunes the kopia format.

| Field | Type | Description |
|-------|------|-------------|
| `hash` | `string` | Hash / encryption / splitter algorithms used at repository creation. |
| `encryption` | `string` |  |
| `splitter` | `string` |  |
| `eccOverheadPercent` | `int` | ECCOverheadPercent enables Reed-Solomon error correction (0 = off). |
| `cacheDir` | `string` | CacheDir for kopia metadata caches (default: workspace cache). |
| `quickMaintenance` | `Duration` | MaintenanceInterval for quick maintenance (default 1h) and full (24h). |
| `fullMaintenance` | `Duration` |  |

### GitRemote

GitRemote configures the git-remote replica format.

| Field | Type | Description |
|-------|------|-------------|
| `urlTemplate` | `string` | URLTemplate builds the target URL. Placeholders: {host} {owner} {name} {owner_path} (owner with "/" replaced by "-"). |
| `username` | `string` |  |
| `password` | `SecretRef` |  |
| `sshKey` | `SecretRef` |  |
| `createWith` | `string` | CreateWith names a configured source used to create missing target repositories through the provider API. |
| `targetOwner` | `string` | TargetOwner overrides the owner used with CreateWith. |
| `includePullRefs` | `bool` | IncludePullRefs pushes refs/pull/* as refs/bilge-pump/pull/* (default false). |
| `allowCommitReferences` | `bool` | AllowCommitReferences pushes history whose commit messages reference issues in other repositories (GitHub) or work items (Azure Repos, where commit mention linking could not be turned off) on the replica's server. By default such a replica is refused: the server would add events or links to those items, typically in the source. |

### Policy

Policy ties sources to destinations with schedule, retention and checks.

| Field | Type | Description |
|-------|------|-------------|
| `name` | `string` |  |
| `description` | `string` |  |
| `sources` | `[]string` |  |
| `destinations` | `[]string` |  |
| `schedule` | `Schedule` |  |
| `artifacts` | `ArtifactSelection` |  |
| `incremental` | `Incremental` |  |
| `retention` | `Retention` |  |
| `verify` | `Verify` |  |
| `drill` | `Drill` |  |
| `concurrency` | `int` | Concurrency is the number of units processed in parallel (default 4). |
| `unitTimeout` | `Duration` | UnitTimeout bounds a single unit (default 6h); RunTimeout a whole run (0 = none). |
| `runTimeout` | `Duration` |  |
| `retries` | `int` | Retries per unit for transient failures (default 2). |
| `notifications` | `[]string` | Notifications names notifiers to use for this policy. |
| `tags` | `map[string]string` |  |

### Schedule

Schedule configures when a policy runs (daemon / server mode).

| Field | Type | Description |
|-------|------|-------------|
| `cron` | `string` | Cron expression (5 fields, or 6 with seconds) or @hourly/@daily/@every 6h. |
| `timezone` | `string` | IANA name, default UTC |
| `jitter` | `Duration` | Jitter randomizes the start by up to this duration. |
| `enabled` | `bool` | default true when Cron is set |
| `missedRuns` | `string` | MissedRuns: "skip" (default) or "run-once" after downtime. One of: `skip`, `run-once`. |

### Incremental

Incremental controls how runs treat repositories that have not changed. See
[Unchanged repositories](../guides/backup.md#unchanged-repositories).

| Field | Type | Description |
|-------|------|-------------|
| `skipUnchanged` | `bool` | SkipUnchanged keeps the existing snapshot of a repository instead of writing a new one when its refs and platform activity are the same as when that snapshot was taken (default true). |
| `fullEvery` | `Duration` | FullEvery captures every repository at least this often even when it looks unchanged (default 7d). With immutability it is capped at half the lock period. |

### ArtifactSelection

ArtifactSelection chooses artifact kinds. Empty Include = defaults (all except opt-in kinds such as packages).

| Field | Type | Description |
|-------|------|-------------|
| `include` | `[]string` |  |
| `exclude` | `[]string` |  |

### Retention

Retention configures which snapshots are kept. A snapshot is kept if any rule keeps it. With no rules set, everything is kept; with any rule, the newest snapshot of each unit is always kept.

| Field | Type | Description |
|-------|------|-------------|
| `keepLast` | `int` |  |
| `keepHourly` | `int` |  |
| `keepDaily` | `int` |  |
| `keepWeekly` | `int` |  |
| `keepMonthly` | `int` |  |
| `keepYearly` | `int` |  |
| `keepWithin` | `Duration` | KeepWithin keeps every snapshot newer than this. |
| `keepWithinHourly` | `Duration` | KeepWithin* keep the latest snapshot per bucket within the duration. |
| `keepWithinDaily` | `Duration` |  |
| `keepWithinWeekly` | `Duration` |  |
| `keepWithinMonthly` | `Duration` |  |
| `keepWithinYearly` | `Duration` |  |
| `keepTags` | `[]string` | KeepTags keeps snapshots having any of these tags ("key" or "key=value"). |
| `minKeep` | `int` | MinKeep is a floor: never keep fewer than this many snapshots per unit (at least 1: the newest snapshot is always kept). |
| `prune` | `bool` | Prune applies retention after each run (default true). |
| `timezone` | `string` | Timezone used for calendar buckets (default UTC). |

### Verify

Verify configures integrity checks.

| Field | Type | Description |
|-------|------|-------------|
| `fsck` | `bool` | Fsck runs git fsck on workspaces before snapshotting (default true). |
| `afterWrite` | `bool` | AfterWrite reads back snapshot metadata and compares refs (default true). |
| `schedule` | `string` | Schedule runs a full storage verification (cron). |
| `readDataPercent` | `float64` | ReadDataPercent of content to read back during scheduled verify (default 10). |

### Drill

Drill configures automated restore tests.

| Field | Type | Description |
|-------|------|-------------|
| `enabled` | `bool` |  |
| `schedule` | `string` | cron |
| `sampleSize` | `int` | SampleSize units per drill (default 5); SamplePercent overrides if set. |
| `samplePercent` | `float64` |  |
| `target` | `string` | Target: local (default) or provider (restore into a sandbox org). One of: `local`, `provider`. |
| `targetSource` | `string` |  |
| `targetOwner` | `string` |  |
| `cleanup` | `bool` | Cleanup deletes drill restores afterwards (default true). |
| `reportDir` | `string` | ReportDir writes JSON/JUnit/Markdown reports here. |
| `maxAge` | `Duration` | MaxAge fails the drill if the latest snapshot is older (default 48h). |

### Notifier

Notifier sends run events somewhere.

| Field | Type | Description |
|-------|------|-------------|
| `name` | `string` |  |
| `type` | `string` | One of: `slack`, `teams`, `email`, `sns`, `webhook`, `pagerduty`. |
| `events` | `[]string` | Events to send: success, failure, partial, warning, drill-success, drill-failure, verify-failure, restore-success, restore-failure, source-alert (default: failure, partial, drill-failure, verify-failure, source-alert). `on` is accepted as an alias. |
| `slack` | `SlackNotifier` |  |
| `teams` | `TeamsNotifier` |  |
| `email` | `EmailNotifier` |  |
| `sns` | `SNSNotifier` |  |
| `webhook` | `WebhookNotifier` |  |
| `pagerduty` | `PagerDuty` |  |

### SlackNotifier

SlackNotifier posts to a Slack incoming webhook.

| Field | Type | Description |
|-------|------|-------------|
| `webhookUrl` | `SecretRef` |  |

### TeamsNotifier

TeamsNotifier posts an Adaptive Card to a Teams workflow / incoming webhook.

| Field | Type | Description |
|-------|------|-------------|
| `webhookUrl` | `SecretRef` |  |

### EmailNotifier

EmailNotifier sends mail over SMTP.

| Field | Type | Description |
|-------|------|-------------|
| `host` | `string` |  |
| `port` | `int` |  |
| `username` | `string` |  |
| `password` | `SecretRef` |  |
| `from` | `string` |  |
| `to` | `[]string` |  |
| `tls` | `string` | TLS: starttls (default) \| tls \| none One of: `starttls`, `tls`, `none`. |

### SNSNotifier

SNSNotifier publishes to an Amazon SNS topic with the AWS credentials of the process (environment, profile or task role).

| Field | Type | Description |
|-------|------|-------------|
| `topicArn` | `string` |  |

### WebhookNotifier

WebhookNotifier POSTs JSON events, signed with HMAC-SHA256 when Secret is set.

| Field | Type | Description |
|-------|------|-------------|
| `url` | `string` |  |
| `secret` | `SecretRef` |  |
| `headers` | `map[string]SecretRef` |  |

### PagerDuty

PagerDuty triggers Events API v2 incidents.

| Field | Type | Description |
|-------|------|-------------|
| `routingKey` | `SecretRef` |  |
| `severity` | `string` | critical \| error \| warning \| info |

### Server

Server configures `bilge-pump server`.

| Field | Type | Description |
|-------|------|-------------|
| `listen` | `string` | default :8080 |
| `publicUrl` | `string` | external URL (OIDC redirects, links) |
| `tls` | `TLS` |  |
| `store` | `Store` |  |
| `configMode` | `string` | ConfigMode: file (GitOps; console is read-only) or database (editable). One of: `file`, `database`. |
| `auth` | `Auth` |  |
| `workers` | `int` | Workers is the number of concurrent jobs per instance (default 2). |
| `trustedProxies` | `[]string` | TrustedProxies are CIDRs whose X-Forwarded-* headers are honoured. |
| `scheduler` | `bool` | Scheduler disables the scheduler on this instance when false (for API-only replicas). Default true. |

### TLS

TLS configures HTTPS termination in the server.

| Field | Type | Description |
|-------|------|-------------|
| `certFile` | `string` |  |
| `keyFile` | `string` |  |

### Store

Store configures server state persistence.

| Field | Type | Description |
|-------|------|-------------|
| `driver` | `string` | Driver: sqlite (default) \| postgres One of: `sqlite`, `postgres`. |
| `path` | `string` | Path for sqlite (default <cacheDir>/server.db). |
| `dsn` | `SecretRef` | DSN for postgres, e.g. "env:BILGE_PUMP_DATABASE_URL". |

### Auth

Auth configures server authentication.

| Field | Type | Description |
|-------|------|-------------|
| `local` | `LocalAuth` |  |
| `oidc` | `OIDC` |  |
| `sessionSecret` | `SecretRef` | SessionSecret signs session cookies (32+ bytes). Generated and stored in the database when empty. |
| `sessionTtl` | `Duration` | default 12h |

### LocalAuth

LocalAuth configures local username/password accounts.

| Field | Type | Description |
|-------|------|-------------|
| `enabled` | `bool` | default true unless OIDC is configured |
| `bootstrapAdmin` | `string` | Bootstrap admin created on first start when no users exist. |
| `bootstrapAdminPassword` | `SecretRef` |  |

### OIDC

OIDC configures single sign-on.

| Field | Type | Description |
|-------|------|-------------|
| `issuer` | `string` |  |
| `clientId` | `string` |  |
| `clientSecret` | `SecretRef` |  |
| `scopes` | `[]string` |  |
| `groupsClaim` | `string` | GroupsClaim (default "groups") and the groups mapped to roles. |
| `adminGroups` | `[]string` |  |
| `operatorGroups` | `[]string` |  |
| `viewerGroups` | `[]string` |  |
| `defaultRole` | `string` | DefaultRole for authenticated users in no mapped group ("" = deny). |

### Telemetry

Telemetry configures logs, metrics and traces.

| Field | Type | Description |
|-------|------|-------------|
| `log` | `Log` |  |
| `metrics` | `Metrics` |  |
| `tracing` | `Tracing` |  |

### Log

Log configures structured logging.

| Field | Type | Description |
|-------|------|-------------|
| `level` | `string` | One of: `debug`, `info`, `warn`, `error`. |
| `format` | `string` | One of: `text`, `json`. |
| `file` | `string` |  |

### Metrics

Metrics configures Prometheus metrics.

| Field | Type | Description |
|-------|------|-------------|
| `enabled` | `bool` |  |
| `listen` | `string` | Listen exposes /metrics in daemon mode (server mode uses the server port). |
| `pushGateway` | `string` | PushGateway pushes metrics at the end of one-shot CLI runs. |
| `textfileDir` | `string` | TextfileDir writes node_exporter textfile collector output. |

### Tracing

Tracing configures OpenTelemetry tracing.

| Field | Type | Description |
|-------|------|-------------|
| `enabled` | `bool` |  |
| `endpoint` | `string` |  |
| `protocol` | `string` | Protocol: grpc (default) \| http One of: `grpc`, `http`. |
| `insecure` | `bool` |  |
| `sampleRatio` | `float64` |  |
| `headers` | `map[string]SecretRef` |  |

