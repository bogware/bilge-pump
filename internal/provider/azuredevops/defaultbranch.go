package azuredevops

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/bogware/bilge-pump/internal/model"
)

// SetDefaultBranch implements provider.DefaultBranchSetter: Azure Repos
// makes the first branch pushed to an empty repository its default, which
// need not be the source's. Project wikis keep their own branch.
func (p *Provider) SetDefaultBranch(ctx context.Context, target model.Unit, ref string) error {
	if target.Repo == nil || target.Repo.Extra[extraKind] == kindWiki {
		return nil
	}
	id := target.Repo.Extra[extraRepoID]
	if id == "" || !strings.HasPrefix(ref, "refs/heads/") {
		return errors.New("not a branch of a known repository")
	}
	org, projName, err := orgProject(target.Owner)
	if err != nil {
		return err
	}
	pr, err := p.getProject(ctx, org, projName)
	if err != nil {
		return err
	}
	u := p.c.api(svcCore, org, escapeSeg(pr.Name)+"/_apis/git/repositories/"+escapeSeg(id), nil, "")
	var repo repository
	if _, err := p.c.getJSON(ctx, u, &repo); err != nil {
		return err
	}
	if strings.EqualFold(repo.DefaultBranch, ref) {
		return nil
	}
	_, err = p.c.do(ctx, request{method: http.MethodPatch, url: u, body: map[string]string{"defaultBranch": ref}}, nil)
	return err
}
