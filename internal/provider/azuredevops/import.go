package azuredevops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/bogware/bilge-pump/internal/guard"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
)

// EnsureRepo makes sure the target repository exists and returns its unit.
// source may be nil (for example when the git-remote format creates
// replicas).
//
// Write guard rules (see internal/guard): a missing project is created when
// target.Create is set; a missing repository is created when target.Create
// is set; an existing repository is used only when bilge-pump owns it (it
// created it, it lies in a project bilge-pump created, or an operator adopted
// it), whether it is empty or not. Project wiki units (source
// Extra["ado.kind"] == "projectWiki") are restored into the target project's
// wiki, which needs a project bilge-pump owns.
func (p *Provider) EnsureRepo(ctx context.Context, target provider.RepoTarget, source *model.UnitManifest) (model.Unit, error) {
	org, projName, err := orgProject(target.Owner)
	if err != nil {
		return model.Unit{}, err
	}
	if target.Name == "" {
		return model.Unit{}, errors.New("azuredevops: target repository name is required")
	}
	g := guard.FromContext(ctx)
	pr, err := p.ensureProject(ctx, org, projName, target.Create, source)
	if err != nil {
		return model.Unit{}, err
	}
	if source != nil && source.Unit.Repo != nil && source.Unit.Repo.Extra[extraKind] == kindWiki {
		return p.ensureProjectWiki(ctx, org, pr, target)
	}
	pp := escapeSeg(pr.Name)
	var repo repository
	_, err = p.c.getJSON(ctx, p.c.api(svcCore, org, pp+"/_apis/git/repositories/"+escapeSeg(target.Name), nil, ""), &repo)
	switch {
	case err == nil:
		p.rememberRepo(pr.ID, repo)
		res := p.repoRes(org, pr, repo)
		if err := g.CheckWrite(res); err != nil {
			return model.Unit{}, fmt.Errorf("repository %s/%s already exists: %w; restore under a new repository name", target.Owner, target.Name, err)
		}
		if !target.AllowExisting && (repo.Size > 0 || repo.DefaultBranch != "") {
			return model.Unit{}, fmt.Errorf("repository %s/%s already exists and is not empty (allow restoring into existing repositories to proceed)", target.Owner, target.Name)
		}
		if err := claimForPush(g, res, "inside project "+org+"/"+pr.Name+" owned by bilge-pump"); err != nil {
			return model.Unit{}, err
		}
	case isNotFound(err):
		if !target.Create {
			return model.Unit{}, fmt.Errorf("repository %s/%s does not exist and creation is not allowed", target.Owner, target.Name)
		}
		res := guard.Resource{Provider: Kind, Host: p.guardHost(), Kind: guard.KindRepo, Owner: org + "/" + pr.Name, Name: target.Name}
		if err := g.CheckCreate(res); err != nil {
			return model.Unit{}, err
		}
		body := map[string]any{"name": target.Name, "project": map[string]string{"id": pr.ID}}
		if _, err := p.c.do(ctx, request{method: http.MethodPost, url: p.c.api(svcCore, org, pp+"/_apis/git/repositories", nil, ""), body: body}, &repo); err != nil {
			return model.Unit{}, fmt.Errorf("creating repository %s/%s: %w", target.Owner, target.Name, err)
		}
		if repo.ID == "" {
			return model.Unit{}, fmt.Errorf("creating repository %s/%s: the response carries no repository ID", target.Owner, target.Name)
		}
		p.rememberRepo(pr.ID, repo)
		if err := g.Created(p.repoRes(org, pr, repo)); err != nil {
			return model.Unit{}, err
		}
	default:
		return model.Unit{}, err
	}
	u := p.repoUnit(org, pr, repo)
	// Pushing restored history must not link or resolve work items that
	// commit messages mention by number ("fixes #12"): those numbers name
	// work items of the target organization, which bilge-pump must not change.
	// The engine refuses to push such history when this fails.
	if err := p.disableCommitLinks(ctx, org, pr, repo); err == nil {
		u.Repo.Extra[provider.ExtraCommitLinksDisabled] = "true"
	} else {
		u.Repo.Extra[provider.ExtraCommitLinksError] = err.Error()
	}
	return u, nil
}

