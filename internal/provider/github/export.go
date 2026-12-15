package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"

	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
	"github.com/bogware/bilge-pump/internal/redact"
)

// exporter carries state for exporting one unit.
type exporter struct {
	p     *Provider
	a     *api
	u     model.Unit
	kinds model.ArtifactSet
	w     provider.MetadataWriter
	att   *attachmentCollector
	// commentsDone tracks whether issue_comments was already written.
	commentsDone bool
}

// Export implements provider.Provider.
func (p *Provider) Export(ctx context.Context, u model.Unit, kinds model.ArtifactSet, w provider.MetadataWriter) error {
	owner := u.Owner
	if u.Type == model.UnitGist {
		if o := repoExtra(u, "owner"); o != "" {
			owner = o
		}
	}
	a, err := p.auth.forOwner(ctx, owner)
	if err != nil {
		return err
	}
	x := &exporter{p: p, a: a, u: u, kinds: kinds, w: w}
	if kinds.Has(model.ArtifactAttachments) {
		x.att = newAttachmentCollector(p.ep.WebHost)
	}
	switch u.Type {
	case model.UnitRepo:
		err = x.repo(ctx)
	case model.UnitOrg:
		err = x.org(ctx)
	case model.UnitGist:
		err = x.gist(ctx)
	default:
		return fmt.Errorf("github: unsupported unit type %q", u.Type)
	}
	if err != nil {
		return err
	}
	if x.att != nil {
		if err := x.att.download(ctx, x); err != nil {
			return err
		}
	}
	return nil
}

func repoExtra(u model.Unit, key string) string {
	if u.Repo == nil || u.Repo.Extra == nil {
		return ""
	}
	return u.Repo.Extra[key]
}

// step runs fn for kind when requested. Permission / availability errors
// become Skip entries; other errors fail the unit.
func (x *exporter) step(ctx context.Context, kind model.ArtifactKind, fn func() error) error {
	if !x.kinds.Has(kind) {
		return nil
	}
	err := fn()
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if skippable(err) {
		x.w.Skip(kind, skipReason(err))
		return nil
	}
	return fmt.Errorf("exporting %s: %w", kind, err)
}

// optional runs a secondary part of a kind: availability errors only warn.
func (x *exporter) optional(ctx context.Context, what string, fn func() error) error {
	err := fn()
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if skippable(err) {
		x.notCaptured(what, err)
		return nil
	}
	return fmt.Errorf("%s: %w", what, err)
}

// notCaptured records a part that could not be read: a note when the
// feature is disabled or not offered, otherwise a warning.
func (x *exporter) notCaptured(what string, err error) {
	if featureUnavailable(err) {
		x.w.Unavailable(what, skipReason(err))
		return
	}
	x.w.Warn("%s not captured: %s", what, skipReason(err))
}

// stream copies a list endpoint into a JSONL stream. transform may modify
// records or return (nil, nil) to drop one. The stream file is created only
// once the first page succeeds, so a forbidden endpoint leaves no empty
// stream behind.
func (x *exporter) stream(ctx context.Context, kind model.ArtifactKind, name, apiPath, key string, transform func(obj) (obj, error)) (int, error) {
	var rw provider.RecordWriter
	count := 0
	err := x.a.list(ctx, apiPath, key, func(raw json.RawMessage) error {
		o, err := decodeObj(raw)
		if err != nil {
			return err
		}
		if transform != nil {
			if o, err = transform(o); err != nil {
				return err
			}
			if o == nil {
				return nil
			}
		}
		if rw == nil {
			if rw, err = x.w.Records(kind, name); err != nil {
				return err
			}
		}
		count++
		return rw.Write(o)
	})
	if rw == nil && err == nil {
		rw, err = x.w.Records(kind, name)
	}
	if rw != nil {
		if cerr := rw.Close(); err == nil {
			err = cerr
		}
	}
	return count, err
}

