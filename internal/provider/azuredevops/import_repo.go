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
)

// buildPolicyType is the "Build" branch policy type ID (global constant).
const buildPolicyType = "0609b952-1397-4640-95ec-e00a01b2c241"

// minReviewersPolicyType and requiredReviewersPolicyType reference identities.
const requiredReviewersPolicyType = "fd2167ab-b0be-447a-8ec8-39368250530e"

func (im *importer) importRepo(ctx context.Context, target model.Unit) error {
	repoID := ""
	if target.Repo != nil {
		repoID = target.Repo.Extra[extraRepoID]
	}
	if repoID == "" && im.pr.ID != "" {
		repo, err := im.targetRepo(ctx, target)
		switch {
		case err == nil:
			repoID = repo.ID
		case !im.opts.DryRun || !errors.Is(err, errRepoMissing):
			return err
		}
	}
	// Branch policies and build definitions are project resources (a
	// policy is scoped to a repository by its settings, not stored with
	// it), so they need a project bilge-pump owns.
	var projectLevel []model.ArtifactKind
	if im.kinds.Has(model.ArtifactBranchPolicies) && im.r.Has("branch_policies") {
		if im.repoOnly {
			projectLevel = append(projectLevel, model.ArtifactBranchPolicies)
		} else if err := im.importBranchPolicies(ctx, repoID); err != nil {
			return err
		}
	}
	if im.kinds.Has(model.ArtifactPipelines) && im.r.Has("pipelines") {
		if im.repoOnly {
			projectLevel = append(projectLevel, model.ArtifactPipelines)
		} else if err := im.importBuildDefinitions(ctx, "pipelines", repoID, target.Name); err != nil {
			return err
		}
	}
	defer im.skipProjectKinds(projectLevel)
	if im.kinds.Has(model.ArtifactPullRequests) && im.r.Has("pull_requests") {
		if err := im.importPullRequests(ctx, repoID); err != nil {
			return err
		}
	}
	if im.kinds.Has(model.ArtifactWebhooks) && im.r.Has("webhooks") {
		im.manualHooks()
	}
	if im.kinds.Has(model.ArtifactPermissions) && im.r.Has("permissions") {
		im.rep.Skipped[model.ArtifactPermissions]++
		im.manual("Repository permissions for %s reference source-organization identities; review permissions.json and reapply them in the target.", target.DisplayName())
	}
	return nil
}

func (im *importer) manualHooks() {
	_ = im.r.Records("webhooks", func(dec func(any) error) error {
		var h struct {
			EventType   string `json:"eventType"`
			ConsumerID  string `json:"consumerId"`
			PublisherID string `json:"publisherId"`
		}
		if dec(&h) == nil {
			im.rep.Skipped[model.ArtifactWebhooks]++
			im.manual("Recreate service hook %s -> %s (event %s); its credentials cannot be restored.", h.PublisherID, h.ConsumerID, h.EventType)
		}
		return nil
	})
}

func (im *importer) importBranchPolicies(ctx context.Context, repoID string) error {
	return im.r.Records("branch_policies", func(dec func(any) error) error {
		var pol map[string]any
		if err := dec(&pol); err != nil {
			return err
		}
		typ, _ := pol["type"].(map[string]any)
		settings, _ := pol["settings"].(map[string]any)
		if settings != nil {
			if scopes, ok := settings["scope"].([]any); ok {
				for _, s := range scopes {
					if sm, ok := s.(map[string]any); ok {
						sm["repositoryId"] = repoID
					}
				}
			}
		}
		tid := str(typ, "id")
		switch tid {
		case buildPolicyType:
			im.warn("build validation policy %v references a build definition ID from the source project; verify it after restore", settings["displayName"])
		case requiredReviewersPolicyType:
			im.warn("required reviewers policy references source identities; verify reviewers after restore")
		}
		body := map[string]any{"isEnabled": pol["isEnabled"], "isBlocking": pol["isBlocking"], "type": map[string]any{"id": tid}, "settings": settings}
		if _, err := im.mutate(ctx, request{method: http.MethodPost, url: im.api(im.pp()+"/_apis/policy/configurations", nil, ""), body: body}, nil); err != nil {
			im.rep.Skipped[model.ArtifactBranchPolicies]++
			im.warn("branch policy %s: %v", tid, err)
			return nil
		}
		im.rep.Created[model.ArtifactBranchPolicies]++
		return nil
	})
}

