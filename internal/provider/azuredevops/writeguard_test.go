package azuredevops

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/guard"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
)

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "metadata", filepath.FromSlash(name)), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// repoStore is a stateful set of repositories in one fake project.
type repoStore struct {
	mu    sync.Mutex
	f     *fakeADO
	proj  string
	repos map[string]map[string]any // lowercase name -> repository
}

func newRepoStore(f *fakeADO, proj, projID string, repos ...map[string]any) *repoStore {
	s := &repoStore{f: f, proj: proj, repos: map[string]map[string]any{}}
	for _, r := range repos {
		s.repos[strings.ToLower(r["name"].(string))] = r
	}
	f.on("GET", "/contoso/(?:"+proj+"|"+projID+")/_apis/git/repositories/([^/]+)", func(w http.ResponseWriter, _ *http.Request, m []string, _ []byte) {
		if r := s.get(m[1]); r != nil {
			writeJSON(w, r)
			return
		}
		http.Error(w, `{"message":"repository not found"}`, http.StatusNotFound)
	})
	f.on("GET", "/contoso/(?:"+proj+"|"+projID+")/_apis/git/repositories", func(w http.ResponseWriter, _ *http.Request, _ []string, _ []byte) {
		s.mu.Lock()
		defer s.mu.Unlock()
		var out []any
		for _, r := range s.repos {
			out = append(out, r)
		}
		writeJSON(w, list(out...))
	})
	f.on("POST", "/contoso/"+proj+"/_apis/git/repositories", func(w http.ResponseWriter, _ *http.Request, _ []string, b []byte) {
		var req struct{ Name string }
		_ = json.Unmarshal(b, &req)
		r := s.repo(req.Name, "id-"+req.Name, 0, "")
		s.mu.Lock()
		s.repos[strings.ToLower(req.Name)] = r
		s.mu.Unlock()
		writeJSON(w, r)
	})
	f.on("DELETE", "/contoso/"+proj+"/_apis/git/(?:repositories|recycleBin/repositories)/.*", func(w http.ResponseWriter, _ *http.Request, _ []string, _ []byte) {
		w.WriteHeader(http.StatusNoContent)
	})
	return s
}

func (s *repoStore) repo(name, id string, size int, branch string) map[string]any {
	return map[string]any{
		"id": id, "name": name, "size": size, "defaultBranch": branch,
		"remoteUrl": s.f.srv.URL + "/contoso/" + s.proj + "/_git/" + name,
		"sshUrl":    "git@ssh.example.com:v3/contoso/" + s.proj + "/" + name,
	}
}

func (s *repoStore) get(nameOrID string) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.repos[strings.ToLower(nameOrID)]; ok {
		return r
	}
	for _, r := range s.repos {
		if strings.EqualFold(r["id"].(string), nameOrID) {
			return r
		}
	}
	return nil
}

// exportFake serves the reads of a full export of project Fabrikam and its
// repository widgets.
func exportFake(t *testing.T) *fakeADO {
	f := newFake(t)
	f.json("GET", "/contoso/_apis/projects/(Fabrikam|p-fab)", map[string]any{"id": "p-fab", "name": "Fabrikam", "visibility": "private",
		"capabilities": map[string]any{"processTemplate": map[string]any{"templateTypeId": "proc-agile", "templateName": "Agile"}}})
	repoBase := "/contoso/Fabrikam/_apis/git/repositories/r-widgets"
	f.json("GET", repoBase, map[string]any{"id": "r-widgets", "name": "widgets"})
	f.on("GET", repoBase+"/pullrequests", func(w http.ResponseWriter, r *http.Request, _ []string, _ []byte) {
		if r.URL.Query().Get("$skip") != "0" {
			writeJSON(w, list())
			return
		}
		writeJSON(w, list(map[string]any{"pullRequestId": 7, "title": "Add widget", "status": "completed"}))
	})
	for _, s := range []string{"threads", "iterations", "workitems", "labels"} {
		f.json("GET", repoBase+"/pullRequests/7/"+s, list())
	}
	f.json("GET", "/contoso/Fabrikam/_apis/policy/configurations", list(map[string]any{"id": 1, "settings": map[string]any{"scope": []any{map[string]any{"repositoryId": "r-widgets"}}}}))
	f.json("GET", "/contoso/_apis/accesscontrollists/.*", map[string]any{"value": []any{}})
	f.json("GET", "/contoso/_apis/hooks/subscriptions", list())
	f.json("GET", "/contoso/Fabrikam/_apis/build/definitions", list())
	f.json("POST", "/contoso/Fabrikam/_apis/wit/wiql", map[string]any{"workItems": []any{map[string]any{"id": 1}}})
	f.json("POST", "/contoso/Fabrikam/_apis/wit/workitemsbatch", list(map[string]any{"id": 1, "rev": 1, "fields": map[string]any{"System.Title": "item", "System.WorkItemType": "Task"}}))
	f.json("GET", "/contoso/Fabrikam/_apis/wit/recyclebin", list())
	f.json("GET", "/contoso/Fabrikam/_apis/wit/classificationnodes", list())
	f.json("GET", "/contoso/Fabrikam/_apis/wit/workitemtypes", list())
	f.json("GET", "/contoso/Fabrikam/_apis/wit/queries", list())
	f.json("GET", "/contoso/_apis/projects/p-fab/teams", list())
	f.json("GET", "/contoso/Fabrikam/_apis/distributedtask/variablegroups", list(map[string]any{"name": "Prod", "variables": map[string]any{}}))
	f.json("GET", "/contoso/Fabrikam/_apis/wiki/wikis", map[string]any{"value": []any{}})
	f.json("GET", "/contoso/_apis/graph/groups", list())
	f.json("GET", "/contoso/_apis/graph/users", list())
	f.json("GET", "/contoso/_apis/process/processes", list())
	return f
}

func widgetsUnit(p *Provider) model.Unit {
	return model.Unit{Type: model.UnitRepo, Provider: Kind, Host: p.hostName(), Owner: "contoso/Fabrikam", Name: "widgets", ID: "r-widgets",
		Repo: &model.RepoInfo{CloneURL: "https://contoso@dev.azure.com/contoso/Fabrikam/_git/widgets", Extra: map[string]string{extraRepoID: "r-widgets"}}}
}