// writeAll writes pre-fetched records into a stream.
func (x *exporter) writeAll(kind model.ArtifactKind, name string, recs []obj) error {
	rw, err := x.w.Records(kind, name)
	if err != nil {
		return err
	}
	for _, r := range recs {
		if err := rw.Write(r); err != nil {
			rw.Close()
			return err
		}
	}
	return rw.Close()
}

func (x *exporter) repoPath(parts ...string) string {
	return esc(append([]string{"repos", x.u.Owner, x.u.Name}, parts...)...)
}

// scan feeds text fields to the attachment collector.
func (x *exporter) scan(source string, o obj, fields ...string) {
	if x.att == nil {
		return
	}
	for _, f := range fields {
		x.att.scan(source, str(o, f))
	}
}

func (x *exporter) repo(ctx context.Context) error {
	steps := []struct {
		kind model.ArtifactKind
		fn   func(context.Context) error
	}{
		{model.ArtifactSettings, x.repoSettings},
		{model.ArtifactRepoTopics, x.repoTopics},
		{model.ArtifactLabels, x.repoLabels},
		{model.ArtifactIssues, x.repoIssues},
		{model.ArtifactPullRequests, x.repoPulls},
		{model.ArtifactReleases, x.repoReleases},
		{model.ArtifactCommitComments, x.repoCommitComments},
		{model.ArtifactBranchPolicies, x.repoBranchPolicies},
		{model.ArtifactWebhooks, x.repoWebhooks},
		{model.ArtifactDeployKeys, x.repoDeployKeys},
		{model.ArtifactEnvironments, x.repoEnvironments},
		{model.ArtifactVariables, x.repoVariables},
		{model.ArtifactSecrets, x.repoSecrets},
		{model.ArtifactPipelines, x.repoPipelines},
		{model.ArtifactPermissions, x.repoPermissions},
		{model.ArtifactDiscussions, x.repoDiscussions},
		{model.ArtifactProjects, x.repoProjects},
		{model.ArtifactSecurity, x.repoSecurity},
	}
	for _, s := range steps {
		fn := s.fn
		if err := x.step(ctx, s.kind, func() error { return fn(ctx) }); err != nil {
			return err
		}
	}
	if x.kinds.Has(model.ArtifactPackages) {
		x.w.Skip(model.ArtifactPackages, "packages are exported with the owning organization unit (metadata only)")
	}
	if x.kinds.Has(model.ArtifactReleaseAssets) && !x.kinds.Has(model.ArtifactReleases) {
		x.w.Skip(model.ArtifactReleaseAssets, "release assets require the releases artifact")
	}
	return nil
}

func (x *exporter) repoSettings(ctx context.Context) error {
	var raw json.RawMessage
	if _, err := x.a.get(ctx, x.repoPath(), &raw); err != nil {
		return err
	}
	o, err := decodeObj(raw)
	if err != nil {
		return err
	}
	if err := x.w.Document(model.ArtifactSettings, "repository", o); err != nil {
		return err
	}
	extra := obj{}
	fetch := func(key, p string, wrapKey string) error {
		return x.optional(ctx, "repository "+key, func() error {
			var v json.RawMessage
			if _, err := x.a.get(ctx, p, &v); err != nil {
				return err
			}
			if wrapKey != "" {
				items, err := extractItems(v, wrapKey)
				if err != nil {
					return err
				}
				extra[key] = items
				return nil
			}
			extra[key] = v
			return nil
		})
	}
	if err := fetch("autolinks", x.repoPath("autolinks"), ""); err != nil {
		return err
	}
	if str(o, "owner", "type") == "Organization" { // custom properties exist for organization repositories only
		if err := fetch("custom_properties", x.repoPath("properties", "values"), ""); err != nil {
			return err
		}
	}
	if str(o, "has_pages") == "true" {
		if err := fetch("pages", x.repoPath("pages"), ""); err != nil {
			return err
		}
	}
	if err := fetch("automated_security_fixes", x.repoPath("automated-security-fixes"), ""); err != nil {
		return err
	}
	// 204 = enabled, 404 = disabled.
	_, err = x.a.get(ctx, x.repoPath("vulnerability-alerts"), nil)
	switch {
	case err == nil:
		extra["vulnerability_alerts"] = true
	case isNotFound(err):
		extra["vulnerability_alerts"] = false
	case ctx.Err() != nil:
		return ctx.Err()
	default:
		x.notCaptured("vulnerability alert setting", err)
	}
	return x.w.Document(model.ArtifactSettings, "repository_settings", extra)
}

