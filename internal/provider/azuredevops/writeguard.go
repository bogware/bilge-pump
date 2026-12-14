package azuredevops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/bogware/bilge-pump/internal/guard"
)

// This file connects the provider to internal/guard. Every request the
// provider's HTTP client sends passes guard.Transport with classify, which
// decides what (if anything) the request changes:
//
//   - GET, HEAD and OPTIONS read.
//   - POSTs on the read-only allowlist (readOnlyPOST) read.
//   - POST /{org}/_apis/projects creates a project.
//   - POST /{org}/{project}/_apis/git/repositories creates a repository.
//   - other changes below /{org}/{project}/_apis/git/repositories/{repo}
//     (and the repository's recycle-bin entry) target that repository;
//     deleting the repository itself additionally needs guard.CheckDelete.
//   - every other change below /{org}/{project}/ targets the project.
//   - a few organization-level routes that act on one project (teams,
//     project properties, variable groups) target that project.
//   - every other change is refused, as is any change to a host the
//     provider does not talk to.
//
// Project and repository path segments may be names or GUIDs; they are
// resolved (through the provider's caches, or a read) to resources carrying
// both, with repository owners always "organization/projectName" so that
// guard.Container matches the owning project.

// serviceHosts are the dedicated Azure DevOps Services hosts
// (<svc>.dev.azure.com, legacy <org>.<svc>.visualstudio.com).
var serviceHosts = map[string]bool{
	string(svcVSSPS): true, string(svcVSRM): true, string(svcAudit): true, string(svcFeeds): true,
	"pkgs": true, "almsearch": true, "vsaex": true,
}

// peekLimit bounds the request bodies the classifier inspects.
const peekLimit = 1 << 20

// readOnlyPOST reports whether a POST to the API path (lowercased segments
// after "_apis") only reads. The list is explicit: a POST that is not on it
// is treated as a change.
//
//	wit/wiql                                 WIQL query (work item export)
//	wit/workitemsbatch                       get work items by IDs (work item export)
//	git/repositories/{repo}/commitsbatch     get commits by criteria
//	git/repositories/{repo}/itemsbatch       get items by paths
//	git/repositories/{repo}/pullrequestquery get pull requests by commits
//	graph/subjectquery                       resolve graph subjects
//	search/{workitem,code,wiki}searchresults search queries
func readOnlyPOST(api []string) bool {
	switch len(api) {
	case 2:
		switch api[0] + "/" + api[1] {
		case "wit/wiql", "wit/workitemsbatch", "graph/subjectquery",
			"search/workitemsearchresults", "search/codesearchresults", "search/wikisearchresults":
			return true
		}
	case 4:
		if api[0] == "git" && api[1] == "repositories" {
			switch api[3] {
			case "commitsbatch", "itemsbatch", "pullrequestquery":
				return true
			}
		}
	}
	return false
}

// guardHost is the host recorded on guard resources: the same string the
// provider puts in model.Unit.Host.
func (p *Provider) guardHost() string { return p.hostName() }

func (p *Provider) projectRes(org string, pr *project) guard.Resource {
	return guard.Resource{Provider: Kind, Host: p.guardHost(), Kind: guard.KindProject, Owner: org, Name: pr.Name, ID: pr.ID}
}

func (p *Provider) repoRes(org string, pr *project, r repository) guard.Resource {
	res := guard.Resource{Provider: Kind, Host: p.guardHost(), Kind: guard.KindRepo, Owner: org + "/" + pr.Name, Name: r.Name, ID: r.ID}
	for _, u := range []string{r.RemoteURL, r.SSHURL} {
		if u != "" {
			res.URLs = append(res.URLs, u)
		}
	}
	return res
}

// rememberRepo caches a repository for classification.
func (p *Provider) rememberRepo(projectID string, r repository) {
	if r.ID == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	rc := r
	if rc.Project.ID == "" {
		// Record where the repository was seen, so a lookup by ID under
		// another project does not match it.
		rc.Project.ID = projectID
	}
	p.repos[strings.ToLower(r.ID)] = &rc
	p.repos[strings.ToLower(projectID+"/"+r.Name)] = &rc
}