// commitLinkOptions are the repository options that make Azure Repos act on
// work item mentions in pushed commit messages: linking the commit to the
// work item, and resolving it on keywords such as "fixes".
var commitLinkOptions = []string{"WitMentionsEnabled", "WitResolutionMentionsEnabled"}

// disableCommitLinks turns off commit mention linking and resolution on a
// repository bilge-pump created or owns, then reads the options back. There is no
// REST API for these options; this uses the web UI's endpoint, so a server
// that lacks it reports an error and the restore stays fail-closed.
func (p *Provider) disableCommitLinks(ctx context.Context, org string, pr *project, repo repository) error {
	base := p.c.host(svcCore, org) + "/" + url.PathEscape(pr.ID) + "/_api/_versioncontrol/"
	q := url.Values{"__v": {"5"}, "repositoryId": {repo.ID}}.Encode()
	for _, k := range commitLinkOptions {
		opt, err := json.Marshal(map[string]any{"key": k, "value": false})
		if err != nil {
			return err
		}
		if _, err := p.c.do(ctx, request{method: http.MethodPost, url: base + "UpdateRepositoryOption?" + q, body: map[string]string{"option": string(opt)}}, nil); err != nil {
			return fmt.Errorf("turning off %s: %w", k, err)
		}
	}
	// The change takes a moment to show: read it back a few times.
	var still string
	for attempt := 0; attempt < 10; attempt++ {
		if attempt > 0 {
			if err := p.c.sleep(ctx, time.Second); err != nil {
				return err
			}
		}
		var resp struct {
			Options []struct {
				Key   string `json:"key"`
				Value any    `json:"value"`
			} `json:"__wrappedArray"`
		}
		if _, err := p.c.getJSON(ctx, base+"RepositoryOptions?"+q, &resp); err != nil {
			return fmt.Errorf("reading repository options: %w", err)
		}
		off := map[string]bool{}
		for _, o := range resp.Options {
			if v, ok := o.Value.(bool); ok && !v {
				off[o.Key] = true
			}
		}
		still = ""
		for _, k := range commitLinkOptions {
			if !off[k] {
				still = k
				break
			}
		}
		if still == "" {
			return nil
		}
	}
	return fmt.Errorf("repository option %s is still on", still)
}

// EnsureProject makes sure the project named by owner ("org/project")
// exists, creating it when create is set (see EnsureRepo), and returns its
// project unit. It is not part of provider.Provider; the engine
// type-asserts it before restoring a project unit into a new project.
func (p *Provider) EnsureProject(ctx context.Context, owner string, create bool, source *model.UnitManifest) (model.Unit, error) {
	org, projName, err := orgProject(owner)
	if err != nil {
		return model.Unit{}, err
	}
	pr, err := p.ensureProject(ctx, org, projName, create, source)
	if err != nil {
		return model.Unit{}, err
	}
	return model.Unit{Type: model.UnitOrg, Provider: Kind, Source: p.name, Host: p.hostName(), Owner: org + "/" + pr.Name, ID: pr.ID}, nil
}

// ensureProject returns the project, creating it when missing and allowed.
func (p *Provider) ensureProject(ctx context.Context, org, projName string, create bool, source *model.UnitManifest) (*project, error) {
	pr, err := p.getProject(ctx, org, projName)
	if err == nil {
		return pr, nil
	}
	if !isNotFound(err) {
		return nil, err
	}
	if !create {
		return nil, fmt.Errorf("target project %s/%s does not exist and creation is not allowed", org, projName)
	}
	return p.createProject(ctx, org, projName, source)
}