func (x *exporter) repoTopics(ctx context.Context) error {
	var t struct {
		Names []string `json:"names"`
	}
	if _, err := x.a.get(ctx, x.repoPath("topics"), &t); err != nil {
		return err
	}
	if t.Names == nil {
		t.Names = []string{}
	}
	return x.w.Document(model.ArtifactRepoTopics, "topics", obj{"names": t.Names})
}

func (x *exporter) repoLabels(ctx context.Context) error {
	if _, err := x.stream(ctx, model.ArtifactLabels, "labels", x.repoPath("labels"), "", nil); err != nil {
		return err
	}
	_, err := x.stream(ctx, model.ArtifactLabels, "milestones", withQuery(x.repoPath("milestones"), "state", "all", "sort", "due_on", "direction", "asc"), "", func(o obj) (obj, error) {
		x.scan("milestone", o, "description")
		return o, nil
	})
	return err
}

// issueNumberFromURL returns the trailing number of an issue/pull URL.
func issueNumberFromURL(u string) int64 {
	n, _ := strconv.ParseInt(path.Base(u), 10, 64)
	return n
}

func (x *exporter) repoIssues(ctx context.Context) error {
	if _, err := x.stream(ctx, model.ArtifactIssues, "issues", withQuery(x.repoPath("issues"), "state", "all", "sort", "created", "direction", "asc"), "", func(o obj) (obj, error) {
		if _, isPR := o["pull_request"]; isPR {
			return nil, nil // exported with pull requests
		}
		x.scan("issue", o, "body")
		return o, nil
	}); err != nil {
		return err
	}
	if err := x.issueComments(ctx, model.ArtifactIssues); err != nil {
		return err
	}
	return x.optional(ctx, "issue events", func() error {
		_, err := x.stream(ctx, model.ArtifactIssues, "issue_events", x.repoPath("issues", "events"), "", func(o obj) (obj, error) {
			if iss := sub(o, "issue"); iss != nil {
				o["issue_number"] = iss["number"]
				delete(o, "issue") // the full issue is already in issues.jsonl
			}
			return o, nil
		})
		return err
	})
}

// issueComments writes conversation comments for issues and pull requests.
func (x *exporter) issueComments(ctx context.Context, kind model.ArtifactKind) error {
	if x.commentsDone {
		return nil
	}
	x.commentsDone = true
	_, err := x.stream(ctx, kind, "issue_comments", withQuery(x.repoPath("issues", "comments"), "sort", "created", "direction", "asc"), "", func(o obj) (obj, error) {
		o["issue_number"] = issueNumberFromURL(str(o, "issue_url"))
		x.scan("comment", o, "body")
		return o, nil
	})
	return err
}