// importBuildDefinitions re-posts build definitions (YAML and classic) with
// the repository and project remapped. Secret variables get placeholders.
func (im *importer) importBuildDefinitions(ctx context.Context, stream, repoID, repoName string) error {
	queues := map[string]int{}
	return im.r.Records(stream, func(dec func(any) error) error {
		var def map[string]any
		if err := dec(&def); err != nil {
			return err
		}
		name := str(def, "name")
		for _, k := range []string{"id", "uri", "url", "_links", "revision", "createdDate", "authoredBy", "project", "latestBuild", "latestCompletedBuild", "metrics"} {
			delete(def, k)
		}
		if repo, ok := def["repository"].(map[string]any); ok {
			repo["id"] = repoID
			repo["name"] = repoName
			repo["type"] = "TfsGit"
			delete(repo, "url")
		}
		def["project"] = map[string]any{"id": im.pr.ID}
		if q, ok := def["queue"].(map[string]any); ok {
			qname := str(q, "name")
			id, err := im.queueID(ctx, queues, qname)
			if err != nil || id == 0 {
				delete(def, "queue")
				if qname != "" {
					im.warn("pipeline %s: agent queue %q not found in target project; using the default", name, qname)
				}
			} else {
				def["queue"] = map[string]any{"id": id}
			}
		}
		if vars, ok := def["variables"].(map[string]any); ok {
			for vn, vv := range vars {
				if m, ok := vv.(map[string]any); ok {
					if sec, _ := m["isSecret"].(bool); sec {
						if im.kinds.Has(model.ArtifactSecrets) {
							m["value"] = model.SecretPlaceholder(vn)
							im.rep.PlaceholderSecrets = append(im.rep.PlaceholderSecrets, fmt.Sprintf("pipeline %s: %s", name, vn))
						} else {
							delete(vars, vn)
							im.warn("pipeline %s: secret variable %s omitted (secrets not selected)", name, vn)
						}
					}
				}
			}
		}
		if _, err := im.mutate(ctx, request{method: http.MethodPost, url: im.api(im.pp()+"/_apis/build/definitions", nil, ""), body: def}, nil); err != nil {
			im.rep.Skipped[model.ArtifactPipelines]++
			im.warn("pipeline %s: %v", name, err)
			return nil
		}
		im.rep.Created[model.ArtifactPipelines]++
		return nil
	})
}

func (im *importer) queueID(ctx context.Context, cache map[string]int, name string) (int, error) {
	if name == "" {
		return 0, nil
	}
	if id, ok := cache[name]; ok {
		return id, nil
	}
	var resp struct {
		Value []struct {
			ID int `json:"id"`
		} `json:"value"`
	}
	if _, err := im.p.c.getJSON(ctx, im.api(im.pp()+"/_apis/distributedtask/queues", url.Values{"queueName": {name}}, "-preview.1"), &resp); err != nil {
		return 0, err
	}
	id := 0
	if len(resp.Value) > 0 {
		id = resp.Value[0].ID
	}
	cache[name] = id
	return id, nil
}

type prComment struct {
	Content     string          `json:"content"`
	CommentType string          `json:"commentType"`
	Author      json.RawMessage `json:"author"`
	PublishedAt string          `json:"publishedDate"`
	IsDeleted   bool            `json:"isDeleted"`
}

type prThread struct {
	Status        string          `json:"status"`
	ThreadContext json.RawMessage `json:"threadContext"`
	Comments      []prComment     `json:"comments"`
	IsDeleted     bool            `json:"isDeleted"`
}

