package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/bogware/bilge-pump/internal/guard"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
)

// EnsureRepo implements provider.Provider. source may be nil (git-remote
// replica creation), in which case a private repository with no description
// is created. Gist sources create a new gist with a placeholder file whose
// history the engine then replaces with a forced push.
//
// The write guard on ctx decides: an existing target must be owned by bilge-pump
// (created by it or adopted by an operator) and must not be a backup source;
// a missing one is created and recorded in the guard's ledger.
func (p *Provider) EnsureRepo(ctx context.Context, target provider.RepoTarget, source *model.UnitManifest) (model.Unit, error) {
	if source != nil && source.Unit.Type == model.UnitGist {
		return p.ensureGist(ctx, target, source)
	}
	if target.Owner == "" || target.Name == "" {
		return model.Unit{}, errors.New("github: restore target needs owner and name")
	}
	g := guard.FromContext(ctx)
	a, err := p.auth.forOwner(ctx, target.Owner)
	if err != nil {
		return model.Unit{}, err
	}
	var raw json.RawMessage
	ok, err := a.exists(ctx, esc("repos", target.Owner, target.Name), &raw)
	if err != nil {
		return model.Unit{}, fmt.Errorf("checking %s/%s: %w", target.Owner, target.Name, err)
	}
	if ok {
		o, err := decodeObj(raw)
		if err != nil {
			return model.Unit{}, err
		}
		u := p.repoUnit(o)
		if err := g.CheckWrite(p.unitResource(u)); err != nil {
			return model.Unit{}, fmt.Errorf("github: will not restore into existing repository %s/%s: choose a new target name, or adopt it with `bilge-pump guard adopt` if it is a dedicated restore target that is not a backup source: %w", target.Owner, target.Name, err)
		}
		if !target.AllowExisting {
			empty, err := p.repoEmpty(ctx, a, target.Owner, target.Name)
			if err != nil {
				return model.Unit{}, err
			}
			if !empty {
				return model.Unit{}, fmt.Errorf("github: repository %s/%s already exists and is not empty (use --allow-existing to restore into it)", target.Owner, target.Name)
			}
		}
		return u, nil
	}
	if !target.Create {
		return model.Unit{}, fmt.Errorf("github: repository %s/%s does not exist (enable creation to create it)", target.Owner, target.Name)
	}
	want := guard.Resource{Provider: Kind, Host: strings.ToLower(p.ep.WebHost), Kind: guard.KindRepo, Owner: target.Owner, Name: target.Name}
	if err := g.CheckCreate(want); err != nil {
		return model.Unit{}, fmt.Errorf("github: %w", err)
	}

	body := map[string]any{"name": target.Name, "auto_init": false}
	vis := target.Visibility
	var info *model.RepoInfo
	if source != nil {
		info = source.Unit.Repo
	}
	if info != nil {
		if vis == "" {
			vis = info.Visibility
		}
		body["description"] = info.Description
		if hp := info.Extra["homepage"]; hp != "" {
			body["homepage"] = hp
		}
		body["has_wiki"] = info.HasWiki || info.WikiURL != ""
		body["is_template"] = info.Template
		if v := info.Extra["hasIssues"]; v != "" {
			body["has_issues"] = v == "true"
		}
		if v := info.Extra["hasProjects"]; v != "" {
			body["has_projects"] = v == "true"
		}
		if v := info.Extra["hasDiscussions"]; v != "" {
			body["has_discussions"] = v == "true"
		}
	}
	if vis == "" {
		vis = "private"
	}
	isUser, err := p.isAuthenticatedUser(ctx, a, target.Owner)
	if err != nil {
		return model.Unit{}, err
	}
	if vis == "internal" && isUser {
		vis = "private" // internal visibility exists only for enterprise organizations
	}
	body["visibility"] = vis
	body["private"] = vis != "public"
	path := esc("orgs", target.Owner, "repos")
	if isUser {
		path = "user/repos" // the guard takes the owner from the scope
	}
	var created json.RawMessage
	if _, err := a.do(guard.WithScope(ctx, want), http.MethodPost, path, body, &created); err != nil {
		return model.Unit{}, fmt.Errorf("creating %s/%s: %w", target.Owner, target.Name, err)
	}
	o, err := decodeObj(created)
	if err != nil {
		return model.Unit{}, err
	}
	u := p.repoUnit(o)
	if err := g.Created(p.unitResource(u)); err != nil {
		return model.Unit{}, fmt.Errorf("github: created %s/%s but could not record it as owned by bilge-pump: %w", u.Owner, u.Name, err)
	}
	return u, nil
}