func (p *Provider) forgetRepo(projectID string, r repository) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.repos, strings.ToLower(r.ID))
	delete(p.repos, strings.ToLower(projectID+"/"+r.Name))
}

// lookupRepo resolves a repository name or ID inside a project, from the
// cache or with a read.
func (p *Provider) lookupRepo(ctx context.Context, org string, pr *project, nameOrID string) (*repository, error) {
	p.mu.Lock()
	r, ok := p.repos[strings.ToLower(nameOrID)]
	if !ok {
		r, ok = p.repos[strings.ToLower(pr.ID+"/"+nameOrID)]
	}
	p.mu.Unlock()
	if ok && (r.Project.ID == "" || strings.EqualFold(r.Project.ID, pr.ID)) {
		return r, nil
	}
	var repo repository
	u := p.c.api(svcCore, org, escapeSeg(pr.Name)+"/_apis/git/repositories/"+escapeSeg(nameOrID), nil, "")
	if _, err := p.c.getJSON(ctx, u, &repo); err != nil {
		return nil, err
	}
	// A repository ID may resolve under another project's URL: never
	// attribute it to the project the request names.
	if repo.Project.ID != "" && !strings.EqualFold(repo.Project.ID, pr.ID) {
		return nil, fmt.Errorf("repository %s belongs to another project (%s), not %s", nameOrID, repo.Project.ID, pr.Name)
	}
	p.rememberRepo(pr.ID, repo)
	return &repo, nil
}

// splitRequestPath returns the organization and the path segments after it
// for a request to one of the provider's hosts.
func (p *Provider) splitRequestPath(u *url.URL) (string, []string, error) {
	host := strings.ToLower(u.Hostname())
	base := strings.ToLower(p.c.base.Hostname())
	segs := pathSegments(u)
	legacyBase := strings.HasSuffix(base, ".visualstudio.com")
	switch {
	case host == base || (p.c.services && serviceHosts[strings.TrimSuffix(host, "."+base)] && strings.HasSuffix(host, "."+base)):
		baseSegs := pathSegments(p.c.base)
		if len(segs) < len(baseSegs) {
			return "", nil, fmt.Errorf("path %s is outside %s", u.EscapedPath(), p.c.base.EscapedPath())
		}
		for i, b := range baseSegs {
			if !strings.EqualFold(segs[i], b) {
				return "", nil, fmt.Errorf("path %s is outside %s", u.EscapedPath(), p.c.base.EscapedPath())
			}
		}
		segs = segs[len(baseSegs):]
		if len(segs) == 0 {
			return "", nil, errors.New("no organization in the request path")
		}
		return segs[0], segs[1:], nil
	case (p.c.services || legacyBase) && strings.HasSuffix(host, ".visualstudio.com"):
		// Legacy layout: https://{org}[.{svc}].visualstudio.com[/DefaultCollection]/...
		labels := strings.Split(strings.TrimSuffix(host, ".visualstudio.com"), ".")
		if len(labels) > 2 || (len(labels) == 2 && !serviceHosts[labels[1]]) || labels[0] == "" {
			return "", nil, fmt.Errorf("unexpected host %s", host)
		}
		if len(segs) > 0 && strings.EqualFold(segs[0], "DefaultCollection") {
			segs = segs[1:]
		}
		return labels[0], segs, nil
	}
	return "", nil, fmt.Errorf("unexpected host %s (bilge-pump only changes resources on %s)", host, base)
}

func pathSegments(u *url.URL) []string {
	var out []string
	for s := range strings.SplitSeq(u.EscapedPath(), "/") {
		if s == "" {
			continue
		}
		if us, err := url.PathUnescape(s); err == nil {
			s = us
		}
		out = append(out, s)
	}
	return out
}

func lower(ss []string) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = strings.ToLower(s)
	}
	return out
}

