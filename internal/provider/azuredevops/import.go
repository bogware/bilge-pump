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

	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
)

// EnsureRepo makes sure the target repository exists in an existing project
// and returns its unit. Projects are never created. source may be nil (for
// example when the git-remote format creates replicas). Project wiki units
// (source Extra["ado.kind"] == "projectWiki") are restored into the target
// project's wiki, creating it when allowed.
func (p *Provider) EnsureRepo(ctx context.Context, target provider.RepoTarget, source *model.UnitManifest) (model.Unit, error) {
	org, projName, err := orgProject(target.Owner)
	if err != nil {
		return model.Unit{}, err
	}
	if target.Name == "" {
		return model.Unit{}, errors.New("azuredevops: target repository name is required")
	}
	pr, err := p.getProject(ctx, org, projName)
	if err != nil {
		if isNotFound(err) {
			return model.Unit{}, fmt.Errorf("target project %s/%s does not exist; create it in Azure DevOps first (bilge never creates projects)", org, projName)
		}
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
		if !target.AllowExisting && (repo.Size > 0 || repo.DefaultBranch != "") {
			return model.Unit{}, fmt.Errorf("repository %s/%s already exists and is not empty (allow restoring into existing repositories to proceed)", target.Owner, target.Name)
		}
	case isNotFound(err):
		if !target.Create {
			return model.Unit{}, fmt.Errorf("repository %s/%s does not exist and creation is not allowed", target.Owner, target.Name)
		}
		body := map[string]any{"name": target.Name, "project": map[string]string{"id": pr.ID}}
		if _, err := p.c.do(ctx, request{method: http.MethodPost, url: p.c.api(svcCore, org, pp+"/_apis/git/repositories", nil, ""), body: body}, &repo); err != nil {
			return model.Unit{}, fmt.Errorf("creating repository %s/%s: %w", target.Owner, target.Name, err)
		}
	default:
		return model.Unit{}, err
	}
	return p.repoUnit(org, pr, repo), nil
}

func (p *Provider) ensureProjectWiki(ctx context.Context, org string, pr *project, target provider.RepoTarget) (model.Unit, error) {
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
	if found == nil {
		if !target.Create {
			return model.Unit{}, fmt.Errorf("project %s has no project wiki and creation is not allowed", pr.Name)
		}
		var w wiki
		body := map[string]any{"name": target.Name, "type": kindWiki, "projectId": pr.ID}
		if _, err := p.c.do(ctx, request{method: http.MethodPost, url: p.c.api(svcCore, org, escapeSeg(pr.Name)+"/_apis/wiki/wikis", nil, ""), body: body}, &w); err != nil {
			return model.Unit{}, fmt.Errorf("creating project wiki: %w", err)
		}
		found = &w
	} else if !target.AllowExisting {
		return model.Unit{}, fmt.Errorf("project %s already has a project wiki (%s); allow restoring into existing repositories to overwrite it", pr.Name, found.Name)
	}
	remote := found.RemoteURL
	if remote == "" {
		remote = p.webBase(org) + "/" + escapeSeg(pr.Name) + "/_git/" + escapeSeg(found.Name)
	}
	return model.Unit{
		Type: model.UnitRepo, Provider: Kind, Source: p.name, Host: p.hostName(),
		Owner: org + "/" + pr.Name, Name: found.Name, ID: found.RepositoryID,
		Repo: &model.RepoInfo{CloneURL: remote, Extra: map[string]string{
			extraOrg: org, extraProject: pr.Name, extraProjectID: pr.ID,
			extraRepoID: found.RepositoryID, extraKind: kindWiki, "ado.wikiId": found.ID,
		}},
	}, nil
}

// DeleteRepo deletes a repository created by a restore drill. It is not part
// of provider.Provider; the engine type-asserts it. As a safety rail it
// refuses any repository whose name does not contain "-bilge-drill-". The
// repository is also purged from the recycle bin (best effort).
func (p *Provider) DeleteRepo(ctx context.Context, u model.Unit) error {
	if !strings.Contains(u.Name, "-bilge-drill-") {
		return fmt.Errorf("refusing to delete repository %q: only restore-drill repositories (name containing \"-bilge-drill-\") may be deleted", u.Name)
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
	if !strings.Contains(repo.Name, "-bilge-drill-") {
		return fmt.Errorf("refusing to delete repository %q", repo.Name)
	}
	if _, err := p.c.do(ctx, request{method: http.MethodDelete, url: p.c.api(svcCore, org, pp+"/_apis/git/repositories/"+repo.ID, nil, "")}, nil); err != nil && !isNotFound(err) {
		return fmt.Errorf("deleting drill repository %s: %w", repo.Name, err)
	}
	_, _ = p.c.do(ctx, request{method: http.MethodDelete, url: p.c.api(svcCore, org, pp+"/_apis/git/recycleBin/repositories/"+repo.ID, nil, "")}, nil)
	return nil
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
}

// Import implements provider.Provider. In dry-run mode no mutating API call
// is made and Created counts what would be created.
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
	pr, err := p.getProject(ctx, org, projName)
	if err != nil {
		return nil, err
	}
	im := &importer{p: p, org: org, pr: pr, opts: opts, kinds: kinds, r: r, rep: rep, nodes: map[string]bool{}}
	if _, sp, err := orgProject(opts.SourceUnit.Owner); err == nil {
		im.srcPrj = sp
	}
	if target.Type == model.UnitRepo {
		if target.Repo != nil && target.Repo.Extra[extraKind] == kindWiki {
			return rep, nil
		}
		return rep, im.importRepo(ctx, target)
	}
	return rep, im.importProject(ctx)
}

// mutate performs a mutating call unless in dry-run mode.
func (im *importer) mutate(ctx context.Context, r request, out any) (bool, error) {
	if im.opts.DryRun {
		return false, nil
	}
	_, err := im.p.c.do(ctx, r, out)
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

// mapUser maps a source identity to the target using the user map.
func (im *importer) mapUser(unique, display string) string {
	for _, k := range []string{unique, strings.ToLower(unique), display} {
		if v, ok := im.opts.UserMap[k]; ok && k != "" {
			return v
		}
	}
	if unique != "" {
		return unique
	}
	return display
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