// createProject creates a private Git project with the source project's
// process when the target organization has it (matched by ID, then name),
// otherwise with the organization's default process, waits for the
// asynchronous creation to finish and records the project (and the
// repositories Azure DevOps creates with it) as created by bilge-pump.
func (p *Provider) createProject(ctx context.Context, org, name string, source *model.UnitManifest) (*project, error) {
	g := guard.FromContext(ctx)
	res := guard.Resource{Provider: Kind, Host: p.guardHost(), Kind: guard.KindProject, Owner: org, Name: name}
	if err := g.CheckCreate(res); err != nil {
		return nil, err
	}
	procID, procName, err := p.chooseProcess(ctx, org, source)
	if err != nil {
		return nil, err
	}
	body := map[string]any{
		"name":        name,
		"description": "Restored by bilge-pump.",
		"visibility":  "private",
		"capabilities": map[string]any{
			"versioncontrol":  map[string]string{"sourceControlType": "Git"},
			"processTemplate": map[string]string{"templateTypeId": procID},
		},
	}
	var op struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if _, err := p.c.do(ctx, request{method: http.MethodPost, url: p.c.api(svcCore, org, "_apis/projects", nil, ""), body: body}, &op); err != nil {
		return nil, fmt.Errorf("creating project %s/%s (process %s): %w", org, name, procName, err)
	}
	if err := p.waitOperation(ctx, org, op.ID, op.Status); err != nil {
		return nil, fmt.Errorf("creating project %s/%s: %w", org, name, err)
	}
	pr, err := p.getProject(ctx, org, name)
	if err != nil {
		return nil, fmt.Errorf("reading created project %s/%s: %w", org, name, err)
	}
	if err := g.Created(p.projectRes(org, pr)); err != nil {
		return nil, err
	}
	// Azure DevOps creates a default repository with the project; it was
	// created by bilge-pump too, and pushes to it are matched by URL.
	repos, err := p.c.listAll(ctx, p.c.api(svcCore, org, escapeSeg(pr.Name)+"/_apis/git/repositories", nil, ""))
	if err != nil {
		return nil, fmt.Errorf("listing repositories of created project %s/%s: %w", org, pr.Name, err)
	}
	for _, raw := range repos {
		var r repository
		if json.Unmarshal(raw, &r) != nil || r.ID == "" {
			continue
		}
		p.rememberRepo(pr.ID, r)
		if err := g.Created(p.repoRes(org, pr, r)); err != nil {
			return nil, err
		}
	}
	return pr, nil
}

// chooseProcess picks the process template for a new project.
func (p *Provider) chooseProcess(ctx context.Context, org string, source *model.UnitManifest) (id, name string, err error) {
	var procs struct {
		Value []struct {
			ID        string `json:"id"`
			Name      string `json:"name"`
			IsDefault bool   `json:"isDefault"`
		} `json:"value"`
	}
	if _, err := p.c.getJSON(ctx, p.c.api(svcCore, org, "_apis/process/processes", nil, ""), &procs); err != nil {
		return "", "", fmt.Errorf("listing processes of %s: %w", org, err)
	}
	wantID, wantName := p.sourceProcess(ctx, source)
	for _, pick := range []func(id, name string, def bool) bool{
		func(id, _ string, _ bool) bool { return wantID != "" && strings.EqualFold(id, wantID) },
		func(_, name string, _ bool) bool { return wantName != "" && strings.EqualFold(name, wantName) },
		func(_, _ string, def bool) bool { return def },
	} {
		for _, pr := range procs.Value {
			if pick(pr.ID, pr.Name, pr.IsDefault) {
				return pr.ID, pr.Name, nil
			}
		}
	}
	return "", "", fmt.Errorf("organization %s has no default process", org)
}

// sourceProcess returns the process of the project the source unit came
// from: recorded at discovery, or read from the source project when it is
// reachable through this provider (a read).
func (p *Provider) sourceProcess(ctx context.Context, source *model.UnitManifest) (id, name string) {
	if source == nil {
		return "", ""
	}
	u := source.Unit
	if u.Repo != nil && (u.Repo.Extra[extraProcessID] != "" || u.Repo.Extra[extraProcessName] != "") {
		return u.Repo.Extra[extraProcessID], u.Repo.Extra[extraProcessName]
	}
	if u.Provider != Kind || !strings.EqualFold(u.Host, p.hostName()) {
		return "", ""
	}
	org, proj, err := orgProject(u.Owner)
	if err != nil {
		return "", ""
	}
	if u.Repo != nil && u.Repo.Extra[extraProjectID] != "" {
		proj = u.Repo.Extra[extraProjectID]
	} else if u.Type == model.UnitOrg && u.ID != "" {
		proj = u.ID
	}
	pr, err := p.getProject(ctx, org, proj)
	if err != nil {
		return "", ""
	}
	return pr.process()
}

