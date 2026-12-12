package azuredevops

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/bogware/bilge-pump/internal/model"
)

func (im *importer) importProject(ctx context.Context) error {
	k := im.kinds
	if k.Has(model.ArtifactBoards) && im.r.Has("boards/classification_nodes") {
		if err := im.importClassificationNodes(ctx); err != nil {
			return err
		}
	}
	if k.Has(model.ArtifactTeams) && im.r.Has("teams") {
		if err := im.importTeams(ctx); err != nil {
			return err
		}
	}
	if (k.Has(model.ArtifactVariables) || k.Has(model.ArtifactSecrets)) && im.r.Has("variable_groups") {
		if err := im.importVariableGroups(ctx); err != nil {
			return err
		}
	}
	if k.Has(model.ArtifactServiceConns) && im.r.Has("service_connections") {
		_ = im.r.Records("service_connections", func(dec func(any) error) error {
			var sc struct {
				Name string `json:"name"`
				Type string `json:"type"`
				URL  string `json:"url"`
			}
			if dec(&sc) == nil {
				im.rep.Skipped[model.ArtifactServiceConns]++
				im.manual("Create service connection %q (type %s, url %s) with fresh credentials.", sc.Name, sc.Type, sc.URL)
			}
			return nil
		})
	}
	if k.Has(model.ArtifactPipelines) {
		if err := im.importProjectPipelines(ctx); err != nil {
			return err
		}
	}
	if k.Has(model.ArtifactWiki) && im.r.Has("wikis") {
		if err := im.importCodeWikis(ctx); err != nil {
			return err
		}
	}
	if k.Has(model.ArtifactWorkItems) && im.r.Has("work_items") {
		if err := im.importWorkItems(ctx); err != nil {
			return err
		}
	}
	if k.Has(model.ArtifactTestPlans) && im.r.Has("test_plans") {
		im.rep.Skipped[model.ArtifactTestPlans]++
		im.manual("Test plans and suites are not recreated automatically; test case work items were restored with work items. See test_plans.jsonl.")
	}
	if k.Has(model.ArtifactWebhooks) && im.r.Has("webhooks") {
		im.manualHooks()
	}
	if k.Has(model.ArtifactPermissions) && im.r.Has("permissions") {
		im.rep.Skipped[model.ArtifactPermissions]++
		im.manual("Project permissions reference source-organization identities; review permissions.json and reapply them in project %s.", im.pr.Name)
	}
	return nil
}

