package github

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/bogware/bilge-pump/internal/model"
)

// auditLogWindow bounds the organization audit log export.
const (
	auditLogWindow    = 90 * 24 * time.Hour
	auditLogMaxEvents = 100000
)

var packageTypes = []string{"npm", "maven", "rubygems", "docker", "nuget", "container"}

func (x *exporter) orgPath(parts ...string) string {
	return esc(append([]string{"orgs", x.u.Owner}, parts...)...)
}

func (x *exporter) org(ctx context.Context) error {
	steps := []struct {
		kind model.ArtifactKind
		fn   func(context.Context) error
	}{
		{model.ArtifactSettings, x.orgSettings},
		{model.ArtifactTeams, x.orgTeams},
		{model.ArtifactPermissions, x.orgPermissions},
		{model.ArtifactSecrets, x.orgSecrets},
		{model.ArtifactVariables, x.orgVariables},
		{model.ArtifactWebhooks, x.orgWebhooks},
		{model.ArtifactBranchPolicies, x.orgRulesets},
		{model.ArtifactProjects, x.orgProjects},
		{model.ArtifactAuditLog, x.orgAuditLog},
		{model.ArtifactSecurity, x.orgSecurity},
		{model.ArtifactPackages, x.orgPackages},
	}
	for _, s := range steps {
		fn := s.fn
		if err := x.step(ctx, s.kind, func() error { return fn(ctx) }); err != nil {
			return err
		}
	}
	return nil
}

func (x *exporter) getObj(ctx context.Context, p string) (obj, error) {
	var raw json.RawMessage
	if _, err := x.a.get(ctx, p, &raw); err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return obj{}, nil
	}
	return decodeObj(raw)
}

func (x *exporter) orgSettings(ctx context.Context) error {
	o, err := x.getObj(ctx, x.orgPath())
	if err != nil {
		return err
	}
	if err := x.w.Document(model.ArtifactSettings, "organization", o); err != nil {
		return err
	}
	settings := obj{}
	parts := []struct{ key, path, wrap string }{
		{"actions_permissions", x.orgPath("actions", "permissions"), ""},
		{"actions_workflow_permissions", x.orgPath("actions", "permissions", "workflow"), ""},
		{"custom_properties_schema", x.orgPath("properties", "schema"), ""},
		{"custom_repository_roles", x.orgPath("custom-repository-roles"), "custom_roles"},
		{"issue_types", x.orgPath("issue-types"), ""},
	}
	for _, part := range parts {
		if err := x.optional(ctx, "organization "+part.key, func() error {
			var raw json.RawMessage
			if _, err := x.a.get(ctx, part.path, &raw); err != nil {
				return err
			}
			if part.wrap != "" {
				items, err := extractItems(raw, part.wrap)
				if err != nil {
					return err
				}
				settings[part.key] = items
				return nil
			}
			settings[part.key] = raw
			return nil
		}); err != nil {
			return err
		}
	}
	return x.w.Document(model.ArtifactSettings, "organization_settings", settings)
}

func (x *exporter) orgTeams(ctx context.Context) error {
	teams, err := x.a.listAll(ctx, x.orgPath("teams"), "")
	if err != nil {
		return err
	}
	if err := x.writeAll(model.ArtifactTeams, "teams", teams); err != nil {
		return err
	}
	members, err := x.w.Records(model.ArtifactTeams, "team_members")
	if err != nil {
		return err
	}
	defer members.Close()
	repos, err := x.w.Records(model.ArtifactTeams, "team_repos")
	if err != nil {
		return err
	}
	defer repos.Close()
	for _, t := range teams {
		slug := str(t, "slug")
		for _, role := range []string{"maintainer", "member"} {
			if err := x.optional(ctx, "members of team "+slug, func() error {
				return x.a.list(ctx, withQuery(x.orgPath("teams", slug, "members"), "role", role), "", func(raw json.RawMessage) error {
					m, err := decodeObj(raw)
					if err != nil {
						return err
					}
					return members.Write(obj{"team": slug, "login": m["login"], "id": m["id"], "role": role})
				})
			}); err != nil {
				return err
			}
		}
		if err := x.optional(ctx, "repositories of team "+slug, func() error {
			return x.a.list(ctx, x.orgPath("teams", slug, "repos"), "", func(raw json.RawMessage) error {
				r, err := decodeObj(raw)
				if err != nil {
					return err
				}
				return repos.Write(obj{"team": slug, "repository": r["full_name"], "name": r["name"], "role_name": r["role_name"], "permissions": r["permissions"]})
			})
		}); err != nil {
			return err
		}
	}
	if err := members.Close(); err != nil {
		return err
	}
	return repos.Close()
}

