package github

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"

	gh "github.com/google/go-github/v93/github"

	"github.com/bogware/bilge-pump/internal/guard"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/redact"
)

// repoSettingsFields are copied from the source repository on restore.
// Visibility, ownership and archival are deliberately excluded.
var repoSettingsFields = []string{
	"description", "homepage", "has_issues", "has_projects", "has_wiki", "has_discussions",
	"allow_squash_merge", "allow_merge_commit", "allow_rebase_merge", "allow_auto_merge",
	"delete_branch_on_merge", "allow_update_branch", "squash_merge_commit_title",
	"squash_merge_commit_message", "merge_commit_title", "merge_commit_message",
	"web_commit_signoff_required", "is_template", "allow_forking",
}

func (im *importer) doc(name string) (obj, error) {
	var o obj
	if err := im.r.Document(name, &o); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return o, nil
}

func (im *importer) repoSettings(ctx context.Context) error {
	src, err := im.doc("repository")
	if err != nil || src == nil {
		return err
	}
	patch := obj{}
	for _, f := range repoSettingsFields {
		if v, ok := src[f]; ok && v != nil {
			patch[f] = v
		}
	}
	if db := str(src, "default_branch"); db != "" {
		if ok, _ := im.a.exists(ctx, im.repoPath("branches", db), nil); ok {
			patch["default_branch"] = db
		}
	}
	err = im.send(ctx, http.MethodPatch, im.repoPath(), patch, nil)
	if _, ok := patch["allow_forking"]; ok && err != nil && statusOf(err) == http.StatusUnprocessableEntity &&
		strings.Contains(strings.ToLower(apiMessage(err)), "fork") {
		// The organization forbids forking private repositories, which
		// rejects the whole update: apply the rest.
		delete(patch, "allow_forking")
		im.manual("the source allowed forking, which the organization of %s/%s does not allow for private repositories", im.t.Owner, im.t.Name)
		err = im.send(ctx, http.MethodPatch, im.repoPath(), patch, nil)
	}
	if err != nil {
		return fmt.Errorf("updating repository settings: %w", err)
	}
	im.created(model.ArtifactSettings)
	if boolean(src, "archived") {
		im.manual("the source repository was archived; archive %s/%s after verifying the restore", im.t.Owner, im.t.Name)
	}
	if str(src, "visibility") != "" {
		im.manual("source visibility was %q; review the visibility of %s/%s", str(src, "visibility"), im.t.Owner, im.t.Name)
	}
	extra, err := im.doc("repository_settings")
	if err != nil || extra == nil {
		return err
	}
	if v, ok := extra["vulnerability_alerts"].(bool); ok && v {
		if err := im.send(ctx, http.MethodPut, im.repoPath("vulnerability-alerts"), nil, nil); err != nil {
			im.warn("enabling vulnerability alerts: %v", err)
		}
	}
	if asf := sub(extra, "automated_security_fixes"); asf != nil && boolean(asf, "enabled") {
		if err := im.send(ctx, http.MethodPut, im.repoPath("automated-security-fixes"), nil, nil); err != nil {
			im.warn("enabling automated security fixes: %v", err)
		}
	}
	if links, ok := extra["autolinks"].([]any); ok {
		existing := map[string]bool{}
		if list, err := im.a.listAll(ctx, im.repoPath("autolinks"), ""); err == nil {
			for _, l := range list {
				existing[str(l, "key_prefix")] = true
			}
		}
		for _, raw := range links {
			l, ok := raw.(map[string]any)
			if !ok || existing[str(l, "key_prefix")] {
				continue
			}
			body := obj{"key_prefix": l["key_prefix"], "url_template": l["url_template"]}
			if v, ok := l["is_alphanumeric"]; ok {
				body["is_alphanumeric"] = v
			}
			if err := im.send(ctx, http.MethodPost, im.repoPath("autolinks"), body, nil); err != nil {
				im.warn("autolink %s: %v", str(l, "key_prefix"), err)
			}
		}
	}
	if props, ok := extra["custom_properties"].([]any); ok && len(props) > 0 {
		if err := im.send(ctx, http.MethodPatch, im.repoPath("properties", "values"), obj{"properties": props}, nil); err != nil {
			im.warn("custom property values: %v", err)
		}
	}
	if pages := sub(extra, "pages"); pages != nil {
		im.manual("GitHub Pages was enabled (source %v, build type %s); re-enable Pages for %s/%s", pages["source"], str(pages, "build_type"), im.t.Owner, im.t.Name)
	}
	return nil
}

