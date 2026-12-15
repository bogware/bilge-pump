# Security Policy

bilge-pump handles source code, credentials and encryption keys. We take
vulnerabilities seriously and appreciate responsible disclosure.

## Reporting a vulnerability

**Do not open a public issue, discussion or pull request.**

Report privately using GitHub's
[private vulnerability reporting](https://github.com/bogware/bilge-pump/security/advisories/new)
("Report a vulnerability" on the Security tab).

Please include:

- affected version(s) / commit
- a description of the issue and its impact
- reproduction steps or a proof of concept
- any suggested remediation

Do not include real credentials, customer data or personal information in the
report. Use sanitized examples.

## What to expect

| Stage | Target |
|-------|--------|
| Acknowledgement | within 3 business days |
| Initial assessment | within 10 business days |
| Fix or mitigation for critical issues | as fast as possible, typically within 30 days |

We coordinate disclosure with the reporter, publish a GitHub Security
Advisory, request a CVE where appropriate and credit reporters who wish to be
credited.

## Supported versions

Until 1.0, only the latest minor release receives security fixes. After 1.0,
the two most recent minor releases are supported.

## Scope

In scope: the `bilge-pump` CLI, the server/web console, container images, Helm
chart and deployment templates published from this repository, and the backup
data formats (confidentiality and integrity of encrypted backups).

Out of scope: vulnerabilities in third-party services (GitHub, Azure DevOps,
cloud storage providers) and issues requiring a compromised host.

## Hardening guidance

See [docs/operations/security.md](docs/operations/security.md) for the
recommended production configuration: least-privilege provider credentials,
client-side encryption with KMS-wrapped keys, immutable storage, and network
isolation of the server.

## Release integrity

Release artifacts are signed with [Sigstore cosign](https://docs.sigstore.dev/)
(keyless) and ship with SBOMs and SLSA provenance. Verification steps are in
[docs/install.md](docs/install.md#verifying-releases), and
[docs/operations/supply-chain.md](docs/operations/supply-chain.md) explains how
releases are built.
