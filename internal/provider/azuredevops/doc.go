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
// is restored by EnsureRepo creating (or reusing) the wiki of a target
// project bilge-pump owns and pushing into its repository. Code wikis are folders
// in ordinary repositories. Their publication settings are recorded in the
// project unit's wikis.json and are re-published on restore when the
// repository exists.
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
//     process has no Issue type). They are tagged bilge-pump-restored-pull-request
//     and record status, branches, reviewers, votes and the discussion.
//   - Build definitions (YAML and classic) are re-posted against the restored
//     repository. Variable groups, environments and release definitions are
//     recreated. Branch policies are re-created with repository IDs remapped.
//   - Service connections, service hooks, permissions, test plans, task
//     groups and team memberships reference credentials or source identities.
//     They are reported as manual steps.
//
// # Write guard
//
// bilge-pump never changes what it backs up: it writes only to resources it
// created (or that an operator adopted with `bilge-pump guard adopt`). The
// provider enforces this with internal/guard at three points:
//
//   - Every HTTP request, on every Azure DevOps host and on every retry,
//     passes guard.Transport. Reads (GET/HEAD/OPTIONS and an explicit list
//     of read-only POST queries such as WIQL and workitemsbatch) always
//     pass. A change needs a write-mode guard on the request context and is
//     attributed to the project or repository its URL names (names and GUIDs
//     are resolved); organization-level changes and changes to unknown
//     hosts are refused. A refused request is never retried.
//   - Backups (Export) record every exported repository and project as a
//     protected backup source in the guard ledger.
//   - EnsureRepo creates missing projects and repositories (recording them
//     as created) and uses an existing repository only when the guard
//     allows writing to it. Empty repositories are no exception.
//     DeleteRepo deletes only drill repositories bilge-pump created, matched by
//     their immutable ID.
//
// Import restores everything into a project bilge-pump owns, with every change
// scoped to that project. Into a project bilge-pump does not own (a new
// repository restored next to existing ones) only repository-scoped
// artifacts are restored: active pull requests with their threads. Work
// items, pipelines, branch policies and other project-level artifacts are
// reported as skipped, and a project unit cannot be restored there at all.
//
// # Projects
//
// When a restore target names a missing project and creation is allowed,
// the project is created (private, Git) with the source project's process
// when the target organization has it (matched by ID, then name) or the
// organization's default process otherwise. Creation is asynchronous; the
// operation is polled until it succeeds or times out. Repositories Azure
// DevOps creates with the project count as created by bilge-pump.
//
// # Notifications
//
// Unless ImportOptions.NotifyUsers is set, a restore does not notify people:
// work items are created and updated with suppressNotifications=true, are
// assigned (System.AssignedTo) only to users the user map names, and
// @mentions in restored text are neutralized. Pull requests are created
// without reviewers and team members are never added (they are reported as
// manual steps).
package azuredevops