func (im *importer) repoTopics(ctx context.Context) error {
	t, err := im.doc("topics")
	if err != nil || t == nil {
		return err
	}
	names := strs(t, "names")
	if err := im.send(ctx, http.MethodPut, im.repoPath("topics"), obj{"names": names}, nil); err != nil {
		return err
	}
	im.created(model.ArtifactRepoTopics)
	return nil
}

func (im *importer) repoLabels(ctx context.Context) error {
	existing := map[string]bool{}
	if list, err := im.a.listAll(ctx, im.repoPath("labels"), ""); err == nil {
		for _, l := range list {
			existing[strings.ToLower(str(l, "name"))] = true
		}
	} else {
		return fmt.Errorf("listing target labels: %w", err)
	}
	labels, err := im.loadAll("labels")
	if err != nil {
		return err
	}
	for _, l := range labels {
		name := str(l, "name")
		body := obj{"name": name, "color": str(l, "color"), "description": str(l, "description")}
		if existing[strings.ToLower(name)] {
			delete(body, "name")
			body["new_name"] = name
			if err := im.send(ctx, http.MethodPatch, im.repoPath("labels", name), body, nil); err != nil {
				im.warn("label %q: %v", name, err)
			}
			im.skipped(model.ArtifactLabels)
			continue
		}
		if err := im.send(ctx, http.MethodPost, im.repoPath("labels"), body, nil); err != nil {
			im.warn("label %q: %v", name, err)
			im.skipped(model.ArtifactLabels)
			continue
		}
		im.created(model.ArtifactLabels)
	}
	byTitle := map[string]int64{}
	if list, err := im.a.listAll(ctx, withQuery(im.repoPath("milestones"), "state", "all"), ""); err == nil {
		for _, m := range list {
			byTitle[str(m, "title")] = num(m, "number")
		}
	}
	milestones, err := im.loadAll("milestones")
	if err != nil {
		return err
	}
	for _, m := range milestones {
		title := str(m, "title")
		if n, ok := byTitle[title]; ok {
			im.milestones[num(m, "number")] = n
			im.skipped(model.ArtifactLabels)
			continue
		}
		body := obj{"title": title, "state": str(m, "state"), "description": str(m, "description")}
		if d := str(m, "due_on"); d != "" {
			body["due_on"] = d
		}
		var out struct {
			Number int64 `json:"number"`
		}
		if err := im.send(ctx, http.MethodPost, im.repoPath("milestones"), body, &out); err != nil {
			im.warn("milestone %q: %v", title, err)
			continue
		}
		im.milestones[num(m, "number")] = out.Number
		im.created(model.ArtifactLabels)
	}
	return nil
}

// actionsSettingFailed reports a repository Actions setting that could not
// be copied. GitHub answers 409 when the organization's or enterprise's
// policy decides the setting, so the repository keeps the policy's value: a
// manual step, not an error. what describes the source's value.
func (im *importer) actionsSettingFailed(what string, err error, args ...any) {
	desc := fmt.Sprintf(what, args...)
	if statusOf(err) == http.StatusConflict {
		im.manual("the organization's Actions policy decides %s for %s/%s, so the source's value was not applied; change the policy if the repository needs it",
			desc, im.t.Owner, im.t.Name)
		return
	}
	im.warn("actions setting %s: %v", desc, err)
}

