package azuredevops

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
)

func TestDiscoverWithContinuation(t *testing.T) {
	f := newFake(t)
	f.on("GET", "/contoso/_apis/projects", func(w http.ResponseWriter, r *http.Request, _ []string, _ []byte) {
		if r.URL.Query().Get("continuationToken") == "" {
			w.Header().Set("x-ms-continuationtoken", "page2")
			writeJSON(w, list(map[string]any{"id": "p-fab", "name": "Fabrikam"}))
			return
		}
		writeJSON(w, list(map[string]any{"id": "p-tail", "name": "Tailwind"}))
	})
	fabrikamProject(f)
	f.json("GET", "/contoso/_apis/projects/(Tailwind|p-tail)", map[string]any{"id": "p-tail", "name": "Tailwind", "visibility": "public"})
	f.json("GET", "/contoso/Fabrikam/_apis/git/repositories", list(
		map[string]any{"id": "r1", "name": "widgets", "remoteUrl": "https://example.com/r1", "defaultBranch": "refs/heads/main", "size": 2048},
		map[string]any{"id": "r2", "name": "empty", "remoteUrl": "https://example.com/r2", "isDisabled": true},
	))
	f.json("GET", "/contoso/Tailwind/_apis/git/repositories", list(map[string]any{"id": "r3", "name": "site", "remoteUrl": "https://example.com/r3"}))
	f.json("GET", "/contoso/Fabrikam/_apis/wiki/wikis", map[string]any{"value": []any{
		map[string]any{"id": "w1", "name": "Fabrikam.wiki", "type": "projectWiki", "repositoryId": "rw", "remoteUrl": "https://dev.azure.com/contoso/p-fab/_wiki/wikis/w1"}, // a web URL, not clonable
		map[string]any{"id": "w2", "name": "Docs", "type": "codeWiki", "repositoryId": "r1"},
	}})
	f.on("GET", "/contoso/Tailwind/_apis/wiki/wikis", func(w http.ResponseWriter, _ *http.Request, _ []string, _ []byte) {
		http.Error(w, `{"message":"forbidden"}`, http.StatusForbidden)
	})

	p, _ := newTestProvider(t, f, config.AzureDevOpsSource{Organizations: []string{"contoso"}})
	var keys []string
	units := map[string]model.Unit{}
	if err := p.Discover(context.Background(), func(u model.Unit) error {
		keys = append(keys, u.Key())
		units[u.Key()] = u
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	host := strings.ToLower(strings.Split(strings.TrimPrefix(f.srv.URL, "http://"), ":")[0])
	want := []string{
		"azuredevops/" + host + "/contoso/org",
		"azuredevops/" + host + "/contoso/Fabrikam/org",
		"azuredevops/" + host + "/contoso/Fabrikam/repo/widgets",
		"azuredevops/" + host + "/contoso/Fabrikam/repo/empty",
		"azuredevops/" + host + "/contoso/Fabrikam/repo/Fabrikam.wiki",
		"azuredevops/" + host + "/contoso/Tailwind/org",
		"azuredevops/" + host + "/contoso/Tailwind/repo/site",
	}
	if strings.Join(keys, "\n") != strings.Join(want, "\n") {
		t.Fatalf("keys:\n%s\nwant:\n%s", strings.Join(keys, "\n"), strings.Join(want, "\n"))
	}
	w := units[want[2]]
	if w.Repo.Extra[extraRepoID] != "r1" || w.Repo.SizeKB != 2 || w.Repo.Visibility != "private" {
		t.Errorf("widgets = %+v", w.Repo)
	}
	if e := units[want[3]]; !e.Repo.Disabled || !e.Repo.Empty {
		t.Errorf("empty = %+v", e.Repo)
	}
	if wk := units[want[4]]; wk.Repo.Extra[extraKind] != kindWiki || !strings.HasSuffix(wk.Repo.CloneURL, "/contoso/Fabrikam/_git/Fabrikam.wiki") {
		t.Errorf("wiki = %+v", wk.Repo)
	}
}

func TestThrottlingRetry(t *testing.T) {
	f := newFake(t)
	calls := 0
	f.on("GET", "/contoso/_apis/projects/Fabrikam", func(w http.ResponseWriter, _ *http.Request, _ []string, _ []byte) {
		calls++
		if calls == 1 {
			w.Header().Set("Retry-After", "7")
			http.Error(w, `{"message":"throttled"}`, http.StatusTooManyRequests)
			return
		}
		if calls == 2 {
			http.Error(w, "bad gateway", http.StatusBadGateway)
			return
		}
		writeJSON(w, map[string]any{"id": "p-fab", "name": "Fabrikam"})
	})
	p, slept := newTestProvider(t, f, config.AzureDevOpsSource{Projects: []string{"contoso/Fabrikam"}})
	pr, err := p.getProject(context.Background(), "contoso", "Fabrikam")
	if err != nil {
		t.Fatal(err)
	}
	if pr.ID != "p-fab" || calls != 3 {
		t.Fatalf("pr=%+v calls=%d", pr, calls)
	}
	var sawRetryAfter bool
	for _, d := range *slept {
		if d == 7*time.Second {
			sawRetryAfter = true
		}
	}
	if !sawRetryAfter {
		t.Fatalf("Retry-After not honoured: %v", *slept)
	}
}

// Azure DevOps Services counts usage per organization.
func TestThrottlingIsPerOrganization(t *testing.T) {
	c, err := newClient("", "", config.HTTPClient{}, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	var slept []time.Duration
	c.sleep = func(_ context.Context, d time.Duration) error { slept = append(slept, d); return nil }
	c.setPause(c.throttleScope("https://dev.azure.com/Contoso/_apis/projects"), time.Minute)
	for _, u := range []string{"https://dev.azure.com/fabrikam/_apis/projects", "https://vssps.dev.azure.com/fabrikam/_apis/graph/users"} {
		if _ = c.waitPause(context.Background(), c.throttleScope(u)); len(slept) > 0 {
			t.Fatalf("%s waits for another organization", u)
		}
	}
	if _ = c.waitPause(context.Background(), c.throttleScope("https://vsrm.dev.azure.com/contoso/x/_apis/release")); len(slept) != 1 {
		t.Fatal("the throttled organization does not wait")
	}
}

func TestRetriesExhausted(t *testing.T) {
	f := newFake(t)
	f.on("GET", "/contoso/_apis/projects/Fabrikam", func(w http.ResponseWriter, _ *http.Request, _ []string, _ []byte) {
		http.Error(w, `{"message":"unavailable"}`, http.StatusServiceUnavailable)
	})
	p, _ := newTestProvider(t, f, config.AzureDevOpsSource{Projects: []string{"contoso/Fabrikam"}})
	if _, err := p.getProject(context.Background(), "contoso", "Fabrikam"); err == nil || !strings.Contains(err.Error(), "giving up") {
		t.Fatalf("err = %v", err)
	}
	if f.count("GET /contoso/_apis/projects/Fabrikam") != 4 {
		t.Fatalf("calls = %d", f.count("GET"))
	}
}

func readLines(t *testing.T, path string) []map[string]any {
	t.Helper()
	fh, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	var out []map[string]any
	sc := bufio.NewScanner(fh)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		out = append(out, m)
	}
	return out
}

func TestWorkItemExport(t *testing.T) {
	old := wiqlPageSize
	wiqlPageSize = 2
	defer func() { wiqlPageSize = old }()

	f := newFake(t)
	fabrikamProject(f)
	f.on("POST", "/contoso/Fabrikam/_apis/wit/wiql", func(w http.ResponseWriter, _ *http.Request, _ []string, body []byte) {
		var q struct{ Query string }
		_ = json.Unmarshal(body, &q)
		var ids []int
		switch {
		case strings.Contains(q.Query, "> 0 "):
			ids = []int{1, 2}
		case strings.Contains(q.Query, "> 2 "):
			ids = []int{3, 4}
		case strings.Contains(q.Query, "> 4 "):
			ids = []int{5}
		}
		var wis []any
		for _, id := range ids {
			wis = append(wis, map[string]any{"id": id})
		}
		writeJSON(w, map[string]any{"workItems": wis})
	})
	attURL := f.srv.URL + "/contoso/_apis/wit/attachments/abc-guid"
	f.on("POST", "/contoso/Fabrikam/_apis/wit/workitemsbatch", func(w http.ResponseWriter, _ *http.Request, _ []string, body []byte) {
		var req struct{ IDs []int }
		_ = json.Unmarshal(body, &req)
		var out []any
		for _, id := range req.IDs {
			wi := map[string]any{"id": id, "rev": 1, "fields": map[string]any{"System.Title": "item", "System.WorkItemType": "Task"}}
			switch id {
			case 1:
				wi["fields"].(map[string]any)["System.CommentCount"] = 1
			case 2:
				wi["relations"] = []any{map[string]any{"rel": "AttachedFile", "url": attURL, "attributes": map[string]any{"name": "design.png"}}}
			case 3:
				wi["rev"] = 2
			}
			out = append(out, wi)
		}
		writeJSON(w, list(out...))
	})
	f.on("GET", "/contoso/_apis/wit/attachments/abc-guid", func(w http.ResponseWriter, _ *http.Request, _ []string, _ []byte) {
		_, _ = w.Write([]byte("PNGDATA"))
	})
	f.json("GET", "/contoso/Fabrikam/_apis/wit/workItems/3/revisions", list(map[string]any{"id": 3, "rev": 1}, map[string]any{"id": 3, "rev": 2}))
	f.json("GET", "/contoso/Fabrikam/_apis/wit/workItems/1/comments", map[string]any{"comments": []any{map[string]any{"workItemId": 1, "text": "hello"}}})
	f.json("GET", "/contoso/Fabrikam/_apis/wit/recyclebin", list())

	p, _ := newTestProvider(t, f, config.AzureDevOpsSource{Projects: []string{"contoso/Fabrikam"}})
	dir := t.TempDir()
	ww, err := provider.NewWorkspaceWriter(dir)
	if err != nil {
		t.Fatal(err)
	}
	u := model.Unit{Type: model.UnitOrg, Provider: Kind, Owner: "contoso/Fabrikam"}
	if err := p.Export(context.Background(), u, model.NewArtifactSet(model.ArtifactWorkItems, model.ArtifactAttachments), ww); err != nil {
		t.Fatal(err)
	}
	if n := f.count("POST /contoso/Fabrikam/_apis/wit/wiql"); n != 3 {
		t.Fatalf("wiql calls = %d", n)
	}
	items := readLines(t, filepath.Join(dir, "metadata", "work_items.jsonl"))
	if len(items) != 5 {
		t.Fatalf("items = %d", len(items))
	}
	atts := items[1]["attachments"].([]any)
	path := atts[0].(map[string]any)["path"].(string)
	b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(path)))
	if err != nil || string(b) != "PNGDATA" {
		t.Fatalf("attachment: %q %v", b, err)
	}
	if revs := readLines(t, filepath.Join(dir, "metadata", "work_item_revisions.jsonl")); len(revs) != 2 {
		t.Fatalf("revisions = %d", len(revs))
	}
	if cs := readLines(t, filepath.Join(dir, "metadata", "work_item_comments.jsonl")); len(cs) != 1 {
		t.Fatalf("comments = %d", len(cs))
	}
}

