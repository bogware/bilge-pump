// Package github implements the bilge-pump provider for github.com, GitHub
// Enterprise Cloud (including Enterprise Managed Users and ghe.com data
// residency) and GitHub Enterprise Server.
//
// # Authentication
//
//   - token: classic or fine-grained personal access token.
//   - app: GitHub App (JWT). Installations are discovered per owner unless
//     installationId is configured; installation tokens refresh automatically.
//   - device: OAuth device flow token obtained with DeviceLogin (stored by
//     the CLI in the OS keychain and referenced from config).
//
// Credentials are only attached to requests for the configured GitHub hosts,
// never to redirect targets such as release asset storage.
//
// # Write guard
//
// bilge-pump never changes what it backs up. Every HTTP client of this provider
// (REST API, uploads, GraphQL, on github.com, ghe.com data residency and
// GitHub Enterprise Server) sends requests through guard.Transport, outside
// the retry transport, so a refused request fails once and is never retried.
// Reads always pass. A mutating request needs a write-mode guard on the
// request context and must identify what it changes:
//
//	/repos/{owner}/{repo}/...          (API and uploads hosts)  that repository
//	POST /orgs/{org}/repos             creation of the repository named in the body
//	POST /user/repos                   creation; the owner comes from the declared scope
//	POST /gists                        creation of a gist
//	/gists/{id}/...                    that gist
//	other /orgs/{org}/...              the organization (must be owned or adopted)
//	GraphQL mutation                   the scope declared with guard.WithScope
//	anything else                      refused
//
// GraphQL documents are lexed (comments, strings, fragments); a document
// containing any mutation is a mutation, subscriptions and unparseable
// documents are refused. The authentication helpers (GitHub App JWT client,
// installation token exchange, OAuth device flow) only allow the token
// endpoints to be posted to.
//
// EnsureRepo creates missing targets and records them (immutable ID and git
// URLs) in the guard's ledger; an existing target is used only when bilge-pump
// created or an operator adopted it and it is not a backup source, even when
// it is empty. Import checks the live target the same way and runs every
// request with the target as scope. DeleteRepo deletes only drill
// repositories bilge-pump created, confirmed by their live ID. WriteAccess reports
// whether the configured token could write (classic token scopes).
//
// # Rate limits
//
// Primary limits (X-RateLimit-Remaining = 0) pause until the reset time.
// Secondary limits (403/429 with Retry-After or "secondary rate limit") back
// off with jitter. Content-creating requests are spaced at least one second
// apart during restore, as GitHub recommends.
//
// # Metadata streams
//
// Records are raw GitHub API JSON (every field preserved). Streams are
// metadata/<name>.jsonl (one record per line) unless marked "doc"
// (metadata/<name>.json).
//
//	Unit  Kind                 Stream                          Notes
//	repo  settings             repository (doc)                full repository object
//	repo  settings             repository_settings (doc)       autolinks, pages, custom properties, security toggles
//	repo  topics               topics (doc)                    {"names": [...]}
//	repo  labels               labels, milestones
//	repo  issues               issues                          pull requests excluded
//	repo  issues               issue_comments                  issue + PR conversation; adds issue_number
//	repo  issues               issue_events                    repository issue events; adds issue_number
//	repo  pull-requests        pull_requests
//	repo  pull-requests        pull_request_reviews            adds pull_number
//	repo  pull-requests        pull_request_review_comments    adds pull_number
//	repo  pull-requests        pull_request_commits            compact commit list; adds pull_number
//	repo  releases             releases                        assets carry bilge_pump_attachment when downloaded
//	repo  release-assets       (attachments)                   metadata/attachments/releases/<release>/<asset>-<name>
//	repo  commit-comments      commit_comments
//	repo  branch-policies      branch_protection               {"branch", "protection"}
//	repo  branch-policies      rulesets                        full ruleset objects
//	repo  webhooks             webhooks                        config.secret removed
//	repo  deploy-keys          deploy_keys                     public keys only
//	repo  environments         environments (doc)              + bilge_pump_deployment_branch_policies
//	repo  environments         environment_variables           adds environment
//	repo  environments         environment_secrets             names only; adds environment
//	repo  variables            actions_variables
//	repo  secrets              secrets                         {scope: actions|dependabot|codespaces, name, dates}
//	repo  pipelines            workflows, actions_permissions (doc)
//	repo  permissions          collaborators, teams, invitations
//	repo  discussions          discussion_categories (doc), discussions   comments and replies nested
//	repo  projects             projects_v2 (doc), projects_v2_items      Projects (v2) linked to the repository
//	repo  security             code_scanning_alerts, dependabot_alerts, secret_scanning_alerts   leaked secret values redacted
//	repo  attachments          attachments                     {url, source, path|error}
//	org   settings             organization (doc), organization_settings (doc)
//	org   teams                teams, team_members, team_repos
//	org   permissions          members, outside_collaborators, invitations
//	org   secrets              secrets                         names, visibility, selected_repositories
//	org   variables            actions_variables               values, visibility, selected_repositories
//	org   webhooks             webhooks
//	org   branch-policies      rulesets
//	org   projects             projects_v2 (doc), projects_v2_items
//	org   audit-log            audit_log                       last 90 days, at most 100k events
//	org   security             code_security_configurations (doc)
//	org   packages (opt-in)    packages                        metadata and versions; binaries not downloaded
//	gist  settings             gist (doc), gist_comments       file contents live in the gist's git repository
//
// # Restore
//
// Restored content carries an attribution line when ImportOptions.Attribution
// is set, and a hidden marker (<!-- bilge-pump:source=URL -->) so re-running a
// restore skips items already restored. @mentions are neutralized to avoid
// notifying every mentioned user. Unless ImportOptions.NotifyUsers is set,
// restores do not involve people who were not explicitly mapped in
// ImportOptions.UserMap (a mapping is consent): issues and pull requests are
// assigned only to mapped users, collaborators are invited and team members
// added only when mapped (the others are listed as manual steps), and pull
// requests are opened as drafts so code owners are not asked for reviews
// (the report lists the ones to mark ready). On plans without draft pull
// requests GitHub rejects the draft and the pull request is restored as an
// issue. With NotifyUsers every user is assigned, invited and added as in the
// source. Secrets are created with placeholder values
// (never overwriting existing secrets) and listed in the import report.
// Webhooks are recreated inactive. Pull requests are recreated as pull
// requests when their branches (or preserved pull refs) allow it, otherwise as
// issues labelled bilge-pump:restored-pr.
package github
