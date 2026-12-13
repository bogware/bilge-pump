package github

import (
	"context"
	"fmt"
	"strings"

	"github.com/bogware/bilge-pump/internal/model"
)

const qTargetRepo = `query($owner:String!,$name:String!){repository(owner:$owner,name:$name){id owner{id login}
discussionCategories(first:100){nodes{id name}}}}`

const qTargetDiscussions = `query($owner:String!,$name:String!,$cursor:String){repository(owner:$owner,name:$name){
discussions(first:100,after:$cursor){pageInfo{hasNextPage endCursor} nodes{body}}}}`

const mCreateDiscussion = `mutation($repo:ID!,$cat:ID!,$title:String!,$body:String!){createDiscussion(input:{repositoryId:$repo,categoryId:$cat,title:$title,body:$body}){discussion{id}}}`
const mAddDiscussionComment = `mutation($d:ID!,$body:String!,$reply:ID){addDiscussionComment(input:{discussionId:$d,body:$body,replyToId:$reply}){comment{id}}}`
const mMarkAnswer = `mutation($id:ID!){markDiscussionCommentAsAnswer(input:{id:$id}){clientMutationId}}`
const mCloseDiscussion = `mutation($id:ID!){closeDiscussion(input:{discussionId:$id}){clientMutationId}}`