// classify is the guard.Classifier of the provider's HTTP client.
func (p *Provider) classify(req *http.Request) (guard.Request, error) {
	if !guard.IsMutatingMethod(req.Method) {
		return guard.Request{}, nil
	}
	c := guard.Request{Mutating: true}
	org, rest, err := p.splitRequestPath(req.URL)
	if err != nil {
		return c, err
	}
	c.Op = req.Method + " /" + org + "/" + strings.Join(rest, "/")

	// Locate the API path: /{org}/_apis/..., /{org}/{project}[/{team}]/_apis/...
	// or /{org}/{project}/_git/{repo}/...
	projectSeg, idx := "", -1
	for i, s := range rest {
		ls := strings.ToLower(s)
		if ls == "_apis" || ls == "_git" || ls == "_api" {
			idx = i
			break
		}
	}
	switch idx {
	case 0:
	case 1, 2: // project, or project/team
		projectSeg = rest[0]
	default:
		return c, errors.New("not an API route")
	}
	isGit := strings.EqualFold(rest[idx], "_git")
	isWebAPI := strings.EqualFold(rest[idx], "_api") // the web UI's endpoints
	api := rest[idx+1:]
	lapi := lower(api)
	if isWebAPI && (idx != 1 || len(lapi) != 2 || lapi[0] != "_versioncontrol" || lapi[1] != "updaterepositoryoption") {
		return c, errors.New("unsupported web UI route")
	}
	if !isGit && req.Method == http.MethodPost && readOnlyPOST(lapi) {
		return guard.Request{}, nil
	}
	if isGit && req.Method == http.MethodPost && len(lapi) == 2 && lapi[1] == "git-upload-pack" {
		return guard.Request{}, nil // git fetch
	}
	ctx := req.Context()
	g := guard.FromContext(ctx)
	if g == nil {
		return c, nil // refused by guard.Check without looking anything up
	}

	if projectSeg == "" {
		return p.classifyOrgLevel(ctx, req, org, lapi, api, c)
	}
	pr, err := p.getProject(ctx, org, projectSeg)
	if err != nil {
		return c, fmt.Errorf("cannot identify project %q: %w", projectSeg, err)
	}
	projRes := p.projectRes(org, pr)

	target := func(repoSeg string) (guard.Request, error) {
		r, err := p.lookupRepo(ctx, org, pr, repoSeg)
		if err != nil {
			return c, fmt.Errorf("cannot identify repository %q: %w", repoSeg, err)
		}
		res := p.repoRes(org, pr, *r)
		c.Target = &res
		return c, nil
	}
	switch {
	case isWebAPI:
		// A repository option (commit mention linking): the repository is
		// named by the query.
		id := req.URL.Query().Get("repositoryId")
		if id == "" {
			return c, errors.New("repository option change names no repository")
		}
		return target(id)
	case isGit:
		if len(api) == 0 || idx != 1 {
			return c, errors.New("not a repository route")
		}
		return target(api[0])
	case len(lapi) == 2 && lapi[0] == "git" && lapi[1] == "repositories":
		if req.Method != http.MethodPost || idx != 1 {
			return c, errors.New("unsupported change to the repository collection")
		}
		var body struct {
			Name    string `json:"name"`
			Project *struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"project"`
		}
		if err := peekJSON(req, &body); err != nil {
			return c, err
		}
		if body.Name == "" {
			return c, errors.New("repository name missing from the request")
		}
		if body.Project != nil && ((body.Project.ID != "" && !strings.EqualFold(body.Project.ID, pr.ID)) ||
			(body.Project.ID == "" && body.Project.Name != "" && !strings.EqualFold(body.Project.Name, pr.Name))) {
			return c, errors.New("the request body names a different project than its URL")
		}
		c.Create = &guard.Resource{Provider: Kind, Host: p.guardHost(), Kind: guard.KindRepo, Owner: org + "/" + pr.Name, Name: body.Name}
		return c, nil
	case len(lapi) >= 3 && lapi[0] == "git" && lapi[1] == "repositories":
		rc, err := target(api[2])
		// Deleting the repository itself: the transport applies
		// guard.CheckDelete (only what bilge-pump created).
		rc.Delete = req.Method == http.MethodDelete && len(lapi) == 3
		return rc, err
	case len(lapi) == 4 && lapi[0] == "git" && lapi[1] == "recyclebin" && lapi[2] == "repositories":
		// A deleted repository is no longer listed; identify it by its ID
		// (the ledger keeps it until the purge is done).
		res := guard.Resource{Provider: Kind, Host: p.guardHost(), Kind: guard.KindRepo, Owner: org + "/" + pr.Name, ID: api[3]}
		if r, err := p.lookupRepo(ctx, org, pr, api[3]); err == nil {
			res = p.repoRes(org, pr, *r)
		}
		c.Target = &res
		c.Delete = req.Method == http.MethodDelete
		return c, nil
	}
	c.Target = &projRes
	return c, nil
}

// classifyOrgLevel handles changes to /{org}/_apis/...: project creation and
// the few organization-level routes that act on a single project.
func (p *Provider) classifyOrgLevel(ctx context.Context, req *http.Request, org string, lapi, api []string, c guard.Request) (guard.Request, error) {
	switch {
	case len(lapi) == 1 && lapi[0] == "projects" && req.Method == http.MethodPost:
		var body struct {
			Name string `json:"name"`
		}
		if err := peekJSON(req, &body); err != nil {
			return c, err
		}
		if body.Name == "" {
			return c, errors.New("project name missing from the request")
		}
		c.Create = &guard.Resource{Provider: Kind, Host: p.guardHost(), Kind: guard.KindProject, Owner: org, Name: body.Name}
		return c, nil
	case len(lapi) >= 3 && lapi[0] == "projects" && (lapi[2] == "teams" || lapi[2] == "properties"):
		pr, err := p.getProject(ctx, org, api[1])
		if err != nil {
			return c, fmt.Errorf("cannot identify project %q: %w", api[1], err)
		}
		res := p.projectRes(org, pr)
		c.Target = &res
		return c, nil
	case len(lapi) == 2 && lapi[0] == "distributedtask" && lapi[1] == "variablegroups" && req.Method == http.MethodPost:
		// Variable groups are created at organization level and shared
		// with the projects listed in the body: exactly one is allowed.
		var body struct {
			Refs []struct {
				ProjectReference struct {
					ID   string `json:"id"`
					Name string `json:"name"`
				} `json:"projectReference"`
			} `json:"variableGroupProjectReferences"`
		}
		if err := peekJSON(req, &body); err != nil {
			return c, err
		}
		var res *guard.Resource
		for _, r := range body.Refs {
			ref := r.ProjectReference.ID
			if ref == "" {
				ref = r.ProjectReference.Name
			}
			if ref == "" {
				return c, errors.New("variable group project reference without an ID")
			}
			pr, err := p.getProject(ctx, org, ref)
			if err != nil {
				return c, fmt.Errorf("cannot identify project %q: %w", ref, err)
			}
			pres := p.projectRes(org, pr)
			if res != nil && !strings.EqualFold(res.ID, pres.ID) {
				return c, errors.New("variable group shared with more than one project")
			}
			res = &pres
		}
		if res == nil {
			return c, errors.New("variable group without a project reference")
		}
		c.Target = res
		return c, nil
	}
	return c, errors.New("organization-level changes are never made (bilge-pump only writes inside projects and repositories it created)")
}

func peekJSON(req *http.Request, v any) error {
	b, err := guard.PeekBody(req, peekLimit)
	if err != nil {
		return fmt.Errorf("inspecting request body: %w", err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("inspecting request body: %w", err)
	}
	return nil
}

// claimForPush makes sure the git URLs of r (allowed by CheckWrite,
// possibly only because its project is owned) are recognized by the git push
// guard, which matches owned resources by URL. guard.OwnContained records it
// without ever making it deletable.
func claimForPush(g *guard.Guard, r guard.Resource, _ string) error {
	for _, u := range r.URLs {
		if !g.OwnsURL(u) {
			return g.OwnContained(r)
		}
	}
	return nil
}
