package azuredevops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path"
	"strconv"
	"strings"

	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
)

// wiqlPageSize is the WIQL $top used per ID-range query. Azure DevOps caps
// WIQL results at 20,000 items, so IDs are enumerated in ascending ranges.
var wiqlPageSize = 10000

// workItemBatchSize is the maximum number of IDs per workitemsbatch call.
const workItemBatchSize = 200

// Project metadata streams:
//
//	work_items.jsonl                  workItemRecord (all fields, relations; attachments downloaded)
//	work_item_revisions.jsonl         every revision of every work item
//	work_item_comments.jsonl          work item comments
//	work_items_deleted.jsonl          recycle bin entries
//	boards/classification_nodes.json  area and iteration trees
//	boards/work_item_types.json       work item type definitions
//	boards/queries.json               shared query tree
//	boards/teams.jsonl                per team: settings, field values, iterations, backlogs, boards
//	pipelines/build_definitions.jsonl all build definitions (secrets removed)
//	pipelines/release_definitions.jsonl classic release definitions (secrets removed)
//	pipelines/task_groups.json, pipelines/environments.jsonl, pipelines/deployment_groups.json
//	pipelines/agent_queues.json         agent queue IDs and names (release stages refer to queues by ID)
//	variable_groups.jsonl             variable groups (secret values removed)
//	secrets.jsonl                     secretRecord: names of secret variables (never values)
//	service_connections.jsonl         service endpoints without authorization parameters
//	teams.jsonl                       team + members
//	permissions.json                  project and git namespace ACLs
//	project.json                      project, capabilities, properties, process
//	wikis.json                        project and code wiki definitions
//	test_plans.jsonl                  plans, suites and suite test case references
//	packages.jsonl                    project-scoped Azure Artifacts feeds and package versions (opt-in)
//	webhooks.jsonl                    project-level service hook subscriptions
func (p *Provider) exportProject(ctx context.Context, u model.Unit, kinds model.ArtifactSet, w provider.MetadataWriter) error {
	org, projName, err := orgProject(u.Owner)
	if err != nil {
		return err
	}
	pr, err := p.getProject(ctx, org, projName)
	if err != nil {
		return err
	}
	if err := protect(ctx, p.projectRes(org, pr)); err != nil {
		return err
	}
	pp := escapeSeg(pr.Name)
	if kinds.Has(model.ArtifactAuditLog) {
		w.Skip(model.ArtifactAuditLog, "the audit log is captured on the organization unit")
	}

	var secrets []secretRecord
	addSecret := func(scope, name string) { secrets = append(secrets, secretRecord{Scope: scope, Name: name}) }

	err = runSteps(kinds, w, []exportStep{
		{model.ArtifactWorkItems, "work items", func() error {
			return p.exportWorkItems(ctx, org, pr, kinds.Has(model.ArtifactAttachments), w)
		}},
		{model.ArtifactBoards, "boards", func() error { return p.exportBoards(ctx, org, pr, w) }},
		{model.ArtifactPipelines, "pipelines", func() error { return p.exportProjectPipelines(ctx, org, pr, w, addSecret) }},
		{model.ArtifactVariables, "variable groups", func() error {
			_, err := p.writeList(ctx, w, model.ArtifactVariables, "variable_groups",
				p.c.api(svcCore, org, pp+"/_apis/distributedtask/variablegroups", nil, "-preview.2"),
				func(m json.RawMessage) (any, error) {
					var g struct {
						Name string `json:"name"`
					}
					_ = json.Unmarshal(m, &g)
					return scrubRaw(m, func(n string) { addSecret("variableGroup:"+g.Name, n) })
				})
			return err
		}},
		{model.ArtifactServiceConns, "service connections", func() error {
			_, err := p.writeList(ctx, w, model.ArtifactServiceConns, "service_connections",
				p.c.api(svcCore, org, pp+"/_apis/serviceendpoint/endpoints", url.Values{"includeFailed": {"true"}}, "-preview.4"),
				func(m json.RawMessage) (any, error) { return scrubRaw(m, nil) })
			return err
		}},
		{model.ArtifactTeams, "teams", func() error { return p.exportTeams(ctx, org, pr, w) }},
		{model.ArtifactPermissions, "project permissions", func() error {
			projACL, err := p.fetchACL(ctx, org, nsProject, "$PROJECT:vstfs:///Classification/TeamProject/"+pr.ID, false)
			if err != nil {
				return err
			}
			gitACL, err := p.fetchACL(ctx, org, nsGitRepositories, "repoV2/"+pr.ID, false)
			if err != nil {
				return err
			}
			return w.Document(model.ArtifactPermissions, "permissions", map[string]any{"project": projACL, "git": gitACL})
		}},
		{model.ArtifactSettings, "project settings", func() error {
			doc := map[string]any{"project": pr}
			var props json.RawMessage
			if _, err := p.c.getJSON(ctx, p.c.api(svcCore, org, "_apis/projects/"+pr.ID+"/properties", nil, "-preview.1"), &props); err == nil {
				doc["properties"] = props
			} else if !isForbidden(err) && !isNotFound(err) {
				return err
			}
			var caps struct {
				ProcessTemplate struct {
					TemplateTypeID string `json:"templateTypeId"`
				} `json:"processTemplate"`
			}
			if json.Unmarshal(pr.Capabilities, &caps) == nil && caps.ProcessTemplate.TemplateTypeID != "" {
				var proc json.RawMessage
				if _, err := p.c.getJSON(ctx, p.c.api(svcCore, org, "_apis/process/processes/"+caps.ProcessTemplate.TemplateTypeID, nil, ""), &proc); err == nil {
					doc["process"] = proc
				}
			}
			return w.Document(model.ArtifactSettings, "project", doc)
		}},
		{model.ArtifactWiki, "wikis", func() error {
			wikis, err := p.listWikis(ctx, org, pr)
			if err != nil {
				return err
			}
			for i := range wikis {
				if wikis[i].Type == "codeWiki" && wikis[i].RepositoryID != "" {
					var repo repository
					if _, err := p.c.getJSON(ctx, p.c.api(svcCore, org, pp+"/_apis/git/repositories/"+wikis[i].RepositoryID, nil, ""), &repo); err == nil {
						wikis[i].RepositoryName = repo.Name
					}
				}
			}
			return w.Document(model.ArtifactWiki, "wikis", wikis)
		}},
		{model.ArtifactTestPlans, "test plans", func() error { return p.exportTestPlans(ctx, org, pr, w) }},
		{model.ArtifactPackages, "packages", func() error {
			return p.exportFeeds(ctx, org, pp+"/", w)
		}},
		{model.ArtifactWebhooks, "service hooks", func() error {
			return p.writeHooks(ctx, w, org, func(pi map[string]any) bool {
				return strings.EqualFold(str(pi, "projectId"), pr.ID) && str(pi, "repository") == ""
			})
		}},
	})
	if err != nil {
		return err
	}
	if kinds.Has(model.ArtifactSecrets) {
		// Collect names even when the owning kinds were not requested.
		if !kinds.Has(model.ArtifactVariables) {
			err := p.c.list(ctx, p.c.api(svcCore, org, pp+"/_apis/distributedtask/variablegroups", nil, "-preview.2"), func(m json.RawMessage) error {
				var g struct {
					Name string `json:"name"`
				}
				_ = json.Unmarshal(m, &g)
				_, err := scrubRaw(m, func(n string) { addSecret("variableGroup:"+g.Name, n) })
				return err
			})
			if err != nil && !isForbidden(err) && !isNotFound(err) {
				return fmt.Errorf("variable group secret names: %w", err)
			}
		}
		if !kinds.Has(model.ArtifactPipelines) {
			if err := p.exportBuildDefinitions(ctx, org, pr, nil, discardWriter{}, "discard", addSecret); err != nil && !isForbidden(err) && !isNotFound(err) {
				return fmt.Errorf("pipeline secret names: %w", err)
			}
		}
		rw, err := w.Records(model.ArtifactSecrets, "secrets")
		if err != nil {
			return err
		}
		for _, s := range secrets {
			if err := rw.Write(s); err != nil {
				rw.Close()
				return err
			}
		}
		return rw.Close()
	}
	return nil
}

