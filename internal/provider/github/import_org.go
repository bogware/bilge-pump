package github

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/bogware/bilge-pump/internal/model"
)

// orgSettingsFields are copied to the target organization.
var orgSettingsFields = []string{
	"description", "blog", "location", "company", "default_repository_permission",
	"members_can_create_repositories", "members_can_create_public_repositories",
	"members_can_create_private_repositories", "members_can_create_internal_repositories",
	"members_can_fork_private_repositories", "web_commit_signoff_required",
	"has_organization_projects", "has_repository_projects",
	"members_can_create_pages", "members_can_create_public_pages", "members_can_create_private_pages",
}

func (im *importer) orgPath(parts ...string) string {
	return esc(append([]string{"orgs", im.t.Owner}, parts...)...)
}

func (im *importer) org(ctx context.Context) error {
	steps := []struct {
		kind model.ArtifactKind
		fn   func(context.Context) error
	}{
		{model.ArtifactSettings, im.orgSettings},
		{model.ArtifactTeams, im.orgTeams},
		{model.ArtifactPermissions, im.orgPermissions},
		{model.ArtifactSecrets, im.orgSecrets},
		{model.ArtifactVariables, im.orgVariables},
		{model.ArtifactWebhooks, func(ctx context.Context) error {
			return im.restoreHooks(ctx, im.orgPath("hooks"), "organization "+im.t.Owner)
		}},
		{model.ArtifactBranchPolicies, func(ctx context.Context) error { return im.restoreRulesets(ctx, im.orgPath("rulesets")) }},
		{model.ArtifactProjects, im.orgProjects},
	}
	for _, s := range steps {
		if err := im.step(ctx, s.kind, s.fn); err != nil {
			return err
		}
	}
	im.notRestorable()
	return nil
}

func (im *importer) orgSettings(ctx context.Context) error {
	src, err := im.doc("organization")
	if err != nil || src == nil {
		return err
	}
	patch := obj{}
	for _, f := range orgSettingsFields {
		if v, ok := src[f]; ok && v != nil {
			patch[f] = v
		}
	}
	if err := im.send(ctx, http.MethodPatch, im.orgPath(), patch, nil); err != nil {
		return fmt.Errorf("updating organization settings: %w", err)
	}
	im.created(model.ArtifactSettings)
	settings, err := im.doc("organization_settings")
	if err != nil || settings == nil {
		return err
	}
	if p := sub(settings, "actions_permissions"); p != nil {
		body := obj{"enabled_repositories": p["enabled_repositories"]}
		if v := str(p, "allowed_actions"); v != "" {
			body["allowed_actions"] = v
		}
		if err := im.send(ctx, http.MethodPut, im.orgPath("actions", "permissions"), body, nil); err != nil {
			im.warn("organization actions permissions: %v", err)
		}
	}
	if wf := sub(settings, "actions_workflow_permissions"); wf != nil {
		if err := im.send(ctx, http.MethodPut, im.orgPath("actions", "permissions", "workflow"), wf, nil); err != nil {
			im.warn("organization workflow permissions: %v", err)
		}
	}
	if props, ok := settings["custom_properties_schema"].([]any); ok && len(props) > 0 {
		if err := im.send(ctx, http.MethodPatch, im.orgPath("properties", "schema"), obj{"properties": props}, nil); err != nil {
			im.warn("custom properties schema: %v", err)
		}
	}
	if roles, ok := settings["custom_repository_roles"].([]any); ok {
		existing := map[string]bool{}
		if list, err := im.a.listAll(ctx, im.orgPath("custom-repository-roles"), "custom_roles"); err == nil {
			for _, r := range list {
				existing[str(r, "name")] = true
			}
		}
		for _, raw := range roles {
			r, ok := raw.(map[string]any)
			if !ok || existing[str(r, "name")] {
				continue
			}
			body := obj{"name": r["name"], "description": r["description"], "base_role": r["base_role"], "permissions": r["permissions"]}
			if err := im.send(ctx, http.MethodPost, im.orgPath("custom-repository-roles"), body, nil); err != nil {
				im.warn("custom repository role %s: %v", str(r, "name"), err)
			}
		}
	}
	if types, ok := settings["issue_types"].([]any); ok {
		existing := map[string]bool{}
		if list, err := im.a.listAll(ctx, im.orgPath("issue-types"), ""); err == nil {
			for _, t := range list {
				existing[strings.ToLower(str(t, "name"))] = true
			}
		}
		for _, raw := range types {
			t, ok := raw.(map[string]any)
			if !ok || existing[strings.ToLower(str(t, "name"))] {
				continue
			}
			body := obj{"name": t["name"], "description": t["description"], "is_enabled": t["is_enabled"]}
			if c := str(t, "color"); c != "" {
				body["color"] = c
			}
			if err := im.send(ctx, http.MethodPost, im.orgPath("issue-types"), body, nil); err != nil {
				im.warn("issue type %s: %v", str(t, "name"), err)
			}
		}
	}
	return nil
}

