package azuredevops

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
)

// Repository metadata streams:
//
//	pull_requests.jsonl     pullRequestRecord (PR + threads + iterations + work item refs + labels)
//	branch_policies.jsonl   policy configurations scoped to the repository
//	permissions.json        Git Repositories namespace ACLs (aclDocument)
//	repository.json         repository properties
//	webhooks.jsonl          service hook subscriptions for the repository (secrets masked)
//	pipelines.jsonl         build definitions (YAML and classic) using the repository (secrets removed)
func (p *Provider) exportRepo(ctx context.Context, u model.Unit, kinds model.ArtifactSet, w provider.MetadataWriter) error {
	org, projName, err := orgProject(u.Owner)
	if err != nil {
		return err
	}
	pr, err := p.getProject(ctx, org, projName)
	if err != nil {
		return err
	}
	if err := p.protectRepoUnit(ctx, u); err != nil {
		return err
	}
	repoID := u.ID
	if u.Repo != nil && u.Repo.Extra[extraRepoID] != "" {
		repoID = u.Repo.Extra[extraRepoID]
	}
	if repoID == "" {
		repoID = u.Name
	}
	base := escapeSeg(pr.Name) + "/_apis/git/repositories/" + escapeSeg(repoID)

	if kinds.Has(model.ArtifactCommitComments) {
		w.Skip(model.ArtifactCommitComments, "Azure DevOps has no commit comments outside pull request threads")
	}

	return runSteps(kinds, w, []exportStep{
		{model.ArtifactPullRequests, "pull requests", func() error {
			return p.exportPullRequests(ctx, org, base, w)
		}},
		{model.ArtifactBranchPolicies, "branch policies", func() error {
			pols, err := p.projectPolicies(ctx, org, pr)
			if err != nil {
				return err
			}
			rw, err := w.Records(model.ArtifactBranchPolicies, "branch_policies")
			if err != nil {
				return err
			}
			for _, pol := range pols {
				if r := policyRepo(pol); r != "" && strings.EqualFold(r, repoID) {
					if err := rw.Write(pol); err != nil {
						rw.Close()
						return err
					}
				}
			}
			return rw.Close()
		}},
		{model.ArtifactPermissions, "repository permissions", func() error {
			doc, err := p.fetchACL(ctx, org, nsGitRepositories, "repoV2/"+pr.ID+"/"+repoID, false)
			if err != nil {
				return err
			}
			return w.Document(model.ArtifactPermissions, "permissions", doc)
		}},
		{model.ArtifactSettings, "repository settings", func() error {
			var repo json.RawMessage
			if _, err := p.c.getJSON(ctx, p.c.api(svcCore, org, base, nil, ""), &repo); err != nil {
				return err
			}
			return w.Document(model.ArtifactSettings, "repository", repo)
		}},
		{model.ArtifactWebhooks, "service hooks", func() error {
			return p.writeHooks(ctx, w, org, func(pi map[string]any) bool {
				return strings.EqualFold(str(pi, "repository"), repoID)
			})
		}},
		{model.ArtifactPipelines, "build definitions", func() error {
			q := url.Values{"repositoryId": {repoID}, "repositoryType": {"TfsGit"}}
			return p.exportBuildDefinitions(ctx, org, pr, q, w, "pipelines", nil)
		}},
	})
}

// policyRepo returns the repository a policy configuration is scoped to
// ("" for project-wide or cross-repository policies).
func policyRepo(raw json.RawMessage) string {
	var pol struct {
		Settings struct {
			Scope []struct {
				RepositoryID *string `json:"repositoryId"`
			} `json:"scope"`
		} `json:"settings"`
	}
	if json.Unmarshal(raw, &pol) != nil || len(pol.Settings.Scope) == 0 {
		return ""
	}
	id := ""
	for _, s := range pol.Settings.Scope {
		if s.RepositoryID == nil {
			return ""
		}
		if id != "" && !strings.EqualFold(id, *s.RepositoryID) {
			return ""
		}
		id = *s.RepositoryID
	}
	return strings.ToLower(id)
}

