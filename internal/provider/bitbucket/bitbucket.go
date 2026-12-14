// Package bitbucket registers the Bitbucket provider. It is a stub: configurations
// using `type: bitbucket` validate and appear in `bilge-pump doctor`, but every
// operation returns provider.ErrNotImplemented.
//
// # Intended design (for contributors)
//
// Two API families must be supported:
//   - Bitbucket Cloud: REST API 2.0 (https://api.bitbucket.org/2.0) with
//     workspace access tokens, repository access tokens, OAuth consumers or
//     app passwords (Basic auth with username).
//   - Bitbucket Data Center / Server: REST API 1.0 under /rest/api/1.0 with
//     HTTP access tokens (Bearer) or Basic auth.
//
// Discovery: Cloud workspaces (/repositories/{workspace}, optionally
// filtered by project key) and Data Center projects
// (/projects/{key}/repos) plus personal repositories (~user). Owner =
// workspace or project key, Name = repository slug. Each workspace/project
// becomes an org unit.
//
// Artifact mapping:
//
//	git, lfs              repository and LFS objects (Cloud LFS via git-lfs)
//	wiki                  Cloud wiki repository (<repo>.git/wiki) where enabled
//	pull-refs             Data Center refs/pull-requests/*
//	issues                Cloud issue tracker (deprecated by Atlassian; read-only export)
//	pull-requests         pull requests, activities, comments, tasks, approvals
//	pipelines, variables  bitbucket-pipelines.yml lives in git; repository/workspace/deployment variables (secured -> placeholders)
//	secrets               names of secured variables (restored as placeholders)
//	environments          deployment environments
//	branch-policies       branch restrictions, branching model, merge checks
//	webhooks              repository/workspace webhooks (secrets redacted)
//	deploy-keys, settings access keys, repository settings
//	teams, permissions    groups, user/group repository and project permissions
//	releases(+assets)     Cloud downloads
//
// Restore re-creates repositories and pushes git data, then re-creates
// metadata through the API with attribution notes.
package bitbucket

import (
	"context"
	"fmt"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/gitx"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
)

// Kind is the provider type name.
const Kind = "bitbucket"

func init() { provider.Register(Kind, New) }

var errPlanned = fmt.Errorf("support for Bitbucket is planned; track progress at https://github.com/bogware/bilge-pump/issues: %w", provider.ErrNotImplemented)

// Provider is the Bitbucket stub.
type Provider struct{ name string }

// New returns the stub provider. It never fails so configurations can be
// prepared ahead of Bitbucket support landing.
func New(_ context.Context, src config.Source, _ provider.Options) (provider.Provider, error) {
	return &Provider{name: src.Name}, nil
}

// Name implements provider.Provider.
func (p *Provider) Name() string { return p.name }

// Kind implements provider.Provider.
func (p *Provider) Kind() string { return Kind }

// Capabilities implements provider.Provider (nothing is supported yet).
func (p *Provider) Capabilities() provider.Capabilities {
	return provider.Capabilities{Backup: model.ArtifactSet{}, Restore: model.ArtifactSet{}}
}

// Check implements provider.Provider.
func (p *Provider) Check(context.Context) (provider.CheckResult, error) {
	return provider.CheckResult{}, errPlanned
}

// Discover implements provider.Provider.
func (p *Provider) Discover(context.Context, func(model.Unit) error) error { return errPlanned }

// GitCredentials implements provider.Provider.
func (p *Provider) GitCredentials(context.Context, model.Unit) (gitx.Credentials, error) {
	return gitx.Credentials{}, errPlanned
}

// Export implements provider.Provider.
func (p *Provider) Export(context.Context, model.Unit, model.ArtifactSet, provider.MetadataWriter) error {
	return errPlanned
}

// EnsureRepo implements provider.Provider.
func (p *Provider) EnsureRepo(context.Context, provider.RepoTarget, *model.UnitManifest) (model.Unit, error) {
	return model.Unit{}, errPlanned
}

// Import implements provider.Provider.
func (p *Provider) Import(context.Context, model.Unit, model.ArtifactSet, provider.MetadataReader, provider.ImportOptions) (*provider.ImportReport, error) {
	return nil, errPlanned
}