func (im *importer) isOrgMember(ctx context.Context, login string) bool {
	ok, err := im.a.exists(ctx, im.orgPath("members", login), nil)
	return ok && err == nil
}

func (im *importer) orgTeams(ctx context.Context) error {
	teams, err := im.loadAll("teams")
	if err != nil {
		return err
	}
	existing := map[string]int64{}
	list, err := im.a.listAll(ctx, im.orgPath("teams"), "")
	if err != nil {
		return fmt.Errorf("listing target teams: %w", err)
	}
	for _, t := range list {
		existing[str(t, "slug")] = num(t, "id")
	}
	// Parents first.
	depth := func(t obj) int {
		d := 0
		for p := sub(t, "parent"); p != nil && d < 10; d++ {
			p = sub(p, "parent")
		}
		return d
	}
	sort.SliceStable(teams, func(i, j int) bool { return depth(teams[i]) < depth(teams[j]) })
	for _, t := range teams {
		slug := str(t, "slug")
		if _, ok := existing[slug]; ok {
			im.skipped(model.ArtifactTeams)
			continue
		}
		body := obj{"name": t["name"], "description": t["description"], "privacy": t["privacy"]}
		if ns := str(t, "notification_setting"); ns != "" {
			body["notification_setting"] = ns
		}
		if parent := sub(t, "parent"); parent != nil {
			if id, ok := existing[str(parent, "slug")]; ok {
				body["parent_team_id"] = id
			}
		}
		var out struct {
			ID   int64  `json:"id"`
			Slug string `json:"slug"`
		}
		if err := im.send(ctx, http.MethodPost, im.orgPath("teams"), body, &out); err != nil {
			im.warn("team %s: %v", slug, err)
			im.skipped(model.ArtifactTeams)
			continue
		}
		existing[slug] = out.ID
		im.created(model.ArtifactTeams)
	}
	members, err := im.loadAll("team_members")
	if err != nil {
		return err
	}
	notMember := map[string]bool{}
	for _, m := range members {
		src := str(m, "login")
		if src == "" {
			continue
		}
		login, ok := im.involve(src)
		if !ok {
			// Adding someone to a team notifies them.
			im.manual("add %s to team %s (not added automatically: map the user in the user map, or enable user notifications)", src, str(m, "team"))
			continue
		}
		if !im.isOrgMember(ctx, login) {
			// Adding a non-member to a team would send an org invitation:
			// leave that decision to an administrator.
			if !notMember[login] {
				notMember[login] = true
				im.manual("%s is not a member of %s; invite them, then add them to team %s", login, im.t.Owner, str(m, "team"))
			}
			continue
		}
		if err := im.send(ctx, http.MethodPut, im.orgPath("teams", str(m, "team"), "memberships", login), obj{"role": str(m, "role")}, nil); err != nil {
			im.warn("adding %s to team %s: %v", login, str(m, "team"), err)
		}
	}
	repos, err := im.loadAll("team_repos")
	if err != nil {
		return err
	}
	for _, r := range repos {
		name := str(r, "name")
		perm := apiPermission(highestPermission(r))
		err := im.send(ctx, http.MethodPut, im.orgPath("teams", str(r, "team"), "repos", im.t.Owner, name), obj{"permission": perm}, nil)
		if isNotFound(err) {
			im.manual("team %s: repository %s not found in %s; restore repositories first and re-run the organization restore", str(r, "team"), name, im.t.Owner)
			continue
		}
		if err != nil {
			im.warn("team %s permission on %s: %v", str(r, "team"), name, err)
		}
	}
	return nil
}

