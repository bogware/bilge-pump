package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/gitx"
	"github.com/bogware/bilge-pump/internal/guard"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
	"github.com/bogware/bilge-pump/internal/version"
)

// Kind is the provider type name.
const Kind = "github"

func init() { provider.Register(Kind, New) }

// Provider implements provider.Provider for GitHub.
type Provider struct {
	name string
	cfg  config.GitHubSource
	ep   endpoints
	auth *authenticator
	clk  clock
	rt   *retryTransport

	// maxAttachmentBytes bounds individual attachment / asset downloads.
	maxAttachmentBytes int64
}

var _ provider.Provider = (*Provider)(nil)

// deps are injectable for tests.
type deps struct {
	clock       clock
	mutationGap *time.Duration
}

// New constructs a GitHub provider from a source configuration.
func New(ctx context.Context, src config.Source, opts provider.Options) (provider.Provider, error) {
	return newProvider(ctx, src, opts, deps{})
}

func newProvider(ctx context.Context, src config.Source, opts provider.Options, d deps) (*Provider, error) {
	if src.GitHub == nil {
		return nil, errors.New("github: source has no github section")
	}
	cfg := *src.GitHub
	ep, err := deriveEndpoints(cfg.APIURL, cfg.GraphQLURL)
	if err != nil {
		return nil, err
	}
	clk := d.clock
	if clk == nil {
		clk = realClock{}
	}
	base, err := newBaseTransport(src.HTTP)
	if err != nil {
		return nil, err
	}
	rt := newRetryTransport(base, src.HTTP, clk)
	rt.log = opts.Logger
	if d.mutationGap != nil {
		rt.mutationGap = *d.mutationGap
	}
	ua := opts.UserAgent
	if ua == "" {
		ua = version.UserAgent()
	}
	resolve := opts.Secrets
	if resolve == nil {
		resolve = func(context.Context, config.SecretRef) (string, error) { return "", nil }
	}
	var token string
	var key []byte
	switch cfg.Auth.Method {
	case authToken, authDevice:
		token, err = resolve(ctx, cfg.Auth.Token)
		if err != nil {
			return nil, fmt.Errorf("github: %w", err)
		}
		if token == "" && cfg.Auth.Method == authDevice {
			return nil, errors.New("github: no device-flow token stored; run `bilge-pump auth github-device` first")
		}
	case authApp:
		pk, err := resolve(ctx, cfg.Auth.PrivateKey)
		if err != nil {
			return nil, fmt.Errorf("github: %w", err)
		}
		key = []byte(pk)
	}
	cls, err := newClassifier(ep)
	if err != nil {
		return nil, err
	}
	// The write guard sits outside the retry transport so a refused request
	// fails once and is never retried. The authentication helpers get their
	// own classifier that only lets token exchanges through.
	auth, err := newAuthenticator(cfg.Auth.Method, ep, guard.Transport(rt, cls.classify), guard.Transport(rt, cls.classifyAuth), ua, clk, token, cfg.Auth.AppID, cfg.Auth.InstallationID, key)
	if err != nil {
		return nil, fmt.Errorf("github: %w", err)
	}
	return &Provider{name: src.Name, cfg: cfg, ep: ep, auth: auth, clk: clk, rt: rt, maxAttachmentBytes: 2 << 30}, nil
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
			model.ArtifactIssues, model.ArtifactPullRequests, model.ArtifactDiscussions, model.ArtifactProjects,
			model.ArtifactLabels, model.ArtifactReleases, model.ArtifactReleaseAssets, model.ArtifactAttachments,
			model.ArtifactGists, model.ArtifactCommitComments, model.ArtifactRepoTopics, model.ArtifactDeployKeys,
			model.ArtifactEnvironments, model.ArtifactPipelines, model.ArtifactVariables, model.ArtifactSecrets,
			model.ArtifactSettings, model.ArtifactBranchPolicies, model.ArtifactWebhooks, model.ArtifactTeams,
			model.ArtifactPermissions, model.ArtifactPackages, model.ArtifactSecurity, model.ArtifactAuditLog,
		),
		Restore: model.NewArtifactSet(
			model.ArtifactGit, model.ArtifactPullRefs, model.ArtifactLFS, model.ArtifactWiki,
			model.ArtifactIssues, model.ArtifactPullRequests, model.ArtifactDiscussions, model.ArtifactProjects,
			model.ArtifactLabels, model.ArtifactReleases, model.ArtifactReleaseAssets, model.ArtifactGists,
			model.ArtifactCommitComments, model.ArtifactRepoTopics, model.ArtifactDeployKeys,
			model.ArtifactEnvironments, model.ArtifactPipelines, model.ArtifactVariables, model.ArtifactSecrets,
			model.ArtifactSettings, model.ArtifactBranchPolicies, model.ArtifactWebhooks, model.ArtifactTeams,
			model.ArtifactPermissions,
		),
		CreateRepos: true,
		UnitTypes:   []model.UnitType{model.UnitRepo, model.UnitOrg, model.UnitGist},
	}
}

