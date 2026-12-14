# Example configurations

Each directory contains a complete, validated `bilge-pump.yaml`. The
`examples_test.go` test loads every example with the real configuration
loader, so these files always match the current schema.

| Example | Shows |
|---------|-------|
| [minimal-local](minimal-local/) | Smallest useful setup: one GitHub org to local disk with a passphrase (also as [TOML](minimal-local/bilge-pump.toml)) |
| [github-org-to-s3](github-org-to-s3/) | GitHub App, kopia on S3, AWS KMS plus break-glass age key, Object Lock (compliance), GFS retention, drills, Slack and PagerDuty |
| [azure-devops-to-azure-blob](azure-devops-to-azure-blob/) | Azure DevOps with managed identity, Azure Blob immutability, Key Vault key wrapping, Teams |
| [multi-destination-3-2-1](multi-destination-3-2-1/) | GitHub Enterprise and Azure DevOps written to S3 (immutable), Azure Blob and NAS git bundles |
| [enterprise-server-ghes](enterprise-server-ghes/) | GitHub Enterprise Server, private CA, rate limiting, Vault secrets and Vault Transit, MinIO, email |
| [plain-git-mirror-to-sftp](plain-git-mirror-to-sftp/) | Arbitrary git servers over SSH/HTTPS, archive format on SFTP, age recipients |
| [cross-provider-replica](cross-provider-replica/) | `git-remote` hot standby from GitHub to Azure DevOps, plus point-in-time snapshots |
| [server-database-mode](server-database-mode/) | `bilge-pump server` with PostgreSQL, Entra ID SSO and role mapping, OpenTelemetry |

All names, IDs, hostnames and ARNs are placeholders. Secrets are always
**references** (`env:`, `file:`, `aws-sm:`, `azure-kv:`, `vault:`, ...),
never values. See
[docs/reference/secret-references.md](../docs/reference/secret-references.md).

Validate your own configuration with:

```sh
bilge-pump config validate -c bilge-pump.yaml
```