func (im *importer) orgPermissions(ctx context.Context) error {
	members, err := im.loadAll("members")
	if err != nil {
		return err
	}
	for _, m := range members {
		login := im.mapUser(str(m, "login"))
		if login == "" {
			continue
		}
		if im.isOrgMember(ctx, login) {
			im.skipped(model.ArtifactPermissions)
			continue
		}
		im.manual("invite %s to organization %s with role %s", login, im.t.Owner, str(m, "role"))
	}
	if outside, err := im.loadAll("outside_collaborators"); err == nil && len(outside) > 0 {
		im.manual("%d outside collaborators are restored per repository (restore repository permissions)", len(outside))
	}
	return nil
}

// repoIDs resolves repository names in the target org to IDs.
func (im *importer) repoIDs(ctx context.Context, names []string) []int64 {
	ids := []int64{}
	for _, n := range names {
		var r struct {
			ID int64 `json:"id"`
		}
		if ok, _ := im.a.exists(ctx, esc("repos", im.t.Owner, n), &r); ok {
			ids = append(ids, r.ID)
		} else {
			im.warn("repository %s/%s not found; not added to selected repositories", im.t.Owner, n)
		}
	}
	return ids
}

func (im *importer) orgSecrets(ctx context.Context) error {
	secrets, err := im.loadAll("secrets")
	if err != nil {
		return err
	}
	for _, s := range secrets {
		scope := str(s, "scope")
		if scope == "" {
			scope = "actions"
		}
		vis := str(s, "visibility")
		if vis == "" {
			vis = "private"
		}
		extra := obj{"visibility": vis}
		if vis == "selected" {
			extra["selected_repository_ids"] = im.repoIDs(ctx, strs(s, "selected_repositories"))
		}
		label := fmt.Sprintf("organization %s (%s)", im.t.Owner, scope)
		if err := im.putPlaceholderSecret(ctx, im.orgPath(scope, "secrets"), im.orgPath(scope, "secrets", "public-key"), str(s, "name"), label, extra); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			im.warn("organization secret %s (%s): %v", str(s, "name"), scope, err)
			im.skipped(model.ArtifactSecrets)
		}
	}
	return nil
}

func (im *importer) orgVariables(ctx context.Context) error {
	vars, err := im.loadAll("actions_variables")
	if err != nil {
		return err
	}
	for _, v := range vars {
		body := obj{"name": v["name"], "value": v["value"], "visibility": v["visibility"]}
		if str(v, "visibility") == "selected" {
			body["selected_repository_ids"] = im.repoIDs(ctx, strs(v, "selected_repositories"))
		}
		if err := im.upsertVariable(ctx, im.orgPath("actions", "variables"), body); err != nil {
			im.warn("organization variable %s: %v", str(v, "name"), err)
			im.skipped(model.ArtifactVariables)
			continue
		}
		im.created(model.ArtifactVariables)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Gists
// ---------------------------------------------------------------------------

func (im *importer) gist(ctx context.Context) error {
	if !im.kind.Has(model.ArtifactSettings) && !im.kind.Has(model.ArtifactGists) {
		return nil
	}
	kind := model.ArtifactSettings
	if !im.kind.Has(kind) {
		kind = model.ArtifactGists
	}
	g, err := im.doc("gist")
	if err != nil || g == nil {
		return err
	}
	id := im.t.Name
	if err := im.send(ctx, http.MethodPatch, esc("gists", id), obj{"description": str(g, "description")}, nil); err != nil {
		im.warn("gist description: %v", err)
	} else {
		im.created(kind)
	}
	comments, err := im.loadAll("gist_comments")
	if err != nil {
		return err
	}
	for _, c := range comments {
		body := im.header(str(c, "user", "login"), str(c, "created_at")) + im.neutralize(str(c, "body"))
		if err := im.send(ctx, http.MethodPost, esc("gists", id, "comments"), obj{"body": body}, nil); err != nil {
			im.warn("gist comment: %v", err)
			continue
		}
		im.created(kind)
	}
	// Remove the placeholder file once history has been pushed.
	if err := im.send(ctx, http.MethodPatch, esc("gists", id), obj{"files": obj{"bilge-pump-restore-placeholder.md": nil}}, nil); err != nil && !isNotFound(err) && statusOf(err) != http.StatusUnprocessableEntity {
		im.warn("removing gist placeholder file: %v", err)
	}
	return nil
}