// Check implements provider.Provider.
func (p *Provider) Check(ctx context.Context) (provider.CheckResult, error) {
	var res provider.CheckResult
	if p.auth.method == authApp {
		var app struct {
			Slug string `json:"slug"`
			Name string `json:"name"`
		}
		if _, err := p.auth.appAPI.get(ctx, "app", &app); err != nil {
			return res, fmt.Errorf("authenticating as GitHub App: %w", err)
		}
		insts, err := p.auth.installations(ctx)
		if err != nil {
			return res, fmt.Errorf("listing App installations: %w", err)
		}
		accounts := make([]string, 0, len(insts))
		for _, in := range insts {
			accounts = append(accounts, str(in, "account", "login"))
		}
		res.Identity = fmt.Sprintf("GitHub App %s (%d installations: %s)", app.Slug, len(insts), strings.Join(accounts, ", "))
		for _, o := range p.cfg.Organizations {
			if _, err := p.auth.forOwner(ctx, o); err != nil {
				res.Warnings = append(res.Warnings, err.Error())
			}
		}
		if p.cfg.AuthenticatedUser {
			res.Warnings = append(res.Warnings, "authenticatedUser is ignored with GitHub App authentication")
		}
	} else {
		a := p.auth.tokAPI
		var user struct {
			Login string `json:"login"`
			Type  string `json:"type"`
		}
		resp, err := a.get(ctx, "user", &user)
		if err != nil {
			return res, fmt.Errorf("authenticating with token: %w", err)
		}
		res.Identity = user.Login
		hdr := ""
		if resp != nil && resp.Response != nil {
			hdr = resp.Header.Get("X-OAuth-Scopes")
		}
		if hdr == "" {
			res.Warnings = append(res.Warnings, "token scopes cannot be introspected (fine-grained token); make sure it grants read access to contents, metadata, issues, pull requests, administration, actions, environments, secrets, variables, webhooks, discussions and organization members/projects")
		} else {
			for _, s := range strings.Split(hdr, ",") {
				if s = strings.TrimSpace(s); s != "" {
					res.Scopes = append(res.Scopes, s)
				}
			}
			res.Warnings = append(res.Warnings, scopeWarnings(res.Scopes)...)
		}
	}
	for _, org := range p.cfg.Organizations {
		a, err := p.auth.forOwner(ctx, org)
		if err != nil {
			continue // App: reported above
		}
		private := 0
		if err := a.list(ctx, withQuery(esc("orgs", org, "repos"), "type", "private"), "", func(json.RawMessage) error { private++; return nil }); err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("listing repositories of %s: %v", org, err))
			continue
		}
		if w := hiddenRepos(ctx, a, org, private); w != "" {
			res.Warnings = append(res.Warnings, w)
		}
	}
	api, err := p.auth.anyAPI(ctx)
	if err == nil {
		var rl struct {
			Resources struct {
				Core struct {
					Limit     int   `json:"limit"`
					Remaining int   `json:"remaining"`
					Reset     int64 `json:"reset"`
				} `json:"core"`
			} `json:"resources"`
		}
		if _, err := api.get(ctx, "rate_limit", &rl); err == nil {
			c := rl.Resources.Core
			res.RateLimit = fmt.Sprintf("%d/%d core requests remaining (resets %s)", c.Remaining, c.Limit, time.Unix(c.Reset, 0).UTC().Format(time.RFC3339))
		}
	}
	return res, nil
}

