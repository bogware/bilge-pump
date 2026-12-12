package github

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/bogware/bilge-pump/internal/model"
)

// SetDefaultBranch implements provider.DefaultBranchSetter: GitHub makes
// the first branch pushed to an empty repository its default, which need
// not be the source's.
func (p *Provider) SetDefaultBranch(ctx context.Context, target model.Unit, ref string) error {
	if target.Type == model.UnitGist {
		return nil // gists have no default branch to choose
	}
	branch, ok := strings.CutPrefix(ref, "refs/heads/")
	if !ok || target.Type != model.UnitRepo || target.Owner == "" || target.Name == "" {
		return errors.New("not a branch of a repository")
	}
	a, err := p.auth.forOwner(ctx, target.Owner)
	if err != nil {
		return err
	}
	var repo obj
	if _, err := a.get(ctx, esc("repos", target.Owner, target.Name), &repo); err != nil {
		return err
	}
	if str(repo, "default_branch") == branch {
		return nil
	}
	_, err = a.do(ctx, http.MethodPatch, esc("repos", target.Owner, target.Name), obj{"default_branch": branch}, nil)
	return err
}
