package github

import (
	"context"
	"encoding/json"

	"github.com/bogware/bilge-pump/internal/model"
)

// GraphQL is used for data that has no REST API (Discussions, Projects v2,
// enterprise membership). Queries are hand-written and responses decoded as
// raw JSON so that every returned field is preserved in the backup.

const discussionFields = `id number title body createdAt updatedAt url closed closedAt isAnswered locked upvoteCount
author{login} category{id name slug emoji isAnswerable} labels(first:50){nodes{name}} answer{id}`

const commentFields = `id body createdAt updatedAt url isAnswer upvoteCount author{login}`

const qDiscussions = `query($owner:String!,$name:String!,$cursor:String){repository(owner:$owner,name:$name){
hasDiscussionsEnabled
discussionCategories(first:100){nodes{id name slug emoji description isAnswerable}}
discussions(first:25,after:$cursor,orderBy:{field:CREATED_AT,direction:ASC}){pageInfo{hasNextPage endCursor} nodes{` + discussionFields + `
comments(first:50){pageInfo{hasNextPage endCursor} nodes{` + commentFields + `
replies(first:50){pageInfo{hasNextPage endCursor} nodes{` + commentFields + `}}}}}}}}`

const qDiscussionComments = `query($owner:String!,$name:String!,$number:Int!,$cursor:String){repository(owner:$owner,name:$name){
discussion(number:$number){comments(first:50,after:$cursor){pageInfo{hasNextPage endCursor} nodes{` + commentFields + `
replies(first:50){pageInfo{hasNextPage endCursor} nodes{` + commentFields + `}}}}}}}`

const qCommentReplies = `query($id:ID!,$cursor:String){node(id:$id){... on DiscussionComment{replies(first:50,after:$cursor){pageInfo{hasNextPage endCursor} nodes{` + commentFields + `}}}}}`

type gqlConn struct {
	PageInfo pageInfo          `json:"pageInfo"`
	Nodes    []json.RawMessage `json:"nodes"`
}

func (x *exporter) repoDiscussions(ctx context.Context) error {
	if x.u.Repo != nil && repoExtra(x.u, "hasDiscussions") == "false" {
		x.w.Skip(model.ArtifactDiscussions, "discussions are disabled for this repository")
		return nil
	}
	vars := map[string]any{"owner": x.u.Owner, "name": x.u.Name, "cursor": nil}
	var rw interface {
		Write(any) error
		Close() error
	}
	defer func() {
		if rw != nil {
			rw.Close()
		}
	}()
	for {
		var data struct {
			Repository *struct {
				HasDiscussionsEnabled bool `json:"hasDiscussionsEnabled"`
				DiscussionCategories  struct {
					Nodes []json.RawMessage `json:"nodes"`
				} `json:"discussionCategories"`
				Discussions gqlConn `json:"discussions"`
			} `json:"repository"`
		}
		if err := x.a.graphql(ctx, qDiscussions, vars, &data); err != nil {
			return err
		}
		r := data.Repository
		if r == nil {
			return &apiError{Status: 404, Message: "repository not visible to GraphQL", Path: "graphql"}
		}
		if !r.HasDiscussionsEnabled {
			x.w.Skip(model.ArtifactDiscussions, "discussions are disabled for this repository")
			return nil
		}
		if rw == nil {
			cats := make([]obj, 0, len(r.DiscussionCategories.Nodes))
			for _, c := range r.DiscussionCategories.Nodes {
				o, err := decodeObj(c)
				if err != nil {
					return err
				}
				cats = append(cats, o)
			}
			if err := x.w.Document(model.ArtifactDiscussions, "discussion_categories", cats); err != nil {
				return err
			}
			w, err := x.w.Records(model.ArtifactDiscussions, "discussions")
			if err != nil {
				return err
			}
			rw = w
		}
		for _, n := range r.Discussions.Nodes {
			d, err := decodeObj(n)
			if err != nil {
				return err
			}
			if err := x.completeDiscussion(ctx, d); err != nil {
				return err
			}
			x.scan("discussion", d, "body")
			if err := rw.Write(d); err != nil {
				return err
			}
		}
		if !r.Discussions.PageInfo.HasNextPage {
			break
		}
		vars["cursor"] = r.Discussions.PageInfo.EndCursor
	}
	err := rw.Close()
	rw = nil
	return err
}

// completeDiscussion fetches remaining pages of comments and replies and
// flattens connections into plain arrays.
func (x *exporter) completeDiscussion(ctx context.Context, d obj) error {
	conn := sub(d, "comments")
	comments := arr(conn, "nodes")
	pi := sub(conn, "pageInfo")
	for boolean(pi, "hasNextPage") {
		var data struct {
			Repository struct {
				Discussion struct {
					Comments json.RawMessage `json:"comments"`
				} `json:"discussion"`
			} `json:"repository"`
		}
		if err := x.a.graphql(ctx, qDiscussionComments, map[string]any{"owner": x.u.Owner, "name": x.u.Name, "number": num(d, "number"), "cursor": str(pi, "endCursor")}, &data); err != nil {
			return err
		}
		c, err := decodeObj(data.Repository.Discussion.Comments)
		if err != nil {
			return err
		}
		comments = append(comments, arr(c, "nodes")...)
		pi = sub(c, "pageInfo")
	}
	for _, c := range comments {
		x.scan("discussion comment", c, "body")
		rconn := sub(c, "replies")
		replies := arr(rconn, "nodes")
		rpi := sub(rconn, "pageInfo")
		for boolean(rpi, "hasNextPage") {
			var data struct {
				Node struct {
					Replies json.RawMessage `json:"replies"`
				} `json:"node"`
			}
			if err := x.a.graphql(ctx, qCommentReplies, map[string]any{"id": str(c, "id"), "cursor": str(rpi, "endCursor")}, &data); err != nil {
				return err
			}
			rc, err := decodeObj(data.Node.Replies)
			if err != nil {
				return err
			}
			replies = append(replies, arr(rc, "nodes")...)
			rpi = sub(rc, "pageInfo")
		}
		for _, r := range replies {
			x.scan("discussion reply", r, "body")
		}
		c["replies"] = objsToAny(replies)
	}
	d["comments"] = objsToAny(comments)
	if l := sub(d, "labels"); l != nil {
		d["labels"] = l["nodes"]
	}
	return nil
}