type prHeader struct {
	ID            int             `json:"pullRequestId"`
	Status        string          `json:"status"`
	Title         string          `json:"title"`
	Description   string          `json:"description"`
	SourceRefName string          `json:"sourceRefName"`
	TargetRefName string          `json:"targetRefName"`
	IsDraft       bool            `json:"isDraft"`
	CreatedBy     json.RawMessage `json:"createdBy"`
	CreationDate  string          `json:"creationDate"`
	ClosedDate    string          `json:"closedDate"`
	MergeCommit   struct {
		CommitID string `json:"commitId"`
	} `json:"lastMergeCommit"`
	Reviewers []struct {
		DisplayName string `json:"displayName"`
		UniqueName  string `json:"uniqueName"`
		Vote        int    `json:"vote"`
	} `json:"reviewers"`
}

func (t prThread) textComments() []prComment {
	var out []prComment
	if t.IsDeleted {
		return nil
	}
	for _, c := range t.Comments {
		if c.IsDeleted || strings.EqualFold(c.CommentType, "system") || strings.TrimSpace(c.Content) == "" {
			continue
		}
		out = append(out, c)
	}
	return out
}

// importPullRequests recreates active pull requests whose branches exist in
// the target. Completed and abandoned pull requests (or active ones whose
// branches are missing) are preserved as work items (type Issue, falling back
// to Task) describing the original pull request and its discussion.
func (im *importer) importPullRequests(ctx context.Context, repoID string) error {
	refCache := map[string]bool{}
	base := im.pp() + "/_apis/git/repositories/" + repoID
	return im.r.Records("pull_requests", func(dec func(any) error) error {
		var rec struct {
			PullRequest prHeader   `json:"pullRequest"`
			Threads     []prThread `json:"threads"`
		}
		if err := dec(&rec); err != nil {
			return err
		}
		h := rec.PullRequest
		by, byName := identity(h.CreatedBy)
		note := im.attribution(fmt.Sprintf("pull request !%d", h.ID), im.creditUser(by, byName), h.CreationDate)
		if strings.EqualFold(h.Status, "active") && im.refExists(ctx, refCache, base, h.SourceRefName) && im.refExists(ctx, refCache, base, h.TargetRefName) {
			desc := im.neutralize(h.Description)
			if note != "" {
				desc = note + "\n\n" + desc
			}
			body := map[string]any{"sourceRefName": h.SourceRefName, "targetRefName": h.TargetRefName, "title": h.Title, "description": truncate(desc, 4000), "isDraft": h.IsDraft}
			var created struct {
				ID int `json:"pullRequestId"`
			}
			ok, err := im.mutate(ctx, request{method: http.MethodPost, url: im.api(base+"/pullrequests", nil, ""), body: body}, &created)
			if err != nil {
				im.rep.Skipped[model.ArtifactPullRequests]++
				im.warn("pull request !%d: %v", h.ID, err)
				return nil
			}
			im.rep.Created[model.ArtifactPullRequests]++
			for _, t := range rec.Threads {
				cs := t.textComments()
				if len(cs) == 0 {
					continue
				}
				var comments []map[string]any
				for i, c := range cs {
					u, d := identity(c.Author)
					text := im.neutralize(c.Content)
					if n := im.attribution("comment", im.creditUser(u, d), c.PublishedAt); n != "" {
						text = "_" + n + "_\n\n" + text
					}
					parent := 0
					if i > 0 {
						parent = 1
					}
					comments = append(comments, map[string]any{"parentCommentId": parent, "content": text, "commentType": 1})
				}
				tb := map[string]any{"comments": comments, "status": threadStatus(t.Status)}
				if len(t.ThreadContext) > 0 && string(t.ThreadContext) != "null" {
					tb["threadContext"] = t.ThreadContext
				}
				if ok {
					if _, err := im.mutate(ctx, request{method: http.MethodPost, url: im.api(fmt.Sprintf("%s/pullRequests/%d/threads", base, created.ID), nil, ""), body: tb}, nil); err != nil {
						im.warn("pull request !%d thread: %v", h.ID, err)
					}
				}
			}
			return nil
		}
		// Preserve history as a work item: a project resource.
		if im.repoOnly {
			im.rep.Skipped[model.ArtifactPullRequests]++
			if !im.prItemsWarned {
				im.prItemsWarned = true
				im.warn("completed, abandoned and unmergeable pull requests are preserved as work items, which needs a project created by bilge-pump; they were skipped (restore into a project bilge-pump created to include them)")
			}
			return nil
		}
		var b strings.Builder
		b.WriteString(htmlNote(note))
		fmt.Fprintf(&b, "<p><b>Status:</b> %s<br><b>Source:</b> %s<br><b>Target:</b> %s<br><b>Created:</b> %s by %s",
			html.EscapeString(h.Status), html.EscapeString(h.SourceRefName), html.EscapeString(h.TargetRefName), html.EscapeString(h.CreationDate), html.EscapeString(im.creditUser(by, byName)))
		if h.ClosedDate != "" {
			fmt.Fprintf(&b, "<br><b>Closed:</b> %s", html.EscapeString(h.ClosedDate))
		}
		if h.MergeCommit.CommitID != "" {
			fmt.Fprintf(&b, "<br><b>Merge commit:</b> %s", html.EscapeString(h.MergeCommit.CommitID))
		}
		b.WriteString("</p>")
		if len(h.Reviewers) > 0 {
			b.WriteString("<p><b>Reviewers:</b><ul>")
			for _, r := range h.Reviewers {
				fmt.Fprintf(&b, "<li>%s (vote %d)</li>", html.EscapeString(im.creditUser(r.UniqueName, r.DisplayName)), r.Vote)
			}
			b.WriteString("</ul></p>")
		}
		b.WriteString("<div>" + html.EscapeString(h.Description) + "</div>")
		for _, t := range rec.Threads {
			for _, c := range t.textComments() {
				u, d := identity(c.Author)
				fmt.Fprintf(&b, "<hr><p><b>%s</b> (%s):</p><div>%s</div>", html.EscapeString(im.creditUser(u, d)), html.EscapeString(c.PublishedAt), html.EscapeString(c.Content))
			}
		}
		title := truncate(fmt.Sprintf("[PR !%d] %s", h.ID, h.Title), 255)
		fields := map[string]any{"System.Title": title, "System.Description": b.String(), "System.Tags": "bilge-pump-restored-pull-request"}
		if err := im.createHistoryItem(ctx, fields); err != nil {
			im.rep.Skipped[model.ArtifactPullRequests]++
			im.warn("pull request !%d (as work item): %v", h.ID, err)
			return nil
		}
		im.rep.Created[model.ArtifactPullRequests]++
		return nil
	})
}

