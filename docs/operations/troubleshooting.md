# Troubleshooting

Start with:

```sh
bilge-pump doctor
bilge-pump --log-level debug backup --policy nightly --unit example-org/widgets
```

`doctor` output is redacted and safe to share in issues.

| Symptom | Likely cause | Fix |
|---------|--------------|-----|
| `git: not found`, or LFS skipped | system git or git-lfs missing | Install git 2.40+ and git-lfs, or use the container image |
| `secret reference must look like scheme:value` | a literal secret in the config | Use `env:`, `file:`, `keyring:` or a secret manager |
| `config references unset environment variables` | `${VAR}` without a value | Export the variable, or use `${VAR:-default}` |
| Artifacts listed as *skipped: permission denied* | token or app lacks a permission | See the permission matrices for [GitHub](../guides/github.md#permissions) and [Azure DevOps](../guides/azure-devops.md#pat-scopes); run `bilge-pump sources check` |
| `403` / secondary rate limit, slow runs | API budget exhausted | Use a GitHub App, lower `concurrency`, set `http.requestsPerSecond` |
| `none of the configured key wrappers can unlock this keyring` | wrong passphrase, missing KMS permission, or a changed wrapper | Check `bilge-pump keys status`; restore the old wrapper configuration; KMS needs `Decrypt` |
| `snapshot is locked by retention or legal hold` | immutability working as designed | Wait for the lock to expire, or release the legal hold |
| `fsck` failures on one repository | corrupt workspace cache, or corruption upstream | Delete that unit's workspace under the cache directory and rerun. If it persists, the source repository is damaged: investigate before retention prunes the good snapshots |
| Runs re-clone everything | the cache isn't persistent | Mount a persistent volume at `BILGE_PUMP_CACHE_DIR` (`/data` in containers) |
| `no space left on device` | cache or temp too small | Grow the volume, set `workspace.minFreeSpaceMB`, or move `tempDir` |
| Console login loops | `publicUrl` or proxy headers wrong | Set `server.publicUrl` and `trustedProxies` |
| `replicas > 1 requires postgres` | Helm guard | Configure PostgreSQL before scaling out |

## Getting help

Open an issue with the bug report form, and attach the `bilge-pump doctor`
output. Never paste tokens, keys or private repository names.
