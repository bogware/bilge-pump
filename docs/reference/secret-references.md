# Secret references

Configuration never contains secret values. Every secret field takes a
**reference** of the form `scheme:value`, resolved when it is needed.
Resolved values are cached in memory for the lifetime of the process and
registered with the redactor, so they never appear in logs, errors, job
logs or the console.

| Scheme | Example | Source |
|--------|---------|--------|
| `env` | `env:GITHUB_TOKEN` | Environment variable |
| `file` | `file:/run/secrets/github-app.pem` | File contents (trailing newline trimmed). Works with Docker/Kubernetes secrets. |
| `keyring` | `keyring:bilge-pump/github` | OS keychain (`service/account`): macOS Keychain, Windows Credential Manager, Secret Service (Linux) |
| `vault` | `vault:secret/bilge-pump/github#token` | HashiCorp Vault KV v2 (`mount/path#field`). Uses `VAULT_ADDR`, `VAULT_TOKEN`, `VAULT_NAMESPACE` or the agent. |
| `aws-sm` | `aws-sm:bilge-pump/github#token` | AWS Secrets Manager. The secret ID or ARN, with an optional `#json-field`. Default AWS credential chain. |
| `aws-ssm` | `aws-ssm:/bilge-pump/github/token` | AWS SSM Parameter Store, decrypting SecureStrings. |
| `azure-kv` | `azure-kv:example-kv/github-token` | Azure Key Vault secret (`vault-name/secret-name[/version]`). Default Azure credential chain. |
| `gcp-sm` | `gcp-sm:projects/example/secrets/github-token` | Google Secret Manager. `/versions/N` is optional (default `latest`). |
| `plain` | `plain:not-a-secret` | Literal value. **Discouraged**: logs a warning. Use it only for tests. |

## Choosing a scheme

- **Workstations:** `keyring:`. The wizard can store secrets in the OS
  keychain for you.
- **Containers / Kubernetes:** `file:` with mounted secrets, or `env:` filled
  from a secret store. Use `aws-sm:`, `azure-kv:` or `gcp-sm:` with workload
  identity, so there are no static credentials at all.
- **On-premises:** `vault:`.

## Least privilege

Grant read access only to the specific secrets bilge-pump uses: for example,
`secretsmanager:GetSecretValue` on named ARNs, or the Key Vault *Secrets
User* role on a dedicated vault.
