package azuredevops

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
)

func exportInto(t *testing.T, p *Provider, ws string, u model.Unit, kinds model.ArtifactSet, reuse bool) map[string]string {
	t.Helper()
	m := &model.UnitManifest{Unit: u, CapturedAt: time.Now()}
	w, err := provider.NewWorkspaceWriterReusing(ws, func(*model.UnitManifest) bool { return reuse })
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Export(context.Background(), u, kinds, w); err != nil {
		t.Fatal(err)
	}
	if err := w.Finish(); err != nil {
		t.Fatal(err)
	}
	m.Artifacts, m.Skipped, m.Warnings = w.Result()
	if err := model.WriteManifest(ws, m); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	md := filepath.Join(ws, model.WorkspaceMetadataDir)
	if err := filepath.Walk(md, func(f string, fi os.FileInfo, err error) error {
		if err != nil || fi.IsDir() {
			return err
		}
		b, err := os.ReadFile(f)
		rel, _ := filepath.Rel(md, f)
		files[filepath.ToSlash(rel)] = string(b)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return files
}

// compareReuse exports, applies change, and requires an export with reuse
// to equal one without. It returns the requests of the export with reuse.
func compareReuse(t *testing.T, f *fakeADO, p *Provider, u model.Unit, kinds model.ArtifactSet, change func()) []string {
	t.Helper()
	ws := t.TempDir()
	exportInto(t, p, ws, u, kinds, true)
	change()
	before := len(f.calls)
	got := exportInto(t, p, ws, u, kinds, true)
	calls := append([]string(nil), f.calls[before:]...)
	want := exportInto(t, p, t.TempDir(), u, kinds, false)
	if len(got) != len(want) {
		t.Errorf("%d files, want %d", len(got), len(want))
	}
	for name := range want {
		if got[name] != want[name] {
			t.Errorf("%s differs from a full export\n got: %s\nwant: %s", name, got[name], want[name])
		}
	}
	return calls
}

func TestWorkItemReuseEqualsFullExport(t *testing.T) {
	f := newFake(t)
	fabrikamProject(f)
	ids, rev := []int{1, 2, 3, 4}, map[int]int{1: 2, 2: 2, 3: 2, 4: 2}
	changed := map[int]string{1: "2026-01-01T00:00:00Z", 2: "2026-01-01T00:00:00Z", 3: "2026-01-01T00:00:00Z", 4: time.Now().UTC().Format(time.RFC3339)}
	f.on("POST", "/contoso/Fabrikam/_apis/wit/wiql", func(w http.ResponseWriter, _ *http.Request, _ []string, _ []byte) {
		var wis []any
		for _, id := range ids {
			wis = append(wis, map[string]any{"id": id})
		}
		writeJSON(w, map[string]any{"workItems": wis})
	})
	f.on("POST", "/contoso/Fabrikam/_apis/wit/workitemsbatch", func(w http.ResponseWriter, _ *http.Request, _ []string, body []byte) {
		var req struct{ IDs []int }
		_ = json.Unmarshal(body, &req)
		var out []any
		for _, id := range req.IDs {
			out = append(out, map[string]any{"id": id, "rev": rev[id], "fields": map[string]any{"System.ChangedDate": changed[id], "System.CommentCount": 1},
				"relations": []any{map[string]any{"rel": "AttachedFile", "url": f.srv.URL + "/contoso/_apis/wit/attachments/g" + strconv.Itoa(id), "attributes": map[string]any{"name": "design.png", "resourceSize": 7}}}})
		}
		writeJSON(w, list(out...))
	})
	f.on("GET", "/contoso/_apis/wit/attachments/g.", func(w http.ResponseWriter, _ *http.Request, _ []string, _ []byte) {
		_, _ = w.Write([]byte("PNGDATA"))
	})
	f.on("GET", "/contoso/Fabrikam/_apis/wit/workItems/(.)/revisions", func(w http.ResponseWriter, _ *http.Request, m []string, _ []byte) {
		id, _ := strconv.Atoi(m[1])
		var out []any
		for r := 1; r <= rev[id]; r++ {
			out = append(out, map[string]any{"id": id, "rev": r, "title": "<b>"})
		}
		writeJSON(w, list(out...))
	})
	f.on("GET", "/contoso/Fabrikam/_apis/wit/workItems/(.)/comments", func(w http.ResponseWriter, _ *http.Request, m []string, _ []byte) {
		id, _ := strconv.Atoi(m[1])
		writeJSON(w, map[string]any{"comments": []any{map[string]any{"workItemId": id, "text": "hello"}}})
	})
	f.json("GET", "/contoso/Fabrikam/_apis/wit/recyclebin", list())

	p, _ := newTestProvider(t, f, config.AzureDevOpsSource{Projects: []string{"contoso/Fabrikam"}})
	u := model.Unit{Type: model.UnitOrg, Provider: Kind, Owner: "contoso/Fabrikam"}
	calls := compareReuse(t, f, p, u, model.NewArtifactSet(model.ArtifactWorkItems, model.ArtifactAttachments), func() {
		rev[2], changed[2] = 3, "2026-01-02T00:00:00Z" // edited
		ids = []int{1, 2, 4}                           // 3 is deleted
	})
	for _, c := range calls {
		if strings.Contains(c, "/workItems/1/") || strings.HasSuffix(c, "/attachments/g1") {
			t.Errorf("unchanged item requested: %s", c)
		}
	}
	all := strings.Join(calls, "\n")
	for _, want := range []string{"/workItems/2/revisions", "/workItems/4/revisions"} { // 4 changed moments before the capture
		if !strings.Contains(all, want) {
			t.Errorf("%s was not read", want)
		}
	}
}

func TestPullRequestReuseEqualsFullExport(t *testing.T) {
	f := newFake(t)
	fabrikamProject(f)
	base := "/contoso/Fabrikam/_apis/git/repositories/r1"
	title, comment := "Second", "LGTM"
	f.on("GET", base+"/pullrequests", func(w http.ResponseWriter, _ *http.Request, _ []string, _ []byte) {
		closed := "2026-01-01T00:00:00Z"
		writeJSON(w, list(
			map[string]any{"pullRequestId": 1, "title": "First <1>", "status": "completed", "closedDate": closed},
			map[string]any{"pullRequestId": 2, "title": title, "status": "abandoned", "closedDate": closed},
			map[string]any{"pullRequestId": 3, "title": "Third", "status": "active"}))
	})
	f.on("GET", base+"/pullRequests/(.)/(threads|iterations|workitems|labels)", func(w http.ResponseWriter, _ *http.Request, m []string, _ []byte) {
		c := "done"
		if m[1] == "3" {
			c = comment
		}
		writeJSON(w, list(map[string]any{"id": m[1] + m[2], "content": c}))
	})
	p, _ := newTestProvider(t, f, config.AzureDevOpsSource{Projects: []string{"contoso/Fabrikam"}})
	u := model.Unit{Type: model.UnitRepo, Owner: "contoso/Fabrikam", Name: "widgets", Repo: &model.RepoInfo{Extra: map[string]string{extraRepoID: "r1"}}}
	calls := compareReuse(t, f, p, u, model.NewArtifactSet(model.ArtifactPullRequests), func() { title, comment = "Second, renamed", "Please rename" })
	all := strings.Join(calls, "\n")
	if strings.Contains(all, "/pullRequests/1/") {
		t.Error("unchanged closed pull request requested again")
	}
	if !strings.Contains(all, "/pullRequests/2/threads") || !strings.Contains(all, "/pullRequests/3/threads") {
		t.Errorf("changed or active pull request not requested: %s", all)
	}
}