func scopeWarnings(scopes []string) []string {
	has := map[string]bool{}
	for _, s := range scopes {
		has[s] = true
	}
	var w []string
	need := []struct{ scope, alt, why string }{
		{"repo", "", "private repositories, issues, pull requests and settings"},
		{"read:org", "admin:org", "teams, members and organization settings"},
		{"admin:org", "", "organization secrets, variables, webhooks and rulesets"},
		{"admin:repo_hook", "repo", "repository webhooks"},
		{"read:project", "project", "Projects (v2)"},
		{"gist", "", "secret gists"},
		{"read:packages", "write:packages", "packages metadata (opt-in)"},
	}
	for _, n := range need {
		if !has[n.scope] && (n.alt == "" || !has[n.alt]) {
			w = append(w, fmt.Sprintf("token lacks %q scope: %s will be skipped", n.scope, n.why))
		}
	}
	return w
}

// GitCredentials implements provider.Provider.
func (p *Provider) GitCredentials(ctx context.Context, u model.Unit) (gitx.Credentials, error) {
	owner := u.Owner
	if u.Type == model.UnitGist {
		if login := repoExtra(u, "owner"); login != "" {
			owner = login
		}
	}
	return p.auth.gitCredentials(ctx, owner)
}

// ---------------------------------------------------------------------------
// Discovery
// ---------------------------------------------------------------------------

// Discover implements provider.Provider.
func (p *Provider) Discover(ctx context.Context, fn func(model.Unit) error) error {
	seen := map[string]bool{}
	emit := func(u model.Unit) error {
		k := strings.ToLower(u.Key())
		if seen[k] {
			return nil
		}
		seen[k] = true
		return fn(u)
	}

	orgs := append([]string(nil), p.cfg.Organizations...)
	for _, ent := range p.cfg.Enterprises {
		eo, err := p.enterpriseOrgs(ctx, ent)
		if err != nil {
			return fmt.Errorf("listing organizations of enterprise %q: %w", ent, err)
		}
		orgs = append(orgs, eo...)
	}
	orgSeen := map[string]bool{}
	for _, org := range orgs {
		if orgSeen[strings.ToLower(org)] {
			continue
		}
		orgSeen[strings.ToLower(org)] = true
		if err := emit(model.Unit{Type: model.UnitOrg, Provider: Kind, Source: p.name, Host: p.ep.WebHost, Owner: org}); err != nil {
			return err
		}
		a, err := p.auth.forOwner(ctx, org)
		if err != nil {
			return err
		}
		private := 0
		if err := a.list(ctx, withQuery(esc("orgs", org, "repos"), "type", "all"), "", func(r json.RawMessage) error {
			return p.emitRepo(r, func(u model.Unit) error {
				if u.Repo.Visibility != "public" {
					private++
				}
				return emit(u)
			})
		}); err != nil {
			return fmt.Errorf("listing repositories of %q: %w", org, err)
		}
		if w := hiddenRepos(ctx, a, org, private); w != "" && p.rt.log != nil {
			p.rt.log.Warn(w)
		}
	}

	login := ""
	if p.auth.method != authApp {
		var me struct {
			Login string `json:"login"`
		}
		if _, err := p.auth.tokAPI.get(ctx, "user", &me); err == nil {
			login = me.Login
		} else if p.cfg.AuthenticatedUser {
			return fmt.Errorf("identifying authenticated user: %w", err)
		}
	}
	if p.cfg.AuthenticatedUser && p.auth.method != authApp {
		// The whole account is a backup scope: a repository added to it
		// would be part of the next backup, so bilge-pump must never create one
		// there (configured organizations/users are protected by the
		// engine; this login is only known here).
		if g := guard.FromContext(ctx); g != nil && login != "" {
			if err := g.Protect(true, guard.Resource{Provider: Kind, Host: strings.ToLower(p.ep.WebHost), Kind: guard.KindOrg, Owner: login}); err != nil {
				return fmt.Errorf("recording backup source: %w", err)
			}
		}
		if err := p.auth.tokAPI.list(ctx, withQuery("user/repos", "affiliation", "owner", "visibility", "all"), "", func(r json.RawMessage) error {
			return p.emitRepo(r, emit)
		}); err != nil {
			return fmt.Errorf("listing authenticated user's repositories: %w", err)
		}
	}
	for _, u := range p.cfg.Users {
		a, err := p.auth.forOwner(ctx, u)
		if err != nil {
			return err
		}
		path := withQuery(esc("users", u, "repos"), "type", "owner")
		if strings.EqualFold(u, login) {
			path = withQuery("user/repos", "affiliation", "owner", "visibility", "all")
		}
		if err := a.list(ctx, path, "", func(r json.RawMessage) error { return p.emitRepo(r, emit) }); err != nil {
			return fmt.Errorf("listing repositories of user %q: %w", u, err)
		}
	}
	for _, full := range p.cfg.Repositories {
		owner, name, ok := strings.Cut(full, "/")
		if !ok || owner == "" || name == "" {
			return fmt.Errorf("invalid repository %q: expected owner/name", full)
		}
		probe := model.Unit{Type: model.UnitRepo, Provider: Kind, Source: p.name, Host: p.ep.WebHost, Owner: owner, Name: name}
		if seen[strings.ToLower(probe.Key())] {
			continue
		}
		a, err := p.auth.forOwner(ctx, owner)
		if err != nil {
			return err
		}
		var raw json.RawMessage
		if _, err := a.get(ctx, esc("repos", owner, name), &raw); err != nil {
			return fmt.Errorf("getting repository %q: %w", full, err)
		}
		if err := p.emitRepo(raw, emit); err != nil {
			return err
		}
	}
	if p.cfg.Gists {
		if err := p.discoverGists(ctx, login, emit); err != nil {
			return err
		}
	}
	return nil
}