func (im *importer) repoPipelines(ctx context.Context) error {
	perms, err := im.doc("actions_permissions")
	if err != nil {
		return err
	}
	if perms != nil {
		if p := sub(perms, "permissions"); p != nil {
			body := obj{"enabled": p["enabled"]}
			if v := str(p, "allowed_actions"); v != "" {
				body["allowed_actions"] = v
			}
			if err := im.send(ctx, http.MethodPut, im.repoPath("actions", "permissions"), body, nil); err != nil {
				im.actionsSettingFailed("which actions may run (enabled: %v, allowed: %s)", err, p["enabled"], str(p, "allowed_actions"))
			}
		}
		if s := sub(perms, "selected_actions"); s != nil {
			if err := im.send(ctx, http.MethodPut, im.repoPath("actions", "permissions", "selected-actions"), s, nil); err != nil {
				im.actionsSettingFailed("the list of allowed actions", err)
			}
		}
		if wf := sub(perms, "workflow"); wf != nil {
			if err := im.send(ctx, http.MethodPut, im.repoPath("actions", "permissions", "workflow"), wf, nil); err != nil {
				im.actionsSettingFailed("workflow token permissions (default: %s, can approve pull requests: %v)", err,
					str(wf, "default_workflow_permissions"), wf["can_approve_pull_request_reviews"])
			}
		}
		if acc := sub(perms, "access"); acc != nil {
			if err := im.send(ctx, http.MethodPut, im.repoPath("actions", "permissions", "access"), obj{"access_level": acc["access_level"]}, nil); err != nil {
				im.actionsSettingFailed("access to its actions from other repositories (%s)", err, str(acc, "access_level"))
			}
		}
		im.created(model.ArtifactPipelines)
	}
	// Re-disable workflows that were disabled in the source.
	workflows, err := im.loadAll("workflows")
	if err != nil {
		return err
	}
	var disabled []obj
	for _, w := range workflows {
		if strings.HasPrefix(str(w, "state"), "disabled") {
			disabled = append(disabled, w)
		}
	}
	if len(disabled) == 0 {
		return nil
	}
	target, err := im.a.listAll(ctx, im.repoPath("actions", "workflows"), "workflows")
	if err != nil {
		return fmt.Errorf("listing target workflows: %w", err)
	}
	byPath := map[string]string{}
	for _, w := range target {
		byPath[str(w, "path")] = str(w, "id")
	}
	for _, w := range disabled {
		id, ok := byPath[str(w, "path")]
		if !ok {
			continue
		}
		if err := im.send(ctx, http.MethodPut, im.repoPath("actions", "workflows", id, "disable"), nil, nil); err != nil {
			im.warn("disabling workflow %s: %v", str(w, "path"), err)
		}
	}
	return nil
}

// upsertVariable creates or updates an Actions variable at base.
func (im *importer) upsertVariable(ctx context.Context, base string, body obj) error {
	err := im.send(ctx, http.MethodPost, base, body, nil)
	if st := statusOf(err); st == http.StatusConflict || st == http.StatusUnprocessableEntity {
		return im.send(ctx, http.MethodPatch, base+"/"+esc(str(body, "name")), body, nil)
	}
	return err
}

func (im *importer) repoVariables(ctx context.Context) error {
	vars, err := im.loadAll("actions_variables")
	if err != nil {
		return err
	}
	for _, v := range vars {
		if err := im.upsertVariable(ctx, im.repoPath("actions", "variables"), obj{"name": v["name"], "value": v["value"]}); err != nil {
			im.warn("variable %s: %v", str(v, "name"), err)
			im.skipped(model.ArtifactVariables)
			continue
		}
		im.created(model.ArtifactVariables)
	}
	return nil
}

// putPlaceholderSecret creates secret name under base (".../secrets") with a
// placeholder value, never overwriting an existing secret.
func (im *importer) putPlaceholderSecret(ctx context.Context, base, keyPath, name, label string, extra obj) error {
	if ok, err := im.a.exists(ctx, base+"/"+esc(name), nil); err != nil {
		return err
	} else if ok {
		im.skipped(model.ArtifactSecrets)
		im.warn("secret %s (%s) already exists in the target; left unchanged", name, label)
		return nil
	}
	if im.dry {
		im.created(model.ArtifactSecrets)
		im.rep.PlaceholderSecrets = append(im.rep.PlaceholderSecrets, label+": "+name)
		return nil
	}
	var key struct {
		KeyID string `json:"key_id"`
		Key   string `json:"key"`
	}
	if _, err := im.a.get(ctx, keyPath, &key); err != nil {
		return fmt.Errorf("getting public key: %w", err)
	}
	enc, err := sealSecret(key.Key, model.SecretPlaceholder(name))
	if err != nil {
		return err
	}
	body := obj{"encrypted_value": enc, "key_id": key.KeyID}
	for k, v := range extra {
		body[k] = v
	}
	if err := im.send(ctx, http.MethodPut, base+"/"+esc(name), body, nil); err != nil {
		return err
	}
	im.created(model.ArtifactSecrets)
	im.rep.PlaceholderSecrets = append(im.rep.PlaceholderSecrets, label+": "+name)
	return nil
}

