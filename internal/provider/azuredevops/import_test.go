package azuredevops

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/guard"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
)

// writeWorkspace builds a materialized workspace with metadata files.
func writeWorkspace(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		p := filepath.Join(dir, "metadata", filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func workItemsWorkspace(t *testing.T) string {
	wi10 := `{"workItem":{"id":10,"rev":3,"fields":{"System.WorkItemType":"Epic","System.Title":"Parent","System.State":"Active","System.TeamProject":"Legacy","System.AreaPath":"Legacy\\Team A","System.IterationPath":"Legacy","System.CreatedBy":{"displayName":"Octo User","uniqueName":"octo-user@example.com"},"System.CreatedDate":"2024-01-02T03:04:05Z","System.AssignedTo":{"displayName":"Octo User","uniqueName":"octo-user@example.com"}},"relations":[{"rel":"System.LinkTypes.Hierarchy-Forward","url":"https://dev.azure.com/legacy/_apis/wit/workItems/11"},{"rel":"Hyperlink","url":"https://example.com/spec"}]}}`
	wi11 := `{"workItem":{"id":11,"rev":1,"fields":{"System.WorkItemType":"Task","System.Title":"Child","System.AreaPath":"Legacy","System.IterationPath":"Legacy"},"relations":[{"rel":"System.LinkTypes.Hierarchy-Reverse","url":"https://dev.azure.com/legacy/_apis/wit/workItems/10"},{"rel":"System.LinkTypes.Related","url":"https://dev.azure.com/legacy/_apis/wit/workItems/999"},{"rel":"AttachedFile","url":"https://dev.azure.com/legacy/_apis/wit/attachments/g1"}]},"attachments":[{"url":"https://dev.azure.com/legacy/_apis/wit/attachments/g1","name":"log.txt","path":"metadata/attachments/work-items/11/g1-log.txt"}]}`
	dir := writeWorkspace(t, map[string]string{
		"work_items.jsonl":                     wi11 + "\n" + wi10 + "\n",
		"work_item_comments.jsonl":             `{"workItemId":10,"text":"first!","createdBy":{"displayName":"Octo User","uniqueName":"octo-user@example.com"},"createdDate":"2024-01-03T00:00:00Z"}` + "\n",
		"attachments/work-items/11/g1-log.txt": "log contents",
	})
	return dir
}

func TestImportWorkItemsRemapsRelations(t *testing.T) {
	f := newFake(t)
	fabrikamProject(f)
	var mu sync.Mutex
	next := 100
	created := map[string]int{} // title -> new id
	var createBodies []string
	f.on("POST", `/contoso/Fabrikam/_apis/wit/workitems/\$(\w+)`, func(w http.ResponseWriter, r *http.Request, m []string, body []byte) {
		if r.Header.Get("Content-Type") != "application/json-patch+json" {
			t.Errorf("content type = %s", r.Header.Get("Content-Type"))
		}
		if r.URL.Query().Get("bypassRules") != "true" {
			t.Errorf("bypassRules not requested")
		}
		var ops []patchOp
		_ = json.Unmarshal(body, &ops)
		mu.Lock()
		defer mu.Unlock()
		createBodies = append(createBodies, string(body))
		id := next
		next++
		for _, op := range ops {
			if op.Path == "/fields/System.Title" {
				created[op.Value.(string)] = id
			}
		}
		writeJSON(w, map[string]any{"id": id})
	})
	f.on("POST", `/contoso/Fabrikam/_apis/wit/classificationnodes/.*`, func(w http.ResponseWriter, _ *http.Request, _ []string, _ []byte) {
		writeJSON(w, map[string]any{"id": 1})
	})
	f.json("POST", "/contoso/Fabrikam/_apis/wit/attachments", map[string]any{"id": "new-att", "url": f.srv.URL + "/contoso/_apis/wit/attachments/new-att"})
	f.json("POST", `/contoso/Fabrikam/_apis/wit/workItems/\d+/comments`, map[string]any{"id": 1})
	var patches []string
	f.on("PATCH", `/contoso/Fabrikam/_apis/wit/workitems/(\d+)`, func(w http.ResponseWriter, _ *http.Request, m []string, body []byte) {
		mu.Lock()
		patches = append(patches, m[1]+":"+string(body))
		mu.Unlock()
		writeJSON(w, map[string]any{"id": m[1]})
	})

	p, _ := newTestProvider(t, f, config.AzureDevOpsSource{Projects: []string{"contoso/Fabrikam"}})
	dir := workItemsWorkspace(t)
	target := model.Unit{Type: model.UnitOrg, Owner: "contoso/Fabrikam"}
	opts := provider.ImportOptions{Attribution: true, SourceUnit: model.Unit{Type: model.UnitOrg, Owner: "legacy/Legacy"}, UserMap: map[string]string{"octo-user@example.com": "example-user@example.com"}}
	ctx, _ := ownedProjectCtx(t, p, "contoso", "Fabrikam", "p-fab")
	rep, err := p.Import(ctx, target, model.NewArtifactSet(model.ArtifactWorkItems, model.ArtifactAttachments), provider.NewWorkspaceReader(dir), opts)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Created[model.ArtifactWorkItems] != 2 || rep.Created[model.ArtifactAttachments] != 1 {
		t.Fatalf("report = %+v", rep)
	}
	if created["Parent"] != 100 || created["Child"] != 101 {
		t.Fatalf("creation order/ids = %v", created)
	}
	all := strings.Join(createBodies, "\n")
	for _, want := range []string{`Fabrikam\\Team A`, "example-user@example.com", "Restored by bilge-pump", "new-att", "https://example.com/spec"} {
		if !strings.Contains(all, want) {
			t.Errorf("create bodies missing %q:\n%s", want, all)
		}
	}
	if strings.Contains(all, "System.TeamProject") || strings.Contains(all, "Legacy\\\\") {
		t.Errorf("source project leaked into create bodies:\n%s", all)
	}
	// Exactly one hierarchy link (reciprocal pair deduplicated), from the new parent to the new child.
	if len(patches) != 1 || !strings.HasPrefix(patches[0], "100:") || !strings.Contains(patches[0], "Hierarchy-Forward") || !strings.Contains(patches[0], "/_apis/wit/workItems/101") {
		t.Fatalf("patches = %v", patches)
	}
	if f.count("POST /contoso/Fabrikam/_apis/wit/workItems/100/comments") != 1 {
		t.Fatalf("comment not restored: %v", f.mutations())
	}
	if !strings.Contains(strings.Join(rep.Warnings, "\n"), "999") {
		t.Errorf("expected warning about unrestored link target, got %v", rep.Warnings)
	}
	if !strings.Contains(fmt.Sprint(f.mutations()), "classificationnodes/Areas") {
		t.Errorf("area path not created: %v", f.mutations())
	}
}

func TestImportDryRunMakesNoMutations(t *testing.T) {
	f := newFake(t)
	fabrikamProject(f)
	p, _ := newTestProvider(t, f, config.AzureDevOpsSource{Projects: []string{"contoso/Fabrikam"}})
	dir := workItemsWorkspace(t)
	vg := `{"name":"Prod","variables":{"A":{"value":"1"},"B":{"isSecret":true}}}`
	if err := os.WriteFile(filepath.Join(dir, "metadata", "variable_groups.jsonl"), []byte(vg+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := provider.ImportOptions{DryRun: true, Attribution: true, SourceUnit: model.Unit{Owner: "legacy/Legacy"}}
	kinds := model.NewArtifactSet(model.ArtifactWorkItems, model.ArtifactAttachments, model.ArtifactVariables, model.ArtifactSecrets, model.ArtifactBoards)
	ctx, _ := ownedProjectCtx(t, p, "contoso", "Fabrikam", "p-fab")
	rep, err := p.Import(ctx, model.Unit{Type: model.UnitOrg, Owner: "contoso/Fabrikam"}, kinds, provider.NewWorkspaceReader(dir), opts)
	if err != nil {
		t.Fatal(err)
	}
	if m := f.mutations(); len(m) != 0 {
		t.Fatalf("dry run made mutating calls: %v", m)
	}
	if rep.Created[model.ArtifactWorkItems] != 2 || rep.Created[model.ArtifactVariables] != 1 || len(rep.PlaceholderSecrets) != 1 {
		t.Fatalf("report = %+v", rep)
	}
}

func TestVariableGroupImportUsesPlaceholders(t *testing.T) {
	f := newFake(t)
	fabrikamProject(f)
	var body string
	f.on("POST", "/contoso/_apis/distributedtask/variablegroups", func(w http.ResponseWriter, _ *http.Request, _ []string, b []byte) {
		body = string(b)
		writeJSON(w, map[string]any{"id": 1})
	})
	p, _ := newTestProvider(t, f, config.AzureDevOpsSource{Projects: []string{"contoso/Fabrikam"}})
	dir := writeWorkspace(t, map[string]string{"variable_groups.jsonl": `{"name":"Prod","variables":{"DB_PASS":{"isSecret":true}}}` + "\n"})
	ctx, _ := ownedProjectCtx(t, p, "contoso", "Fabrikam", "p-fab")
	rep, err := p.Import(ctx, model.Unit{Type: model.UnitOrg, Owner: "contoso/Fabrikam"}, model.NewArtifactSet(model.ArtifactVariables, model.ArtifactSecrets), provider.NewWorkspaceReader(dir), provider.ImportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, model.SecretPlaceholder("DB_PASS")) || !strings.Contains(body, `"p-fab"`) {
		t.Fatalf("body = %s", body)
	}
	if len(rep.PlaceholderSecrets) != 1 || rep.PlaceholderSecrets[0] != "variable group Prod: DB_PASS" {
		t.Fatalf("placeholders = %v", rep.PlaceholderSecrets)
	}
}

func TestEnsureRepoAndDeleteRepo(t *testing.T) {
	f := newFake(t)
	fabrikamProject(f)
	exists := map[string]bool{}
	f.on("GET", `/contoso/Fabrikam/_apis/git/repositories/([^/]+)`, func(w http.ResponseWriter, _ *http.Request, m []string, _ []byte) {
		if !exists[m[1]] {
			http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
			return
		}
		writeJSON(w, map[string]any{"id": "id-" + m[1], "name": m[1], "remoteUrl": "https://example.com/" + m[1]})
	})
	f.on("POST", "/contoso/Fabrikam/_apis/git/repositories", func(w http.ResponseWriter, _ *http.Request, _ []string, b []byte) {
		var req struct{ Name string }
		_ = json.Unmarshal(b, &req)
		exists[req.Name] = true
		writeJSON(w, map[string]any{"id": "id-" + req.Name, "name": req.Name, "remoteUrl": "https://example.com/" + req.Name})
	})
	f.on("DELETE", `/contoso/Fabrikam/_apis/git/(repositories|recycleBin/repositories)/.*`, func(w http.ResponseWriter, _ *http.Request, _ []string, _ []byte) {
		w.WriteHeader(http.StatusNoContent)
	})
	options := map[string]bool{"ForksEnabled": true, "WitMentionsEnabled": true, "WitResolutionMentionsEnabled": true}
	f.on("POST", `/contoso/p-fab/_api/_versioncontrol/UpdateRepositoryOption`, func(w http.ResponseWriter, r *http.Request, _ []string, b []byte) {
		var req struct{ Option string }
		var opt struct {
			Key   string
			Value bool
		}
		if json.Unmarshal(b, &req) != nil || json.Unmarshal([]byte(req.Option), &opt) != nil || r.URL.Query().Get("repositoryId") != "id-widgets-bilge-pump-drill-1" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		options[opt.Key] = opt.Value
		writeJSON(w, map[string]any{})
	})
	reads := 0
	f.on("GET", `/contoso/p-fab/_api/_versioncontrol/RepositoryOptions`, func(w http.ResponseWriter, _ *http.Request, _ []string, _ []byte) {
		reads++
		var list []any
		for k, v := range options {
			if reads == 1 && k == "WitMentionsEnabled" {
				v = true // the server shows the change a moment later
			}
			list = append(list, map[string]any{"key": k, "value": v})
		}
		writeJSON(w, map[string]any{"__wrappedArray": list})
	})
	p, _ := newTestProvider(t, f, config.AzureDevOpsSource{Projects: []string{"contoso/Fabrikam"}})
	ctx := writeCtx(guard.NewMemoryLedger())

	if _, err := p.EnsureRepo(ctx, provider.RepoTarget{Owner: "contoso/Fabrikam", Name: "widgets"}, nil); err == nil {
		t.Fatal("expected error when creation is not allowed")
	}
	u, err := p.EnsureRepo(ctx, provider.RepoTarget{Owner: "contoso/Fabrikam", Name: "widgets-bilge-pump-drill-1", Create: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if u.Repo.CloneURL != "https://example.com/widgets-bilge-pump-drill-1" || u.Repo.Extra[extraRepoID] != "id-widgets-bilge-pump-drill-1" {
		t.Fatalf("unit = %+v", u.Repo)
	}
	// Commit mention linking is turned off before restored history is
	// pushed, and reported so the engine skips its commit message check.
	if options["WitMentionsEnabled"] || options["WitResolutionMentionsEnabled"] || !options["ForksEnabled"] {
		t.Errorf("repository options = %v", options)
	}
	if u.Repo.Extra[provider.ExtraCommitLinksDisabled] != "true" || reads != 2 {
		t.Errorf("commit links not reported disabled after %d reads: %v", reads, u.Repo.Extra)
	}
	if err := p.DeleteRepo(ctx, model.Unit{Owner: "contoso/Fabrikam", Name: "widgets"}); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Fatalf("safety rail not enforced: %v", err)
	}
	if f.count("DELETE") != 0 {
		t.Fatal("DELETE issued for a non-drill repository")
	}
	if err := p.DeleteRepo(ctx, u); err != nil {
		t.Fatal(err)
	}
	if f.count("DELETE /contoso/Fabrikam/_apis/git/repositories/id-widgets-bilge-pump-drill-1") != 1 {
		t.Fatalf("calls = %v", f.mutations())
	}
}

func TestEnsureRepoMissingProject(t *testing.T) {
	f := newFake(t)
	p, _ := newTestProvider(t, f, config.AzureDevOpsSource{Projects: []string{"contoso/Fabrikam"}})
	_, err := p.EnsureRepo(writeCtx(nil), provider.RepoTarget{Owner: "contoso/Nope", Name: "x"}, nil)
	if err == nil || !strings.Contains(err.Error(), "creation is not allowed") {
		t.Fatalf("err = %v", err)
	}
	// Without a write guard the project is not created either.
	_, err = p.EnsureRepo(context.Background(), provider.RepoTarget{Owner: "contoso/Nope", Name: "x", Create: true}, nil)
	mustDeny(t, err)
	if w := f.mutations(); len(w) != 0 {
		t.Fatalf("mutating requests sent: %v", w)
	}
}

// Restored text credits people by display name: an Entra ID unique name is
// an email address that must not spread into another organization.
func TestCreditUser(t *testing.T) {
	im := &importer{opts: provider.ImportOptions{UserMap: map[string]string{"mapped@example.com": "target-user@example.com"}}}
	for _, c := range []struct{ unique, display, want string }{
		{"octo-user@example.com", "Octo User", "Octo User"},
		{"octo-user@example.com", "", "octo-user"},
		{"guest_example.com#EXT#@contoso.onmicrosoft.com", "guest@example.com", "guest"},
		{"", "plain@example.com", "plain"},
		{"mapped@example.com", "Mapped User", "target-user@example.com"},
		{`CONTOSO\octo`, "", `CONTOSO\octo`},
	} {
		if got := im.creditUser(c.unique, c.display); got != c.want {
			t.Errorf("creditUser(%q, %q) = %q, want %q", c.unique, c.display, got, c.want)
		}
	}
}

// Release stages refer to agent queues by ID, which differ per project:
// they are mapped by name (falling back to the hosted queue).
func TestImportReleaseDefinitionRemapsQueues(t *testing.T) {
	f := newFake(t)
	fabrikamProject(f)
	f.on("GET", `/contoso/Fabrikam/_apis/distributedtask/queues`, func(w http.ResponseWriter, r *http.Request, _ []string, _ []byte) {
		ids := map[string]int{"Azure Pipelines": 42, "Self Hosted": 43}
		if id, ok := ids[r.URL.Query().Get("queueName")]; ok {
			writeJSON(w, map[string]any{"value": []any{map[string]any{"id": id}}})
			return
		}
		writeJSON(w, map[string]any{"value": []any{}})
	})
	var mu sync.Mutex
	var posted []map[string]any
	f.on("POST", `/contoso/Fabrikam/_apis/release/definitions`, func(w http.ResponseWriter, _ *http.Request, _ []string, body []byte) {
		var d map[string]any
		_ = json.Unmarshal(body, &d)
		mu.Lock()
		posted = append(posted, d)
		mu.Unlock()
		writeJSON(w, map[string]any{"id": 1})
	})
	stage := func(name string, queue int) string {
		return fmt.Sprintf(`{"name":%q,"deployPhases":[{"phaseType":"agentBasedDeployment","deploymentInput":{"queueId":%d}}]}`, name, queue)
	}
	dir := writeWorkspace(t, map[string]string{
		"pipelines/release_definitions.jsonl": `{"id":5,"name":"Deploy","environments":[` + stage("hosted", 9) + `,` + stage("own", 7) + `,` + stage("gone", 8) + `]}` + "\n",
		"pipelines/agent_queues.json":         `[{"id":7,"name":"Self Hosted"},{"id":8,"name":"Retired Pool"}]`,
		"pipelines/build_definitions.jsonl":   `{"id":1,"name":"ci","queue":{"id":9,"name":"Azure Pipelines"}}` + "\n",
	})
	p, _ := newTestProvider(t, f, config.AzureDevOpsSource{Projects: []string{"contoso/Fabrikam"}})
	ctx, _ := ownedProjectCtx(t, p, "contoso", "Fabrikam", "p-fab")
	rep, err := p.Import(ctx, model.Unit{Type: model.UnitOrg, Owner: "contoso/Fabrikam"}, model.NewArtifactSet(model.ArtifactPipelines),
		provider.NewWorkspaceReader(dir), provider.ImportOptions{SourceUnit: model.Unit{Type: model.UnitOrg, Owner: "legacy/Legacy"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(posted) != 1 {
		t.Fatalf("release definitions posted: %d (report %+v)", len(posted), rep)
	}
	got := map[string]float64{}
	for _, e := range posted[0]["environments"].([]any) {
		em := e.(map[string]any)
		ph := em["deployPhases"].([]any)[0].(map[string]any)
		got[em["name"].(string)] = ph["deploymentInput"].(map[string]any)["queueId"].(float64)
	}
	if got["hosted"] != 42 || got["own"] != 43 || got["gone"] != 42 {
		t.Errorf("queue IDs = %v, want hosted 42, own 43, gone 42 (fallback)", got)
	}
	if !strings.Contains(strings.Join(rep.ManualSteps, "\n"), `"Retired Pool"`) {
		t.Errorf("fallback not reported: %q", rep.ManualSteps)
	}
}

func TestSetDefaultBranch(t *testing.T) {
	f := newFake(t)
	fabrikamProject(f)
	f.json("GET", "/contoso/Fabrikam/_apis/git/repositories/r-1", map[string]any{"id": "r-1", "name": "widgets", "defaultBranch": "refs/heads/master", "project": map[string]any{"id": "p-fab"}})
	f.json("PATCH", "/contoso/Fabrikam/_apis/git/repositories/r-1", map[string]any{"id": "r-1"})
	p, _ := newTestProvider(t, f, config.AzureDevOpsSource{Projects: []string{"contoso/Fabrikam"}})
	ctx, _ := ownedProjectCtx(t, p, "contoso", "Fabrikam", "p-fab")
	repo := func(kind string) model.Unit {
		return model.Unit{Type: model.UnitRepo, Owner: "contoso/Fabrikam", Name: "widgets", Repo: &model.RepoInfo{Extra: map[string]string{extraRepoID: "r-1", extraKind: kind}}}
	}
	if err := p.SetDefaultBranch(ctx, repo(kindWiki), "refs/heads/main"); err != nil || len(f.writes()) != 0 {
		t.Fatalf("wiki: err %v, writes %v", err, f.writes())
	}
	if err := p.SetDefaultBranch(ctx, repo(kindRepo), "refs/heads/main"); err != nil {
		t.Fatal(err)
	}
	if w := f.requests("PATCH", "/contoso/Fabrikam/_apis/git/repositories/r-1"); len(w) != 1 || !strings.Contains(w[0].Body, `"defaultBranch":"refs/heads/main"`) {
		t.Fatalf("patches = %+v", w)
	}
	if err := p.SetDefaultBranch(ctx, repo(kindRepo), "refs/heads/master"); err != nil || len(f.writes()) != 1 {
		t.Fatalf("unchanged branch: err %v, writes %v", err, f.writes())
	}
}