func (p *Provider) exportPullRequests(ctx context.Context, org, base string, w provider.MetadataWriter) error {
	rw, err := w.Records(model.ArtifactPullRequests, "pull_requests")
	if err != nil {
		return err
	}
	prev := newPreviousPulls(provider.PreviousOf(w))
	defer prev.close()
	q := url.Values{"searchCriteria.status": {"all"}}
	err = p.c.listSkip(ctx, p.c.api(svcCore, org, base+"/pullrequests", q, ""), 100, func(m json.RawMessage) error {
		var hdr struct {
			PullRequestID int `json:"pullRequestId"`
		}
		if err := json.Unmarshal(m, &hdr); err != nil {
			return err
		}
		if rec, ok := prev.closed(hdr.PullRequestID, m); ok {
			return rw.Write(rec)
		}
		prBase := base + "/pullRequests/" + strconv.Itoa(hdr.PullRequestID)
		rec := pullRequestRecord{PullRequest: m}
		var err error
		if rec.Threads, err = p.c.listAll(ctx, p.c.api(svcCore, org, prBase+"/threads", nil, "")); err != nil {
			return fmt.Errorf("PR %d threads: %w", hdr.PullRequestID, err)
		}
		if rec.Iterations, err = p.c.listAll(ctx, p.c.api(svcCore, org, prBase+"/iterations", nil, "")); err != nil {
			return fmt.Errorf("PR %d iterations: %w", hdr.PullRequestID, err)
		}
		if rec.WorkItemRefs, err = p.c.listAll(ctx, p.c.api(svcCore, org, prBase+"/workitems", nil, "")); err != nil {
			return fmt.Errorf("PR %d work items: %w", hdr.PullRequestID, err)
		}
		if rec.Labels, err = p.c.listAll(ctx, p.c.api(svcCore, org, prBase+"/labels", nil, "-preview.1")); err != nil && !isNotFound(err) {
			w.Warn("PR %d labels: %v", hdr.PullRequestID, err)
		}
		return rw.Write(rec)
	})
	if cerr := rw.Close(); err == nil {
		err = cerr
	}
	return err
}

// exportBuildDefinitions writes full build definitions (list + get) with
// secret variable values removed. onSecret receives secret variable names.
func (p *Provider) exportBuildDefinitions(ctx context.Context, org string, pr *project, q url.Values, w provider.MetadataWriter, stream string, onSecret func(scope, name string)) error {
	var ids []struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
	}
	if err := p.c.list(ctx, p.c.api(svcCore, org, escapeSeg(pr.Name)+"/_apis/build/definitions", q, ""), func(m json.RawMessage) error {
		var d struct {
			ID   int    `json:"id"`
			Name string `json:"name"`
		}
		if err := json.Unmarshal(m, &d); err != nil {
			return err
		}
		ids = append(ids, d)
		return nil
	}); err != nil {
		return err
	}
	rw, err := w.Records(model.ArtifactPipelines, stream)
	if err != nil {
		return err
	}
	for _, d := range ids {
		var raw json.RawMessage
		u := p.c.api(svcCore, org, escapeSeg(pr.Name)+"/_apis/build/definitions/"+strconv.Itoa(d.ID), nil, "")
		if _, err := p.c.getJSON(ctx, u, &raw); err != nil {
			if isNotFound(err) {
				continue // deleted meanwhile
			}
			rw.Close()
			return fmt.Errorf("build definition %d: %w", d.ID, err)
		}
		v, err := scrubRaw(raw, func(name string) {
			if onSecret != nil {
				onSecret("buildDefinition:"+d.Name, name)
			}
		})
		if err != nil {
			rw.Close()
			return err
		}
		if err := rw.Write(v); err != nil {
			rw.Close()
			return err
		}
	}
	return rw.Close()
}