func (im *importer) repoSecrets(ctx context.Context) error {
	secrets, err := im.loadAll("secrets")
	if err != nil {
		return err
	}
	for _, s := range secrets {
		scope := str(s, "scope")
		if scope == "" {
			scope = "actions"
		}
		label := fmt.Sprintf("repository %s/%s (%s)", im.t.Owner, im.t.Name, scope)
		if err := im.putPlaceholderSecret(ctx, im.repoPath(scope, "secrets"), im.repoPath(scope, "secrets", "public-key"), str(s, "name"), label, nil); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			im.warn("secret %s (%s): %v", str(s, "name"), scope, err)
			im.skipped(model.ArtifactSecrets)
		}
	}
	return nil
}

func (im *importer) userID(ctx context.Context, login string) (int64, bool) {
	var u struct {
		ID int64 `json:"id"`
	}
	ok, err := im.a.exists(ctx, esc("users", login), &u)
	return u.ID, ok && err == nil
}

func (im *importer) teamID(ctx context.Context, org, slug string) (int64, bool) {
	var t struct {
		ID int64 `json:"id"`
	}
	ok, err := im.a.exists(ctx, esc("orgs", org, "teams", slug), &t)
	return t.ID, ok && err == nil
}

func (im *importer) repoEnvironments(ctx context.Context) error {
	var envs []obj
	if err := im.r.Document("environments", &envs); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, e := range envs {
		name := str(e, "name")
		body := obj{}
		var reviewers []obj
		for _, rule := range arr(e, "protection_rules") {
			switch str(rule, "type") {
			case "wait_timer":
				body["wait_timer"] = rule["wait_timer"]
			case "required_reviewers":
				if v, ok := rule["prevent_self_review"]; ok {
					body["prevent_self_review"] = v
				}
				for _, rv := range arr(rule, "reviewers") {
					r := sub(rv, "reviewer")
					switch str(rv, "type") {
					case "User":
						login := im.mapUser(str(r, "login"))
						if id, ok := im.userID(ctx, login); ok {
							reviewers = append(reviewers, obj{"type": "User", "id": id})
						} else {
							im.warn("environment %s: reviewer %s not found in target", name, login)
						}
					case "Team":
						if id, ok := im.teamID(ctx, im.t.Owner, str(r, "slug")); ok {
							reviewers = append(reviewers, obj{"type": "Team", "id": id})
						} else {
							im.warn("environment %s: reviewer team %s not found in target", name, str(r, "slug"))
						}
					}
				}
			}
		}
		if len(reviewers) > 0 {
			body["reviewers"] = reviewers
		}
		if dbp := sub(e, "deployment_branch_policy"); dbp != nil {
			body["deployment_branch_policy"] = obj{"protected_branches": dbp["protected_branches"], "custom_branch_policies": dbp["custom_branch_policies"]}
		} else {
			body["deployment_branch_policy"] = nil
		}
		if err := im.send(ctx, http.MethodPut, im.repoPath("environments", name), body, nil); err != nil {
			im.warn("environment %s: %v", name, err)
			im.skipped(model.ArtifactEnvironments)
			continue
		}
		im.created(model.ArtifactEnvironments)
		if pols, ok := e["bilge_pump_deployment_branch_policies"].([]any); ok {
			for _, raw := range pols {
				pol, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				pb := obj{"name": pol["name"]}
				if t := str(pol, "type"); t != "" {
					pb["type"] = t
				}
				if err := im.send(ctx, http.MethodPost, im.repoPath("environments", name, "deployment-branch-policies"), pb, nil); err != nil && statusOf(err) != http.StatusUnprocessableEntity {
					im.warn("environment %s branch policy %s: %v", name, str(pol, "name"), err)
				}
			}
		}
	}
	vars, err := im.loadAll("environment_variables")
	if err != nil {
		return err
	}
	for _, v := range vars {
		env := str(v, "environment")
		if err := im.upsertVariable(ctx, im.repoPath("environments", env, "variables"), obj{"name": v["name"], "value": v["value"]}); err != nil {
			im.warn("environment %s variable %s: %v", env, str(v, "name"), err)
		}
	}
	secs, err := im.loadAll("environment_secrets")
	if err != nil {
		return err
	}
	for _, s := range secs {
		env := str(s, "environment")
		label := fmt.Sprintf("environment %s of %s/%s", env, im.t.Owner, im.t.Name)
		if err := im.putPlaceholderSecret(ctx, im.repoPath("environments", env, "secrets"), im.repoPath("environments", env, "secrets", "public-key"), str(s, "name"), label, nil); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			im.warn("environment %s secret %s: %v", env, str(s, "name"), err)
		}
	}
	return nil
}