type targetRepo struct {
	Repository *struct {
		ID    string `json:"id"`
		Owner struct {
			ID    string `json:"id"`
			Login string `json:"login"`
		} `json:"owner"`
		DiscussionCategories struct {
			Nodes []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"nodes"`
		} `json:"discussionCategories"`
	} `json:"repository"`
}

func (im *importer) targetRepo(ctx context.Context) (*targetRepo, error) {
	var tr targetRepo
	if err := im.a.graphql(ctx, qTargetRepo, map[string]any{"owner": im.t.Owner, "name": im.t.Name}, &tr); err != nil {
		return nil, err
	}
	if tr.Repository == nil {
		return nil, fmt.Errorf("target repository %s/%s not visible to GraphQL", im.t.Owner, im.t.Name)
	}
	return &tr, nil
}

func (im *importer) repoDiscussions(ctx context.Context) error {
	if im.missing {
		return im.countMissing("discussions", model.ArtifactDiscussions)
	}
	discussions, err := im.loadAll("discussions")
	if err != nil || len(discussions) == 0 {
		return err
	}
	tr, err := im.targetRepo(ctx)
	if err != nil {
		return err
	}
	cats := map[string]string{}
	for _, c := range tr.Repository.DiscussionCategories.Nodes {
		cats[strings.ToLower(c.Name)] = c.ID
	}
	done := map[string]bool{}
	vars := map[string]any{"owner": im.t.Owner, "name": im.t.Name, "cursor": nil}
	for {
		var data struct {
			Repository struct {
				Discussions struct {
					PageInfo pageInfo `json:"pageInfo"`
					Nodes    []struct {
						Body string `json:"body"`
					} `json:"nodes"`
				} `json:"discussions"`
			} `json:"repository"`
		}
		if err := im.a.graphql(ctx, qTargetDiscussions, vars, &data); err != nil {
			return err
		}
		for _, n := range data.Repository.Discussions.Nodes {
			if m := markerRE.FindStringSubmatch(n.Body); m != nil {
				done[m[1]] = true
			}
		}
		if !data.Repository.Discussions.PageInfo.HasNextPage {
			break
		}
		vars["cursor"] = data.Repository.Discussions.PageInfo.EndCursor
	}
	for _, d := range discussions {
		url := str(d, "url")
		if done[url] {
			im.skipped(model.ArtifactDiscussions)
			continue
		}
		catID, ok := cats[strings.ToLower(str(d, "category", "name"))]
		if !ok {
			im.skipped(model.ArtifactDiscussions)
			im.manual("discussion %q: category %q does not exist in %s/%s; create it and re-run the restore", str(d, "title"), str(d, "category", "name"), im.t.Owner, im.t.Name)
			continue
		}
		body := im.header(str(d, "author", "login"), str(d, "createdAt")) + im.neutralize(str(d, "body")) + marker(url)
		var created struct {
			CreateDiscussion struct {
				Discussion struct {
					ID string `json:"id"`
				} `json:"discussion"`
			} `json:"createDiscussion"`
		}
		if err := im.mutate(ctx, mCreateDiscussion, map[string]any{"repo": tr.Repository.ID, "cat": catID, "title": im.neutralizeRefs(str(d, "title")), "body": body}, &created); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			im.warn("discussion %q: %v", str(d, "title"), err)
			im.skipped(model.ArtifactDiscussions)
			continue
		}
		im.created(model.ArtifactDiscussions)
		did := created.CreateDiscussion.Discussion.ID
		if did == "" {
			continue // dry run
		}
		for _, c := range arr(d, "comments") {
			cid, err := im.addDiscussionComment(ctx, did, c, nil)
			if err != nil {
				im.warn("discussion %q comment: %v", str(d, "title"), err)
				continue
			}
			if boolean(c, "isAnswer") {
				if err := im.mutate(ctx, mMarkAnswer, map[string]any{"id": cid}, nil); err != nil {
					im.warn("marking answer: %v", err)
				}
			}
			for _, r := range arr(c, "replies") {
				if _, err := im.addDiscussionComment(ctx, did, r, cid); err != nil {
					im.warn("discussion %q reply: %v", str(d, "title"), err)
				}
			}
		}
		if boolean(d, "closed") {
			if err := im.mutate(ctx, mCloseDiscussion, map[string]any{"id": did}, nil); err != nil {
				im.warn("closing discussion %q: %v", str(d, "title"), err)
			}
		}
	}
	return nil
}

func (im *importer) addDiscussionComment(ctx context.Context, did string, c obj, replyTo any) (string, error) {
	var out struct {
		AddDiscussionComment struct {
			Comment struct {
				ID string `json:"id"`
			} `json:"comment"`
		} `json:"addDiscussionComment"`
	}
	body := im.header(str(c, "author", "login"), str(c, "createdAt")) + im.neutralize(str(c, "body"))
	err := im.mutate(ctx, mAddDiscussionComment, map[string]any{"d": did, "body": body, "reply": replyTo}, &out)
	return out.AddDiscussionComment.Comment.ID, err
}

// ---------------------------------------------------------------------------
// Projects (v2)
// ---------------------------------------------------------------------------

const qOwnerProjects = `query($login:String!){repositoryOwner(login:$login){id ... on ProjectV2Owner{projectsV2(first:100){nodes{id title}}}}}`
const mCreateProject = `mutation($owner:ID!,$title:String!,$repo:ID){createProjectV2(input:{ownerId:$owner,title:$title,repositoryId:$repo}){projectV2{id fields(first:50){nodes{... on ProjectV2FieldCommon{id name}}}}}}`
const mUpdateProject = `mutation($id:ID!,$desc:String,$readme:String,$public:Boolean,$closed:Boolean){updateProjectV2(input:{projectId:$id,shortDescription:$desc,readme:$readme,public:$public,closed:$closed}){projectV2{id}}}`
const mCreateField = `mutation($p:ID!,$type:ProjectV2CustomFieldType!,$name:String!,$opts:[ProjectV2SingleSelectFieldOptionInput!]){createProjectV2Field(input:{projectId:$p,dataType:$type,name:$name,singleSelectOptions:$opts}){projectV2Field{... on ProjectV2FieldCommon{id name} ... on ProjectV2SingleSelectField{options{id name}}}}}`
const mAddDraft = `mutation($p:ID!,$title:String!,$body:String){addProjectV2DraftIssue(input:{projectId:$p,title:$title,body:$body}){projectItem{id}}}`
const mAddItem = `mutation($p:ID!,$c:ID!){addProjectV2ItemById(input:{projectId:$p,contentId:$c}){item{id}}}`
const mSetField = `mutation($p:ID!,$i:ID!,$f:ID!,$v:ProjectV2FieldValue!){updateProjectV2ItemFieldValue(input:{projectId:$p,itemId:$i,fieldId:$f,value:$v}){projectV2Item{id}}}`
const qIssueNode = `query($owner:String!,$name:String!,$n:Int!){repository(owner:$owner,name:$name){issueOrPullRequest(number:$n){... on Issue{id} ... on PullRequest{id}}}}`

func (im *importer) repoProjects(ctx context.Context) error {
	if im.missing {
		return im.countMissing("projects_v2", model.ArtifactProjects)
	}
	tr, err := im.targetRepo(ctx)
	if err != nil {
		return err
	}
	return im.projects(ctx, tr.Repository.ID)
}

func (im *importer) orgProjects(ctx context.Context) error { return im.projects(ctx, "") }

type fieldInfo struct {
	id      string
	options map[string]string // option name -> id
}

func (im *importer) projects(ctx context.Context, repoID string) error {
	projects, err := im.loadAll("projects_v2")
	if err != nil || len(projects) == 0 {
		return err
	}
	items, err := im.loadGroupedStr("projects_v2_items", "project_id")
	if err != nil {
		return err
	}
	var owner struct {
		RepositoryOwner *struct {
			ID         string `json:"id"`
			ProjectsV2 struct {
				Nodes []struct {
					ID    string `json:"id"`
					Title string `json:"title"`
				} `json:"nodes"`
			} `json:"projectsV2"`
		} `json:"repositoryOwner"`
	}
	if err := im.a.graphql(ctx, qOwnerProjects, map[string]any{"login": im.t.Owner}, &owner); err != nil {
		return err
	}
	if owner.RepositoryOwner == nil {
		return fmt.Errorf("owner %s not visible to GraphQL", im.t.Owner)
	}
	existing := map[string]bool{}
	for _, p := range owner.RepositoryOwner.ProjectsV2.Nodes {
		existing[p.Title] = true
	}
	iterationWarned := false
	for _, p := range projects {
		title := str(p, "title")
		if existing[title] {
			im.skipped(model.ArtifactProjects)
			continue
		}
		vars := map[string]any{"owner": owner.RepositoryOwner.ID, "title": title, "repo": nil}
		if repoID != "" {
			vars["repo"] = repoID
		}
		var created struct {
			CreateProjectV2 struct {
				ProjectV2 struct {
					ID     string `json:"id"`
					Fields struct {
						Nodes []struct {
							ID   string `json:"id"`
							Name string `json:"name"`
						} `json:"nodes"`
					} `json:"fields"`
				} `json:"projectV2"`
			} `json:"createProjectV2"`
		}
		if err := im.mutate(ctx, mCreateProject, vars, &created); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			im.warn("project %q: %v", title, err)
			im.skipped(model.ArtifactProjects)
			continue
		}
		im.created(model.ArtifactProjects)
		pid := created.CreateProjectV2.ProjectV2.ID
		if pid == "" {
			continue // dry run
		}
		if err := im.mutate(ctx, mUpdateProject, map[string]any{"id": pid, "desc": str(p, "shortDescription"), "readme": str(p, "readme"), "public": boolean(p, "public"), "closed": boolean(p, "closed")}, nil); err != nil {
			im.warn("project %q settings: %v", title, err)
		}
		fields := map[string]*fieldInfo{}
		for _, f := range created.CreateProjectV2.ProjectV2.Fields.Nodes {
			if f.ID != "" {
				fields[f.Name] = &fieldInfo{id: f.ID, options: map[string]string{}}
			}
		}
		for _, raw := range anySlice(p["fields"]) {
			f, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			name, dt := str(f, "name"), str(f, "dataType")
			if _, exists := fields[name]; exists {
				continue
			}
			switch dt {
			case "TEXT", "NUMBER", "DATE", "SINGLE_SELECT":
			case "ITERATION":
				if !iterationWarned {
					im.manual("iteration fields cannot be recreated through the API; recreate them manually in restored projects")
					iterationWarned = true
				}
				continue
			default:
				continue // built-in fields (assignees, labels, ...)
			}
			fv := map[string]any{"p": pid, "type": dt, "name": name, "opts": nil}
			if dt == "SINGLE_SELECT" {
				var opts []map[string]any
				for _, o := range arr(f, "options") {
					color := str(o, "color")
					if color == "" {
						color = "GRAY"
					}
					opts = append(opts, map[string]any{"name": str(o, "name"), "color": color, "description": str(o, "description")})
				}
				if len(opts) == 0 {
					// GitHub allows removing every option of a field, but not
					// creating one without options.
					im.manual("project %q: create the single select field %q yourself; it has no options in the source, and GitHub cannot create such a field", title, name)
					continue
				}
				fv["opts"] = opts
			}
			var out struct {
				CreateProjectV2Field struct {
					ProjectV2Field struct {
						ID      string `json:"id"`
						Options []struct {
							ID   string `json:"id"`
							Name string `json:"name"`
						} `json:"options"`
					} `json:"projectV2Field"`
				} `json:"createProjectV2Field"`
			}
			if err := im.mutate(ctx, mCreateField, fv, &out); err != nil {
				im.warn("project %q field %q: %v", title, name, err)
				continue
			}
			fi := &fieldInfo{id: out.CreateProjectV2Field.ProjectV2Field.ID, options: map[string]string{}}
			for _, o := range out.CreateProjectV2Field.ProjectV2Field.Options {
				fi.options[o.Name] = o.ID
			}
			fields[name] = fi
		}
		for _, it := range items[str(p, "id")] {
			if err := im.projectItem(ctx, pid, it, fields); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				im.warn("project %q item: %v", title, err)
			}
		}
	}
	return nil
}

func anySlice(v any) []any {
	s, _ := v.([]any)
	return s
}

func (im *importer) loadGroupedStr(name, key string) (map[string][]obj, error) {
	out := map[string][]obj{}
	err := im.r.Records(name, func(dec func(any) error) error {
		var o obj
		if err := dec(&o); err != nil {
			return err
		}
		k := str(o, key)
		out[k] = append(out[k], o)
		return nil
	})
	return out, err
}

// projectItem adds an item: issues/PRs restored in this run are linked;
// everything else becomes a draft issue referencing the original.
func (im *importer) projectItem(ctx context.Context, pid string, it obj, fields map[string]*fieldInfo) error {
	content := sub(it, "content")
	typ := str(content, "__typename")
	var itemID string
	srcFull := strings.ToLower(im.opts.SourceUnit.Owner + "/" + im.opts.SourceUnit.Name)
	if (typ == "Issue" || typ == "PullRequest") && strings.ToLower(str(content, "repository", "nameWithOwner")) == srcFull {
		if n, ok := im.restored[num(content, "number")]; ok && n > 0 {
			var node struct {
				Repository struct {
					IssueOrPullRequest struct {
						ID string `json:"id"`
					} `json:"issueOrPullRequest"`
				} `json:"repository"`
			}
			if err := im.a.graphql(ctx, qIssueNode, map[string]any{"owner": im.t.Owner, "name": im.t.Name, "n": n}, &node); err == nil && node.Repository.IssueOrPullRequest.ID != "" {
				var out struct {
					AddProjectV2ItemByID struct {
						Item struct {
							ID string `json:"id"`
						} `json:"item"`
					} `json:"addProjectV2ItemById"`
				}
				if err := im.mutate(ctx, mAddItem, map[string]any{"p": pid, "c": node.Repository.IssueOrPullRequest.ID}, &out); err == nil {
					itemID = out.AddProjectV2ItemByID.Item.ID
				}
			}
		}
	}
	if itemID == "" {
		title := str(content, "title")
		if title == "" {
			title = "(untitled item)"
		}
		body := str(content, "body")
		if u := str(content, "url"); u != "" {
			body = fmt.Sprintf("Originally linked to %s\n\n%s", u, body)
		}
		var out struct {
			AddProjectV2DraftIssue struct {
				ProjectItem struct {
					ID string `json:"id"`
				} `json:"projectItem"`
			} `json:"addProjectV2DraftIssue"`
		}
		if err := im.mutate(ctx, mAddDraft, map[string]any{"p": pid, "title": title, "body": im.neutralize(body)}, &out); err != nil {
			return err
		}
		itemID = out.AddProjectV2DraftIssue.ProjectItem.ID
	}
	if itemID == "" {
		return nil
	}
	for _, raw := range anySlice(it["fieldValues"]) {
		fv, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		fi := fields[str(fv, "field", "name")]
		if fi == nil {
			continue
		}
		var value map[string]any
		switch str(fv, "__typename") {
		case "ProjectV2ItemFieldTextValue":
			value = map[string]any{"text": str(fv, "text")}
		case "ProjectV2ItemFieldNumberValue":
			value = map[string]any{"number": fv["number"]}
		case "ProjectV2ItemFieldDateValue":
			value = map[string]any{"date": str(fv, "date")}
		case "ProjectV2ItemFieldSingleSelectValue":
			id, ok := fi.options[str(fv, "name")]
			if !ok {
				continue
			}
			value = map[string]any{"singleSelectOptionId": id}
		default:
			continue
		}
		if err := im.mutate(ctx, mSetField, map[string]any{"p": pid, "i": itemID, "f": fi.id, "v": value}, nil); err != nil {
			im.warn("setting project field %s: %v", str(fv, "field", "name"), err)
		}
	}
	return nil
}

// countMissing reports the items in metadata file name as would-be-created:
// a dry run against a target that does not exist yet cannot look it up.
func (im *importer) countMissing(name string, kind model.ArtifactKind) error {
	items, err := im.loadAll(name)
	if err != nil {
		return err
	}
	for range items {
		im.created(kind)
	}
	return nil
}
