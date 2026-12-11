// Package azuredevops implements the Azure DevOps provider for Azure DevOps
// Services (https://dev.azure.com/{organization}) and Azure DevOps Server
// (https://HOST/tfs/{collection}).
//
// It talks to the REST API directly (no SDK). The client handles:
//   - api-version (default 7.1, with per-endpoint preview suffixes);
//   - continuation-token and $top/$skip pagination;
//   - throttling: Retry-After and X-RateLimit-Delay are honoured, even on
//     successful responses;
//   - retries with exponential backoff, and a client-side rate limiter;
//   - proxies, custom CA bundles and the dedicated service hosts used by
//     Services (vssps., vsrm., auditservice., feeds.). On Server every API
//     shares the collection URL.
//
// # Authentication
//
// Personal access tokens are sent as Basic auth with an empty user. Entra ID
// methods (service principal, certificate, managed identity, workload
// identity, Azure CLI, default chain) use azidentity with the Azure DevOps
// resource scope. Git uses the same credentials: a PAT as an HTTP password,
// or an Entra token as a Bearer header that is refreshed on every call.
//
// # Units and keys
//
//	azuredevops/<host>/<org>/org                     organization (groups, users, permissions, audit log, org feeds)
//	azuredevops/<host>/<org>/<project>/org           project (work items, boards, pipelines, variable groups, ...)
//	azuredevops/<host>/<org>/<project>/repo/<repo>   git repository with PRs, policies, permissions, hooks, build definitions
//	azuredevops/<host>/<org>/<project>/repo/<wiki>   project wiki (RepoInfo.Extra["ado.kind"] = "projectWiki")
//
// # Wikis
//
// A project wiki is backed by a hidden git repository. It is backed up as its
// own repository unit, so pages, page history and the .attachments folder are
// captured with full git fidelity by the engine's normal mirror path. The unit
// is restored by EnsureRepo creating (or reusing) the target project's wiki
// and pushing into its repository. Code wikis are folders in ordinary
// repositories. Their publication settings are recorded in the project unit's
// wikis.json and are re-published on restore when the repository exists.
//
// # Secrets
//
// Secret values are never readable through the API. Every exported
// definition is scrubbed (values of isSecret variables are removed,
// authorization parameters and credential-like inputs are masked), and the
// secret names are listed in secrets.jsonl. On restore, secrets are
// recreated with model.SecretPlaceholder values and reported in
// ImportReport.PlaceholderSecrets.
//
// # Restore mapping
//
// Restore is best effort and adds attribution notes where it can:
//   - Work items are created in ID order (bypassRules when permitted, so
//     original authors, dates and states are kept), with area and iteration
//     paths created on demand. Attachments are re-uploaded, comments re-added
//     and links between restored items re-created through a source-to-target
//     ID map.
//   - Active pull requests are recreated when both branches exist. Completed
//     and abandoned pull requests become Issue work items (Task when the
//     process has no Issue type). They are tagged bilge-restored-pull-request
//     and record status, branches, reviewers, votes and the discussion.
//   - Build definitions (YAML and classic) are re-posted against the restored
//     repository. Variable groups, environments and release definitions are
//     recreated. Branch policies are re-created with repository IDs remapped.
//   - Service connections, service hooks, permissions, test plans, task
//     groups and team memberships reference credentials or source identities.
//     They are reported as manual steps.
//
// Projects are never created; restore targets must name an existing project.
package azuredevops