func (im *importer) importClassificationNodes(ctx context.Context) error {
	var roots []map[string]any
	var wrapped struct {
		Value []map[string]any `json:"value"`
	}
	if err := im.r.Document("boards/classification_nodes", &wrapped); err != nil {
		return fmt.Errorf("reading classification nodes: %w", err)
	}
	roots = wrapped.Value
	for _, root := range roots {
		structure := "Areas"
		if strings.EqualFold(str(root, "structureType"), "iteration") {
			structure = "Iterations"
		}
		var walk func(n map[string]any, path string)
		walk = func(n map[string]any, path string) {
			children, _ := n["children"].([]any)
			for _, c := range children {
				cm, ok := c.(map[string]any)
				if !ok {
					continue
				}
				child := path + `\` + str(cm, "name")
				attrs, _ := cm["attributes"].(map[string]any)
				im.ensureNode(ctx, structure, child, attrs)
				im.rep.Created[model.ArtifactBoards]++
				walk(cm, child)
			}
		}
		walk(root, im.pr.Name)
	}
	return nil
}

func (im *importer) importTeams(ctx context.Context) error {
	return im.r.Records("teams", func(dec func(any) error) error {
		var rec struct {
			Team struct {
				Name        string `json:"name"`
				Description string `json:"description"`
			} `json:"team"`
			Members []json.RawMessage `json:"members"`
		}
		if err := dec(&rec); err != nil {
			return err
		}
		name := rec.Team.Name
		if im.srcPrj != "" && strings.EqualFold(name, im.srcPrj+" Team") {
			name = im.pr.Name + " Team" // default team exists already
			im.rep.Skipped[model.ArtifactTeams]++
		} else {
			body := map[string]any{"name": name, "description": rec.Team.Description}
			if _, err := im.mutate(ctx, request{method: http.MethodPost, url: im.api("_apis/projects/"+im.pr.ID+"/teams", nil, ""), body: body}, nil); err != nil {
				if !isConflict(err) && statusOf(err) != http.StatusBadRequest {
					im.warn("team %s: %v", name, err)
				}
				im.rep.Skipped[model.ArtifactTeams]++
			} else {
				im.rep.Created[model.ArtifactTeams]++
			}
		}
		if len(rec.Members) > 0 {
			im.manual("Add %d member(s) to team %q (source identities cannot be mapped automatically).", len(rec.Members), name)
		}
		return nil
	})
}

func (im *importer) importVariableGroups(ctx context.Context) error {
	return im.r.Records("variable_groups", func(dec func(any) error) error {
		var g map[string]any
		if err := dec(&g); err != nil {
			return err
		}
		name := str(g, "name")
		if strings.EqualFold(str(g, "type"), "AzureKeyVault") {
			im.rep.Skipped[model.ArtifactVariables]++
			im.manual("Recreate Key Vault-linked variable group %q and link it to its vault.", name)
			return nil
		}
		vars, _ := g["variables"].(map[string]any)
		for vn, vv := range vars {
			m, ok := vv.(map[string]any)
			if !ok {
				continue
			}
			if sec, _ := m["isSecret"].(bool); sec {
				if im.kinds.Has(model.ArtifactSecrets) {
					m["value"] = model.SecretPlaceholder(vn)
					im.rep.PlaceholderSecrets = append(im.rep.PlaceholderSecrets, fmt.Sprintf("variable group %s: %s", name, vn))
				} else {
					delete(vars, vn)
					im.warn("variable group %s: secret %s omitted (secrets not selected)", name, vn)
				}
			}
		}
		body := map[string]any{
			"name": name, "description": g["description"], "type": "Vsts", "variables": vars,
			"variableGroupProjectReferences": []any{map[string]any{
				"name": name, "description": g["description"],
				"projectReference": map[string]any{"id": im.pr.ID, "name": im.pr.Name},
			}},
		}
		if _, err := im.mutate(ctx, request{method: http.MethodPost, url: im.p.c.api(svcCore, im.org, "_apis/distributedtask/variablegroups", nil, "-preview.2"), body: body}, nil); err != nil {
			im.rep.Skipped[model.ArtifactVariables]++
			im.warn("variable group %s: %v", name, err)
			return nil
		}
		im.rep.Created[model.ArtifactVariables]++
		return nil
	})
}

func (im *importer) importProjectPipelines(ctx context.Context) error {
	if im.r.Has("pipelines/environments") {
		err := im.r.Records("pipelines/environments", func(dec func(any) error) error {
			var rec struct {
				Environment struct {
					Name        string `json:"name"`
					Description string `json:"description"`
				} `json:"environment"`
				Checks []json.RawMessage `json:"checks"`
			}
			if err := dec(&rec); err != nil {
				return err
			}
			body := map[string]any{"name": rec.Environment.Name, "description": rec.Environment.Description}
			if _, err := im.mutate(ctx, request{method: http.MethodPost, url: im.api(im.pp()+"/_apis/distributedtask/environments", nil, "-preview.1"), body: body}, nil); err != nil {
				im.rep.Skipped[model.ArtifactPipelines]++
				im.warn("environment %s: %v", rec.Environment.Name, err)
				return nil
			}
			im.rep.Created[model.ArtifactPipelines]++
			if len(rec.Checks) > 0 {
				im.manual("Reconfigure %d approval/check(s) on environment %q.", len(rec.Checks), rec.Environment.Name)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	if im.r.Has("pipelines/release_definitions") {
		srcQueues := im.sourceQueueNames()
		queues := map[string]int{}
		err := im.r.Records("pipelines/release_definitions", func(dec func(any) error) error {
			var def map[string]any
			if err := dec(&def); err != nil {
				return err
			}
			name := str(def, "name")
			for _, k := range []string{"id", "url", "_links", "revision", "createdBy", "createdOn", "modifiedBy", "modifiedOn", "projectReference", "lastRelease"} {
				delete(def, k)
			}
			im.placeholderVars(def, "release "+name)
			if envs, ok := def["environments"].([]any); ok {
				for _, e := range envs {
					if em, ok := e.(map[string]any); ok {
						delete(em, "id")
						delete(em, "currentRelease")
						im.placeholderVars(em, "release "+name+"/"+str(em, "name"))
						im.remapReleaseQueues(ctx, em, srcQueues, queues, name)
					}
				}
			}
			if _, err := im.mutate(ctx, request{method: http.MethodPost, url: im.p.c.api(svcVSRM, im.org, im.pp()+"/_apis/release/definitions", nil, ""), body: def}, nil); err != nil {
				im.rep.Skipped[model.ArtifactPipelines]++
				im.manual("Recreate release definition %q manually (automatic restore failed: %v).", name, err)
				return nil
			}
			im.rep.Created[model.ArtifactPipelines]++
			return nil
		})
		if err != nil {
			return err
		}
	}
	if im.r.Has("pipelines/task_groups") {
		im.manual("Task groups are not recreated automatically; see pipelines/task_groups.json.")
	}
	return nil
}

// placeholderVars replaces secret variable values in def["variables"].
func (im *importer) placeholderVars(def map[string]any, scope string) {
	vars, ok := def["variables"].(map[string]any)
	if !ok {
		return
	}
	for vn, vv := range vars {
		if m, ok := vv.(map[string]any); ok {
			if sec, _ := m["isSecret"].(bool); sec {
				if im.kinds.Has(model.ArtifactSecrets) {
					m["value"] = model.SecretPlaceholder(vn)
					im.rep.PlaceholderSecrets = append(im.rep.PlaceholderSecrets, scope+": "+vn)
				} else {
					delete(vars, vn)
				}
			}
		}
	}
}

func (im *importer) importCodeWikis(ctx context.Context) error {
	var wikis []wiki
	if err := im.r.Document("wikis", &wikis); err != nil {
		return fmt.Errorf("reading wikis: %w", err)
	}
	for _, w := range wikis {
		if w.Type != "codeWiki" {
			continue
		}
		if w.RepositoryName == "" {
			im.manual("Re-publish code wiki %q (source repository unknown).", w.Name)
			continue
		}
		var repo repository
		if _, err := im.p.c.getJSON(ctx, im.api(im.pp()+"/_apis/git/repositories/"+escapeSeg(w.RepositoryName), nil, ""), &repo); err != nil {
			im.manual("Re-publish code wiki %q from repository %s after restoring it.", w.Name, w.RepositoryName)
			continue
		}
		body := map[string]any{"name": w.Name, "type": "codeWiki", "projectId": im.pr.ID, "repositoryId": repo.ID, "mappedPath": w.MappedPath}
		if len(w.Versions) > 0 {
			body["version"] = map[string]string{"version": w.Versions[0].Version}
		}
		if _, err := im.mutate(ctx, request{method: http.MethodPost, url: im.api(im.pp()+"/_apis/wiki/wikis", nil, ""), body: body}, nil); err != nil {
			if !isConflict(err) {
				im.warn("code wiki %s: %v", w.Name, err)
			}
			im.rep.Skipped[model.ArtifactWiki]++
			continue
		}
		im.rep.Created[model.ArtifactWiki]++
	}
	return nil
}

// ---------------------------------------------------------------------------
// Work items
// ---------------------------------------------------------------------------

// readOnlyFields are never written on create.
var readOnlyFields = map[string]bool{
	"System.Id": true, "System.Rev": true, "System.Watermark": true, "System.TeamProject": true,
	"System.AreaId": true, "System.IterationId": true, "System.NodeName": true,
	"System.AuthorizedAs": true, "System.AuthorizedDate": true, "System.RevisedDate": true,
	"System.PersonId": true, "System.CommentCount": true, "System.ExternalLinkCount": true,
	"System.HyperLinkCount": true, "System.AttachedFileCount": true, "System.RelatedLinkCount": true,
	"System.RemoteLinkCount": true, "System.BoardColumn": true, "System.BoardColumnDone": true,
	"System.BoardLane": true, "System.Parent": true, "System.History": true, "System.WorkItemType": true,
	"System.ChangedDate": true, "System.ChangedBy": true,
}

// bypassOnlyFields can only be written with bypassRules.
var bypassOnlyFields = map[string]bool{
	"System.CreatedDate": true, "System.CreatedBy": true,
	"Microsoft.VSTS.Common.StateChangeDate": true, "Microsoft.VSTS.Common.ActivatedDate": true,
	"Microsoft.VSTS.Common.ActivatedBy": true, "Microsoft.VSTS.Common.ClosedDate": true,
	"Microsoft.VSTS.Common.ClosedBy": true, "Microsoft.VSTS.Common.ResolvedDate": true,
	"Microsoft.VSTS.Common.ResolvedBy": true,
}

var levelField = regexp.MustCompile(`^System\.(AreaLevel|IterationLevel)\d+$`)

var wiURLID = regexp.MustCompile(`(?i)/_apis/wit/workitems/(\d+)$`)

type wiComment struct {
	WorkItemID  int             `json:"workItemId"`
	Text        string          `json:"text"`
	CreatedBy   json.RawMessage `json:"createdBy"`
	CreatedDate string          `json:"createdDate"`
	IsDeleted   bool            `json:"isDeleted"`
}

// importWorkItems recreates work items in ID order, then comments, and
// finally links between restored items using the source->target ID map.
func (im *importer) importWorkItems(ctx context.Context) error {
	type item struct {
		wi   workItem
		atts []attachmentRef
	}
	var items []item
	if err := im.r.Records("work_items", func(dec func(any) error) error {
		var rec workItemRecord
		if err := dec(&rec); err != nil {
			return err
		}
		var wi workItem
		if err := json.Unmarshal(rec.WorkItem, &wi); err != nil {
			return err
		}
		items = append(items, item{wi: wi, atts: rec.Attachments})
		return nil
	}); err != nil {
		return fmt.Errorf("reading work items: %w", err)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].wi.ID < items[j].wi.ID })

	comments := map[int][]wiComment{}
	_ = im.r.Records("work_item_comments", func(dec func(any) error) error {
		var c wiComment
		if dec(&c) == nil && !c.IsDeleted {
			comments[c.WorkItemID] = append(comments[c.WorkItemID], c)
		}
		return nil
	})

	// Classification paths first.
	for _, it := range items {
		for field, structure := range map[string]string{"System.AreaPath": "Areas", "System.IterationPath": "Iterations"} {
			var pth string
			if raw, ok := it.wi.Fields[field]; ok && json.Unmarshal(raw, &pth) == nil && pth != "" {
				im.ensureNode(ctx, structure, im.remapPath(pth), nil)
			}
		}
	}

	idMap := map[int]int{}
	bypass := true
	for _, it := range items {
		newID, err := im.createWorkItem(ctx, it.wi, it.atts, &bypass)
		if err != nil {
			im.rep.Skipped[model.ArtifactWorkItems]++
			im.warn("work item %d: %v", it.wi.ID, err)
			continue
		}
		idMap[it.wi.ID] = newID
		im.rep.Created[model.ArtifactWorkItems]++
		for _, c := range comments[it.wi.ID] {
			u, d := identity(c.CreatedBy)
			text := htmlNote(im.attribution("comment", im.creditUser(u, d), c.CreatedDate)) + im.neutralize(c.Text)
			if _, err := im.mutate(ctx, request{method: http.MethodPost, url: im.api(fmt.Sprintf("%s/_apis/wit/workItems/%d/comments", im.pp(), newID), nil, "-preview.4"), body: map[string]string{"text": text}}, nil); err != nil {
				im.warn("work item %d comment: %v", it.wi.ID, err)
			}
		}
	}

	// Links.
	type link struct {
		from, to int
		rel      string
	}
	seen := map[link]bool{}
	var pending []link
	external := 0
	for _, it := range items {
		if _, ok := idMap[it.wi.ID]; !ok {
			continue
		}
		for _, rel := range it.wi.Relations {
			m := wiURLID.FindStringSubmatch(rel.URL)
			if m == nil {
				if rel.Rel == "ArtifactLink" {
					external++
				}
				continue
			}
			to, _ := strconv.Atoi(m[1])
			l := link{from: it.wi.ID, to: to, rel: rel.Rel}
			// Canonicalize reciprocal link pairs so each link is added once.
			switch {
			case strings.HasSuffix(l.rel, "-Reverse"):
				l = link{from: to, to: it.wi.ID, rel: strings.TrimSuffix(l.rel, "-Reverse") + "-Forward"}
			case l.rel == "System.LinkTypes.Related" && l.to < l.from:
				l = link{from: to, to: it.wi.ID, rel: l.rel}
			}
			if seen[l] {
				continue
			}
			seen[l] = true
			pending = append(pending, l)
		}
	}
	for _, l := range pending {
		from, ok1 := idMap[l.from]
		to, ok2 := idMap[l.to]
		if !ok1 || !ok2 {
			im.warn("link %s %d -> %d skipped: linked work item was not restored", l.rel, l.from, l.to)
			continue
		}
		ops := []patchOp{{Op: "add", Path: "/relations/-", Value: map[string]any{
			"rel": l.rel, "url": im.p.webBase(im.org) + "/_apis/wit/workItems/" + strconv.Itoa(to),
		}}}
		// The project-scoped route lets the write guard see the project.
		if _, err := im.mutate(ctx, request{method: http.MethodPatch, url: im.api(fmt.Sprintf("%s/_apis/wit/workitems/%d", im.pp(), from), im.notifyQuery(), ""), body: ops, contentType: "application/json-patch+json"}, nil); err != nil {
			im.warn("link %s %d -> %d: %v", l.rel, l.from, l.to, err)
		}
	}
	if external > 0 {
		im.warn("%d artifact link(s) (commits, branches, builds) reference source-project IDs and were not recreated", external)
	}
	return nil
}

// createWorkItem creates one work item. *bypass is cleared (for the rest of
// the import) when the caller lacks the "bypass rules" permission.
func (im *importer) createWorkItem(ctx context.Context, wi workItem, atts []attachmentRef, bypass *bool) (int, error) {
	var typ string
	if raw, ok := wi.Fields["System.WorkItemType"]; ok {
		_ = json.Unmarshal(raw, &typ)
	}
	if typ == "" {
		return 0, fmt.Errorf("missing work item type")
	}
	createdBy, createdByName := identity(wi.Fields["System.CreatedBy"])
	var createdDate string
	_ = json.Unmarshal(wi.Fields["System.CreatedDate"], &createdDate)

	// Upload attachments before creating the item so they can be linked in the same request.
	var attOps []patchOp
	for _, a := range atts {
		u, err := im.uploadAttachment(ctx, a)
		if err != nil {
			im.warn("work item %d attachment %s: %v", wi.ID, a.Name, err)
			continue
		}
		if u != "" {
			attOps = append(attOps, patchOp{Op: "add", Path: "/relations/-", Value: map[string]any{"rel": "AttachedFile", "url": u, "attributes": map[string]any{"name": a.Name}}})
		}
		im.rep.Created[model.ArtifactAttachments]++
	}
	hyperlinks := []patchOp{}
	for _, rel := range wi.Relations {
		if rel.Rel == "Hyperlink" {
			hyperlinks = append(hyperlinks, patchOp{Op: "add", Path: "/relations/-", Value: map[string]any{"rel": "Hyperlink", "url": rel.URL}})
		}
	}

	build := func(useBypass, withState bool) []patchOp {
		var ops []patchOp
		keys := make([]string, 0, len(wi.Fields))
		for k := range wi.Fields {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if readOnlyFields[k] || levelField.MatchString(k) || strings.HasPrefix(k, "WEF_") {
				continue
			}
			if bypassOnlyFields[k] && !useBypass {
				continue
			}
			if !withState && (k == "System.State" || k == "System.Reason") {
				continue
			}
			raw := wi.Fields[k]
			var v any
			switch k {
			case "System.AreaPath", "System.IterationPath":
				var s string
				_ = json.Unmarshal(raw, &s)
				v = im.remapPath(s)
			case "System.AssignedTo":
				// Assigning notifies the assignee: only users the user map
				// names are assigned unless the restore may notify people.
				u, d := identity(raw)
				if u == "" && d == "" {
					continue
				}
				if im.opts.NotifyUsers {
					v = im.mapUser(u, d)
				} else if m, ok := im.mappedUser(u, d); ok {
					v = m
				} else {
					continue
				}
			default:
				if u, d := identity(raw); (u != "" || d != "") && isIdentityValue(raw) {
					v = im.creditUser(u, d)
				} else if err := json.Unmarshal(raw, &v); err != nil {
					continue
				} else if s, ok := v.(string); ok {
					v = im.neutralize(s)
				}
			}
			ops = append(ops, patchOp{Op: "add", Path: "/fields/" + k, Value: v})
		}
		if note := im.attribution(fmt.Sprintf("work item #%d", wi.ID), im.creditUser(createdBy, createdByName), createdDate); note != "" {
			ops = append(ops, patchOp{Op: "add", Path: "/fields/System.History", Value: htmlNote(note)})
		}
		ops = append(ops, attOps...)
		return append(ops, hyperlinks...)
	}

	try := func(useBypass, withState bool) (int, error) {
		q := im.notifyQuery()
		if useBypass {
			q.Set("bypassRules", "true")
		}
		var created struct {
			ID int `json:"id"`
		}
		ok, err := im.mutate(ctx, request{method: http.MethodPost, url: im.api(im.pp()+"/_apis/wit/workitems/$"+url.PathEscape(typ), q, ""), body: build(useBypass, withState), contentType: "application/json-patch+json"}, &created)
		if err != nil {
			return 0, err
		}
		if !ok { // dry run: synthesize a stable fake ID
			return -wi.ID, nil
		}
		return created.ID, nil
	}

	if *bypass {
		id, err := try(true, true)
		if err == nil {
			return id, nil
		}
		if !isForbidden(err) && statusOf(err) != http.StatusBadRequest {
			return 0, err
		}
		*bypass = false
		im.warn("creating work items with bypassRules failed (%v); continuing without original dates/authors", err)
	}
	id, err := try(false, true)
	if err == nil {
		return id, nil
	}
	if statusOf(err) == http.StatusBadRequest {
		id, err2 := try(false, false)
		if err2 == nil {
			im.warn("work item %d: original state could not be set; created in its initial state", wi.ID)
			return id, nil
		}
	}
	return 0, err
}

func isIdentityValue(raw json.RawMessage) bool {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return false
	}
	_, a := obj["uniqueName"]
	_, b := obj["displayName"]
	return a || b
}

// uploadAttachment uploads a stored attachment and returns its new URL.
func (im *importer) uploadAttachment(ctx context.Context, a attachmentRef) (string, error) {
	if a.Path == "" {
		return "", nil
	}
	rc, err := im.r.Attachment(a.Path)
	if err != nil {
		return "", err
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		return "", err
	}
	var resp struct {
		URL string `json:"url"`
	}
	if _, err := im.mutate(ctx, request{method: http.MethodPost, url: im.api(im.pp()+"/_apis/wit/attachments", url.Values{"fileName": {a.Name}}, ""), rawBody: data, contentType: "application/octet-stream"}, &resp); err != nil {
		return "", err
	}
	return resp.URL, nil
}

// defaultQueue is the Microsoft-hosted agent queue every project has.
const defaultQueue = "Azure Pipelines"

// sourceQueueNames maps the source project's agent queue IDs to names, from
// pipelines/agent_queues or, for older snapshots, the queues named by build
// definitions.
func (im *importer) sourceQueueNames() map[int]string {
	out := map[int]string{}
	if im.r.Has("pipelines/agent_queues") {
		var qs []struct {
			ID   int    `json:"id"`
			Name string `json:"name"`
		}
		if im.r.Document("pipelines/agent_queues", &qs) == nil {
			for _, q := range qs {
				out[q.ID] = q.Name
			}
		}
	}
	if im.r.Has("pipelines/build_definitions") {
		_ = im.r.Records("pipelines/build_definitions", func(dec func(any) error) error {
			var d struct {
				Queue struct {
					ID   int    `json:"id"`
					Name string `json:"name"`
				} `json:"queue"`
			}
			if dec(&d) == nil && d.Queue.ID > 0 && d.Queue.Name != "" && out[d.Queue.ID] == "" {
				out[d.Queue.ID] = d.Queue.Name
			}
			return nil
		})
	}
	return out
}

// remapReleaseQueues points the agent phases of a release stage at the
// target project's queues: queue IDs are per project, so the source IDs are
// mapped by queue name, falling back to the hosted queue.
func (im *importer) remapReleaseQueues(ctx context.Context, stage map[string]any, src map[int]string, cache map[string]int, def string) {
	phases, _ := stage["deployPhases"].([]any)
	for _, ph := range phases {
		pm, _ := ph.(map[string]any)
		di, _ := pm["deploymentInput"].(map[string]any)
		qf, ok := di["queueId"].(float64)
		if !ok || qf <= 0 {
			continue
		}
		name := src[int(qf)]
		id := 0
		var lookupErr error
		if name != "" {
			id, lookupErr = im.queueID(ctx, cache, name)
		}
		what := "an unknown agent queue"
		if name != "" {
			what = fmt.Sprintf("agent queue %q, which the target project does not have", name)
		}
		if id == 0 {
			var err error
			if id, err = im.queueID(ctx, cache, defaultQueue); id != 0 {
				im.manual("Release %q stage %q used %s; it now runs on %q. Review the stage's agent pool.", def, str(stage, "name"), what, defaultQueue)
			} else {
				if lookupErr == nil {
					lookupErr = err
				}
				why := ""
				if lookupErr != nil {
					why = fmt.Sprintf(" (looking up queues failed: %v)", lookupErr)
				}
				im.manual("Release %q stage %q used %s, and no %q queue was found%s; set the stage's agent pool before running it.", def, str(stage, "name"), what, defaultQueue, why)
			}
		}
		if id != 0 {
			di["queueId"] = id
		} else {
			delete(di, "queueId") // the source project's ID means nothing here
		}
	}
}