// createHistoryItem creates an Issue work item (falling back to Task).
func (im *importer) createHistoryItem(ctx context.Context, fields map[string]any) error {
	var ops []patchOp
	for k, v := range fields {
		ops = append(ops, patchOp{Op: "add", Path: "/fields/" + k, Value: v})
	}
	var lastErr error
	for _, typ := range []string{"Issue", "Task"} {
		_, err := im.mutate(ctx, request{method: http.MethodPost, url: im.api(im.pp()+"/_apis/wit/workitems/$"+url.PathEscape(typ), im.notifyQuery(), ""), body: ops, contentType: "application/json-patch+json"}, nil)
		if err == nil {
			return nil
		}
		lastErr = err
	}
	return lastErr
}

func (im *importer) refExists(ctx context.Context, cache map[string]bool, base, ref string) bool {
	if ref == "" {
		return false
	}
	if v, ok := cache[ref]; ok {
		return v
	}
	var resp listResponse
	_, err := im.p.c.getJSON(ctx, im.api(base+"/refs", url.Values{"filter": {strings.TrimPrefix(ref, "refs/")}}, ""), &resp)
	exists := false
	if err == nil {
		for _, v := range resp.Value {
			var r struct {
				Name string `json:"name"`
			}
			if json.Unmarshal(v, &r) == nil && r.Name == ref {
				exists = true
			}
		}
	}
	cache[ref] = exists
	return exists
}

func threadStatus(s string) int {
	switch strings.ToLower(s) {
	case "active":
		return 1
	case "fixed":
		return 2
	case "wontfix":
		return 3
	case "closed":
		return 4
	case "bydesign":
		return 5
	case "pending":
		return 6
	default:
		return 1
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

type patchOp struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value,omitempty"`
}