// waitOperation polls an asynchronous operation until it succeeds.
func (p *Provider) waitOperation(ctx context.Context, org, id, status string) error {
	if id == "" {
		return errors.New("the response carries no operation ID")
	}
	attempts := max(1, int(p.projectCreateTimeout/max(p.projectPollInterval, 1)))
	for range attempts {
		switch strings.ToLower(status) {
		case "succeeded":
			return nil
		case "failed", "cancelled":
			return fmt.Errorf("operation %s %s", id, strings.ToLower(status))
		}
		if err := p.c.sleep(ctx, p.projectPollInterval); err != nil {
			return err
		}
		var op struct {
			Status        string `json:"status"`
			ResultMessage string `json:"resultMessage"`
		}
		if _, err := p.c.getJSON(ctx, p.c.api(svcCore, org, "_apis/operations/"+escapeSeg(id), nil, ""), &op); err != nil {
			return err
		}
		status = op.Status
		if strings.EqualFold(status, "failed") && op.ResultMessage != "" {
			return fmt.Errorf("operation %s failed: %s", id, op.ResultMessage)
		}
	}
	if strings.EqualFold(status, "succeeded") {
		return nil
	}
	return fmt.Errorf("operation %s did not finish within %s (last status %q)", id, p.projectCreateTimeout, status)
}

// ensureProjectWiki restores a project wiki unit. Creating or writing a
// project wiki changes the project, so the project must be owned by bilge-pump.
func (p *Provider) ensureProjectWiki(ctx context.Context, org string, pr *project, target provider.RepoTarget) (model.Unit, error) {
	g := guard.FromContext(ctx)
	if err := g.CheckWrite(p.projectRes(org, pr)); err != nil {
		return model.Unit{}, fmt.Errorf("restoring the project wiki: %w; restore it into a project bilge-pump created", err)
	}
	wikis, err := p.listWikis(ctx, org, pr)
	if err != nil {
		return model.Unit{}, fmt.Errorf("listing wikis: %w", err)
	}
	var found *wiki
	for i := range wikis {
		if wikis[i].Type == kindWiki {
			found = &wikis[i]
		}
	}
	created := false
	if found == nil {
		if !target.Create {
			return model.Unit{}, fmt.Errorf("project %s has no project wiki and creation is not allowed", pr.Name)
		}
		var w wiki
		body := map[string]any{"name": target.Name, "type": kindWiki, "projectId": pr.ID}
		if _, err := p.c.do(ctx, request{method: http.MethodPost, url: p.c.api(svcCore, org, escapeSeg(pr.Name)+"/_apis/wiki/wikis", nil, ""), body: body}, &w); err != nil {
			return model.Unit{}, fmt.Errorf("creating project wiki: %w", err)
		}
		found, created = &w, true
	} else if !target.AllowExisting {
		return model.Unit{}, fmt.Errorf("project %s already has a project wiki (%s); allow restoring into existing repositories to overwrite it", pr.Name, found.Name)
	}
	remote := p.wikiGitURL(org, pr, *found)
	res := guard.Resource{Provider: Kind, Host: p.guardHost(), Kind: guard.KindRepo, Owner: org + "/" + pr.Name, Name: found.Name, ID: found.RepositoryID, URLs: []string{remote}}
	if created {
		err = g.Created(res)
	} else {
		err = claimForPush(g, res, "project wiki of project "+org+"/"+pr.Name+" owned by bilge-pump")
	}
	if err != nil {
		return model.Unit{}, err
	}
	u := model.Unit{
		Type: model.UnitRepo, Provider: Kind, Source: p.name, Host: p.hostName(),
		Owner: org + "/" + pr.Name, Name: found.Name, ID: found.RepositoryID,
		Repo: &model.RepoInfo{CloneURL: remote, Extra: map[string]string{
			extraOrg: org, extraProject: pr.Name, extraProjectID: pr.ID,
			extraRepoID: found.RepositoryID, extraKind: kindWiki, "ado.wikiId": found.ID,
		}},
	}
	if created || g.CheckDelete(res) == nil {
		// A project wiki bilge-pump creates starts with an "Initializing wiki"
		// commit that the restored history replaces (also when an earlier
		// restore created the wiki and failed before pushing).
		u.Repo.Extra["requiresForcePush"] = "true"
	}
	wikiRepo := repository{ID: found.RepositoryID, Name: found.Name}
	p.rememberRepo(pr.ID, wikiRepo)
	if err := p.disableCommitLinks(ctx, org, pr, wikiRepo); err == nil {
		u.Repo.Extra[provider.ExtraCommitLinksDisabled] = "true"
	} else {
		u.Repo.Extra[provider.ExtraCommitLinksError] = err.Error()
	}
	return u, nil
}