func (x *exporter) repoPulls(ctx context.Context) error {
	prev := newPreviousPulls(provider.PreviousOf(x.w))
	defer prev.close()
	unchanged := map[int64]bool{}
	var numbers []int64
	if _, err := x.stream(ctx, model.ArtifactPullRequests, "pull_requests", withQuery(x.repoPath("pulls"), "state", "all", "sort", "created", "direction", "asc"), "", func(o obj) (obj, error) {
		numbers = append(numbers, num(o, "number"))
		if prev.unchanged(o) {
			unchanged[num(o, "number")] = true
		}
		x.scan("pull request", o, "body")
		return o, nil
	}); err != nil {
		return err
	}
	if _, err := x.stream(ctx, model.ArtifactPullRequests, "pull_request_review_comments", withQuery(x.repoPath("pulls", "comments"), "sort", "created", "direction", "asc"), "", func(o obj) (obj, error) {
		o["pull_number"] = issueNumberFromURL(str(o, "pull_request_url"))
		x.scan("review comment", o, "body")
		return o, nil
	}); err != nil {
		return err
	}
	if err := x.issueComments(ctx, model.ArtifactPullRequests); err != nil {
		return err
	}
	reviews, err := x.w.Records(model.ArtifactPullRequests, "pull_request_reviews")
	if err != nil {
		return err
	}
	defer reviews.Close()
	commits, err := x.w.Records(model.ArtifactPullRequests, "pull_request_commits")
	if err != nil {
		return err
	}
	defer commits.Close()
	for _, n := range numbers {
		if unchanged[n] {
			if ok, err := prev.copyTo(x, n, reviews, commits); err != nil {
				return err
			} else if ok {
				continue
			}
		}
		ns := strconv.FormatInt(n, 10)
		if err := x.a.list(ctx, x.repoPath("pulls", ns, "reviews"), "", func(raw json.RawMessage) error {
			o, err := decodeObj(raw)
			if err != nil {
				return err
			}
			o["pull_number"] = n
			x.scan("review", o, "body")
			return reviews.Write(o)
		}); err != nil {
			if !skippable(err) {
				return fmt.Errorf("reviews of #%d: %w", n, err)
			}
			x.w.Warn("reviews of pull request #%d not captured: %s", n, skipReason(err))
		}
		if err := x.a.list(ctx, x.repoPath("pulls", ns, "commits"), "", func(raw json.RawMessage) error {
			o, err := decodeObj(raw)
			if err != nil {
				return err
			}
			c := sub(o, "commit")
			return commits.Write(obj{
				"pull_number": n,
				"sha":         o["sha"],
				"message":     c["message"],
				"author":      c["author"],
				"committer":   c["committer"],
				"login":       str(o, "author", "login"),
			})
		}); err != nil {
			if !skippable(err) {
				return fmt.Errorf("commits of #%d: %w", n, err)
			}
			x.w.Warn("commits of pull request #%d not captured: %s", n, skipReason(err))
		}
	}
	if err := reviews.Close(); err != nil {
		return err
	}
	return commits.Close()
}

func (x *exporter) repoReleases(ctx context.Context) error {
	withAssets := x.kinds.Has(model.ArtifactReleaseAssets)
	assetFailures := 0
	was := previousAssets(provider.PreviousOf(x.w))
	_, err := x.stream(ctx, model.ArtifactReleases, "releases", x.repoPath("releases"), "", func(o obj) (obj, error) {
		x.scan("release", o, "body")
		if !withAssets {
			return o, nil
		}
		raw, _ := o["assets"].([]any)
		for _, ra := range raw {
			asset, ok := ra.(map[string]any)
			if !ok {
				continue
			}
			if x.reuseAsset(was, asset) {
				continue
			}
			name := fmt.Sprintf("releases/%s/%s-%s", str(o, "id"), str(asset, "id"), sanitizeFileName(str(asset, "name")))
			p, err := x.attach(ctx, model.ArtifactReleaseAssets, name, str(asset, "url"), "application/octet-stream")
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				assetFailures++
				x.w.Warn("release asset %q of %s not downloaded: %s", str(asset, "name"), str(o, "tag_name"), redact.Error(err))
				continue
			}
			asset["bilge_pump_attachment"] = p
		}
		return o, nil
	})
	if err == nil && assetFailures > 0 {
		x.w.Warn("%d release assets could not be downloaded", assetFailures)
	}
	return err
}

