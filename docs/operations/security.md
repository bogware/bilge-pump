# Security hardening

## Threat model (summary)

| Threat | Mitigations |
|--------|-------------|
| A bilge-pump bug, misconfiguration or wrong restore target damages the source it protects | [Write guard](../guides/safety.md): sources are read-only by construction; writes only to resources bilge-pump created or you adopted; protection wins over ownership; refusals happen before requests leave the process |
| Compromised VCS admin deletes repositories or rewrites history | Backups live outside the platform; immutable destinations; point-in-time restore |
| Ransomware or an attacker with storage credentials deletes backups | Compliance-mode Object Lock / immutability; bilge-pump principal lacks bypass permissions; legal holds |
| Storage provider or bucket exposure | Client-side encryption; storage sees only ciphertext |
| Theft of bilge-pump credentials | Read-only, least-privilege source credentials; short-lived tokens (GitHub App, workload identity); secrets in managers, never in config |
| Loss of encryption keys | Multiple key wrappers, including an offline age break-glass key |
| Secret leakage through logs | All output redacted (registered secret values plus token patterns); git credentials via askpass, never in process arguments |
| Console account takeover | OIDC SSO with MFA from your IdP; role-based access; hashed API tokens; audit log |
| Tampering with audit records | Hash-chained audit log; export to an external SIEM |
| Supply-chain compromise of bilge-pump | Signed and reproducible releases, SBOMs, SLSA provenance, pinned CI actions, manual dependency review; see [supply chain security](supply-chain.md) |

## Checklist

**Credentials**

- [ ] GitHub: use a GitHub App with read-only permissions, scoped to the
      required organizations.
- [ ] Azure DevOps: use a service principal or managed identity with
      read-only access. Avoid PATs, or set short expirations.
- [ ] All secrets come from a secret manager, the OS keychain or mounted
      files. No `plain:` references.
- [ ] Restore credentials (write access) are separate from backup
      credentials and only used during incidents or drills.

**Destinations**

- [ ] Encryption enabled, with at least two wrappers: KMS plus an offline
      age recipient.
- [ ] At least one destination with compliance-mode immutability, in a
      separate account or subscription from the VCS admins.
- [ ] The bilge-pump principal can't bypass governance retention, delete object
      versions or change bucket policy.
- [ ] Storage is TLS-only, private (public access blocked) and logged
      (S3 server access logs or CloudTrail data events, Azure diagnostic
      logs).
- [ ] 3-2-1: three copies, two providers, one immutable and offsite.

**Server**

- [ ] Served over HTTPS only (TLS at the load balancer, or `server.tls`).
- [ ] OIDC SSO with MFA enforced in the IdP. Local accounts limited to one
      break-glass admin.
- [ ] `defaultRole` empty, so users not in a mapped group are denied.
- [ ] Network access restricted to corporate ranges or a private load
      balancer.
- [ ] PostgreSQL connections use TLS (`sslmode=require` or `verify-full`).
- [ ] Audit log exported regularly.

**Runtime**

- [ ] Run as non-root with a read-only root filesystem (default in the
      container and chart).
- [ ] Container images pinned by digest and verified with cosign.
- [ ] Egress restricted to the VCS platforms, storage and identity
      endpoints where your network allows it.

**Operations**

- [ ] Weekly drills enabled, with alerts on stale drills and backups.
- [ ] The restore runbook rehearsed at least once a quarter.
- [ ] Break-glass key custody documented: who holds it, where it is, and
      how it is used.

## Reporting vulnerabilities

See [SECURITY.md](https://github.com/bogware/bilge-pump/blob/main/SECURITY.md).
