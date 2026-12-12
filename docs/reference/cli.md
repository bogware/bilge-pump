# CLI reference

```text
bilge [global flags] <command> [flags]
```

Run `bilge <command> --help` for full details of any command.

## Global flags

| Flag | Description |
|------|-------------|
| `-c, --config FILE` | Configuration file. Default: `$BILGE_CONFIG`, then `./bilge.{yaml,yml,toml,json}`, the user config dir, `/etc/bilge` |
| `--log-level LEVEL` | `debug`, `info`, `warn`, `error` (overrides config) |
| `--log-format FMT` | `text` or `json` (overrides config) |
| `-o, --output FMT` | Result output: `text` (default) or `json` for scripting |
| `--no-color` | Disable colored output (also honors `NO_COLOR`) |
| `-y, --yes` | Assume "yes" for confirmation prompts |
| `-q, --quiet` | Only print errors and final results |

## Exit codes

| Code | Meaning |
|------|---------|
| `0` | Success |
| `1` | Failure |
| `2` | Usage error (bad flags or arguments) |
| `3` | Partial success: some units or checks failed |

## Setup

### `bilge init`

Guided setup wizard. Creates a configuration with sources, destinations,
encryption, a policy and notifications, offers to store secrets in the OS
keychain, runs `doctor`, and optionally starts the first backup.

| Flag | Description |
|------|-------------|
| `--output-file FILE` | File to write (default `bilge.yaml` / `bilge.toml`; `-` for stdout) |
| `--format yaml\|toml` | Configuration format |
| `--non-interactive` | Write a commented example configuration without prompting |
| `--force` | Overwrite an existing file |

### `bilge doctor`

Checks tooling (git, git-lfs, rclone), configuration, source credentials and
permissions, destination reachability and write access, keyrings, free
space and clock skew. Prints a redacted report that is safe to attach to
issues.

### `bilge auth github-device`

Signs in to GitHub with the OAuth device flow and stores the token in the OS
keychain.

| Flag | Description |
|------|-------------|
| `--source NAME` | GitHub source name |
| `--store REF` | Keychain reference `keyring:SERVICE/ACCOUNT` (default `keyring:bilge/github-<source>`) |

## Backup

### `bilge backup`

| Flag | Description |
|------|-------------|
| `--policy NAME` | Policy to run (default: the only policy) |
| `--source NAME` | Restrict to these sources (repeatable) |
| `--destination NAME` | Restrict to these destinations (repeatable) |
| `--unit KEY\|GLOB` | Restrict to unit keys or `owner/name` globs (repeatable) |
| `--dry-run` | Discover and plan without fetching or writing |
| `--tag KEY=VALUE` | Add a snapshot tag (repeatable) |

### `bilge discover`

Lists the units in scope, with the reason each excluded unit was filtered.

| Flag | Description |
|------|-------------|
| `--policy NAME` | Use this policy's sources and scope |
| `--source NAME` | Discover these sources instead (repeatable) |

### `bilge prune`

Applies retention rules.

| Flag | Description |
|------|-------------|
| `--policy NAME` | Policy whose retention to apply |
| `--destination NAME` | Restrict to destinations (repeatable) |
| `--dry-run` | Show keep, delete and locked decisions, with reasons, without deleting |

## Snapshots

### `bilge snapshots list`

| Flag | Description |
|------|-------------|
| `--destination NAME` | Destination (default: all) |
| `--unit KEY` | Unit key, or a prefix ending in `/` |
| `--before TIME` / `--after TIME` | Time window |
| `--tag KEY=VALUE` | Require tag (repeatable) |

### `bilge snapshots show ID`

Details: unit, time, size, tags, refs, artifact counts, encryption,
retain-until and legal hold. Flag: `--destination NAME`.

### `bilge snapshots forget ID...`

Deletes snapshots. Refused while a snapshot is locked by retention or legal
hold. Flag: `--destination NAME`.

### `bilge snapshots hold ID...` / `bilge snapshots release ID...`

Places or releases a legal hold. Flag: `--destination NAME`.

## Restore

### `bilge restore`