func (im *importer) repoReleases(ctx context.Context) error {
	existing := map[string]bool{}
	if list, err := im.a.listAll(ctx, im.repoPath("releases"), ""); err == nil {
		for _, r := range list {
			existing[str(r, "tag_name")] = true
		}
	} else {
		return fmt.Errorf("listing target releases: %w", err)
	}
	rels, err := im.loadAll("releases")
	if err != nil {
		return err
	}
	sort.SliceStable(rels, func(i, j int) bool { return str(rels[i], "created_at") < str(rels[j], "created_at") })
	for _, r := range rels {
		tag := str(r, "tag_name")
		if existing[tag] {
			im.skipped(model.ArtifactReleases)
			continue
		}
		body := obj{
			"tag_name":   tag,
			"name":       str(r, "name"),
			"body":       im.header(str(r, "author", "login"), str(r, "created_at")) + im.neutralize(str(r, "body")),
			"draft":      boolean(r, "draft"),
			"prerelease": boolean(r, "prerelease"),
		}
		if tc := str(r, "target_commitish"); tc != "" {
			body["target_commitish"] = tc
		}
		var out struct {
			ID int64 `json:"id"`
		}
		if err := im.send(ctx, http.MethodPost, im.repoPath("releases"), body, &out); err != nil {
			im.warn("release %s: %v", tag, err)
			im.skipped(model.ArtifactReleases)
			continue
		}
		im.created(model.ArtifactReleases)
		if !im.kind.Has(model.ArtifactReleaseAssets) {
			continue
		}
		for _, asset := range arr(r, "assets") {
			p := str(asset, "bilge_pump_attachment")
			if p == "" {
				im.skipped(model.ArtifactReleaseAssets)
				continue
			}
			if err := im.uploadAsset(ctx, out.ID, asset, p); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				im.warn("release %s asset %s: %v", tag, str(asset, "name"), err)
				im.skipped(model.ArtifactReleaseAssets)
				continue
			}
			im.created(model.ArtifactReleaseAssets)
		}
	}
	return nil
}

func (im *importer) uploadAsset(ctx context.Context, releaseID int64, asset obj, path string) error {
	if im.dry {
		return nil
	}
	rc, err := im.r.Attachment(path)
	if err != nil {
		return err
	}
	defer rc.Close()
	tmp, err := os.CreateTemp("", "bilge-pump-asset-*")
	if err != nil {
		return err
	}
	defer func() { tmp.Close(); os.Remove(tmp.Name()) }()
	if _, err := io.Copy(tmp, rc); err != nil {
		return err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return err
	}
	opts := &gh.UploadOptions{Name: str(asset, "name"), Label: str(asset, "label")}
	_, _, err = im.a.gh.Repositories.UploadReleaseAsset(ctx, im.t.Owner, im.t.Name, releaseID, opts, tmp)
	return im.a.wrap(err, http.MethodPost, "release asset upload")
}

func (im *importer) repoCommitComments(ctx context.Context) error {
	comments, err := im.loadAll("commit_comments")
	if err != nil {
		return err
	}
	for _, c := range comments {
		body := obj{"body": im.header(str(c, "user", "login"), str(c, "created_at")) + im.neutralize(str(c, "body"))}
		if p := str(c, "path"); p != "" {
			body["path"] = p
			if pos := c["position"]; pos != nil {
				body["position"] = pos
			}
		}
		if err := im.send(ctx, http.MethodPost, im.repoPath("commits", str(c, "commit_id"), "comments"), body, nil); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			im.skipped(model.ArtifactCommitComments)
			continue
		}
		im.created(model.ArtifactCommitComments)
	}
	return nil
}