func (p *Provider) repoEmpty(ctx context.Context, a *api, owner, name string) (bool, error) {
	var branches []json.RawMessage
	_, err := a.get(ctx, withQuery(esc("repos", owner, name, "branches"), "per_page", "1"), &branches)
	if err != nil {
		// 409 "Git Repository is empty".
		if statusOf(err) == http.StatusConflict {
			return true, nil
		}
		return false, err
	}
	return len(branches) == 0, nil
}

func (p *Provider) isAuthenticatedUser(ctx context.Context, a *api, owner string) (bool, error) {
	if p.auth.method == authApp {
		// Apps cannot create repositories for users; owners are organizations.
		return false, nil
	}
	var me struct {
		Login string `json:"login"`
	}
	if _, err := a.get(ctx, "user", &me); err != nil {
		return false, fmt.Errorf("identifying authenticated user: %w", err)
	}
	return strings.EqualFold(me.Login, owner), nil
}

func (p *Provider) ensureGist(ctx context.Context, target provider.RepoTarget, source *model.UnitManifest) (model.Unit, error) {
	if p.auth.method == authApp {
		return model.Unit{}, errors.New("github: gists cannot be created with GitHub App authentication; use a token")
	}
	g := guard.FromContext(ctx)
	a := p.auth.tokAPI
	// POST /gists always creates the gist under the token's user, whatever
	// owner the target names: the guard must check that account.
	var me struct {
		Login string `json:"login"`
	}
	if _, err := a.get(ctx, "user", &me); err != nil {
		return model.Unit{}, fmt.Errorf("github: identifying the account that would own the gist: %w", err)
	}
	if me.Login == "" || !strings.EqualFold(me.Login, target.Owner) {
		return model.Unit{}, fmt.Errorf("github: gists are created under the token's own account (%s), not %s; restore the gist with a source whose token belongs to %s", me.Login, target.Owner, target.Owner)
	}
	want := guard.Resource{Provider: Kind, Host: strings.ToLower(p.ep.WebHost), Kind: guard.KindGist, Owner: me.Login}
	if err := g.CheckCreate(want); err != nil {
		return model.Unit{}, fmt.Errorf("github: %w", err)
	}
	public := source.Unit.Repo != nil && source.Unit.Repo.Visibility == "public"
	if target.Visibility != "" {
		public = target.Visibility == "public"
	}
	desc := ""
	if source.Unit.Repo != nil {
		desc = source.Unit.Repo.Description
	}
	body := map[string]any{
		"description": desc,
		"public":      public,
		"files":       map[string]any{"bilge-pump-restore-placeholder.md": map[string]any{"content": "Restoring gist history with bilge-pump…"}},
	}
	var created json.RawMessage
	if _, err := a.do(guard.WithScope(ctx, want), http.MethodPost, "gists", body, &created); err != nil {
		return model.Unit{}, fmt.Errorf("creating gist: %w", err)
	}
	o, err := decodeObj(created)
	if err != nil {
		return model.Unit{}, err
	}
	u := p.gistUnit(o)
	// Record the gist with its ID and both git URLs before handing out the
	// push URL.
	if err := g.Created(p.unitResource(u)); err != nil {
		return model.Unit{}, fmt.Errorf("github: created gist %s but could not record it as owned by bilge-pump: %w", u.ID, err)
	}
	// The gist starts with a placeholder commit: its history must be
	// replaced, so pushes use the push URL with force.
	u.Repo.CloneURL = str(o, "git_push_url")
	u.Repo.Extra["requiresForcePush"] = "true"
	return u, nil
}
