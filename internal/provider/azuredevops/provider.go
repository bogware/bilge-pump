package azuredevops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/gitx"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
	"github.com/bogware/bilge-pump/internal/version"
)

// Kind is the provider type name.
const Kind = "azuredevops"

// Extra keys stored on RepoInfo.Extra.
const (
	extraOrg       = "ado.org"
	extraProject   = "ado.project"
	extraProjectID = "ado.projectId"
	extraRepoID    = "ado.repoId"
	extraKind      = "ado.kind" // "repo" | "projectWiki"
	kindRepo       = "repo"
	kindWiki       = "projectWiki"
)

func init() { provider.Register(Kind, New) }

// Provider implements provider.Provider for Azure DevOps Services and Server.
type Provider struct {
	name    string
	cfg     config.AzureDevOpsSource
	c       *client
	creds   credentialSource
	secrets func(context.Context, config.SecretRef) (string, error)
	now     func() time.Time

	mu       sync.Mutex
	projects map[string]*project          // "org/project" (lowercase) -> project
	policies map[string][]json.RawMessage // projectID -> policy configurations
	hooks    map[string][]json.RawMessage // org -> service hook subscriptions
	teams    map[string][]json.RawMessage // projectID -> teams
}

// New constructs the provider from a source configuration.
func New(ctx context.Context, src config.Source, opts provider.Options) (provider.Provider, error) {
	if src.AzureDevOps == nil {
		return nil, errors.New("azuredevops: configuration section is missing")
	}
	resolve := opts.Secrets
	if resolve == nil {
		resolve = func(context.Context, config.SecretRef) (string, error) {
			return "", errors.New("no secret resolver configured")
		}
	}
	creds, err := newCredentialSource(ctx, src.AzureDevOps.Auth, resolve)
	if err != nil {
		return nil, fmt.Errorf("azuredevops %s: %w", src.Name, err)
	}
	ua := opts.UserAgent
	if ua == "" {
		ua = version.UserAgent()
	}
	c, err := newClient(src.AzureDevOps.URL, src.AzureDevOps.APIVersion, src.HTTP, creds, ua)
	if err != nil {
		return nil, fmt.Errorf("azuredevops %s: %w", src.Name, err)
	}
	return &Provider{
		name:     src.Name,
		cfg:      *src.AzureDevOps,
		c:        c,
		creds:    creds,
		secrets:  resolve,
		now:      time.Now,
		projects: map[string]*project{},
		policies: map[string][]json.RawMessage{},
		hooks:    map[string][]json.RawMessage{},
		teams:    map[string][]json.RawMessage{},
	}, nil
}

// Name implements provider.Provider.
func (p *Provider) Name() string { return p.name }

// Kind implements provider.Provider.
func (p *Provider) Kind() string { return Kind }

// Capabilities implements provider.Provider.
func (p *Provider) Capabilities() provider.Capabilities {
	return provider.Capabilities{
		Backup: model.NewArtifactSet(
			model.ArtifactGit, model.ArtifactPullRefs, model.ArtifactLFS, model.ArtifactWiki,
			model.ArtifactPullRequests, model.ArtifactBranchPolicies, model.ArtifactPermissions,
			model.ArtifactSettings, model.ArtifactWebhooks, model.ArtifactPipelines,
			model.ArtifactWorkItems, model.ArtifactBoards, model.ArtifactVariables,
			model.ArtifactSecrets, model.ArtifactServiceConns, model.ArtifactTeams,
			model.ArtifactTestPlans, model.ArtifactPackages, model.ArtifactAuditLog,
			model.ArtifactAttachments,
		),
		Restore: model.NewArtifactSet(
			model.ArtifactGit, model.ArtifactLFS, model.ArtifactWiki,
			model.ArtifactPullRequests, model.ArtifactBranchPolicies, model.ArtifactPipelines,
			model.ArtifactWorkItems, model.ArtifactBoards, model.ArtifactVariables,
			model.ArtifactSecrets, model.ArtifactTeams, model.ArtifactAttachments,
			model.ArtifactServiceConns, model.ArtifactWebhooks, model.ArtifactPermissions,
		),
		CreateRepos: true,
		UnitTypes:   []model.UnitType{model.UnitRepo, model.UnitOrg},
	}
}

// hostName is the unit host (dev.azure.com or the server host).
func (p *Provider) hostName() string { return strings.ToLower(p.c.base.Hostname()) }

// webBase is the base URL used for clone/web URLs we construct ourselves.
func (p *Provider) webBase(org string) string { return p.c.host(svcCore, org) }