// DeleteRepo deletes a repository created by a restore drill. It is not part
// of provider.Provider; the engine type-asserts it. The live repository must
// be one bilge-pump created (guard.CheckDelete, matched by its immutable ID) and,
// as an extra safety rail, its name must contain "-bilge-pump-drill-". The
// repository is also purged from the recycle bin (best effort).
func (p *Provider) DeleteRepo(ctx context.Context, u model.Unit) error {
	if !strings.Contains(u.Name, "-bilge-pump-drill-") {
		return fmt.Errorf("refusing to delete repository %q: only restore-drill repositories (name containing \"-bilge-pump-drill-\") may be deleted", u.Name)
	}
	org, projName, err := orgProject(u.Owner)
	if err != nil {
		return err
	}
	pr, err := p.getProject(ctx, org, projName)
	if err != nil {
		return err
	}
	pp := escapeSeg(pr.Name)
	var repo repository
	if _, err := p.c.getJSON(ctx, p.c.api(svcCore, org, pp+"/_apis/git/repositories/"+escapeSeg(u.Name), nil, ""), &repo); err != nil {
		if isNotFound(err) {
			return nil
		}
		return err
	}
	if !strings.Contains(repo.Name, "-bilge-pump-drill-") {
		return fmt.Errorf("refusing to delete repository %q", repo.Name)
	}
	p.rememberRepo(pr.ID, repo)
	g := guard.FromContext(ctx)
	res := p.repoRes(org, pr, repo)
	if err := g.CheckDelete(res); err != nil {
		return err
	}
	if _, err := p.c.do(ctx, request{method: http.MethodDelete, url: p.c.api(svcCore, org, pp+"/_apis/git/repositories/"+repo.ID, nil, "")}, nil); err != nil && !isNotFound(err) {
		return fmt.Errorf("deleting drill repository %s: %w", repo.Name, err)
	}
	_, _ = p.c.do(ctx, request{method: http.MethodDelete, url: p.c.api(svcCore, org, pp+"/_apis/git/recycleBin/repositories/"+repo.ID, nil, "")}, nil)
	p.forgetRepo(pr.ID, repo)
	return g.Deleted(res)
}

// importer carries state for one Import call.
type importer struct {
	p      *Provider
	org    string
	pr     *project
	opts   provider.ImportOptions
	kinds  model.ArtifactSet
	r      provider.MetadataReader
	rep    *provider.ImportReport
	srcPrj string // source project name (for area/iteration path remapping)
	nodes  map[string]bool
	// repoOnly is set when the target project is not owned by bilge-pump: only
	// repository-scoped artifacts are restored.
	repoOnly bool
	// denied is the first write guard refusal; no further change is sent.
	denied error
	// prItemsWarned is set once the repo-only pull request warning is given.
	prItemsWarned bool
}

// projectKindsNote is the manual step reported when project-level artifacts
// are skipped because the target project is not owned by bilge-pump.
const projectKindsNote = "Project %s was not created by bilge-pump, so bilge-pump does not change it: %s were not restored. Restore into a project bilge-pump created to include work items, pipelines, branch policies and other project-level artifacts."