func TestPullRequestExport(t *testing.T) {
	f := newFake(t)
	fabrikamProject(f)
	base := "/contoso/Fabrikam/_apis/git/repositories/r1"
	f.on("GET", base+"/pullrequests", func(w http.ResponseWriter, r *http.Request, _ []string, _ []byte) {
		if r.URL.Query().Get("searchCriteria.status") != "all" {
			t.Errorf("status filter missing")
		}
		if r.URL.Query().Get("$skip") != "0" {
			writeJSON(w, list())
			return
		}
		writeJSON(w, list(map[string]any{"pullRequestId": 7, "title": "Add widget", "status": "completed"}))
	})
	f.json("GET", base+"/pullRequests/7/threads", list(map[string]any{"id": 1, "comments": []any{map[string]any{"content": "LGTM"}}}))
	f.json("GET", base+"/pullRequests/7/iterations", list(map[string]any{"id": 1}))
	f.json("GET", base+"/pullRequests/7/workitems", list(map[string]any{"id": "42"}))
	f.json("GET", base+"/pullRequests/7/labels", list(map[string]any{"name": "feature"}))

	p, _ := newTestProvider(t, f, config.AzureDevOpsSource{Projects: []string{"contoso/Fabrikam"}})
	dir := t.TempDir()
	ww, _ := provider.NewWorkspaceWriter(dir)
	u := model.Unit{Type: model.UnitRepo, Owner: "contoso/Fabrikam", Name: "widgets", Repo: &model.RepoInfo{Extra: map[string]string{extraRepoID: "r1"}}}
	if err := p.Export(context.Background(), u, model.NewArtifactSet(model.ArtifactPullRequests, model.ArtifactCommitComments), ww); err != nil {
		t.Fatal(err)
	}
	prs := readLines(t, filepath.Join(dir, "metadata", "pull_requests.jsonl"))
	if len(prs) != 1 || len(prs[0]["threads"].([]any)) != 1 || len(prs[0]["labels"].([]any)) != 1 {
		t.Fatalf("prs = %v", prs)
	}
	_, skipped, _ := ww.Result()
	if len(skipped) != 1 || skipped[0].Kind != model.ArtifactCommitComments {
		t.Fatalf("skipped = %v", skipped)
	}
}