// exportWorkItems enumerates all work item IDs with ascending WIQL ID ranges
// (avoiding the 20,000 result cap), fetches them in batches with all fields
// and relations, then revisions, comments and attachments.
func (p *Provider) exportWorkItems(ctx context.Context, org string, pr *project, attachments bool, w provider.MetadataWriter) error {
	pp := escapeSeg(pr.Name)
	ids, err := p.allWorkItemIDs(ctx, org, pp)
	if err != nil {
		return err
	}
	prev := newPreviousItems(provider.PreviousOf(w))
	defer prev.close()
	items, err := w.Records(model.ArtifactWorkItems, "work_items")
	if err != nil {
		return err
	}
	revs, err := w.Records(model.ArtifactWorkItems, "work_item_revisions")
	if err != nil {
		items.Close()
		return err
	}
	comments, err := w.Records(model.ArtifactWorkItems, "work_item_comments")
	if err != nil {
		items.Close()
		revs.Close()
		return err
	}
	closeAll := func() error {
		e1, e2, e3 := items.Close(), revs.Close(), comments.Close()
		for _, e := range []error{e1, e2, e3} {
			if e != nil {
				return e
			}
		}
		return nil
	}
	for i := 0; i < len(ids); i += workItemBatchSize {
		batch := ids[i:min(i+workItemBatchSize, len(ids))]
		var resp struct {
			Value []json.RawMessage `json:"value"`
		}
		body := map[string]any{"ids": batch, "$expand": "All", "errorPolicy": "Omit"}
		if _, err := p.c.do(ctx, request{method: "POST", url: p.c.api(svcCore, org, pp+"/_apis/wit/workitemsbatch", nil, ""), body: body}, &resp); err != nil {
			_ = closeAll()
			return fmt.Errorf("fetching work items: %w", err)
		}
		for _, raw := range resp.Value {
			if string(raw) == "null" {
				continue
			}
			var wi workItem
			if err := json.Unmarshal(raw, &wi); err != nil {
				_ = closeAll()
				return err
			}
			was := prev.unchanged(wi)
			rec := workItemRecord{WorkItem: raw}
			if attachments {
				for _, rel := range wi.Relations {
					if rel.Rel != "AttachedFile" {
						continue
					}
					if ref, ok := was.attachment(w, rel.URL); ok {
						rec.Attachments = append(rec.Attachments, ref)
						continue
					}
					ref, err := p.downloadAttachment(ctx, wi.ID, rel, w)
					if err != nil {
						if isNotFound(err) || isForbidden(err) {
							w.Warn("work item %d: attachment %s unavailable: %v", wi.ID, rel.URL, err)
							continue
						}
						_ = closeAll()
						return err
					}
					rec.Attachments = append(rec.Attachments, ref)
				}
			}
			if err := items.Write(rec); err != nil {
				_ = closeAll()
				return err
			}
			if was != nil {
				if err := errors.Join(writeRaw(revs, was.revisions), writeRaw(comments, was.comments)); err != nil {
					_ = closeAll()
					return err
				}
				continue
			}
			if wi.Rev > 1 {
				err := p.c.listSkip(ctx, p.c.api(svcCore, org, pp+"/_apis/wit/workItems/"+strconv.Itoa(wi.ID)+"/revisions", nil, ""), 200, func(m json.RawMessage) error {
					return revs.Write(m)
				})
				if err != nil {
					_ = closeAll()
					return fmt.Errorf("work item %d revisions: %w", wi.ID, err)
				}
			}
			if fieldInt(wi.Fields, "System.CommentCount") > 0 {
				if err := p.exportComments(ctx, org, pp, wi.ID, comments); err != nil {
					_ = closeAll()
					return fmt.Errorf("work item %d comments: %w", wi.ID, err)
				}
			}
		}
	}
	if err := closeAll(); err != nil {
		return err
	}
	// Recycle bin (deleted work items) — best effort.
	if _, err := p.writeList(ctx, w, model.ArtifactWorkItems, "work_items_deleted", p.c.api(svcCore, org, pp+"/_apis/wit/recyclebin", nil, ""), nil); err != nil && !isForbidden(err) && !isNotFound(err) {
		return err
	}
	return nil
}