// restoreHooks recreates webhooks inactive with a placeholder secret.
func (im *importer) restoreHooks(ctx context.Context, base, label string) error {
	existing := map[string]bool{}
	if list, err := im.a.listAll(ctx, base, ""); err == nil {
		for _, h := range list {
			existing[str(h, "config", "url")] = true
		}
	} else {
		return fmt.Errorf("listing target webhooks: %w", err)
	}
	hooks, err := im.loadAll("webhooks")
	if err != nil {
		return err
	}
	for _, h := range hooks {
		cfg := sub(h, "config")
		u := str(cfg, "url")
		if u == "" || existing[u] {
			im.skipped(model.ArtifactWebhooks)
			continue
		}
		newCfg := obj{"url": u, "content_type": str(cfg, "content_type"), "insecure_ssl": str(cfg, "insecure_ssl")}
		if newCfg["content_type"] == "" {
			newCfg["content_type"] = "json"
		}
		if newCfg["insecure_ssl"] == "" {
			newCfg["insecure_ssl"] = "0"
		}
		hadSecret := boolean(cfg, "bilge_pump_secret_redacted")
		if hadSecret {
			newCfg["secret"] = model.SecretPlaceholder("WEBHOOK_SECRET")
		}
		body := obj{"name": "web", "active": false, "events": h["events"], "config": newCfg}
		if err := im.send(ctx, http.MethodPost, base, body, nil); err != nil {
			im.warn("webhook %s: %v", redact.URL(u), err)
			im.skipped(model.ArtifactWebhooks)
			continue
		}
		im.created(model.ArtifactWebhooks)
		msg := fmt.Sprintf("webhook %s on %s was recreated inactive", redact.URL(u), label)
		if hadSecret {
			msg += " with a placeholder secret; set the real secret"
		}
		im.manual("%s, then activate it", msg)
	}
	return nil
}

func (im *importer) repoWebhooks(ctx context.Context) error {
	return im.restoreHooks(ctx, im.repoPath("hooks"), im.t.Owner+"/"+im.t.Name)
}

func (im *importer) repoDeployKeys(ctx context.Context) error {
	keys, err := im.loadAll("deploy_keys")
	if err != nil {
		return err
	}
	for _, k := range keys {
		body := obj{"title": str(k, "title"), "key": str(k, "key"), "read_only": true}
		if err := im.send(ctx, http.MethodPost, im.repoPath("keys"), body, nil); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			im.skipped(model.ArtifactDeployKeys)
			im.manual("deploy key %q could not be added (%s); deploy keys must be unique per host — generate a new key pair if needed", str(k, "title"), skipReason(err))
			continue
		}
		im.created(model.ArtifactDeployKeys)
		if !boolean(k, "read_only") {
			im.manual("deploy key %q was restored read-only; grant write access manually if required", str(k, "title"))
		}
	}
	return nil
}

// apiPermission maps role names to the values accepted by the
// collaborator / team repository APIs.
func apiPermission(role string) string {
	switch strings.ToLower(role) {
	case "read", "pull":
		return "pull"
	case "write", "push":
		return "push"
	case "":
		return "pull"
	}
	return role // triage, maintain, admin or a custom role
}

// highestPermission derives the role from a permissions map.
func highestPermission(o obj) string {
	if r := str(o, "role_name"); r != "" {
		return r
	}
	p := sub(o, "permissions")
	for _, r := range []string{"admin", "maintain", "push", "triage", "pull"} {
		if boolean(p, r) {
			return r
		}
	}
	return "pull"
}