// exportAll runs a full export of the repository, project and organization
// units under a capture guard.
func exportAll(t *testing.T, p *Provider, l *guard.Ledger) {
	t.Helper()
	ctx := guard.WithGuard(context.Background(), guard.NewCapture(l, "backup-1"))
	all := p.Capabilities().Backup
	for _, u := range []model.Unit{
		widgetsUnit(p),
		{Type: model.UnitOrg, Provider: Kind, Host: p.hostName(), Owner: "contoso/Fabrikam", ID: "p-fab"},
		{Type: model.UnitOrg, Provider: Kind, Host: p.hostName(), Owner: "contoso", ID: "contoso"},
	} {
		ww, err := provider.NewWorkspaceWriter(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Export(ctx, u, all, ww); err != nil {
			t.Fatalf("export %s: %v", u.Key(), err)
		}
	}
}

func TestExportUnderCaptureGuardSendsNoWrites(t *testing.T) {
	f := exportFake(t)
	p, _ := newTestProvider(t, f, config.AzureDevOpsSource{Projects: []string{"contoso/Fabrikam"}})
	l := guard.NewMemoryLedger()
	exportAll(t, p, l)

	if w := f.writes(); len(w) != 0 {
		t.Fatalf("export sent mutating requests: %v", w)
	}
	if len(f.requests("POST", "/contoso/Fabrikam/_apis/wit/wiql")) == 0 || len(f.requests("POST", "/contoso/Fabrikam/_apis/wit/workitemsbatch")) == 0 {
		t.Fatalf("read-only POST queries were not sent: %v", f.mutations())
	}
	// The exported project and repository are protected backup sources.
	g := guard.New(guard.Write, l, "restore-1")
	mustDeny(t, g.CheckCreate(projectResource(p, "contoso", "Fabrikam", "")))
	mustDeny(t, g.CheckCreate(guard.Resource{Provider: Kind, Host: p.hostName(), Kind: guard.KindRepo, Owner: "contoso/Fabrikam", Name: "widgets"}))
	if g.OwnsURL("https://dev.azure.com/contoso/Fabrikam/_git/widgets") {
		t.Fatal("source clone URL is writable")
	}
}

// missingProjectFake serves organization contoso where project Restored is
// created by the restore.
func missingProjectFake(t *testing.T) (*fakeADO, *repoStore) {
	f := newFake(t)
	var mu sync.Mutex
	created, polls := false, 0
	f.on("GET", "/contoso/_apis/projects/(Restored|p-new)", func(w http.ResponseWriter, _ *http.Request, _ []string, _ []byte) {
		mu.Lock()
		defer mu.Unlock()
		if !created {
			http.Error(w, `{"message":"project not found"}`, http.StatusNotFound)
			return
		}
		writeJSON(w, map[string]any{"id": "p-new", "name": "Restored", "visibility": "private"})
	})
	f.json("GET", "/contoso/_apis/process/processes", list(
		map[string]any{"id": "proc-agile", "name": "Agile", "isDefault": true},
		map[string]any{"id": "proc-scrum-plus", "name": "Scrum Plus"},
	))
	f.on("POST", "/contoso/_apis/projects", func(w http.ResponseWriter, _ *http.Request, _ []string, _ []byte) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "op-1", "status": "queued"})
	})
	f.on("GET", "/contoso/_apis/operations/op-1", func(w http.ResponseWriter, _ *http.Request, _ []string, _ []byte) {
		mu.Lock()
		defer mu.Unlock()
		polls++
		if polls < 2 {
			writeJSON(w, map[string]any{"id": "op-1", "status": "inProgress"})
			return
		}
		created = true
		writeJSON(w, map[string]any{"id": "op-1", "status": "succeeded"})
	})
	s := newRepoStore(f, "Restored", "p-new")
	s.repos["restored"] = s.repo("Restored", "r-default", 0, "") // created with the project
	// Project-level restore endpoints.
	next := 100
	f.on("POST", `/contoso/Restored/_apis/wit/workitems/\$\w+`, func(w http.ResponseWriter, _ *http.Request, _ []string, _ []byte) {
		mu.Lock()
		defer mu.Unlock()
		next++
		writeJSON(w, map[string]any{"id": next})
	})
	f.json("POST", `/contoso/Restored/_apis/wit/classificationnodes/.*`, map[string]any{"id": 1})
	f.json("POST", "/contoso/Restored/_apis/wit/attachments", map[string]any{"url": f.srv.URL + "/contoso/_apis/wit/attachments/new"})
	f.json("POST", `/contoso/Restored/_apis/wit/workItems/\d+/comments`, map[string]any{"id": 1})
	f.json("PATCH", `/contoso/Restored/_apis/wit/workitems/\d+`, map[string]any{"id": 1})
	f.json("POST", "/contoso/_apis/distributedtask/variablegroups", map[string]any{"id": 1})
	return f, s
}

func TestRestoreIntoMissingProjectCreatesIt(t *testing.T) {
	f, _ := missingProjectFake(t)
	p, _ := newTestProvider(t, f, config.AzureDevOpsSource{Organizations: []string{"contoso"}})
	l := guard.NewMemoryLedger()
	ctx := writeCtx(l)
	source := &model.UnitManifest{Unit: model.Unit{Type: model.UnitRepo, Provider: Kind, Owner: "legacy/Legacy", Name: "widgets",
		Repo: &model.RepoInfo{Extra: map[string]string{extraProcessID: "proc-only-in-source", extraProcessName: "scrum plus"}}}}

	u, err := p.EnsureRepo(ctx, provider.RepoTarget{Owner: "contoso/Restored", Name: "widgets", Create: true}, source)
	if err != nil {
		t.Fatal(err)
	}
	if u.Owner != "contoso/Restored" || u.Repo.Extra[extraRepoID] != "id-widgets" {
		t.Fatalf("unit = %+v", u)
	}
	// Created private, with the source's process matched by name.
	creates := f.requests("POST", "/contoso/_apis/projects")
	if len(creates) != 1 || !strings.Contains(creates[0].Body, `"visibility":"private"`) || !strings.Contains(creates[0].Body, `"templateTypeId":"proc-scrum-plus"`) {
		t.Fatalf("project creation = %+v", creates)
	}
	g := guard.FromContext(ctx)
	proj := projectResource(p, "contoso", "Restored", "p-new")
	if err := g.CheckWrite(proj); err != nil {
		t.Fatalf("created project not owned: %v", err)
	}
	var sawProject, sawDefault bool
	for _, e := range l.Entries() {
		if e.Kind == guard.KindProject && e.ID == "p-new" && e.How == guard.HowCreated {
			sawProject = true
		}
		if e.Kind == guard.KindRepo && e.ID == "r-default" && e.How == guard.HowCreated {
			sawDefault = true
		}
	}
	if !sawProject || !sawDefault {
		t.Fatalf("ledger = %+v", l.Entries())
	}
	if !g.OwnsURL(u.Repo.CloneURL) {
		t.Fatal("pushing to the created repository would be refused")
	}

	// The project wiki: created, its starter commit replaced by a force
	// push, and commit mention linking turned off before the push.
	f.json("GET", "/contoso/Restored/_apis/wiki/wikis", map[string]any{"value": []any{}})
	f.json("POST", "/contoso/Restored/_apis/wiki/wikis", map[string]any{"id": "w-1", "name": "Restored.wiki", "type": kindWiki, "repositoryId": "r-wiki"})
	f.json("POST", "/contoso/p-new/_api/_versioncontrol/UpdateRepositoryOption", map[string]any{})
	f.json("GET", "/contoso/p-new/_api/_versioncontrol/RepositoryOptions", map[string]any{"__wrappedArray": []any{
		map[string]any{"key": "WitMentionsEnabled", "value": false}, map[string]any{"key": "WitResolutionMentionsEnabled", "value": false}}})
	optionsBefore := len(f.requests("POST", "/contoso/p-new/_api/_versioncontrol/UpdateRepositoryOption"))
	wikiSrc := &model.UnitManifest{Unit: model.Unit{Type: model.UnitRepo, Repo: &model.RepoInfo{Extra: map[string]string{extraKind: kindWiki}}}}
	wu, err := p.EnsureRepo(ctx, provider.RepoTarget{Owner: "contoso/Restored", Name: "Restored.wiki", Create: true}, wikiSrc)
	if err != nil {
		t.Fatal(err)
	}
	if wu.Repo.Extra["requiresForcePush"] != "true" || wu.Repo.Extra[provider.ExtraCommitLinksDisabled] != "true" {
		t.Fatalf("wiki unit extra = %v", wu.Repo.Extra)
	}
	if n := len(f.requests("POST", "/contoso/p-new/_api/_versioncontrol/UpdateRepositoryOption")) - optionsBefore; n != 2 {
		t.Fatalf("repository option changes = %d", n)
	}

	// Full project import.
	dir := workItemsWorkspace(t)
	writeFile(t, dir, "variable_groups.jsonl", `{"name":"Prod","variables":{"A":{"value":"1"}}}`+"\n")
	kinds := model.NewArtifactSet(model.ArtifactWorkItems, model.ArtifactAttachments, model.ArtifactVariables)
	rep, err := p.Import(ctx, model.Unit{Type: model.UnitOrg, Owner: "contoso/Restored"}, kinds, provider.NewWorkspaceReader(dir),
		provider.ImportOptions{Attribution: true, SourceUnit: model.Unit{Owner: "legacy/Legacy"}})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Created[model.ArtifactWorkItems] != 2 || rep.Created[model.ArtifactVariables] != 1 || len(f.requests("PATCH", `/contoso/Restored/_apis/wit/workitems/\d+`)) != 1 {
		t.Fatalf("report = %+v, writes = %v", rep, f.writes())
	}
}

