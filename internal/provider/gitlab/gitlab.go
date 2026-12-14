// Package gitlab registers the GitLab provider. It is a stub: configurations
// using `type: gitlab` validate and appear in `bilge-pump doctor`, but every
// operation returns provider.ErrNotImplemented.
//
// # Intended design (for contributors)
//
// The GitLab provider should target GitLab.com and self-managed GitLab via
// the REST API v4 (https://docs.gitlab.com/ee/api/rest/) with GraphQL used
// for bulk reads where it is cheaper. Authentication: personal, group or
// project access tokens (PRIVATE-TOKEN header) and OAuth tokens.
//
// Discovery: groups (recursively including subgroups via
// /groups/:id/projects?include_subgroups=true), users (/users/:id/projects)
// and explicit projects. Owner = full group path (e.g. "contoso/platform"),
// Name = project path. Each group becomes an org unit.
//
// Artifact mapping:
//
//	git, lfs, wiki        project repository, LFS objects, <project>.wiki.git
//	pull-refs             refs/merge-requests/*
//	issues                /projects/:id/issues + notes + award emoji + links
//	pull-requests         merge requests + notes + discussions + approvals
//	labels                project and group labels, milestones
//	releases(+assets)     /projects/:id/releases and asset links / generic packages
//	pipelines, variables  .gitlab-ci.yml lives in git; CI/CD variables (masked/protected values -> placeholders)
//	secrets               names of masked variables (restored as placeholders)
//	branch-policies       protected branches/tags, push rules, approval rules
//	webhooks              project/group hooks (tokens redacted)
//	deploy-keys           deploy keys (public part)
//	environments          environments and protected environments
//	teams, permissions    group/project members and access levels
//	packages (opt-in)     package registry metadata
//
// Restore should use the project import/export API where available for
// high-fidelity migrations, falling back to API re-creation with
// attribution notes.
package gitlab

import (
	"context"
	"fmt"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/gitx"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
)

// Kind is the provider type name.
const Kind = "gitlab"

func init() { provider.Register(Kind, New) }

var errPlanned = fmt.Errorf("support for GitLab is planned; track progress at https://github.com/bogware/bilge-pump/issues: %w", provider.ErrNotImplemented)

// Provider is the GitLab stub.
type Provider struct{ name string }

// New returns the stub provider. It never fails so configurations can be
// prepared ahead of GitLab support landing.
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