func (p *Provider) allWorkItemIDs(ctx context.Context, org, pp string) ([]int, error) {
	var ids []int
	last := 0
	for {
		query := fmt.Sprintf("SELECT [System.Id] FROM WorkItems WHERE [System.TeamProject] = @project AND [System.Id] > %d ORDER BY [System.Id] ASC", last)
		var resp struct {
			WorkItems []struct {
				ID int `json:"id"`
			} `json:"workItems"`
		}
		u := p.c.api(svcCore, org, pp+"/_apis/wit/wiql", url.Values{"$top": {strconv.Itoa(wiqlPageSize)}}, "")
		if _, err := p.c.do(ctx, request{method: "POST", url: u, body: map[string]string{"query": query}}, &resp); err != nil {
			return nil, fmt.Errorf("WIQL query: %w", err)
		}
		for _, wi := range resp.WorkItems {
			ids = append(ids, wi.ID)
			if wi.ID > last {
				last = wi.ID
			}
		}
		if len(resp.WorkItems) < wiqlPageSize {
			return ids, nil
		}
	}
}

func (p *Provider) exportComments(ctx context.Context, org, pp string, id int, rw provider.RecordWriter) error {
	base := p.c.api(svcCore, org, pp+"/_apis/wit/workItems/"+strconv.Itoa(id)+"/comments", url.Values{"$top": {"200"}, "order": {"asc"}}, "-preview.4")
	next := base
	for next != "" {
		var resp struct {
			Comments          []json.RawMessage `json:"comments"`
			ContinuationToken string            `json:"continuationToken"`
		}
		if _, err := p.c.getJSON(ctx, next, &resp); err != nil {
			return err
		}
		for _, c := range resp.Comments {
			if err := rw.Write(c); err != nil {
				return err
			}
		}
		if resp.ContinuationToken == "" || len(resp.Comments) == 0 {
			return nil
		}
		next = withParam(base, "continuationToken", resp.ContinuationToken)
	}
	return nil
}

