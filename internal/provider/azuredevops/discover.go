package azuredevops

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/bogware/bilge-pump/internal/model"
)

// Discover enumerates units:
//
//   - one org unit per configured organization (Owner "org");
//   - one org unit per project (Owner "org/project") for project-level
//     metadata such as work items, boards and pipelines;
//   - one repo unit per git repository (Owner "org/project", Name repo);
//   - one repo unit per project wiki (Extra["ado.kind"] = "projectWiki").
//
// Explicitly listed repositories ("org/project/repo") produce only their
// repo unit.
func (p *Provider) Discover(ctx context.Context, fn func(model.Unit) error) error {
	p.resetCaches()
	seen := map[string]bool{}
	emit := func(u model.Unit) error {
		k := u.Key()
		if seen[k] {
			return nil
		}
		seen[k] = true
		return fn(u)
	}
	for _, org := range p.cfg.Organizations {
		if err := emit(p.orgUnit(org)); err != nil {
			return err
		}
		u := p.c.api(svcCore, org, "_apis/projects", url.Values{"stateFilter": {"wellFormed"}, "$top": {"200"}}, "")
		var projects []project
		if err := p.c.list(ctx, u, func(m json.RawMessage) error {
			var pr project
			if err := json.Unmarshal(m, &pr); err != nil {
				return err
			}
			projects = append(projects, pr)
			return nil
		}); err != nil {
			return fmt.Errorf("listing projects of %s: %w", org, err)
		}
		for _, pr := range projects {
			if err := p.discoverProject(ctx, org, pr.Name, emit); err != nil {
				return err
			}
		}
	}
	for _, op := range p.cfg.Projects {
		org, proj, err := orgProject(op)
		if err != nil {
			return fmt.Errorf("projects entry %q: %w", op, err)
		}
		if err := p.discoverProject(ctx, org, proj, emit); err != nil {
			return err
		}
	}
	for _, r := range p.cfg.Repositories {
		parts := strings.SplitN(r, "/", 3)
		if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
			return fmt.Errorf("repositories entry %q must be \"organization/project/repository\"", r)
		}
		pr, err := p.getProject(ctx, parts[0], parts[1])
		if err != nil {
			return err
		}
		var repo repository
		u := p.c.api(svcCore, parts[0], escapeSeg(pr.Name)+"/_apis/git/repositories/"+escapeSeg(parts[2]), nil, "")
		if _, err := p.c.getJSON(ctx, u, &repo); err != nil {
			return fmt.Errorf("getting repository %s: %w", r, err)
		}
		if err := emit(p.repoUnit(parts[0], pr, repo)); err != nil {
			return err
		}
	}
	return nil
}

func (p *Provider) discoverProject(ctx context.Context, org, proj string, emit func(model.Unit) error) error {
	pr, err := p.getProject(ctx, org, proj)
	if err != nil {
		return err
	}
	if err := emit(model.Unit{
		Type: model.UnitOrg, Provider: Kind, Source: p.name, Host: p.hostName(),
		Owner: org + "/" + pr.Name, ID: pr.ID,
	}); err != nil {
		return err
	}
	u := p.c.api(svcCore, org, escapeSeg(pr.Name)+"/_apis/git/repositories", nil, "")
	if err := p.c.list(ctx, u, func(m json.RawMessage) error {
		var repo repository
		if err := json.Unmarshal(m, &repo); err != nil {
			return err
		}
		return emit(p.repoUnit(org, pr, repo))
	}); err != nil {
		return fmt.Errorf("listing repositories of %s/%s: %w", org, pr.Name, err)
	}
	wikis, err := p.listWikis(ctx, org, pr)
	if err != nil {
		if isForbidden(err) || isNotFound(err) {
			return nil // wiki not enabled or not readable
		}
		return err
	}
	for _, w := range wikis {
		if w.Type != kindWiki {
			continue // code wikis live inside their repositories
		}
		remote := p.wikiGitURL(org, pr, w)
		if err := emit(model.Unit{
			Type: model.UnitRepo, Provider: Kind, Source: p.name, Host: p.hostName(),
			Owner: org + "/" + pr.Name, Name: w.Name, ID: w.RepositoryID,
			Repo: &model.RepoInfo{
				CloneURL:   remote,
				WebURL:     p.webBase(org) + "/" + escapeSeg(pr.Name) + "/_wiki/wikis/" + escapeSeg(w.Name),
				Visibility: pr.Visibility,
				Extra: map[string]string{
					extraOrg: org, extraProject: pr.Name, extraProjectID: pr.ID,
					extraRepoID: w.RepositoryID, extraKind: kindWiki, "ado.wikiId": w.ID,
				},
			},
		}); err != nil {
			return err
		}
	}
	return nil
}

func (p *Provider) listWikis(ctx context.Context, org string, pr *project) ([]wiki, error) {
	var resp struct {
		Value []wiki `json:"value"`
	}
	u := p.c.api(svcCore, org, escapeSeg(pr.Name)+"/_apis/wiki/wikis", nil, "")
	if _, err := p.c.getJSON(ctx, u, &resp); err != nil {
		return nil, err
	}
	return resp.Value, nil
}

func (p *Provider) orgUnit(org string) model.Unit {
	return model.Unit{Type: model.UnitOrg, Provider: Kind, Source: p.name, Host: p.hostName(), Owner: org, ID: org}
}

func (p *Provider) repoUnit(org string, pr *project, r repository) model.Unit {
	p.rememberRepo(pr.ID, r)
	vis := strings.ToLower(pr.Visibility)
	extra := map[string]string{
		extraOrg: org, extraProject: pr.Name, extraProjectID: pr.ID,
		extraRepoID: r.ID, extraKind: kindRepo,
	}
	if id, name := pr.process(); id != "" || name != "" {
		extra[extraProcessID], extra[extraProcessName] = id, name
	}
	return model.Unit{
		Type: model.UnitRepo, Provider: Kind, Source: p.name, Host: p.hostName(),
		Owner: org + "/" + pr.Name, Name: r.Name, ID: r.ID,
		Repo: &model.RepoInfo{
			CloneURL:      r.RemoteURL,
			SSHURL:        r.SSHURL,
			WebURL:        r.WebURL,
			DefaultBranch: r.DefaultBranch,
			Visibility:    vis,
			Fork:          r.IsFork,
			Disabled:      r.IsDisabled,
			Empty:         r.Size == 0 && r.DefaultBranch == "",
			SizeKB:        r.Size / 1024,
			Extra:         extra,
		},
	}
}

// wikiGitURL returns the git URL of a project wiki's backing repository. The
// wiki API's remoteUrl is the web address (/_wiki/wikis/...), which git
// can't clone: without credentials up front the server answers it with a
// redirect to the sign-in page.
func (p *Provider) wikiGitURL(org string, pr *project, w wiki) string {
	name := w.Name
	if name == "" {
		name = pr.Name + ".wiki"
	}
	return p.webBase(org) + "/" + escapeSeg(pr.Name) + "/_git/" + escapeSeg(name)
}