// attach downloads rawURL into an attachment.
func (x *exporter) attach(ctx context.Context, kind model.ArtifactKind, name, rawURL, accept string) (string, error) {
	pr, pw := io.Pipe()
	errc := make(chan error, 1)
	go func() {
		_, err := x.a.download(ctx, rawURL, accept, pw, x.p.maxAttachmentBytes)
		pw.CloseWithError(err)
		errc <- err
	}()
	p, err := x.w.Attachment(kind, name, pr)
	pr.CloseWithError(errors.New("attachment writer finished"))
	derr := <-errc
	if derr != nil {
		return "", derr
	}
	return p, err
}

func sanitizeFileName(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			return r
		}
		return '_'
	}, s)
	s = strings.Trim(s, ".")
	if s == "" {
		s = "file"
	}
	if len(s) > 120 {
		s = s[:120]
	}
	return s
}

func (x *exporter) repoCommitComments(ctx context.Context) error {
	_, err := x.stream(ctx, model.ArtifactCommitComments, "commit_comments", x.repoPath("comments"), "", func(o obj) (obj, error) {
		x.scan("commit comment", o, "body")
		return o, nil
	})
	return err
}

func (x *exporter) repoBranchPolicies(ctx context.Context) error {
	var protections []obj
	err := x.a.list(ctx, withQuery(x.repoPath("branches"), "protected", "true"), "", func(raw json.RawMessage) error {
		b, err := decodeObj(raw)
		if err != nil {
			return err
		}
		name := str(b, "name")
		var pr json.RawMessage
		if _, err := x.a.get(ctx, x.repoPath("branches", name, "protection"), &pr); err != nil {
			if skippable(err) {
				x.notCaptured(fmt.Sprintf("protection of branch %q", name), err)
				return nil
			}
			return err
		}
		po, err := decodeObj(pr)
		if err != nil {
			return err
		}
		protections = append(protections, obj{"branch": name, "protection": po})
		return nil
	})
	if err != nil {
		return err
	}
	if err := x.writeAll(model.ArtifactBranchPolicies, "branch_protection", protections); err != nil {
		return err
	}
	return x.optional(ctx, "repository rulesets", func() error {
		return x.rulesets(ctx, x.repoPath("rulesets"), withQuery(x.repoPath("rulesets"), "includes_parents", "false"))
	})
}

// rulesets lists rulesets at listPath and fetches each in full from base/{id}.
func (x *exporter) rulesets(ctx context.Context, base, listPath string) error {
	list, err := x.a.listAll(ctx, listPath, "")
	if err != nil {
		return err
	}
	full := make([]obj, 0, len(list))
	for _, r := range list {
		var raw json.RawMessage
		if _, err := x.a.get(ctx, base+"/"+str(r, "id"), &raw); err != nil {
			if skippable(err) {
				x.notCaptured(fmt.Sprintf("ruleset %q", str(r, "name")), err)
				continue
			}
			return err
		}
		o, err := decodeObj(raw)
		if err != nil {
			return err
		}
		full = append(full, o)
	}
	return x.writeAll(model.ArtifactBranchPolicies, "rulesets", full)
}

func stripHookSecret(o obj) (obj, error) {
	if c := sub(o, "config"); c != nil {
		if _, ok := c["secret"]; ok {
			c["secret"] = nil
			c["bilge_pump_secret_redacted"] = true
		}
	}
	return o, nil
}

func (x *exporter) repoWebhooks(ctx context.Context) error {
	_, err := x.stream(ctx, model.ArtifactWebhooks, "webhooks", x.repoPath("hooks"), "", stripHookSecret)
	return err
}

func (x *exporter) repoDeployKeys(ctx context.Context) error {
	_, err := x.stream(ctx, model.ArtifactDeployKeys, "deploy_keys", x.repoPath("keys"), "", nil)
	return err
}