// hiddenRepos returns a warning when the credential apparently can't see all
// repositories of org. GitHub leaves out what a token has no access to without
// saying so, and a backup of the rest would look complete. private is the
// number of private and internal repositories it does see.
func hiddenRepos(ctx context.Context, a *api, org string, private int) string {
	var o struct {
		// Only present for credentials that may know.
		TotalPrivate *int `json:"total_private_repos"`
	}
	if _, err := a.get(ctx, esc("orgs", org), &o); err != nil {
		return ""
	}
	switch {
	case o.TotalPrivate != nil && private < *o.TotalPrivate:
		return fmt.Sprintf("the credential sees %d of the %d private repositories of %s; the others are not backed up", private, *o.TotalPrivate, org)
	case o.TotalPrivate == nil && private == 0:
		return fmt.Sprintf("the credential sees only public repositories of %s; private ones, if there are any, are not backed up (give a fine-grained token access to all repositories of the organization)", org)
	}
	return ""
}

func (p *Provider) emitRepo(raw json.RawMessage, emit func(model.Unit) error) error {
	o, err := decodeObj(raw)
	if err != nil {
		return err
	}
	return emit(p.repoUnit(o))
}

// repoUnit converts a REST repository object into a unit.
func (p *Provider) repoUnit(o obj) model.Unit {
	clone := str(o, "clone_url")
	created := parseTime(str(o, "created_at"))
	pushed := parseTime(str(o, "pushed_at"))
	vis := str(o, "visibility")
	if vis == "" {
		vis = "public"
		if boolean(o, "private") {
			vis = "private"
		}
	}
	info := &model.RepoInfo{
		CloneURL:      clone,
		SSHURL:        str(o, "ssh_url"),
		WebURL:        str(o, "html_url"),
		DefaultBranch: str(o, "default_branch"),
		Description:   str(o, "description"),
		Visibility:    vis,
		Archived:      boolean(o, "archived"),
		Fork:          boolean(o, "fork"),
		Template:      boolean(o, "is_template"),
		Disabled:      boolean(o, "disabled"),
		HasWiki:       boolean(o, "has_wiki"),
		SizeKB:        num(o, "size"),
		Topics:        strs(o, "topics"),
		Language:      str(o, "language"),
		CreatedAt:     created,
		PushedAt:      pushed,
		Extra: map[string]string{
			"nodeId":         str(o, "node_id"),
			"hasIssues":      str(o, "has_issues"),
			"hasProjects":    str(o, "has_projects"),
			"hasDiscussions": str(o, "has_discussions"),
			"homepage":       str(o, "homepage"),
		},
	}
	if info.HasWiki && clone != "" {
		info.WikiURL = strings.TrimSuffix(clone, ".git") + ".wiki.git"
	}
	info.Empty = info.SizeKB == 0 && (pushed.IsZero() || !pushed.After(created.Add(time.Minute)))
	return model.Unit{
		Type:     model.UnitRepo,
		Provider: Kind,
		Source:   p.name,
		Host:     p.ep.WebHost,
		Owner:    str(o, "owner", "login"),
		Name:     str(o, "name"),
		ID:       str(o, "id"),
		Repo:     info,
	}
}