// orgs returns every organization referenced by the configuration.
func (p *Provider) orgs() []string {
	seen := map[string]bool{}
	var out []string
	add := func(o string) {
		if o != "" && !seen[strings.ToLower(o)] {
			seen[strings.ToLower(o)] = true
			out = append(out, o)
		}
	}
	for _, o := range p.cfg.Organizations {
		add(o)
	}
	for _, pr := range p.cfg.Projects {
		o, _, _ := strings.Cut(pr, "/")
		add(o)
	}
	for _, r := range p.cfg.Repositories {
		o, _, _ := strings.Cut(r, "/")
		add(o)
	}
	return out
}

// Check verifies credentials against every referenced organization.
func (p *Provider) Check(ctx context.Context) (provider.CheckResult, error) {
	res := provider.CheckResult{Scopes: []string{p.creds.describe()}}
	var errs []error
	for _, org := range p.orgs() {
		var cd struct {
			AuthenticatedUser struct {
				ProviderDisplayName string `json:"providerDisplayName"`
				CustomDisplayName   string `json:"customDisplayName"`
			} `json:"authenticatedUser"`
		}
		u := p.c.api(svcCore, org, "_apis/connectionData", url.Values{"api-version": {p.previewVersion("-preview")}}, "")
		if _, err := p.c.getJSON(ctx, u, &cd); err != nil {
			errs = append(errs, fmt.Errorf("organization %s: %w", org, err))
			continue
		}
		who := cd.AuthenticatedUser.CustomDisplayName
		if who == "" {
			who = cd.AuthenticatedUser.ProviderDisplayName
		}
		if res.Identity == "" {
			res.Identity = who
		}
		// Listing projects proves read access to the organization.
		var pl listResponse
		if _, err := p.c.getJSON(ctx, p.c.api(svcCore, org, "_apis/projects", url.Values{"$top": {"1"}}, ""), &pl); err != nil {
			if isForbidden(err) {
				res.Warnings = append(res.Warnings, fmt.Sprintf("organization %s: cannot list projects (missing Project & Team read permission)", org))
				continue
			}
			errs = append(errs, fmt.Errorf("organization %s: %w", org, err))
		}
		if _, err := p.c.getJSON(ctx, p.c.api(svcVSSPS, org, "_apis/graph/groups", url.Values{"$top": {"1"}}, "-preview.1"), &pl); err != nil && isForbidden(err) {
			res.Warnings = append(res.Warnings, fmt.Sprintf("organization %s: graph (groups/users) not readable; org-level teams and permissions will be skipped", org))
		}
	}
	if res.Identity == "" && len(errs) == 0 {
		res.Identity = "unknown"
	}
	return res, errors.Join(errs...)
}

// previewVersion returns the configured version with a preview suffix.
func (p *Provider) previewVersion(suffix string) string {
	v := p.c.apiVersion
	if strings.Contains(v, "preview") {
		return v
	}
	return v + suffix
}

// GitCredentials implements provider.Provider. Entra ID tokens are fetched
// fresh on every call (the SDK caches and refreshes them).
func (p *Provider) GitCredentials(ctx context.Context, _ model.Unit) (gitx.Credentials, error) {
	return p.creds.git(ctx)
}

// orgProject splits a unit owner "org/project".
func orgProject(owner string) (org, proj string, err error) {
	org, proj, ok := strings.Cut(owner, "/")
	if !ok || org == "" || proj == "" {
		return "", "", fmt.Errorf("azure devops owner %q must be \"organization/project\"", owner)
	}
	return org, proj, nil
}

// getProject fetches (and caches) a project by name or ID.
func (p *Provider) getProject(ctx context.Context, org, nameOrID string) (*project, error) {
	key := strings.ToLower(org + "/" + nameOrID)
	p.mu.Lock()
	if pr, ok := p.projects[key]; ok {
		p.mu.Unlock()
		return pr, nil
	}
	p.mu.Unlock()
	var pr project
	u := p.c.api(svcCore, org, "_apis/projects/"+escapeSeg(nameOrID), url.Values{"includeCapabilities": {"true"}}, "")
	if _, err := p.c.getJSON(ctx, u, &pr); err != nil {
		return nil, fmt.Errorf("getting project %s/%s: %w", org, nameOrID, err)
	}
	p.mu.Lock()
	p.projects[key] = &pr
	p.projects[strings.ToLower(org+"/"+pr.Name)] = &pr
	p.projects[strings.ToLower(org+"/"+pr.ID)] = &pr
	p.mu.Unlock()
	return &pr, nil
}