func (p *Provider) downloadAttachment(ctx context.Context, wiID int, rel relation, w provider.MetadataWriter) (attachmentRef, error) {
	name, _ := rel.Attributes["name"].(string)
	if name == "" {
		name = "attachment"
	}
	guid := path.Base(strings.SplitN(rel.URL, "?", 2)[0])
	u := withParam(withParam(rel.URL, "download", "true"), "api-version", p.c.apiVersion)
	body, err := p.c.stream(ctx, u)
	if err != nil {
		return attachmentRef{}, err
	}
	defer body.Close()
	stored, err := w.Attachment(model.ArtifactWorkItems, fmt.Sprintf("work-items/%d/%s-%s", wiID, model.SanitizeKeySegment(guid), model.SanitizeKeySegment(name)), body)
	if err != nil {
		return attachmentRef{}, err
	}
	var size int64
	if v, ok := rel.Attributes["resourceSize"].(float64); ok {
		size = int64(v)
	}
	return attachmentRef{URL: rel.URL, Name: name, Path: stored, Size: size}, nil
}

func fieldInt(f map[string]json.RawMessage, k string) int {
	var n int
	if raw, ok := f[k]; ok {
		_ = json.Unmarshal(raw, &n)
	}
	return n
}

func (p *Provider) exportBoards(ctx context.Context, org string, pr *project, w provider.MetadataWriter) error {
	pp := escapeSeg(pr.Name)
	var nodes json.RawMessage
	if _, err := p.c.getJSON(ctx, p.c.api(svcCore, org, pp+"/_apis/wit/classificationnodes", url.Values{"$depth": {"100"}}, ""), &nodes); err != nil {
		return err
	}
	if err := w.Document(model.ArtifactBoards, "boards/classification_nodes", nodes); err != nil {
		return err
	}
	var types json.RawMessage
	if _, err := p.c.getJSON(ctx, p.c.api(svcCore, org, pp+"/_apis/wit/workitemtypes", nil, ""), &types); err != nil {
		return err
	}
	if err := w.Document(model.ArtifactBoards, "boards/work_item_types", types); err != nil {
		return err
	}
	queries, err := p.queryTree(ctx, org, pp)
	if err != nil {
		return err
	}
	if err := w.Document(model.ArtifactBoards, "boards/queries", queries); err != nil {
		return err
	}
	teams, err := p.projectTeams(ctx, org, pr)
	if err != nil {
		return err
	}
	rw, err := w.Records(model.ArtifactBoards, "boards/teams")
	if err != nil {
		return err
	}
	for _, t := range teams {
		var team struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}
		if err := json.Unmarshal(t, &team); err != nil {
			continue
		}
		tb := pp + "/" + escapeSeg(team.Name) + "/_apis/work"
		rec := map[string]any{"team": t}
		for key, suffix := range map[string]string{"settings": "/teamsettings", "fieldValues": "/teamsettings/teamfieldvalues", "iterations": "/teamsettings/iterations", "backlogs": "/backlogs"} {
			var v json.RawMessage
			if _, err := p.c.getJSON(ctx, p.c.api(svcCore, org, tb+suffix, nil, ""), &v); err != nil {
				if isNotFound(err) || isForbidden(err) {
					w.Warn("team %s %s: %v", team.Name, key, err)
					continue
				}
				rw.Close()
				return err
			}
			rec[key] = v
		}
		var boards listResponse
		if _, err := p.c.getJSON(ctx, p.c.api(svcCore, org, tb+"/boards", nil, ""), &boards); err == nil {
			var details []json.RawMessage
			for _, b := range boards.Value {
				var ref struct {
					ID string `json:"id"`
				}
				_ = json.Unmarshal(b, &ref)
				var d json.RawMessage
				if _, err := p.c.getJSON(ctx, p.c.api(svcCore, org, tb+"/boards/"+ref.ID, nil, ""), &d); err == nil {
					details = append(details, d)
				}
			}
			rec["boards"] = details
		}
		if err := rw.Write(rec); err != nil {
			rw.Close()
			return err
		}
	}
	return rw.Close()
}