func TestEnsureProject(t *testing.T) {
	f, _ := missingProjectFake(t)
	p, _ := newTestProvider(t, f, config.AzureDevOpsSource{Organizations: []string{"contoso"}})
	if _, err := p.EnsureProject(writeCtx(nil), "contoso/Restored", false, nil); err == nil || !strings.Contains(err.Error(), "creation is not allowed") {
		t.Fatalf("err = %v", err)
	}
	ctx := writeCtx(nil)
	u, err := p.EnsureProject(ctx, "contoso/Restored", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if u.Type != model.UnitOrg || u.Owner != "contoso/Restored" || u.ID != "p-new" {
		t.Fatalf("unit = %+v", u)
	}
	// No source process: the organization's default.
	if b := f.requests("POST", "/contoso/_apis/projects")[0].Body; !strings.Contains(b, `"templateTypeId":"proc-agile"`) {
		t.Fatalf("body = %s", b)
	}
	// Existing project: returned as is, nothing created.
	if _, err := p.EnsureProject(ctx, "contoso/Restored", true, nil); err != nil || len(f.requests("POST", "/contoso/_apis/projects")) != 1 {
		t.Fatalf("err = %v, creates = %d", err, len(f.requests("POST", "/contoso/_apis/projects")))
	}
}

func TestProjectCreationFailureAndTimeout(t *testing.T) {
	for _, tc := range []struct{ name, status, want string }{
		{"failed", "failed", "failed"},
		{"timeout", "inProgress", "did not finish"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t)
			f.on("GET", "/contoso/_apis/projects/New", func(w http.ResponseWriter, _ *http.Request, _ []string, _ []byte) {
				http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
			})
			f.json("GET", "/contoso/_apis/process/processes", list(map[string]any{"id": "proc-agile", "name": "Agile", "isDefault": true}))
			f.json("POST", "/contoso/_apis/projects", map[string]any{"id": "op-9", "status": "queued"})
			f.json("GET", "/contoso/_apis/operations/op-9", map[string]any{"id": "op-9", "status": tc.status})
			p, _ := newTestProvider(t, f, config.AzureDevOpsSource{Organizations: []string{"contoso"}})
			p.projectCreateTimeout, p.projectPollInterval = 10, 1
			l := guard.NewMemoryLedger()
			_, err := p.EnsureRepo(writeCtx(l), provider.RepoTarget{Owner: "contoso/New", Name: "widgets", Create: true}, nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v", err)
			}
			if len(l.Entries()) != 0 {
				t.Fatalf("ledger = %+v", l.Entries())
			}
		})
	}
}

func repoWorkspace(t *testing.T) string {
	pr1 := `{"pullRequest":{"pullRequestId":1,"status":"active","title":"Feature","description":"ping @<11111111-2222-3333-4444-555555555555>","sourceRefName":"refs/heads/feature","targetRefName":"refs/heads/main","createdBy":{"uniqueName":"octo-user@example.com"}},"threads":[{"status":"active","comments":[{"content":"LGTM @<11111111-2222-3333-4444-555555555555>","author":{"uniqueName":"octo-user@example.com"}}]}]}`
	pr2 := `{"pullRequest":{"pullRequestId":2,"status":"completed","title":"Old","sourceRefName":"refs/heads/old","targetRefName":"refs/heads/main"}}`
	return writeWorkspace(t, map[string]string{
		"pull_requests.jsonl":   pr1 + "\n" + pr2 + "\n",
		"branch_policies.jsonl": `{"isEnabled":true,"isBlocking":true,"type":{"id":"fa4e907d-c16b-4a4c-9dfa-4906e5d171dd"},"settings":{"scope":[{"repositoryId":"old"}]}}` + "\n",
		"pipelines.jsonl":       `{"name":"CI","repository":{"id":"old"}}` + "\n",
		"webhooks.jsonl":        `{"eventType":"git.push","consumerId":"webHooks","publisherId":"tfs"}` + "\n",
	})
}