func (p *Provider) enterpriseOrgs(ctx context.Context, slug string) ([]string, error) {
	a, err := p.auth.anyAPI(ctx)
	if err != nil {
		return nil, err
	}
	const q = `query($slug:String!,$cursor:String){enterprise(slug:$slug){organizations(first:100,after:$cursor){pageInfo{hasNextPage endCursor} nodes{login}}}}`
	var out []string
	var cursor any
	for {
		var data struct {
			Enterprise *struct {
				Organizations struct {
					PageInfo pageInfo `json:"pageInfo"`
					Nodes    []struct {
						Login string `json:"login"`
					} `json:"nodes"`
				} `json:"organizations"`
			} `json:"enterprise"`
		}
		err := a.graphql(ctx, q, map[string]any{"slug": slug, "cursor": cursor}, &data)
		if err != nil && p.auth.method == authApp && skippable(err) {
			// Apps installed on organizations cannot query the enterprise:
			// fall back to every organization the App is installed on.
			insts, ierr := p.auth.installations(ctx)
			if ierr != nil {
				return nil, err
			}
			for _, in := range insts {
				if str(in, "account", "type") == "Organization" {
					out = append(out, str(in, "account", "login"))
				}
			}
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		if data.Enterprise == nil {
			return nil, fmt.Errorf("enterprise %q not found or not accessible", slug)
		}
		for _, n := range data.Enterprise.Organizations.Nodes {
			out = append(out, n.Login)
		}
		if !data.Enterprise.Organizations.PageInfo.HasNextPage {
			return out, nil
		}
		cursor = data.Enterprise.Organizations.PageInfo.EndCursor
	}
}

type pageInfo struct {
	HasNextPage bool   `json:"hasNextPage"`
	EndCursor   string `json:"endCursor"`
}

func (p *Provider) discoverGists(ctx context.Context, login string, emit func(model.Unit) error) error {
	type src struct{ owner, path string }
	var srcs []src
	if login != "" && (p.cfg.AuthenticatedUser || len(p.cfg.Users) == 0) {
		srcs = append(srcs, src{login, "gists"}) // includes secret gists
	}
	for _, u := range p.cfg.Users {
		if strings.EqualFold(u, login) {
			if len(srcs) == 0 || srcs[0].path != "gists" {
				srcs = append(srcs, src{login, "gists"})
			}
			continue
		}
		srcs = append(srcs, src{u, esc("users", u, "gists")})
	}
	for _, s := range srcs {
		a, err := p.auth.forOwner(ctx, s.owner)
		if err != nil {
			return err
		}
		if err := a.list(ctx, s.path, "", func(r json.RawMessage) error {
			o, err := decodeObj(r)
			if err != nil {
				return err
			}
			return emit(p.gistUnit(o))
		}); err != nil {
			return fmt.Errorf("listing gists of %q: %w", s.owner, err)
		}
	}
	return nil
}

func (p *Provider) gistUnit(o obj) model.Unit {
	owner := str(o, "owner", "login")
	vis := "secret"
	if boolean(o, "public") {
		vis = "public"
	}
	return model.Unit{
		Type:     model.UnitGist,
		Provider: Kind,
		Source:   p.name,
		Host:     p.ep.WebHost,
		Owner:    owner,
		Name:     str(o, "id"),
		ID:       str(o, "id"),
		Repo: &model.RepoInfo{
			CloneURL:    str(o, "git_pull_url"),
			WebURL:      str(o, "html_url"),
			Description: str(o, "description"),
			Visibility:  vis,
			CreatedAt:   parseTime(str(o, "created_at")),
			PushedAt:    parseTime(str(o, "updated_at")),
			Extra:       map[string]string{"owner": owner, "pushUrl": str(o, "git_push_url")},
		},
	}
}

// ---------------------------------------------------------------------------
// Drill cleanup (optional capability used by the engine via type assertion)
// ---------------------------------------------------------------------------

// drillMarker must appear in the name of any repository DeleteRepo removes.
const drillMarker = "-bilge-pump-drill-"

// DeleteRepo deletes a repository created by a restore drill. As safety
// rails it refuses any repository whose name does not contain
// "-bilge-pump-drill-", and the write guard on ctx must confirm that bilge-pump created
// the live repository (same immutable ID) and that it is not a backup source.
// It is not part of provider.Provider; the engine discovers it by type
// assertion.
func (p *Provider) DeleteRepo(ctx context.Context, u model.Unit) error {
	if !strings.Contains(u.Name, drillMarker) {
		return fmt.Errorf("refusing to delete %s/%s: only restore-drill repositories (name containing %q) may be deleted", u.Owner, u.Name, drillMarker)
	}
	if u.Type != "" && u.Type != model.UnitRepo {
		return fmt.Errorf("refusing to delete %s unit %s: only repositories are supported", u.Type, u.DisplayName())
	}
	a, err := p.auth.forOwner(ctx, u.Owner)
	if err != nil {
		return err
	}
	var raw json.RawMessage
	ok, err := a.exists(ctx, esc("repos", u.Owner, u.Name), &raw)
	if err != nil {
		return fmt.Errorf("looking up drill repository %s/%s: %w", u.Owner, u.Name, err)
	}
	if !ok {
		return nil // already gone
	}
	o, err := decodeObj(raw)
	if err != nil {
		return err
	}
	live := p.repoUnit(o)
	if !strings.EqualFold(live.Owner, u.Owner) || !strings.EqualFold(live.Name, u.Name) {
		// GitHub redirected a renamed repository: never delete by redirect.
		return fmt.Errorf("refusing to delete %s/%s: it now resolves to %s/%s", u.Owner, u.Name, live.Owner, live.Name)
	}
	if u.ID != "" && u.ID != live.ID {
		return fmt.Errorf("refusing to delete %s/%s: %w: its ID %s does not match the restored repository's ID %s", u.Owner, u.Name, guard.ErrDenied, live.ID, u.ID)
	}
	res := p.unitResource(live)
	g := guard.FromContext(ctx)
	if err := g.CheckDelete(res); err != nil {
		return fmt.Errorf("refusing to delete %s/%s: %w", u.Owner, u.Name, err)
	}
	_, err = a.do(guard.WithScope(ctx, res), http.MethodDelete, esc("repos", u.Owner, u.Name), nil, nil)
	if err != nil && !isNotFound(err) {
		return fmt.Errorf("deleting drill repository %s/%s: %w", u.Owner, u.Name, err)
	}
	if err := g.Deleted(res); err != nil {
		return fmt.Errorf("deleted drill repository %s/%s but could not update the guard ledger: %w", u.Owner, u.Name, err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Credential write access (provider.WriteAccessReporter)
// ---------------------------------------------------------------------------

var _ provider.WriteAccessReporter = (*Provider)(nil)

// writeScope reports whether a classic OAuth scope lets the token change
// remote state.
func writeScope(s string) bool {
	switch s {
	case "repo", "public_repo", "delete_repo", "workflow", "repo:status", "repo_deployment", "repo:invite",
		"gist", "user", "user:follow", "project", "security_events", "codespace", "copilot", "notifications",
		"delete:packages":
		return true
	}
	return strings.HasPrefix(s, "admin:") || strings.HasPrefix(s, "write:") || strings.HasPrefix(s, "manage_")
}

// WriteAccess implements provider.WriteAccessReporter. Classic personal
// access tokens and OAuth (device flow) tokens report their scopes in
// X-OAuth-Scopes; fine-grained tokens and GitHub Apps cannot be introspected
// this way. It only reads.
func (p *Provider) WriteAccess(ctx context.Context) (canWrite, known bool, detail string, err error) {
	if p.auth.method == authApp {
		return false, false, "GitHub App permissions are set on the App and its installations; grant it read-only permissions for backups", nil
	}
	resp, err := p.auth.tokAPI.get(ctx, "user", nil)
	if err != nil {
		return false, false, "", fmt.Errorf("checking token scopes: %w", err)
	}
	if resp == nil || resp.Response == nil || len(resp.Header.Values("X-OAuth-Scopes")) == 0 {
		return false, false, "fine-grained token: its permissions cannot be introspected; make sure it only grants read access", nil
	}
	var risky []string
	for _, s := range strings.Split(resp.Header.Get("X-OAuth-Scopes"), ",") {
		if s = strings.TrimSpace(s); s != "" && writeScope(s) {
			risky = append(risky, s)
		}
	}
	if len(risky) == 0 {
		return false, true, "token scopes are read-only", nil
	}
	return true, true, "token scopes allow changes: " + strings.Join(risky, ", "), nil
}