// queryTree returns the full shared query hierarchy. The API limits $depth
// to 2, so folders with unexpanded children are fetched recursively.
func (p *Provider) queryTree(ctx context.Context, org, pp string) ([]any, error) {
	var resp struct {
		Value []map[string]any `json:"value"`
	}
	if _, err := p.c.getJSON(ctx, p.c.api(svcCore, org, pp+"/_apis/wit/queries", url.Values{"$depth": {"2"}, "$expand": {"all"}}, ""), &resp); err != nil {
		return nil, err
	}
	out := make([]any, 0, len(resp.Value))
	for _, n := range resp.Value {
		if err := p.expandQueryNode(ctx, org, pp, n, 0); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, nil
}

func (p *Provider) expandQueryNode(ctx context.Context, org, pp string, n map[string]any, depth int) error {
	if depth > 32 {
		return nil
	}
	children, _ := n["children"].([]any)
	if has, _ := n["hasChildren"].(bool); has && len(children) == 0 {
		id := str(n, "id")
		var full map[string]any
		if _, err := p.c.getJSON(ctx, p.c.api(svcCore, org, pp+"/_apis/wit/queries/"+id, url.Values{"$depth": {"2"}, "$expand": {"all"}}, ""), &full); err != nil {
			return err
		}
		children, _ = full["children"].([]any)
		n["children"] = children
	}
	for _, c := range children {
		if cm, ok := c.(map[string]any); ok {
			if err := p.expandQueryNode(ctx, org, pp, cm, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *Provider) exportProjectPipelines(ctx context.Context, org string, pr *project, w provider.MetadataWriter, onSecret func(scope, name string)) error {
	pp := escapeSeg(pr.Name)
	if err := p.exportBuildDefinitions(ctx, org, pr, nil, w, "pipelines/build_definitions", onSecret); err != nil {
		return err
	}
	// Classic release definitions live on the release management host.
	var relIDs []struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
	}
	err := p.c.list(ctx, p.c.api(svcVSRM, org, pp+"/_apis/release/definitions", nil, ""), func(m json.RawMessage) error {
		var d struct {
			ID   int    `json:"id"`
			Name string `json:"name"`
		}
		if err := json.Unmarshal(m, &d); err != nil {
			return err
		}
		relIDs = append(relIDs, d)
		return nil
	})
	if err != nil && !isNotFound(err) && !isForbidden(err) {
		return fmt.Errorf("release definitions: %w", err)
	}
	if err != nil {
		w.Warn("release definitions unavailable: %v", err)
	}
	rw, err := w.Records(model.ArtifactPipelines, "pipelines/release_definitions")
	if err != nil {
		return err
	}
	for _, d := range relIDs {
		var raw json.RawMessage
		if _, err := p.c.getJSON(ctx, p.c.api(svcVSRM, org, pp+"/_apis/release/definitions/"+strconv.Itoa(d.ID), nil, ""), &raw); err != nil {
			if isNotFound(err) {
				continue
			}
			rw.Close()
			return err
		}
		v, err := scrubRaw(raw, func(n string) { onSecret("releaseDefinition:"+d.Name, n) })
		if err != nil {
			rw.Close()
			return err
		}
		if err := rw.Write(v); err != nil {
			rw.Close()
			return err
		}
	}
	if err := rw.Close(); err != nil {
		return err
	}
	var tg json.RawMessage
	if _, err := p.c.getJSON(ctx, p.c.api(svcCore, org, pp+"/_apis/distributedtask/taskgroups", nil, "-preview.1"), &tg); err == nil {
		v, err := scrubRaw(tg, nil)
		if err != nil {
			return err
		}
		if err := w.Document(model.ArtifactPipelines, "pipelines/task_groups", v); err != nil {
			return err
		}
	} else if !isNotFound(err) && !isForbidden(err) {
		return err
	}
	var queues struct {
		Value []struct {
			ID   int    `json:"id"`
			Name string `json:"name"`
		} `json:"value"`
	}
	if _, err := p.c.getJSON(ctx, p.c.api(svcCore, org, pp+"/_apis/distributedtask/queues", nil, "-preview.1"), &queues); err == nil {
		if err := w.Document(model.ArtifactPipelines, "pipelines/agent_queues", queues.Value); err != nil {
			return err
		}
	} else if !isNotFound(err) && !isForbidden(err) {
		return err
	}
	envs, err := w.Records(model.ArtifactPipelines, "pipelines/environments")
	if err != nil {
		return err
	}
	err = p.c.list(ctx, p.c.api(svcCore, org, pp+"/_apis/distributedtask/environments", nil, "-preview.1"), func(m json.RawMessage) error {
		var e struct {
			ID int `json:"id"`
		}
		_ = json.Unmarshal(m, &e)
		rec := map[string]any{"environment": m}
		q := url.Values{"resourceType": {"environment"}, "resourceId": {strconv.Itoa(e.ID)}, "$expand": {"settings"}}
		if checks, err := p.c.listAll(ctx, p.c.api(svcCore, org, pp+"/_apis/pipelines/checks/configurations", q, "-preview.1")); err == nil {
			rec["checks"] = checks
		}
		return envs.Write(rec)
	})
	if cerr := envs.Close(); err == nil {
		err = cerr
	}
	if err != nil && !isNotFound(err) && !isForbidden(err) {
		return err
	}
	var dg json.RawMessage
	if _, err := p.c.getJSON(ctx, p.c.api(svcCore, org, pp+"/_apis/distributedtask/deploymentgroups", nil, "-preview.1"), &dg); err == nil {
		return w.Document(model.ArtifactPipelines, "pipelines/deployment_groups", dg)
	} else if !isNotFound(err) && !isForbidden(err) {
		return err
	}
	return nil
}

func (p *Provider) exportTeams(ctx context.Context, org string, pr *project, w provider.MetadataWriter) error {
	teams, err := p.projectTeams(ctx, org, pr)
	if err != nil {
		return err
	}
	rw, err := w.Records(model.ArtifactTeams, "teams")
	if err != nil {
		return err
	}
	for _, t := range teams {
		var team struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(t, &team)
		var members []json.RawMessage
		err := p.c.listSkip(ctx, p.c.api(svcCore, org, "_apis/projects/"+pr.ID+"/teams/"+team.ID+"/members", nil, ""), 100, func(m json.RawMessage) error {
			members = append(members, m)
			return nil
		})
		if err != nil && !isForbidden(err) {
			rw.Close()
			return err
		}
		if err := rw.Write(map[string]any{"team": t, "members": members}); err != nil {
			rw.Close()
			return err
		}
	}
	return rw.Close()
}

func (p *Provider) exportTestPlans(ctx context.Context, org string, pr *project, w provider.MetadataWriter) error {
	pp := escapeSeg(pr.Name)
	rw, err := w.Records(model.ArtifactTestPlans, "test_plans")
	if err != nil {
		return err
	}
	err = p.c.list(ctx, p.c.api(svcCore, org, pp+"/_apis/testplan/plans", nil, ""), func(m json.RawMessage) error {
		var plan struct {
			ID int `json:"id"`
		}
		_ = json.Unmarshal(m, &plan)
		pid := strconv.Itoa(plan.ID)
		suites, err := p.c.listAll(ctx, p.c.api(svcCore, org, pp+"/_apis/testplan/Plans/"+pid+"/suites", nil, ""))
		if err != nil {
			return err
		}
		var suiteRecs []map[string]any
		for _, s := range suites {
			var suite struct {
				ID int `json:"id"`
			}
			_ = json.Unmarshal(s, &suite)
			cases, err := p.c.listAll(ctx, p.c.api(svcCore, org, pp+"/_apis/testplan/Plans/"+pid+"/Suites/"+strconv.Itoa(suite.ID)+"/TestCase", nil, ""))
			if err != nil {
				return err
			}
			suiteRecs = append(suiteRecs, map[string]any{"suite": s, "testCases": cases})
		}
		return rw.Write(map[string]any{"plan": m, "suites": suiteRecs})
	})
	if cerr := rw.Close(); err == nil {
		err = cerr
	}
	return err
}

// exportFeeds writes Azure Artifacts feeds under scope ("" for organization
// feeds, "project/" for project feeds) with package version metadata.
// Package binaries are not downloaded.
func (p *Provider) exportFeeds(ctx context.Context, org, scope string, w provider.MetadataWriter) error {
	rw, err := w.Records(model.ArtifactPackages, "packages")
	if err != nil {
		return err
	}
	var feeds listResponse
	if _, err := p.c.getJSON(ctx, p.c.api(svcFeeds, org, scope+"_apis/packaging/feeds", nil, ""), &feeds); err != nil {
		rw.Close()
		return err
	}
	for _, f := range feeds.Value {
		var feed struct {
			ID      string          `json:"id"`
			Project json.RawMessage `json:"project"`
		}
		_ = json.Unmarshal(f, &feed)
		if scope == "" && len(feed.Project) > 0 && string(feed.Project) != "null" {
			continue // project-scoped feeds are exported with their project
		}
		var pkgs []json.RawMessage
		err := p.c.listSkip(ctx, p.c.api(svcFeeds, org, scope+"_apis/packaging/Feeds/"+feed.ID+"/packages", url.Values{"includeAllVersions": {"true"}}, ""), 1000, func(m json.RawMessage) error {
			pkgs = append(pkgs, m)
			return nil
		})
		if err != nil && !isForbidden(err) {
			rw.Close()
			return err
		}
		if err := rw.Write(map[string]any{"feed": f, "packages": pkgs}); err != nil {
			rw.Close()
			return err
		}
	}
	w.Skip(model.ArtifactPackages, "package binaries are not downloaded; feed and version metadata only")
	return rw.Close()
}