func objsToAny(in []obj) []any {
	out := make([]any, len(in))
	for i, o := range in {
		out[i] = o
	}
	return out
}

const projectFields = `id number title shortDescription readme public closed url createdAt updatedAt
fields(first:50){nodes{__typename ... on ProjectV2FieldCommon{id name dataType}
 ... on ProjectV2SingleSelectField{options{id name color description}}
 ... on ProjectV2IterationField{configuration{duration startDay iterations{id title startDate duration} completedIterations{id title startDate duration}}}}}
views(first:20){nodes{id name number layout filter}}`

const qRepoProjects = `query($owner:String!,$name:String!,$cursor:String){repository(owner:$owner,name:$name){projectsV2(first:20,after:$cursor){pageInfo{hasNextPage endCursor} nodes{` + projectFields + `}}}}`

const qOrgProjects = `query($login:String!,$cursor:String){organization(login:$login){projectsV2(first:20,after:$cursor){pageInfo{hasNextPage endCursor} nodes{` + projectFields + `}}}}`

const fieldName = `field{... on ProjectV2FieldCommon{name}}`

const qProjectItems = `query($id:ID!,$cursor:String){node(id:$id){... on ProjectV2{items(first:50,after:$cursor){pageInfo{hasNextPage endCursor} nodes{
id type isArchived createdAt updatedAt
content{__typename ... on DraftIssue{title body} ... on Issue{number title url repository{nameWithOwner}} ... on PullRequest{number title url repository{nameWithOwner}}}
fieldValues(first:30){nodes{__typename
 ... on ProjectV2ItemFieldTextValue{text ` + fieldName + `}
 ... on ProjectV2ItemFieldNumberValue{number ` + fieldName + `}
 ... on ProjectV2ItemFieldDateValue{date ` + fieldName + `}
 ... on ProjectV2ItemFieldSingleSelectValue{name optionId ` + fieldName + `}
 ... on ProjectV2ItemFieldIterationValue{title iterationId startDate duration ` + fieldName + `}}}}}}}}`

func (x *exporter) repoProjects(ctx context.Context) error {
	return x.projects(ctx, qRepoProjects, map[string]any{"owner": x.u.Owner, "name": x.u.Name}, "repository")
}

func (x *exporter) orgProjects(ctx context.Context) error {
	return x.projects(ctx, qOrgProjects, map[string]any{"login": x.u.Owner}, "organization")
}

func (x *exporter) projects(ctx context.Context, q string, vars map[string]any, root string) error {
	var projects []obj
	vars["cursor"] = nil
	for {
		var data map[string]json.RawMessage
		if err := x.a.graphql(ctx, q, vars, &data); err != nil {
			return err
		}
		var holder struct {
			ProjectsV2 gqlConn `json:"projectsV2"`
		}
		if raw := data[root]; len(raw) == 0 || string(raw) == "null" {
			return &apiError{Status: 404, Message: root + " not visible to GraphQL", Path: "graphql"}
		} else if err := json.Unmarshal(raw, &holder); err != nil {
			return err
		}
		for _, n := range holder.ProjectsV2.Nodes {
			p, err := decodeObj(n)
			if err != nil {
				return err
			}
			if f := sub(p, "fields"); f != nil {
				p["fields"] = f["nodes"]
			}
			if v := sub(p, "views"); v != nil {
				p["views"] = v["nodes"]
			}
			projects = append(projects, p)
		}
		if !holder.ProjectsV2.PageInfo.HasNextPage {
			break
		}
		vars["cursor"] = holder.ProjectsV2.PageInfo.EndCursor
	}
	if err := x.writeAll(model.ArtifactProjects, "projects_v2", projects); err != nil {
		return err
	}
	items, err := x.w.Records(model.ArtifactProjects, "projects_v2_items")
	if err != nil {
		return err
	}
	defer items.Close()
	for _, p := range projects {
		cursor := any(nil)
		for {
			var data struct {
				Node struct {
					Items gqlConn `json:"items"`
				} `json:"node"`
			}
			if err := x.a.graphql(ctx, qProjectItems, map[string]any{"id": str(p, "id"), "cursor": cursor}, &data); err != nil {
				if skippable(err) {
					x.w.Warn("items of project %q not captured: %s", str(p, "title"), skipReason(err))
					break
				}
				return err
			}
			for _, n := range data.Node.Items.Nodes {
				it, err := decodeObj(n)
				if err != nil {
					return err
				}
				it["project_id"] = p["id"]
				it["project_number"] = p["number"]
				if fv := sub(it, "fieldValues"); fv != nil {
					it["fieldValues"] = fv["nodes"]
				}
				if err := items.Write(it); err != nil {
					return err
				}
			}
			if !data.Node.Items.PageInfo.HasNextPage {
				break
			}
			cursor = data.Node.Items.PageInfo.EndCursor
		}
	}
	return items.Close()
}