func (x *exporter) repoEnvironments(ctx context.Context) error {
	envs, err := x.a.listAll(ctx, x.repoPath("environments"), "environments")
	if err != nil {
		return err
	}
	vars, err := x.w.Records(model.ArtifactEnvironments, "environment_variables")
	if err != nil {
		return err
	}
	defer vars.Close()
	secs, err := x.w.Records(model.ArtifactEnvironments, "environment_secrets")
	if err != nil {
		return err
	}
	defer secs.Close()
	for _, e := range envs {
		name := str(e, "name")
		if dbp := sub(e, "deployment_branch_policy"); dbp != nil && str(dbp, "custom_branch_policies") == "true" {
			if err := x.optional(ctx, "deployment branch policies of "+name, func() error {
				pols, err := x.a.listAll(ctx, x.repoPath("environments", name, "deployment-branch-policies"), "branch_policies")
				if err == nil {
					e["bilge_pump_deployment_branch_policies"] = pols
				}
				return err
			}); err != nil {
				return err
			}
		}
		if err := x.optional(ctx, "variables of environment "+name, func() error {
			return x.a.list(ctx, x.repoPath("environments", name, "variables"), "variables", func(raw json.RawMessage) error {
				o, err := decodeObj(raw)
				if err != nil {
					return err
				}
				o["environment"] = name
				return vars.Write(o)
			})
		}); err != nil {
			return err
		}
		if err := x.optional(ctx, "secret names of environment "+name, func() error {
			return x.a.list(ctx, x.repoPath("environments", name, "secrets"), "secrets", func(raw json.RawMessage) error {
				o, err := decodeObj(raw)
				if err != nil {
					return err
				}
				return secs.Write(secretRecord(o, "environment", name))
			})
		}); err != nil {
			return err
		}
	}
	if err := x.writeAll(model.ArtifactEnvironments, "environments", envs); err != nil {
		return err
	}
	if err := vars.Close(); err != nil {
		return err
	}
	return secs.Close()
}

// secretRecord keeps only non-sensitive secret metadata.
func secretRecord(o obj, scope, environment string) obj {
	r := obj{"scope": scope, "name": o["name"], "created_at": o["created_at"], "updated_at": o["updated_at"]}
	if environment != "" {
		r["environment"] = environment
	}
	if v, ok := o["visibility"]; ok {
		r["visibility"] = v
	}
	return r
}

func (x *exporter) repoVariables(ctx context.Context) error {
	_, err := x.stream(ctx, model.ArtifactVariables, "actions_variables", x.repoPath("actions", "variables"), "variables", nil)
	return err
}

var secretScopes = []string{"actions", "dependabot", "codespaces"}

func (x *exporter) repoSecrets(ctx context.Context) error {
	var recs []obj
	var lastErr error
	ok := 0
	for _, scope := range secretScopes {
		list, err := x.a.listAll(ctx, x.repoPath(scope, "secrets"), "secrets")
		if err != nil {
			if !skippable(err) {
				return err
			}
			lastErr = err
			x.notCaptured(scope+" secret names", err)
			continue
		}
		ok++
		for _, s := range list {
			recs = append(recs, secretRecord(s, scope, ""))
		}
	}
	if ok == 0 && lastErr != nil {
		return lastErr
	}
	return x.writeAll(model.ArtifactSecrets, "secrets", recs)
}