// Import implements provider.Provider. In dry-run mode no mutating API call
// is made and Created counts what would be created.
//
// When the target project is owned by bilge-pump (guard.CheckWrite), everything
// is restored and every change is scoped to that project
// (guard.WithScope). Otherwise only repository-scoped artifacts of a
// repository bilge-pump owns are restored, scoped to that repository; every
// project-level artifact is reported as skipped. A project unit can only be
// restored into a project bilge-pump owns.
func (p *Provider) Import(ctx context.Context, target model.Unit, kinds model.ArtifactSet, r provider.MetadataReader, opts provider.ImportOptions) (*provider.ImportReport, error) {
	rep := provider.NewImportReport()
	if target.Type == model.UnitOrg && !strings.Contains(target.Owner, "/") {
		for _, k := range []model.ArtifactKind{model.ArtifactTeams, model.ArtifactPermissions, model.ArtifactSettings, model.ArtifactAuditLog} {
			if kinds.Has(k) && (r.Has("groups") || r.Has("permissions") || r.Has("organization") || r.Has("audit_log")) {
				rep.Skipped[k]++
			}
		}
		rep.ManualSteps = append(rep.ManualSteps, "Organization-level groups, memberships and permissions must be recreated manually or via Entra ID group sync; see groups.jsonl and permissions.json in the snapshot.")
		return rep, nil
	}
	org, projName, err := orgProject(target.Owner)
	if err != nil {
		return nil, err
	}
	g := guard.FromContext(ctx)
	im := &importer{p: p, org: org, opts: opts, kinds: kinds, r: r, rep: rep, nodes: map[string]bool{}}
	if _, sp, err := orgProject(opts.SourceUnit.Owner); err == nil {
		im.srcPrj = sp
	}
	pr, err := p.getProject(ctx, org, projName)
	switch {
	case err == nil:
	case isNotFound(err) && opts.DryRun:
		// The restore would create the project first (EnsureRepo or
		// EnsureProject with creation allowed); plan against it.
		im.warn("project %s/%s does not exist; a restore with creation allowed creates it", org, projName)
		im.pr = &project{Name: projName}
		return im.run(ctx, target)
	default:
		return nil, err
	}
	im.pr = pr
	projRes := p.projectRes(org, pr)
	if g.CheckWrite(projRes) == nil {
		// A repository inside an owned project can still be protected
		// (a backup source): refuse before changing anything.
		if target.Type == model.UnitRepo && (target.Repo == nil || target.Repo.Extra[extraKind] != kindWiki) {
			repo, err := im.targetRepo(ctx, target)
			switch {
			case err == nil:
				if err := g.CheckWrite(p.repoRes(org, pr, *repo)); err != nil {
					return rep, fmt.Errorf("restoring metadata into repository %s/%s: %w", target.Owner, target.Name, err)
				}
			case !opts.DryRun || !errors.Is(err, errRepoMissing):
				return nil, err
			}
		}
		return im.run(guard.WithScope(ctx, projRes), target)
	}
	if target.Type != model.UnitRepo {
		err := g.CheckWrite(projRes)
		im.skipProjectKinds(projectKindsOf(kinds, r))
		return rep, fmt.Errorf("restoring project metadata into %s/%s: %w", org, pr.Name, err)
	}
	if target.Repo != nil && target.Repo.Extra[extraKind] == kindWiki {
		return rep, nil
	}
	// Repository-only restore inside a project bilge-pump does not own.
	im.repoOnly = true
	repo, err := im.targetRepo(ctx, target)
	if err != nil {
		if opts.DryRun && errors.Is(err, errRepoMissing) {
			// The restore would create the repository first.
			im.warn("repository %s/%s does not exist; a restore with creation allowed creates it", target.Owner, target.Name)
			return im.run(ctx, target)
		}
		return nil, err
	}
	repoRes := p.repoRes(org, pr, *repo)
	if err := g.CheckWrite(repoRes); err != nil {
		return rep, fmt.Errorf("restoring metadata into repository %s/%s: %w", target.Owner, target.Name, err)
	}
	return im.run(guard.WithScope(ctx, repoRes), target)
}

// run imports into the target and reports the first write guard refusal.
func (im *importer) run(ctx context.Context, target model.Unit) (*provider.ImportReport, error) {
	var err error
	if target.Type == model.UnitRepo {
		if target.Repo == nil || target.Repo.Extra[extraKind] != kindWiki {
			err = im.importRepo(ctx, target)
		}
	} else {
		err = im.importProject(ctx)
	}
	if err == nil && im.denied != nil {
		err = im.denied
	}
	return im.rep, err
}