| Flag | Description |
|------|-------------|
| `--destination NAME` | Destination holding the snapshot (default: the only destination) |
| `--snapshot ID` | Exact snapshot |
| `--unit KEY` | Unit key; selects its newest snapshot, or the newest at or before `--at` |
| `--at TIME` | Point in time (RFC 3339 or `YYYY-MM-DD`) |
| `--to TARGET` | `local:PATH`, `git:URL` or `provider:SOURCE/OWNER/NAME` |
| `--bare` | local: write a bare mirror instead of a working tree |
| `--ref REF` | local: ref to check out (default: snapshot HEAD) |
| `--kinds LIST` | Artifact kinds to restore, comma-separated (default: all available) |
| `--include-pull-refs` | Push `refs/pull/*` as `refs/bilge/pull/*` |
| `--create` | provider: create the repository if missing |
| `--allow-existing` | Allow restoring again into a non-empty repository that bilge created earlier (never one it did not create) |
| `--notify-users` | Let a provider restore assign people and send notifications (default: quiet) |
| `--visibility V` | provider: `public`, `private` or `internal` for created repositories |
| `--user-map FILE` | YAML file mapping source users to target users |
| `--git-username U` | git: username for the target URL |
| `--git-password REF` | git: password or token **secret reference** (e.g. `env:TOKEN`) |
| `--git-ssh-key REF` | git: SSH key secret reference (e.g. `file:/path/key`) |
| `--force` | Allow non-fast-forward updates on the target |
| `--dry-run` | Report what would be restored without changing anything |

### `bilge restore file`

Extracts a single file at a ref.

| Flag | Description |
|------|-------------|
| `--destination NAME` | Destination holding the snapshot |
| `--snapshot ID` | Snapshot ID |
| `--ref REF` | Branch, tag or commit |
| `--path PATH` | File path inside the repository |
| `-O, --out FILE` | Output file (`-` for stdout, the default) |

## Verification

### `bilge verify`

| Flag | Description |
|------|-------------|
| `--destination NAME` | Destinations to verify (repeatable; default all) |
| `--policy NAME` | Take verification settings from this policy |
| `--deep` | Materialize and fsck the latest snapshot of every unit |
| `--read-data N` | Percentage of content to read back (0–100) |

### `bilge drill`

| Flag | Description |
|------|-------------|
| `--policy NAME` | Policy to drill |
| `--sample N` | Number of units to sample (default from policy) |

## Long-running modes

### `bilge daemon`

Runs policy schedules (backups, verification, drills) in the foreground, and
exposes metrics on `telemetry.metrics.listen`. Reloads the configuration on
`SIGHUP` (Unix). Stops gracefully on `SIGINT`/`SIGTERM`.

### `bilge server`

Runs the web console, REST API, scheduler and job workers. See
[Server](../guides/server.md).

## Configuration

| Command | Description |
|---------|-------------|
| `bilge config validate` | Validate syntax, references and secret reference format |
| `bilge config show [--resolved=false]` | Print the effective configuration (secrets stay as references) |
| `bilge config schema [--output-file FILE]` | Print the JSON Schema for editor validation |
| `bilge config export --format yaml\|toml\|json [--output-file FILE] [--force]` | Convert the configuration |

## Sources, destinations, keys

| Command | Description |
|---------|-------------|
| `bilge sources list` | List sources |
| `bilge sources check [NAME...]` | Verify connectivity, identity, permissions and rate-limit budget |
| `bilge destinations list` | List destinations |
| `bilge destinations check [NAME...]` | Verify reachability, write access and keyring unlock |
| `bilge destinations init [NAME...]` | Initialize the repository structure and keyring |
| `bilge keys status [--destination NAME]` | Keyring identities and wrappers |
| `bilge keys rotate [--destination NAME]` | Add a new data identity |
| `bilge keys export-identities [--destination NAME] [-O FILE]` | Break-glass export of unwrapped identities (file mode 0600) |

## Other

| Command | Description |
|---------|-------------|
| `bilge version [--json]` | Version, commit, build date, Go version, platform |
| `bilge completion bash\|zsh\|fish\|powershell` | Shell completion script |

## Environment variables

| Variable | Purpose |
|----------|---------|
| `BILGE_CONFIG` | Configuration file path |
| `BILGE_CACHE_DIR` | Default `workspace.cacheDir` |
| `NO_COLOR` | Disable colors |
| `HTTPS_PROXY` / `NO_PROXY` | Outbound proxy |

## bilge guard

Inspect and manage the write guard. See [Safety](../guides/safety.md).

| Command | Description |
|---|---|
| `bilge guard list` | List owned resources and protected backup sources (`-o json` for JSON) |
| `bilge guard adopt RESOURCE [--note TEXT]` | Hand an existing resource to bilge as a dedicated restore target. Refused for backup sources. |
| `bilge guard forget RESOURCE` | Stop treating a resource as owned (protection is never removed) |
| `bilge guard protect RESOURCE` | Protect a resource before its first backup |

`RESOURCE` is `github:OWNER[/REPO]`, `github@HOST:OWNER[/REPO]`, `gist:ID`,
`azuredevops:ORG/PROJECT[/REPO]` or `git:URL`.
