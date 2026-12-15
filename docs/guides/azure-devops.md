# Azure DevOps

bilge-pump supports **Azure DevOps Services** (`dev.azure.com`, including legacy
`*.visualstudio.com` organizations) and **Azure DevOps Server** (on-premises
collections).

## Configuration

```yaml
sources:
  - name: ado
    type: azuredevops
    azuredevops:
      # url: https://ado.example.com/tfs      # Azure DevOps Server
      organizations: [contoso]               # every project of the org (collection on Server)
      projects: [fabrikam/Platform]          # or specific projects
      repositories: [fabrikam/Platform/api]  # or specific repositories
      apiVersion: "7.1"
      auth:
        method: service-principal
        tenantId: 00000000-0000-0000-0000-000000000000
        clientId: 00000000-0000-0000-0000-000000000000
        clientSecret: env:ADO_CLIENT_SECRET
```

## Authentication

| Method | Notes |
|--------|-------|
| `pat` | Personal access token (`token:`). Simple, but tied to a user. PATs expire. |
| `service-principal` | Entra ID app with a client secret. Recommended for automation. |
| `certificate` | Entra ID app with a certificate (`certificate:` PEM/PFX reference). |
| `managed-identity` | Azure VMs, Container Apps, AKS. Set `clientId` for a user-assigned identity. |
| `workload-identity` | AKS / GitHub Actions federation (`federatedTokenFile`). |
| `azure-cli` | Uses the `az login` session. For interactive use. |
| `default` | The Azure SDK default credential chain. |

### Setting up a service principal

The organization must be connected to the Microsoft Entra tenant of the
service principal (**Organization settings → Microsoft Entra**). Organizations
that only use personal Microsoft accounts need a PAT.

1. Create an app registration in Entra ID, and add a client secret or
   certificate.
2. In Azure DevOps, go to **Organization settings → Users → Add users**, add
   the service principal, and grant it a *Basic* access level.
3. Add it to the projects. Reader access is enough for code and work items;
   *Project Administrators* or *Project Collection Administrators* (read
   operations only) are needed to read policies, permissions, service
   connections and variable groups.
4. Optionally, use a Conditional Access policy to restrict where it can sign
   in from.

## PAT scopes

| Artifact | Scope (read-only for backup) |
|----------|------------------------------|
| git, pull-refs, lfs, wiki | Code: Read |
| pull-requests | Code: Read |
| work-items, boards, attachments | Work Items: Read |
| pipelines (YAML + classic build/release definitions) | Build: Read, Release: Read |
| variables, secrets (names) | Variable Groups: Read |
| service-connections (metadata only) | Service Connections: Read |
| branch-policies, settings | Project and Team: Read, Code: Read |
| teams, permissions | Project and Team: Read, Graph: Read, Security: Manage *(read of ACLs)* |
| webhooks (service hooks) | Service Hooks: Read |
| test-plans | Test Management: Read |
| packages *(opt-in)* | Packaging: Read |
| audit-log | Audit Log: Read |

Restores need the corresponding **Read & write** / **Manage** scopes on the
target organization.

## Azure DevOps Server

- Set `url` to the server's base URL (for example
  `https://ado.example.com/tfs`). Collections are listed under
  `organizations`.
- Use `apiVersion` to match your server. For example, Azure DevOps Server
  2022 supports `7.0`, and older servers need `6.0`.
- On-premises Entra ID isn't available; use PATs (or Windows integrated
  authentication through a reverse proxy).

## Notes

- Project wikis are git repositories. Code wikis are backed up as part of
  their repository.
- Work item attachments are downloaded into `metadata/attachments/`.
- Secret pipeline variables and service connection credentials are never
  readable. They are captured by name and restored as placeholders.