func TestNewRepoInUnownedProjectIsRepoScoped(t *testing.T) {
	f := newFake(t)
	fabrikamProject(f)
	newRepoStore(f, "Fabrikam", "p-fab", map[string]any{"id": "r-widgets", "name": "widgets", "size": 2048, "defaultBranch": "refs/heads/main"})
	f.json("GET", "/contoso/Fabrikam/_apis/git/repositories/id-widgets-restored/refs", list(
		map[string]any{"name": "refs/heads/main"}, map[string]any{"name": "refs/heads/feature"}))
	f.json("POST", "/contoso/Fabrikam/_apis/git/repositories/id-widgets-restored/pullrequests", map[string]any{"pullRequestId": 41})
	f.json("POST", "/contoso/Fabrikam/_apis/git/repositories/id-widgets-restored/pullRequests/41/threads", map[string]any{"id": 1})
	p, _ := newTestProvider(t, f, config.AzureDevOpsSource{Projects: []string{"contoso/Fabrikam"}})
	ctx := writeCtx(guard.NewMemoryLedger())

	u, err := p.EnsureRepo(ctx, provider.RepoTarget{Owner: "contoso/Fabrikam", Name: "widgets-restored", Create: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.requests("POST", "/contoso/(Fabrikam|_apis)/.*projects")) != 0 {
		t.Fatal("a project was created")
	}
	kinds := model.NewArtifactSet(model.ArtifactPullRequests, model.ArtifactBranchPolicies, model.ArtifactPipelines, model.ArtifactWebhooks)
	rep, err := p.Import(ctx, u, kinds, provider.NewWorkspaceReader(repoWorkspace(t)), provider.ImportOptions{Attribution: true, SourceUnit: model.Unit{Owner: "legacy/Legacy"}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"POST /contoso/Fabrikam/_apis/git/repositories",
		"POST /contoso/p-fab/_api/_versioncontrol/UpdateRepositoryOption", // commit mention linking off, on the new repository
		"POST /contoso/Fabrikam/_apis/git/repositories/id-widgets-restored/pullrequests",
		"POST /contoso/Fabrikam/_apis/git/repositories/id-widgets-restored/pullRequests/41/threads",
	}
	if got := f.writes(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("writes:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if rep.Created[model.ArtifactPullRequests] != 1 || rep.Skipped[model.ArtifactPullRequests] != 1 ||
		rep.Skipped[model.ArtifactBranchPolicies] != 1 || rep.Skipped[model.ArtifactPipelines] != 1 {
		t.Fatalf("report = %+v", rep)
	}
	if !strings.Contains(strings.Join(rep.ManualSteps, "\n"), "Restore into a project bilge-pump created") || len(rep.Warnings) < 3 {
		t.Fatalf("manual steps = %v, warnings = %v", rep.ManualSteps, rep.Warnings)
	}
	for _, r := range f.requests("POST", ".*/(pullrequests|threads)") {
		if strings.Contains(r.Body, "@<1111") || strings.Contains(r.Body, "reviewers") {
			t.Errorf("mention or reviewers not neutralized: %s", r.Body)
		}
	}

	// Project-level restores into the unowned project are refused up front.
	before := len(f.writes())
	dir := workItemsWorkspace(t)
	rep, err = p.Import(ctx, model.Unit{Type: model.UnitOrg, Owner: "contoso/Fabrikam"}, model.NewArtifactSet(model.ArtifactWorkItems), provider.NewWorkspaceReader(dir), provider.ImportOptions{})
	mustDeny(t, err)
	if rep.Skipped[model.ArtifactWorkItems] != 1 {
		t.Fatalf("report = %+v", rep)
	}
	wikiSrc := &model.UnitManifest{Unit: model.Unit{Type: model.UnitRepo, Repo: &model.RepoInfo{Extra: map[string]string{extraKind: kindWiki}}}}
	_, err = p.EnsureRepo(ctx, provider.RepoTarget{Owner: "contoso/Fabrikam", Name: "Fabrikam.wiki", Create: true}, wikiSrc)
	mustDeny(t, err)
	if len(f.writes()) != before {
		t.Fatalf("project-level writes sent: %v", f.writes()[before:])
	}
}

func TestEnsureRepoRefusesExistingRepos(t *testing.T) {
	f := newFake(t)
	fabrikamProject(f)
	s := newRepoStore(f, "Fabrikam", "p-fab")
	s.repos["empty"] = s.repo("empty", "r-empty", 0, "")
	s.repos["full"] = s.repo("full", "r-full", 4096, "refs/heads/main")
	p, _ := newTestProvider(t, f, config.AzureDevOpsSource{Projects: []string{"contoso/Fabrikam"}})
	l := guard.NewMemoryLedger()
	ctx := writeCtx(l)
	for _, name := range []string{"empty", "full"} {
		_, err := p.EnsureRepo(ctx, provider.RepoTarget{Owner: "contoso/Fabrikam", Name: name, Create: true, AllowExisting: true}, nil)
		mustDeny(t, err)
		if !strings.Contains(err.Error(), "new repository name") || !strings.Contains(err.Error(), "bilge-pump guard adopt") {
			t.Errorf("unhelpful error: %v", err)
		}
	}
	if w := f.writes(); len(w) != 0 {
		t.Fatalf("writes = %v", w)
	}
	// An operator adopted the empty one: it may be used, and pushed to.
	res := guard.Resource{Provider: Kind, Host: p.hostName(), Kind: guard.KindRepo, Owner: "contoso/Fabrikam", Name: "empty", ID: "r-empty"}
	if err := l.Adopt(res, "dedicated restore target"); err != nil {
		t.Fatal(err)
	}
	u, err := p.EnsureRepo(ctx, provider.RepoTarget{Owner: "contoso/Fabrikam", Name: "empty", Create: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !guard.FromContext(ctx).OwnsURL(u.Repo.CloneURL) {
		t.Fatal("adopted repository cannot be pushed to")
	}
	if err := guard.FromContext(ctx).CheckDelete(guard.Resource{Provider: Kind, Host: p.hostName(), Kind: guard.KindRepo, Owner: "contoso/Fabrikam", Name: "empty", ID: "r-empty"}); err == nil {
		t.Fatal("adopted repository became deletable")
	}
}

func TestRestoreOntoProtectedSourceRefused(t *testing.T) {
	f := exportFake(t)
	newRepoStore(f, "Fabrikam", "p-fab", map[string]any{"id": "r-widgets", "name": "widgets", "size": 2048, "defaultBranch": "refs/heads/main",
		"remoteUrl": "https://contoso@dev.azure.com/contoso/Fabrikam/_git/widgets"})
	p, _ := newTestProvider(t, f, config.AzureDevOpsSource{Projects: []string{"contoso/Fabrikam"}})
	l := guard.NewMemoryLedger()
	exportAll(t, p, l)
	// Even if the ledger wrongly lists the source project and repository as
	// created by bilge-pump, protection wins.
	if err := l.Own(guard.Entry{Resource: projectResource(p, "contoso", "Fabrikam", "p-fab"), How: guard.HowCreated}); err != nil {
		t.Fatal(err)
	}
	repo := guard.Resource{Provider: Kind, Host: p.hostName(), Kind: guard.KindRepo, Owner: "contoso/Fabrikam", Name: "widgets", ID: "r-widgets"}
	if err := l.Own(guard.Entry{Resource: repo, How: guard.HowCreated}); err != nil {
		t.Fatal(err)
	}
	ctx := writeCtx(l)
	before := len(f.writes())

	_, err := p.EnsureRepo(ctx, provider.RepoTarget{Owner: "contoso/Fabrikam", Name: "widgets", Create: true, AllowExisting: true}, nil)
	mustDeny(t, err)
	_, err = p.Import(ctx, model.Unit{Type: model.UnitOrg, Owner: "contoso/Fabrikam"}, model.NewArtifactSet(model.ArtifactWorkItems), provider.NewWorkspaceReader(workItemsWorkspace(t)), provider.ImportOptions{})
	mustDeny(t, err)
	err = p.DeleteRepo(ctx, model.Unit{Owner: "contoso/Fabrikam", Name: "widgets-bilge-pump-drill-1"})
	if err != nil {
		t.Fatal(err) // not found: nothing to delete
	}
	// The transport refuses direct writes as well.
	for _, r := range []request{
		{method: http.MethodPost, url: p.c.api(svcCore, "contoso", "Fabrikam/_apis/wit/workitems/$Task", nil, ""), body: []any{}},
		{method: http.MethodPatch, url: p.c.api(svcCore, "contoso", "Fabrikam/_apis/git/repositories/r-widgets", nil, ""), body: map[string]any{}},
	} {
		_, err := p.c.do(ctx, r, nil)
		mustDeny(t, err)
	}
	if w := f.writes(); len(w) != before {
		t.Fatalf("writes = %v", w[before:])
	}
}

func TestNoGuardRefusesEveryChange(t *testing.T) {
	f := newFake(t)
	fabrikamProject(f)
	newRepoStore(f, "Fabrikam", "p-fab", map[string]any{"id": "r-drill", "name": "w-bilge-pump-drill-1"})
	f.on("POST", ".*", func(w http.ResponseWriter, _ *http.Request, _ []string, _ []byte) {
		writeJSON(w, map[string]any{"id": 1})
	})
	p, _ := newTestProvider(t, f, config.AzureDevOpsSource{Projects: []string{"contoso/Fabrikam"}})
	ctx := context.Background()

	_, err := p.EnsureRepo(ctx, provider.RepoTarget{Owner: "contoso/Fabrikam", Name: "new", Create: true}, nil)
	mustDeny(t, err)
	_, err = p.Import(ctx, model.Unit{Type: model.UnitOrg, Owner: "contoso/Fabrikam"}, model.NewArtifactSet(model.ArtifactWorkItems), provider.NewWorkspaceReader(workItemsWorkspace(t)), provider.ImportOptions{})
	mustDeny(t, err)
	mustDeny(t, p.DeleteRepo(ctx, model.Unit{Owner: "contoso/Fabrikam", Name: "w-bilge-pump-drill-1"}))
	before := len(f.reqs)
	for _, r := range []request{
		{method: http.MethodPost, url: p.c.api(svcCore, "contoso", "_apis/projects", nil, ""), body: map[string]any{"name": "x"}},
		{method: http.MethodPost, url: p.c.api(svcCore, "contoso", "Fabrikam/_apis/git/repositories", nil, ""), body: map[string]any{"name": "x"}},
		{method: http.MethodPatch, url: p.c.api(svcCore, "contoso", "Fabrikam/_apis/wit/workitems/1", nil, ""), body: []any{}},
		{method: http.MethodDelete, url: p.c.api(svcCore, "contoso", "Fabrikam/_apis/git/repositories/r-drill", nil, "")},
		{method: http.MethodPut, url: p.c.api(svcCore, "contoso", "Fabrikam/_apis/wiki/wikis/w/pages", nil, ""), body: map[string]any{}},
		{method: http.MethodPost, url: p.c.api(svcVSRM, "contoso", "Fabrikam/_apis/release/definitions", nil, ""), body: map[string]any{}},
		{method: http.MethodPost, url: p.c.api(svcCore, "contoso", "_apis/distributedtask/variablegroups", nil, ""), body: map[string]any{}},
	} {
		_, err := p.c.do(ctx, r, nil)
		mustDeny(t, err)
	}
	if len(f.reqs) != before {
		t.Fatalf("refused requests reached the server (or were retried): %v", f.reqs[before:])
	}
	if w := f.writes(); len(w) != 0 {
		t.Fatalf("writes = %v", w)
	}
	// Read-only queries still work without a guard.
	if _, err := p.c.do(ctx, request{method: http.MethodPost, url: p.c.api(svcCore, "contoso", "Fabrikam/_apis/wit/wiql", nil, ""), body: map[string]string{"query": "SELECT [System.Id] FROM WorkItems"}}, nil); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteRepoGuard(t *testing.T) {
	const name = "widgets-bilge-pump-drill-1"
	res := func(p *Provider, id string) guard.Resource {
		return guard.Resource{Provider: Kind, Host: p.hostName(), Kind: guard.KindRepo, Owner: "contoso/Fabrikam", Name: name, ID: id}
	}
	for _, tc := range []struct {
		name  string
		setup func(p *Provider, l *guard.Ledger) error
		allow bool
	}{
		{"not owned", func(*Provider, *guard.Ledger) error { return nil }, false},
		{"adopted", func(p *Provider, l *guard.Ledger) error { return l.Adopt(res(p, "r-drill"), "test") }, false},
		{"id mismatch", func(p *Provider, l *guard.Ledger) error {
			return l.Own(guard.Entry{Resource: res(p, "r-previous"), How: guard.HowCreated})
		}, false},
		{"project owned only", func(p *Provider, l *guard.Ledger) error {
			return l.Own(guard.Entry{Resource: projectResource(p, "contoso", "Fabrikam", "p-fab"), How: guard.HowCreated})
		}, false},
		{"protected", func(p *Provider, l *guard.Ledger) error {
			if err := l.Own(guard.Entry{Resource: res(p, "r-drill"), How: guard.HowCreated}); err != nil {
				return err
			}
			return l.Protect("backup-1", res(p, "r-drill"))
		}, false},
		{"created", func(p *Provider, l *guard.Ledger) error {
			return l.Own(guard.Entry{Resource: res(p, "r-drill"), How: guard.HowCreated})
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t)
			fabrikamProject(f)
			newRepoStore(f, "Fabrikam", "p-fab", map[string]any{"id": "r-drill", "name": name})
			p, _ := newTestProvider(t, f, config.AzureDevOpsSource{Projects: []string{"contoso/Fabrikam"}})
			l := guard.NewMemoryLedger()
			if err := tc.setup(p, l); err != nil {
				t.Fatal(err)
			}
			ctx := writeCtx(l)
			err := p.DeleteRepo(ctx, model.Unit{Owner: "contoso/Fabrikam", Name: name})
			if !tc.allow {
				mustDeny(t, err)
				if w := f.writes(); len(w) != 0 {
					t.Fatalf("writes = %v", w)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := "DELETE /contoso/Fabrikam/_apis/git/repositories/r-drill\nDELETE /contoso/Fabrikam/_apis/git/recycleBin/repositories/r-drill"
			if got := strings.Join(f.writes(), "\n"); got != want {
				t.Fatalf("writes:\n%s", got)
			}
			if guard.FromContext(ctx).CheckWrite(res(p, "r-drill")) == nil {
				t.Fatal("deleted repository still owned")
			}
		})
	}
}

// errRT fails every request: classifier tests must not reach the network.
type errRT struct{}

func (errRT) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("network disabled in tests")
}

func TestClassifier(t *testing.T) {
	const (
		pid = "0f5d8b6e-2b0c-4a43-9f61-1c2d3e4f5a6b"
		rid = "7a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"
	)
	src := config.Source{Name: "ado", Type: Kind, AzureDevOps: &config.AzureDevOpsSource{
		URL: "https://dev.azure.com", Organizations: []string{"contoso"}, Auth: config.AzureAuth{Method: "pat", Token: "env:ADO_PAT"},
	}}
	pv, err := New(context.Background(), src, provider.Options{Secrets: func(context.Context, config.SecretRef) (string, error) { return "example-pat-value-0000", nil }})
	if err != nil {
		t.Fatal(err)
	}
	p := pv.(*Provider)
	p.c.http.Transport = guard.Transport(errRT{}, p.classify)
	p.c.maxRetries = 0
	p.c.sleep = func(context.Context, time.Duration) error { return nil }
	pr := &project{ID: pid, Name: "Fabrikam"}
	p.projects["contoso/fabrikam"], p.projects["contoso/"+pid] = pr, pr
	other := &project{ID: "22222222-2222-2222-2222-222222222222", Name: "Tailwind"}
	p.projects["contoso/tailwind"], p.projects["contoso/"+other.ID] = other, other
	p.rememberRepo(pid, repository{ID: rid, Name: "widgets"})
	ctx := writeCtx(nil)

	proj := "project contoso/Fabrikam#" + pid
	repo := "repo contoso/Fabrikam/widgets#" + rid
	for _, tc := range []struct {
		method, url, body string
		want              string // "read", "create <kind> <owner>/<name>", "<kind> <owner>/<name>#<id>", "error"
	}{
		{"GET", "https://dev.azure.com/contoso/_apis/projects", "", "read"},
		{"HEAD", "https://example.com/anything", "", "read"},
		{"POST", "https://dev.azure.com/contoso/Fabrikam/_apis/wit/wiql", "{}", "read"},
		{"POST", "https://dev.azure.com/contoso/Fabrikam/Team%20A/_apis/wit/wiql", "{}", "read"},
		{"POST", "https://dev.azure.com/contoso/_apis/wit/wiql", "{}", "read"},
		{"POST", "https://dev.azure.com/contoso/" + pid + "/_apis/wit/workitemsbatch", "{}", "read"},
		{"POST", "https://dev.azure.com/contoso/_apis/wit/workitemsbatch", "{}", "read"},
		{"POST", "https://dev.azure.com/contoso/Fabrikam/_apis/git/repositories/widgets/commitsbatch", "{}", "read"},
		{"POST", "https://dev.azure.com/contoso/Fabrikam/_apis/git/repositories/" + rid + "/itemsbatch", "{}", "read"},
		{"POST", "https://dev.azure.com/contoso/Fabrikam/_apis/git/repositories/widgets/pullrequestquery", "{}", "read"},
		{"POST", "https://vssps.dev.azure.com/contoso/_apis/graph/subjectquery", "{}", "read"},
		{"POST", "https://almsearch.dev.azure.com/contoso/Fabrikam/_apis/search/workitemsearchresults", "{}", "read"},
		{"POST", "https://contoso.almsearch.visualstudio.com/_apis/search/codesearchresults", "{}", "read"},
		{"POST", "https://dev.azure.com/contoso/Fabrikam/_git/widgets/git-upload-pack", "", "read"},
		{"POST", "https://dev.azure.com/contoso/Fabrikam/_apis/wit/wiql/extra", "{}", proj},

		{"POST", "https://dev.azure.com/contoso/_apis/projects", `{"name":"Restored"}`, "create project contoso/Restored"},
		{"POST", "https://dev.azure.com/contoso/_apis/projects", `{}`, "error"},
		{"POST", "https://dev.azure.com/contoso/Fabrikam/_apis/git/repositories", `{"name":"new"}`, "create repo contoso/Fabrikam/new"},
		{"POST", "https://dev.azure.com/contoso/" + pid + "/_apis/git/repositories", `{"name":"new","project":{"id":"` + pid + `"}}`, "create repo contoso/Fabrikam/new"},
		{"POST", "https://dev.azure.com/contoso/Fabrikam/_apis/git/repositories", `{"name":"new","project":{"id":"11111111-1111-1111-1111-111111111111"}}`, "error"},

		// The web UI's repository option endpoint (commit mention linking)
		// changes the repository its query names; no other web UI route.
		{"POST", "https://dev.azure.com/contoso/" + pid + "/_api/_versioncontrol/UpdateRepositoryOption?__v=5&repositoryId=" + rid, `{"option":"{}"}`, repo},
		{"POST", "https://dev.azure.com/contoso/" + pid + "/_api/_versioncontrol/UpdateRepositoryOption?__v=5", `{"option":"{}"}`, "error"},
		{"POST", "https://dev.azure.com/contoso/Tailwind/_api/_versioncontrol/UpdateRepositoryOption?repositoryId=" + rid, `{}`, "error"},
		{"POST", "https://dev.azure.com/contoso/_api/_versioncontrol/UpdateRepositoryOption?repositoryId=" + rid, `{}`, "error"},
		{"POST", "https://dev.azure.com/contoso/" + pid + "/_api/_versioncontrol/DeleteRepository?repositoryId=" + rid, `{}`, "error"},
		{"POST", "https://contoso.visualstudio.com/DefaultCollection/Fabrikam/_apis/git/repositories", `{"name":"new"}`, "create repo contoso/Fabrikam/new"},

		{"POST", "https://dev.azure.com/contoso/Fabrikam/_apis/git/repositories/widgets/pullrequests", "{}", repo},
		{"PATCH", "https://dev.azure.com/contoso/" + pid + "/_apis/git/repositories/" + rid + "/pullrequests/1", "{}", repo},
		{"PATCH", "https://dev.azure.com/contoso/Fabrikam/_apis/git/repositories/" + strings.ToUpper(rid), "{}", repo},
		{"POST", "https://dev.azure.com/contoso/Fabrikam/_git/widgets/git-receive-pack", "", repo},
		{"PATCH", "https://dev.azure.com/contoso/Fabrikam/_apis/git/recycleBin/repositories/" + rid, "{}", repo},
		// Deletes are classified as such; the transport then requires
		// guard.CheckDelete (TestDeleteNeedsCreatedViaTransport).
		{"DELETE", "https://dev.azure.com/contoso/Fabrikam/_apis/git/repositories/" + rid, "", "delete repo contoso/Fabrikam/widgets#" + rid},
		{"DELETE", "https://dev.azure.com/contoso/Fabrikam/_apis/git/recycleBin/repositories/" + rid, "", "delete repo contoso/Fabrikam/widgets#" + rid},

		{"POST", "https://dev.azure.com/contoso/Fabrikam/_apis/wit/workitems/$Task?bypassRules=true", "[]", proj},
		{"PATCH", "https://dev.azure.com/contoso/" + pid + "/_apis/wit/workitems/5", "[]", proj},
		{"POST", "https://dev.azure.com/contoso/Fabrikam/_apis/wit/classificationnodes/Areas", "{}", proj},
		{"PATCH", "https://dev.azure.com/contoso/Fabrikam/Team%20A/_apis/work/teamsettings", "{}", proj},
		{"POST", "https://dev.azure.com/contoso/Fabrikam/_apis/build/definitions", "{}", proj},
		{"POST", "https://dev.azure.com/contoso/Fabrikam/_apis/policy/configurations", "{}", proj},
		{"POST", "https://dev.azure.com/contoso/Fabrikam/_apis/wiki/wikis", "{}", proj},
		{"PUT", "https://dev.azure.com/contoso/Fabrikam/_apis/distributedtask/environments/1", "{}", proj},
		{"POST", "https://dev.azure.com/contoso/Fabrikam/_apis/testplan/plans", "{}", proj},
		{"POST", "https://vsrm.dev.azure.com/contoso/Fabrikam/_apis/release/definitions", "{}", proj},
		{"POST", "https://contoso.visualstudio.com/Fabrikam/_apis/wit/workitems/$Bug", "[]", proj},
		{"POST", "https://contoso.vsrm.visualstudio.com/DefaultCollection/" + pid + "/_apis/release/definitions", "{}", proj},
		{"POST", "https://dev.azure.com/contoso/_apis/projects/" + pid + "/teams", "{}", proj},
		{"PATCH", "https://dev.azure.com/contoso/_apis/projects/" + pid + "/properties", "[]", proj},
		{"POST", "https://dev.azure.com/contoso/_apis/distributedtask/variablegroups", `{"variableGroupProjectReferences":[{"projectReference":{"id":"` + pid + `"}}]}`, proj},
		{"POST", "https://dev.azure.com/contoso/_apis/distributedtask/variablegroups", `{"variableGroupProjectReferences":[{"projectReference":{"id":"` + pid + `"}},{"projectReference":{"id":"22222222-2222-2222-2222-222222222222"}}]}`, "error"},
		{"POST", "https://dev.azure.com/contoso/_apis/distributedtask/variablegroups", `{}`, "error"},

		// Organization-level changes, unknown projects and foreign hosts.
		{"PATCH", "https://dev.azure.com/contoso/_apis/wit/workitems/5", "[]", "error"},
		{"POST", "https://dev.azure.com/contoso/_apis/hooks/subscriptions", "{}", "error"},
		{"DELETE", "https://dev.azure.com/contoso/_apis/projects/" + pid, "", "error"},
		{"PATCH", "https://dev.azure.com/contoso/_apis/projects/" + pid, "{}", "error"},
		{"POST", "https://vssps.dev.azure.com/contoso/_apis/graph/users", "{}", "error"},
		{"PUT", "https://dev.azure.com/contoso/_apis/distributedtask/variablegroups/3", "{}", "error"},
		{"POST", "https://feeds.dev.azure.com/contoso/_apis/packaging/feeds", "{}", "error"},
		{"POST", "https://dev.azure.com/contoso", "{}", "error"},
		{"POST", "https://dev.azure.com/contoso/Unknown/_apis/wit/workitems/$Task", "[]", "error"},
		{"POST", "https://example.com/contoso/Fabrikam/_apis/wit/workitems/$Task", "[]", "error"},
		{"POST", "https://evil.dev.azure.com/contoso/Fabrikam/_apis/wit/workitems/$Task", "[]", "error"},
		{"POST", "https://contoso.evil.visualstudio.com/Fabrikam/_apis/wit/workitems/$Task", "[]", "error"},
		{"POST", "https://dev.azure.com/contoso/Fabrikam/_wiki/wikis/x", "{}", "error"},
	} {
		t.Run(tc.method+" "+tc.url, func(t *testing.T) {
			req, err := http.NewRequestWithContext(ctx, tc.method, tc.url, strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			c, err := p.classify(req)
			got := describeClass(c, err)
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
			if tc.body != "" {
				// The classifier must not consume the body.
				b := make([]byte, len(tc.body)+1)
				n, _ := req.Body.Read(b)
				if string(b[:n]) != tc.body {
					t.Fatalf("body consumed: %q", b[:n])
				}
			}
		})
	}

	// Without a guard, changes are refused before any lookup; reads pass.
	for _, tc := range []struct {
		method, url string
		refused     bool
	}{
		{"POST", "https://dev.azure.com/contoso/Unknown/_apis/wit/workitems/$Task", true},
		{"POST", "https://dev.azure.com/contoso/_apis/projects", true},
		{"POST", "https://dev.azure.com/contoso/Unknown/_apis/wit/wiql", false},
		{"GET", "https://dev.azure.com/contoso/Unknown/_apis/wit/workitems/1", false},
	} {
		req, _ := http.NewRequestWithContext(context.Background(), tc.method, tc.url, strings.NewReader("{}"))
		err := guard.Check(req, p.classify)
		if tc.refused != errors.Is(err, guard.ErrDenied) {
			t.Errorf("%s %s without guard: %v", tc.method, tc.url, err)
		}
	}
}

// TestDeleteNeedsCreatedViaTransport: the transport refuses deleting a
// repository bilge-pump did not create, for both the repo and its recycle-bin
// entry, before any request is sent.
func TestDeleteNeedsCreatedViaTransport(t *testing.T) {
	f := newFake(t)
	fabrikamProject(f)
	p, _ := newTestProvider(t, f, config.AzureDevOpsSource{Organizations: []string{"contoso"}})
	ctx := writeCtx(nil)
	for _, path := range []string{"/contoso/Fabrikam/_apis/git/repositories/", "/contoso/Fabrikam/_apis/git/recycleBin/repositories/"} {
		req, _ := http.NewRequestWithContext(ctx, http.MethodDelete, f.srv.URL+path+"7a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d", nil)
		if err := guard.Check(req, p.classify); !errors.Is(err, guard.ErrDenied) {
			t.Fatalf("DELETE %s: %v, want write-guard refusal", path, err)
		}
	}
}

func describeClass(c guard.Request, err error) string {
	switch {
	case err != nil:
		return "error"
	case !c.Mutating:
		return "read"
	case c.Create != nil:
		return "create " + string(c.Create.Kind) + " " + c.Create.Owner + "/" + c.Create.Name
	case c.Target != nil:
		prefix := ""
		if c.Delete {
			prefix = "delete "
		}
		return prefix + string(c.Target.Kind) + " " + c.Target.Owner + "/" + c.Target.Name + "#" + strings.ToLower(c.Target.ID)
	}
	return "unidentified"
}

func TestNotifyUsers(t *testing.T) {
	wi1 := `{"workItem":{"id":1,"rev":1,"fields":{"System.WorkItemType":"Task","System.Title":"Mapped","System.AssignedTo":{"displayName":"Mapped User","uniqueName":"mapped-user@example.com"},"System.Description":"<div><a href=\"#\" data-vss-mention=\"version:2.0,abc\">@Mapped User</a></div>"}}}`
	wi2 := `{"workItem":{"id":2,"rev":1,"fields":{"System.WorkItemType":"Task","System.Title":"Unmapped","System.AssignedTo":{"displayName":"Other User","uniqueName":"other-user@example.com"}},"relations":[{"rel":"System.LinkTypes.Related","url":"https://dev.azure.com/legacy/_apis/wit/workItems/1"}]}}`
	comment := `{"workItemId":1,"text":"<a data-vss-mention=\"version:2.0,abc\">@Other User</a> see this"}`
	userMap := map[string]string{"mapped-user@example.com": "target-user@example.com"}

	for _, notify := range []bool{false, true} {
		f := newFake(t)
		fabrikamProject(f)
		var mu sync.Mutex
		next := 100
		f.on("POST", `/contoso/Fabrikam/_apis/wit/workitems/\$\w+`, func(w http.ResponseWriter, _ *http.Request, _ []string, _ []byte) {
			mu.Lock()
			defer mu.Unlock()
			next++
			writeJSON(w, map[string]any{"id": next})
		})
		f.json("POST", `/contoso/Fabrikam/_apis/wit/workItems/\d+/comments`, map[string]any{"id": 1})
		f.json("PATCH", `/contoso/Fabrikam/_apis/wit/workitems/\d+`, map[string]any{"id": 1})
		p, _ := newTestProvider(t, f, config.AzureDevOpsSource{Projects: []string{"contoso/Fabrikam"}})
		ctx, _ := ownedProjectCtx(t, p, "contoso", "Fabrikam", "p-fab")
		dir := writeWorkspace(t, map[string]string{"work_items.jsonl": wi1 + "\n" + wi2 + "\n", "work_item_comments.jsonl": comment + "\n"})
		_, err := p.Import(ctx, model.Unit{Type: model.UnitOrg, Owner: "contoso/Fabrikam"}, model.NewArtifactSet(model.ArtifactWorkItems), provider.NewWorkspaceReader(dir),
			provider.ImportOptions{UserMap: userMap, NotifyUsers: notify})
		if err != nil {
			t.Fatal(err)
		}
		writes := append(f.requests("POST", `/contoso/Fabrikam/_apis/wit/workitems/\$\w+`), f.requests("PATCH", `/contoso/Fabrikam/_apis/wit/workitems/\d+`)...)
		if len(writes) != 3 {
			t.Fatalf("work item writes = %v", writes)
		}
		for _, r := range writes {
			if got := r.Query.Get("suppressNotifications") == "true"; got == notify {
				t.Errorf("notify=%v: %s suppressNotifications=%q", notify, r, r.Query.Get("suppressNotifications"))
			}
		}
		all := ""
		for _, r := range f.requests("POST", ".*") {
			all += r.Body + "\n"
		}
		if !strings.Contains(all, "target-user@example.com") {
			t.Errorf("notify=%v: mapped assignee missing", notify)
		}
		if strings.Contains(all, "other-user@example.com") == !notify {
			t.Errorf("notify=%v: unmapped assignee handling wrong:\n%s", notify, all)
		}
		if strings.Contains(all, "data-vss-mention") == !notify {
			t.Errorf("notify=%v: mention handling wrong:\n%s", notify, all)
		}
	}
}

func TestWriteAccessUnknown(t *testing.T) {
	f := newFake(t)
	p, _ := newTestProvider(t, f, config.AzureDevOpsSource{Organizations: []string{"contoso"}})
	canWrite, known, detail, err := p.WriteAccess(context.Background())
	if err != nil || canWrite || known || !strings.Contains(detail, "Code (Read)") || strings.Contains(detail, "example-pat-value") {
		t.Fatalf("WriteAccess = %v %v %q %v", canWrite, known, detail, err)
	}
	if len(f.reqs) != 0 {
		t.Fatalf("requests = %v", f.reqs)
	}
}

func TestClassifierServerLayout(t *testing.T) {
	src := config.Source{Name: "ado", Type: Kind, AzureDevOps: &config.AzureDevOpsSource{
		URL: "https://ado.example.com/tfs", Projects: []string{"DefaultCollection/Fabrikam"}, Auth: config.AzureAuth{Method: "pat", Token: "env:ADO_PAT"},
	}}
	pv, err := New(context.Background(), src, provider.Options{Secrets: func(context.Context, config.SecretRef) (string, error) { return "example-pat-value-0000", nil }})
	if err != nil {
		t.Fatal(err)
	}
	p := pv.(*Provider)
	p.c.http.Transport = guard.Transport(errRT{}, p.classify)
	p.c.maxRetries = 0
	p.c.sleep = func(context.Context, time.Duration) error { return nil }
	pr := &project{ID: "p-fab", Name: "Fabrikam"}
	p.projects["defaultcollection/fabrikam"] = pr
	ctx := writeCtx(nil)
	for _, tc := range []struct{ method, url, want string }{
		{"POST", "https://ado.example.com/tfs/DefaultCollection/Fabrikam/_apis/wit/workitems/$Task", "project DefaultCollection/Fabrikam#p-fab"},
		{"POST", "https://ado.example.com/tfs/DefaultCollection/_apis/projects", "create project DefaultCollection/New"},
		{"POST", "https://ado.example.com/other/DefaultCollection/Fabrikam/_apis/wit/workitems/$Task", "error"},
		{"POST", "https://vsrm.ado.example.com/tfs/DefaultCollection/Fabrikam/_apis/release/definitions", "error"},
		{"POST", "https://contoso.visualstudio.com/Fabrikam/_apis/wit/workitems/$Task", "error"},
		{"POST", "https://ado.example.com/tfs/DefaultCollection/Fabrikam/_apis/wit/wiql", "read"},
	} {
		req, _ := http.NewRequestWithContext(ctx, tc.method, tc.url, strings.NewReader(`{"name":"New"}`))
		c, err := p.classify(req)
		if got := describeClass(c, err); got != tc.want {
			t.Errorf("%s %s: got %q, want %q", tc.method, tc.url, got, tc.want)
		}
	}
	if p.guardHost() != "ado.example.com" {
		t.Fatalf("guard host = %q", p.guardHost())
	}
}

func TestImportRefusesProtectedRepoInOwnedProject(t *testing.T) {
	f := newFake(t)
	fabrikamProject(f)
	newRepoStore(f, "Fabrikam", "p-fab", map[string]any{"id": "r-widgets", "name": "widgets", "size": 2048, "defaultBranch": "refs/heads/main"})
	p, _ := newTestProvider(t, f, config.AzureDevOpsSource{Projects: []string{"contoso/Fabrikam"}})
	ctx, l := ownedProjectCtx(t, p, "contoso", "Fabrikam", "p-fab")
	if err := l.Protect("backup-1", guard.Resource{Provider: Kind, Host: p.hostName(), Kind: guard.KindRepo, Owner: "contoso/Fabrikam", Name: "widgets", ID: "r-widgets"}); err != nil {
		t.Fatal(err)
	}
	target := model.Unit{Type: model.UnitRepo, Owner: "contoso/Fabrikam", Name: "widgets"}
	_, err := p.Import(ctx, target, model.NewArtifactSet(model.ArtifactPullRequests, model.ArtifactBranchPolicies), provider.NewWorkspaceReader(repoWorkspace(t)), provider.ImportOptions{})
	mustDeny(t, err)
	if w := f.writes(); len(w) != 0 {
		t.Fatalf("writes = %v", w)
	}
}

// A repository fetched by ID under one project's URL that belongs to
// another project is not attributed to the URL's project.
func TestLookupRepoChecksProject(t *testing.T) {
	f := newFake(t)
	fabrikamProject(f)
	f.json("GET", "/contoso/Fabrikam/_apis/git/repositories/r-other", map[string]any{"id": "r-other", "name": "secret", "project": map[string]any{"id": "p-tailwind"}})
	f.json("GET", "/contoso/Fabrikam/_apis/git/repositories/r-own", map[string]any{"id": "r-own", "name": "widgets", "project": map[string]any{"id": "p-fab"}})
	p, _ := newTestProvider(t, f, config.AzureDevOpsSource{Projects: []string{"contoso/Fabrikam"}})
	pr := &project{ID: "p-fab", Name: "Fabrikam"}
	if _, err := p.lookupRepo(context.Background(), "contoso", pr, "r-other"); err == nil || !strings.Contains(err.Error(), "another project") {
		t.Fatalf("foreign repository accepted: %v", err)
	}
	if r, err := p.lookupRepo(context.Background(), "contoso", pr, "r-own"); err != nil || r.Name != "widgets" {
		t.Fatalf("own repository: %v %v", r, err)
	}
}