// targetRepo resolves the target repository (a read).
func (im *importer) targetRepo(ctx context.Context, target model.Unit) (*repository, error) {
	ref := target.Name
	if target.Repo != nil && target.Repo.Extra[extraRepoID] != "" {
		ref = target.Repo.Extra[extraRepoID]
	}
	repo, err := im.p.lookupRepo(ctx, im.org, im.pr, ref)
	if isNotFound(err) {
		return nil, fmt.Errorf("looking up target repository %s: %w", target.Name, errRepoMissing)
	}
	if err != nil {
		return nil, fmt.Errorf("looking up target repository: %w", err)
	}
	return repo, nil
}

var errRepoMissing = errors.New("repository does not exist")

// projectKindsOf lists the requested project-level kinds present in r.
func projectKindsOf(kinds model.ArtifactSet, r provider.MetadataReader) []model.ArtifactKind {
	streams := map[model.ArtifactKind][]string{
		model.ArtifactWorkItems:      {"work_items"},
		model.ArtifactBoards:         {"boards/classification_nodes"},
		model.ArtifactTeams:          {"teams"},
		model.ArtifactVariables:      {"variable_groups"},
		model.ArtifactSecrets:        {"variable_groups", "secrets"},
		model.ArtifactServiceConns:   {"service_connections"},
		model.ArtifactPipelines:      {"pipelines", "pipelines/environments", "pipelines/release_definitions", "pipelines/build_definitions"},
		model.ArtifactWiki:           {"wikis"},
		model.ArtifactTestPlans:      {"test_plans"},
		model.ArtifactWebhooks:       {"webhooks"},
		model.ArtifactPermissions:    {"permissions"},
		model.ArtifactBranchPolicies: {"branch_policies"},
		model.ArtifactAttachments:    {"work_items"},
	}
	var out []model.ArtifactKind
	for _, k := range kinds.Sorted() {
		for _, s := range streams[k] {
			if r.Has(s) {
				out = append(out, k)
				break
			}
		}
	}
	return out
}

// skipProjectKinds reports project-level kinds that are not restored
// because the target project is not owned by bilge-pump.
func (im *importer) skipProjectKinds(ks []model.ArtifactKind) {
	if len(ks) == 0 {
		return
	}
	names := make([]string, len(ks))
	for i, k := range ks {
		im.rep.Skipped[k]++
		names[i] = string(k)
		im.warn("%s skipped: project %s/%s was not created by bilge-pump", k, im.org, im.pr.Name)
	}
	im.manual(projectKindsNote, im.org+"/"+im.pr.Name, strings.Join(names, ", "))
}

// mutate performs a mutating call unless in dry-run mode. After the write
// guard refuses one change, no further change is attempted.
func (im *importer) mutate(ctx context.Context, r request, out any) (bool, error) {
	if im.denied != nil {
		return false, im.denied
	}
	if im.opts.DryRun {
		return false, nil
	}
	_, err := im.p.c.do(ctx, r, out)
	if errors.Is(err, guard.ErrDenied) {
		im.denied = err
	}
	return err == nil, err
}

func (im *importer) warn(format string, args ...any) {
	im.rep.Warnings = append(im.rep.Warnings, fmt.Sprintf(format, args...))
}

func (im *importer) manual(format string, args ...any) {
	im.rep.ManualSteps = append(im.rep.ManualSteps, fmt.Sprintf(format, args...))
}

func (im *importer) api(path string, q url.Values, version string) string {
	return im.p.c.api(svcCore, im.org, path, q, version)
}

func (im *importer) pp() string { return escapeSeg(im.pr.Name) }

// notifyQuery returns the query parameters of work item writes:
// suppressNotifications=true unless the restore may notify people.
func (im *importer) notifyQuery() url.Values {
	q := url.Values{}
	if !im.opts.NotifyUsers {
		q.Set("suppressNotifications", "true")
	}
	return q
}

// attribution returns a note crediting the original author, or "".
func (im *importer) attribution(what, by, when string) string {
	if !im.opts.Attribution {
		return ""
	}
	src := im.opts.SourceUnit.DisplayName()
	if by == "" {
		by = "unknown"
	}
	note := fmt.Sprintf("Restored by bilge-pump from %s %s (originally by %s", src, what, by)
	if when != "" {
		note += " on " + when
	}
	return note + ")."
}