func TestVariableGroupSecretsNotWritten(t *testing.T) {
	f := newFake(t)
	fabrikamProject(f)
	f.json("GET", "/contoso/Fabrikam/_apis/distributedtask/variablegroups", list(map[string]any{
		"name": "Prod",
		"variables": map[string]any{
			"API_URL": map[string]any{"value": "https://api.example.com"},
			"DB_PASS": map[string]any{"value": "s3cr3t-value-should-vanish", "isSecret": true},
		},
	}))
	f.json("GET", "/contoso/Fabrikam/_apis/build/definitions", list(map[string]any{"id": 5, "name": "CI"}))
	f.json("GET", "/contoso/Fabrikam/_apis/build/definitions/5", map[string]any{"id": 5, "name": "CI", "variables": map[string]any{
		"TOKEN": map[string]any{"value": "pipeline-secret-should-vanish", "isSecret": true},
	}})
	f.json("GET", "/contoso/Fabrikam/_apis/serviceendpoint/endpoints", list(map[string]any{
		"name": "azure", "type": "azurerm", "url": "https://management.example.com",
		"authorization": map[string]any{"scheme": "ServicePrincipal", "parameters": map[string]any{"serviceprincipalkey": "endpoint-secret-should-vanish"}},
	}))

	p, _ := newTestProvider(t, f, config.AzureDevOpsSource{Projects: []string{"contoso/Fabrikam"}})
	dir := t.TempDir()
	ww, _ := provider.NewWorkspaceWriter(dir)
	u := model.Unit{Type: model.UnitOrg, Owner: "contoso/Fabrikam"}
	if err := p.Export(context.Background(), u, model.NewArtifactSet(model.ArtifactVariables, model.ArtifactSecrets, model.ArtifactServiceConns), ww); err != nil {
		t.Fatal(err)
	}
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		b, _ := os.ReadFile(path)
		if strings.Contains(string(b), "should-vanish") {
			t.Errorf("secret value leaked into %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	secrets := readLines(t, filepath.Join(dir, "metadata", "secrets.jsonl"))
	names := map[string]bool{}
	for _, s := range secrets {
		names[s["scope"].(string)+"/"+s["name"].(string)] = true
	}
	if !names["variableGroup:Prod/DB_PASS"] || !names["buildDefinition:CI/TOKEN"] || len(names) != 2 {
		t.Fatalf("secret names = %v", names)
	}
}

func TestScrub(t *testing.T) {
	var v any
	_ = json.Unmarshal([]byte(`{"consumerInputs":{"url":"https://example.com","basicAuthPassword":"p","httpHeaders":"X: y"},"x":{"isSecret":true,"value":"v"}}`), &v)
	out, _ := json.Marshal(scrub(v, nil))
	s := string(out)
	if strings.Contains(s, `"p"`) || strings.Contains(s, "X: y") || strings.Contains(s, `"value":"v"`) || !strings.Contains(s, "https://example.com") {
		t.Fatalf("scrub = %s", s)
	}
}