func (x *exporter) repoPipelines(ctx context.Context) error {
	if _, err := x.stream(ctx, model.ArtifactPipelines, "workflows", x.repoPath("actions", "workflows"), "workflows", nil); err != nil {
		return err
	}
	perms := obj{}
	get := func(key string, parts ...string) error {
		return x.optional(ctx, "actions "+key, func() error {
			var v json.RawMessage
			if _, err := x.a.get(ctx, x.repoPath(append([]string{"actions", "permissions"}, parts...)...), &v); err != nil {
				return err
			}
			o, err := decodeObj(v)
			if err != nil {
				return err
			}
			perms[key] = o
			return nil
		})
	}
	if err := get("permissions"); err != nil {
		return err
	}
	if err := get("workflow", "workflow"); err != nil {
		return err
	}
	if p := sub(perms, "permissions"); p != nil && str(p, "allowed_actions") == "selected" {
		if err := get("selected_actions", "selected-actions"); err != nil {
			return err
		}
	}
	if x.u.Repo != nil && x.u.Repo.Visibility != "public" {
		if err := get("access", "access"); err != nil {
			return err
		}
	}
	return x.w.Document(model.ArtifactPipelines, "actions_permissions", perms)
}

func (x *exporter) repoPermissions(ctx context.Context) error {
	if _, err := x.stream(ctx, model.ArtifactPermissions, "collaborators", withQuery(x.repoPath("collaborators"), "affiliation", "direct"), "", nil); err != nil {
		return err
	}
	if err := x.optional(ctx, "repository teams", func() error {
		_, err := x.stream(ctx, model.ArtifactPermissions, "teams", x.repoPath("teams"), "", nil)
		return err
	}); err != nil {
		return err
	}
	return x.optional(ctx, "repository invitations", func() error {
		_, err := x.stream(ctx, model.ArtifactPermissions, "invitations", x.repoPath("invitations"), "", nil)
		return err
	})
}

func (x *exporter) repoSecurity(ctx context.Context) error {
	parts := []struct{ name, path string }{
		{"code_scanning_alerts", x.repoPath("code-scanning", "alerts")},
		{"dependabot_alerts", x.repoPath("dependabot", "alerts")},
		{"secret_scanning_alerts", x.repoPath("secret-scanning", "alerts")},
	}
	ok := 0
	var lastErr error
	for _, part := range parts {
		_, err := x.stream(ctx, model.ArtifactSecurity, part.name, part.path, "", func(o obj) (obj, error) {
			// Never store the leaked secret itself.
			for _, k := range []string{"secret", "secret_value"} {
				if _, has := o[k]; has {
					o[k] = redactedMarker
				}
			}
			return o, nil
		})
		if err != nil {
			if !skippable(err) {
				return err
			}
			lastErr = err
			x.notCaptured(strings.ReplaceAll(part.name, "_", " "), err)
			continue
		}
		ok++
	}
	if ok == 0 && lastErr != nil {
		return lastErr
	}
	return nil
}

const redactedMarker = "[REDACTED BY BILGE_PUMP]"

// ---------------------------------------------------------------------------
// Gists
// ---------------------------------------------------------------------------

func (x *exporter) gist(ctx context.Context) error {
	kind := model.ArtifactSettings
	if !x.kinds.Has(kind) {
		if !x.kinds.Has(model.ArtifactGists) {
			return nil
		}
		kind = model.ArtifactGists
	}
	var raw json.RawMessage
	if _, err := x.a.get(ctx, esc("gists", x.u.Name), &raw); err != nil {
		if skippable(err) {
			x.w.Skip(kind, skipReason(err))
			return nil
		}
		return err
	}
	o, err := decodeObj(raw)
	if err != nil {
		return err
	}
	// File contents live in the gist's git repository.
	if files := sub(o, "files"); files != nil {
		for _, f := range files {
			if fm, ok := f.(map[string]any); ok {
				delete(fm, "content")
			}
		}
	}
	delete(o, "history")
	if err := x.w.Document(kind, "gist", o); err != nil {
		return err
	}
	_, err = x.stream(ctx, kind, "gist_comments", esc("gists", x.u.Name, "comments"), "", nil)
	if err != nil && skippable(err) {
		x.w.Warn("gist comments not captured: %s", skipReason(err))
		return nil
	}
	return err
}

// mutating reports whether method changes state (used by dry-run guards).
func mutating(method string) bool { return method != http.MethodGet && method != http.MethodHead }