func (x *exporter) orgPermissions(ctx context.Context) error {
	var recs []obj
	for _, role := range []string{"admin", "member"} {
		list, err := x.a.listAll(ctx, withQuery(x.orgPath("members"), "role", role), "")
		if err != nil {
			return err
		}
		for _, m := range list {
			recs = append(recs, obj{"login": m["login"], "id": m["id"], "type": m["type"], "role": role})
		}
	}
	if err := x.writeAll(model.ArtifactPermissions, "members", recs); err != nil {
		return err
	}
	if err := x.optional(ctx, "outside collaborators", func() error {
		_, err := x.stream(ctx, model.ArtifactPermissions, "outside_collaborators", x.orgPath("outside_collaborators"), "", nil)
		return err
	}); err != nil {
		return err
	}
	return x.optional(ctx, "pending invitations", func() error {
		_, err := x.stream(ctx, model.ArtifactPermissions, "invitations", x.orgPath("invitations"), "", nil)
		return err
	})
}

// selectedRepos returns full names of repositories selected for an org
// secret or variable with "selected" visibility.
func (x *exporter) selectedRepos(ctx context.Context, p string) ([]string, error) {
	list, err := x.a.listAll(ctx, p, "repositories")
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(list))
	for _, r := range list {
		out = append(out, str(r, "name"))
	}
	return out, nil
}

func (x *exporter) orgSecrets(ctx context.Context) error {
	var recs []obj
	ok := 0
	var lastErr error
	for _, scope := range secretScopes {
		list, err := x.a.listAll(ctx, x.orgPath(scope, "secrets"), "secrets")
		if err != nil {
			if !skippable(err) {
				return err
			}
			lastErr = err
			x.w.Warn("organization %s secret names not captured: %s", scope, skipReason(err))
			continue
		}
		ok++
		for _, s := range list {
			r := secretRecord(s, scope, "")
			if str(s, "visibility") == "selected" {
				name := str(s, "name")
				if err := x.optional(ctx, "selected repositories of secret "+name, func() error {
					repos, err := x.selectedRepos(ctx, x.orgPath(scope, "secrets", name, "repositories"))
					r["selected_repositories"] = repos
					return err
				}); err != nil {
					return err
				}
			}
			recs = append(recs, r)
		}
	}
	if ok == 0 && lastErr != nil {
		return lastErr
	}
	return x.writeAll(model.ArtifactSecrets, "secrets", recs)
}

func (x *exporter) orgVariables(ctx context.Context) error {
	list, err := x.a.listAll(ctx, x.orgPath("actions", "variables"), "variables")
	if err != nil {
		return err
	}
	for _, v := range list {
		if str(v, "visibility") == "selected" {
			name := str(v, "name")
			if err := x.optional(ctx, "selected repositories of variable "+name, func() error {
				repos, err := x.selectedRepos(ctx, x.orgPath("actions", "variables", name, "repositories"))
				v["selected_repositories"] = repos
				return err
			}); err != nil {
				return err
			}
		}
	}
	return x.writeAll(model.ArtifactVariables, "actions_variables", list)
}

func (x *exporter) orgWebhooks(ctx context.Context) error {
	_, err := x.stream(ctx, model.ArtifactWebhooks, "webhooks", x.orgPath("hooks"), "", stripHookSecret)
	return err
}

func (x *exporter) orgRulesets(ctx context.Context) error {
	return x.rulesets(ctx, x.orgPath("rulesets"), x.orgPath("rulesets"))
}

func (x *exporter) orgAuditLog(ctx context.Context) error {
	since := x.p.clk.Now().Add(-auditLogWindow).UTC().Format("2006-01-02")
	count := 0
	_, err := x.stream(ctx, model.ArtifactAuditLog, "audit_log", withQuery(x.orgPath("audit-log"), "phrase", "created:>="+since, "include", "all", "order", "asc"), "", func(o obj) (obj, error) {
		count++
		if count > auditLogMaxEvents {
			return nil, errStopIteration
		}
		return o, nil
	})
	if errors.Is(err, errStopIteration) {
		x.w.Warn("audit log truncated at %d events", auditLogMaxEvents)
		return nil
	}
	return err
}

var errStopIteration = errors.New("stop iteration")

func (x *exporter) orgSecurity(ctx context.Context) error {
	cfgs, err := x.a.listAll(ctx, x.orgPath("code-security", "configurations"), "")
	if err != nil {
		return err
	}
	return x.w.Document(model.ArtifactSecurity, "code_security_configurations", cfgs)
}

func (x *exporter) orgPackages(ctx context.Context) error {
	rw, err := x.w.Records(model.ArtifactPackages, "packages")
	if err != nil {
		return err
	}
	defer rw.Close()
	ok := 0
	var lastErr error
	for _, typ := range packageTypes {
		pkgs, err := x.a.listAll(ctx, withQuery(x.orgPath("packages"), "package_type", typ), "")
		if err != nil {
			if !skippable(err) {
				return err
			}
			lastErr = err
			continue
		}
		ok++
		for _, pkg := range pkgs {
			name := str(pkg, "name")
			versions, err := x.a.listAll(ctx, x.orgPath("packages", typ, name, "versions"), "")
			if err != nil {
				if !skippable(err) {
					return err
				}
				x.w.Warn("versions of %s package %q not captured: %s", typ, name, skipReason(err))
			}
			pkg["versions"] = versions
			if err := rw.Write(pkg); err != nil {
				return err
			}
		}
	}
	if ok == 0 && lastErr != nil {
		return lastErr
	}
	x.w.Warn("packages: metadata and version lists captured; package binaries are not downloaded")
	return rw.Close()
}