// mappedUser returns the target identity the user map gives for a source
// identity.
func (im *importer) mappedUser(unique, display string) (string, bool) {
	for _, k := range []string{unique, strings.ToLower(unique), display} {
		if v, ok := im.opts.UserMap[k]; ok && k != "" && v != "" {
			return v, true
		}
	}
	return "", false
}

// mapUser maps a source identity to the target using the user map (for
// attribution text and fields that do not notify).
func (im *importer) mapUser(unique, display string) string {
	if v, ok := im.mappedUser(unique, display); ok {
		return v
	}
	if unique != "" {
		return unique
	}
	return display
}

// creditUser names a source user in restored text and in identity fields
// that notify no one (attribution notes, pull request history, Created By):
// the mapped target user, else the display name. The unique name of an
// Entra ID user is an email address, and guest or personal accounts often
// show their address as the display name; restored content must not spread
// addresses into another organization, so an address loses its domain.
func (im *importer) creditUser(unique, display string) string {
	if v, ok := im.mappedUser(unique, display); ok {
		return v
	}
	name := display
	if name == "" {
		name = unique
	}
	if local, _, ok := strings.Cut(name, "@"); ok && local != "" {
		return local
	}
	return name
}

// neutralize disables @mentions in restored text unless the restore may
// notify people: work item HTML mentions (data-vss-mention) and pull
// request markdown mentions (@<identity>) keep their text but no longer
// reach anyone.
func (im *importer) neutralize(s string) string {
	if im.opts.NotifyUsers {
		return s
	}
	s = strings.ReplaceAll(s, "data-vss-mention", "data-bilge-pump-mention")
	return strings.ReplaceAll(s, "@<", "@\u200b<")
}

// identity extracts displayName/uniqueName from an identity field value.
func identity(raw json.RawMessage) (unique, display string) {
	var obj struct {
		DisplayName string `json:"displayName"`
		UniqueName  string `json:"uniqueName"`
	}
	if json.Unmarshal(raw, &obj) == nil && (obj.UniqueName != "" || obj.DisplayName != "") {
		return obj.UniqueName, obj.DisplayName
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		// Legacy "Display Name <user@example.com>" form.
		if i := strings.LastIndex(s, "<"); i >= 0 && strings.HasSuffix(s, ">") {
			return s[i+1 : len(s)-1], strings.TrimSpace(s[:i])
		}
		return s, s
	}
	return "", ""
}

// remapPath replaces the source project root of an area/iteration path.
func (im *importer) remapPath(p string) string {
	if im.srcPrj == "" {
		return p
	}
	if strings.EqualFold(p, im.srcPrj) {
		return im.pr.Name
	}
	if strings.HasPrefix(strings.ToLower(p), strings.ToLower(im.srcPrj)+`\`) {
		return im.pr.Name + p[len(im.srcPrj):]
	}
	return p
}

// ensureNode creates the classification node path (structure "Areas" or
// "Iterations") below the project root when missing.
func (im *importer) ensureNode(ctx context.Context, structure, fullPath string, attrs map[string]any) {
	segs := strings.Split(fullPath, `\`)
	if len(segs) <= 1 {
		return
	}
	parent := ""
	for i := 1; i < len(segs); i++ {
		key := structure + "|" + strings.ToLower(strings.Join(segs[:i+1], `\`))
		if !im.nodes[key] {
			body := map[string]any{"name": segs[i]}
			if i == len(segs)-1 && len(attrs) > 0 {
				body["attributes"] = attrs
			}
			path := im.pp() + "/_apis/wit/classificationnodes/" + structure
			if parent != "" {
				path += "/" + parent
			}
			if _, err := im.mutate(ctx, request{method: http.MethodPost, url: im.api(path, nil, ""), body: body}, nil); err != nil && !isConflict(err) && statusOf(err) != http.StatusBadRequest {
				im.warn("creating %s node %s: %v", structure, strings.Join(segs[:i+1], `\`), err)
			}
			im.nodes[key] = true
		}
		if parent != "" {
			parent += "/"
		}
		parent += url.PathEscape(segs[i])
	}
}

func htmlNote(note string) string {
	if note == "" {
		return ""
	}
	return "<p><em>" + html.EscapeString(note) + "</em></p>"
}
