package azuredevops

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sync/errgroup"

	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
)

var _ provider.Fingerprinter = (*Provider)(nil)

// fingerprintConcurrency bounds parallel repository checks. The client
// still honours the service's throttling headers.
const fingerprintConcurrency = 8

// Fingerprints implements provider.Fingerprinter. Azure DevOps has no "last
// updated" field on a repository or a pull request, so the state is a digest
// of the listings themselves: every pull request, the comment threads of the
// active ones, branch policies, service hooks and pipeline revisions. New
// comments on closed pull requests and permission changes are not seen;
// periodic full captures pick those up.
func (p *Provider) Fingerprints(ctx context.Context, units []model.Unit, kinds model.ArtifactSet) (map[string]string, error) {
	out := map[string]string{}
	var errs []error
	var mu sync.Mutex
	var g errgroup.Group
	g.SetLimit(fingerprintConcurrency)
	for _, u := range units {
		if u.Repo == nil || u.Repo.Extra[extraKind] != kindRepo || u.Repo.Extra[extraRepoID] == "" {
			continue
		}
		g.Go(func() error {
			fp, err := p.repoFingerprint(ctx, u, kinds)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", u.DisplayName(), err))
				return nil
			}
			out[u.Key()] = fp
			return nil
		})
	}
	_ = g.Wait()
	return out, errors.Join(errs...)
}

func (p *Provider) repoFingerprint(ctx context.Context, u model.Unit, kinds model.ArtifactSet) (string, error) {
	org, projName, err := orgProject(u.Owner)
	if err != nil {
		return "", err
	}
	pr, err := p.getProject(ctx, org, projName)
	if err != nil {
		return "", err
	}
	repoID := u.Repo.Extra[extraRepoID]
	base := escapeSeg(pr.Name) + "/_apis/git/repositories/" + escapeSeg(repoID)
	h := sha256.New()
	add := func(m json.RawMessage) error {
		h.Write(m)
		h.Write([]byte{'\n'})
		return nil
	}
	steps := []struct {
		kind model.ArtifactKind
		fn   func() error
	}{
		{model.ArtifactPullRequests, func() error {
			q := url.Values{"searchCriteria.status": {"all"}}
			return p.c.listSkip(ctx, p.c.api(svcCore, org, base+"/pullrequests", q, ""), 100, func(m json.RawMessage) error {
				var hdr struct {
					PullRequestID int    `json:"pullRequestId"`
					Status        string `json:"status"`
				}
				if err := json.Unmarshal(m, &hdr); err != nil {
					return err
				}
				_ = add(m)
				if hdr.Status != "active" {
					return nil
				}
				return p.c.list(ctx, p.c.api(svcCore, org, base+"/pullRequests/"+strconv.Itoa(hdr.PullRequestID)+"/threads", nil, ""), add)
			})
		}},
		{model.ArtifactBranchPolicies, func() error {
			pols, err := p.projectPolicies(ctx, org, pr)
			if err != nil {
				return err
			}
			for _, pol := range pols {
				if r := policyRepo(pol); r != "" && strings.EqualFold(r, repoID) {
					_ = add(pol)
				}
			}
			return nil
		}},
		{model.ArtifactWebhooks, func() error {
			hooks, err := p.orgHooks(ctx, org)
			if err != nil {
				return err
			}
			for _, raw := range hooks {
				var s struct {
					ID              string         `json:"id"`
					Status          string         `json:"status"`
					ModifiedDate    string         `json:"modifiedDate"`
					PublisherInputs map[string]any `json:"publisherInputs"`
				}
				if err := json.Unmarshal(raw, &s); err != nil {
					return err
				}
				if strings.EqualFold(str(s.PublisherInputs, "repository"), repoID) {
					fmt.Fprintln(h, s.ID, s.Status, s.ModifiedDate)
				}
			}
			return nil
		}},
		{model.ArtifactPipelines, func() error {
			q := url.Values{"repositoryId": {repoID}, "repositoryType": {"TfsGit"}}
			return p.c.list(ctx, p.c.api(svcCore, org, escapeSeg(pr.Name)+"/_apis/build/definitions", q, ""), func(m json.RawMessage) error {
				var d struct {
					ID       int    `json:"id"`
					Revision int    `json:"revision"`
					Name     string `json:"name"`
					Path     string `json:"path"`
				}
				if err := json.Unmarshal(m, &d); err != nil {
					return err
				}
				fmt.Fprintln(h, d.ID, d.Revision, d.Path, d.Name)
				return nil
			})
		}},
	}
	for _, s := range steps {
		if !kinds.Has(s.kind) {
			continue
		}
		fmt.Fprintln(h, "#", s.kind)
		if err := s.fn(); err != nil {
			// What the credential may not read isn't captured either.
			if !isForbidden(err) && !isNotFound(err) {
				return "", fmt.Errorf("%s: %w", s.kind, err)
			}
			fmt.Fprintln(h, "unavailable", statusOf(err))
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