func (im *importer) repoPermissions(ctx context.Context) error {
	collabs, err := im.loadAll("collaborators")
	if err != nil {
		return err
	}
	for _, c := range collabs {
		src := str(c, "login")
		if src == "" || strings.EqualFold(im.mapUser(src), im.t.Owner) {
			continue
		}
		perm := apiPermission(highestPermission(c))
		login, ok := im.involve(src)
		if !ok {
			// Adding a collaborator invites (and notifies) them.
			im.skipped(model.ArtifactPermissions)
			im.manual("grant %s %q access to %s/%s (not invited automatically: map the user in the user map, or enable user notifications)", src, perm, im.t.Owner, im.t.Name)
			continue
		}
		if err := im.send(ctx, http.MethodPut, im.repoPath("collaborators", login), obj{"permission": perm}, nil); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			im.skipped(model.ArtifactPermissions)
			im.manual("grant %s %q access to %s/%s (%s)", login, perm, im.t.Owner, im.t.Name, skipReason(err))
			continue
		}
		im.created(model.ArtifactPermissions)
	}
	teams, err := im.loadAll("teams")
	if err != nil {
		return err
	}
	for _, t := range teams {
		slug := str(t, "slug")
		perm := apiPermission(highestPermission(t))
		if _, ok := im.teamID(ctx, im.t.Owner, slug); !ok {
			im.skipped(model.ArtifactPermissions)
			im.manual("team %q does not exist in %s; restore the organization unit first, then grant it %q on %s", slug, im.t.Owner, perm, im.t.Name)
			continue
		}
		if err := im.send(ctx, http.MethodPut, esc("orgs", im.t.Owner, "teams", slug, "repos", im.t.Owner, im.t.Name), obj{"permission": perm}, nil); err != nil {
			im.skipped(model.ArtifactPermissions)
			if errors.Is(err, guard.ErrDenied) {
				// Team grants change the organization's team, which bilge-pump
				// may only do in organizations it created or adopted.
				im.manual("grant team %s %q access to %s/%s (bilge-pump does not change teams of organizations it did not create)", slug, perm, im.t.Owner, im.t.Name)
				continue
			}
			im.warn("team %s permission: %v", slug, err)
			continue
		}
		im.created(model.ArtifactPermissions)
	}
	invites, err := im.loadAll("invitations")
	if err != nil {
		return err
	}
	for _, inv := range invites {
		im.manual("pending invitation for %s (%s) was not recreated", str(inv, "invitee", "login"), str(inv, "permissions"))
	}
	return nil
}

func (im *importer) repoBranchPolicies(ctx context.Context) error {
	prots, err := im.loadAll("branch_protection")
	if err != nil {
		return err
	}
	for _, p := range prots {
		branch := str(p, "branch")
		src := sub(p, "protection")
		req := protectionRequest(src, im.mapUser)
		err := im.send(ctx, http.MethodPut, im.repoPath("branches", branch, "protection"), req, nil)
		if statusOf(err) == http.StatusUnprocessableEntity && req["restrictions"] != nil {
			req["restrictions"] = nil
			err = im.send(ctx, http.MethodPut, im.repoPath("branches", branch, "protection"), req, nil)
			if err == nil {
				im.manual("push restrictions of branch %s were dropped (only organization repositories support them)", branch)
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			im.warn("branch protection %s: %v", branch, err)
			im.skipped(model.ArtifactBranchPolicies)
			continue
		}
		if rs := sub(src, "required_signatures"); rs != nil && boolean(rs, "enabled") {
			if err := im.send(ctx, http.MethodPost, im.repoPath("branches", branch, "protection", "required_signatures"), nil, nil); err != nil {
				im.warn("required signatures on %s: %v", branch, err)
			}
		}
		im.created(model.ArtifactBranchPolicies)
	}
	return im.restoreRulesets(ctx, im.repoPath("rulesets"))
}

// restoreRulesets recreates rulesets (skipping ones with the same name).
func (im *importer) restoreRulesets(ctx context.Context, base string) error {
	rulesets, err := im.loadAll("rulesets")
	if err != nil || len(rulesets) == 0 {
		return err
	}
	existing := map[string]bool{}
	if list, err := im.a.listAll(ctx, base, ""); err == nil {
		for _, r := range list {
			existing[str(r, "name")] = true
		}
	}
	for _, r := range rulesets {
		name := str(r, "name")
		if existing[name] || (str(r, "source_type") == "Organization" && strings.HasPrefix(base, "repos/")) {
			im.skipped(model.ArtifactBranchPolicies)
			continue
		}
		body, dropped := portableRuleset(r)
		if err := im.send(ctx, http.MethodPost, base, body, nil); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			im.warn("ruleset %q: %v", name, err)
			im.skipped(model.ArtifactBranchPolicies)
			continue
		}
		im.created(model.ArtifactBranchPolicies)
		if len(dropped) > 0 {
			im.manual("ruleset %q: re-add %s (identifiers differ between organizations)", name, strings.Join(dropped, ", "))
		}
	}
	return nil
}
