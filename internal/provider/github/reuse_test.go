package github

import (
	"context"
	"fmt"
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

// exportInto exports u into ws as the engine does, reusing the previous
// capture in ws if reuse is set, and returns the metadata files.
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

// TestReuseEqualsFullExport: an export that reuses the previous one holds
// exactly what a full export would, with requests only for what changed.
func TestReuseEqualsFullExport(t *testing.T) {
	f := newFakeGitHub(t)
	base := "/repos/example-org/widgets"
	f.list(base + "/issues")
	f.list(base + "/issues/comments")
	f.list(base + "/issues/events")
	f.list(base + "/pulls/comments")
	const old = "2026-01-01T00:00:00Z"
	const pulls = 6
	setDetails := func(n int, body string) {
		f.list(fmt.Sprintf("%s/pulls/%d/reviews", base, n), map[string]any{"id": n * 10, "state": "APPROVED", "body": body})
		f.list(fmt.Sprintf("%s/pulls/%d/commits", base, n), map[string]any{"sha": fmt.Sprintf("c%d", n), "commit": map[string]any{"message": "change <a> & <b>"}})
	}
	updated := map[int]string{}
	listPulls := func(skip int) {
		var prs []any
		for n := 1; n <= pulls; n++ {
			if n == skip {
				continue
			}
			prs = append(prs, map[string]any{"number": n, "title": "PR", "updated_at": updated[n], "head": map[string]any{"sha": fmt.Sprintf("h%d", n)}})
		}
		f.list(base+"/pulls", prs...)
	}
	for n := 1; n <= pulls; n++ {
		updated[n] = old
		setDetails(n, "ok")
	}
	listPulls(0)
	assets := []any{}
	addAsset := func(id int, content string) {
		path := fmt.Sprintf("%s/releases/assets/%d", base, id)
		f.handle(http.MethodGet, path, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(content)) })
		assets = append(assets, map[string]any{"id": id, "name": "widget.tar.gz", "size": len(content), "updated_at": old, "url": f.srv.URL + "/api/v3" + path})
		f.list(base+"/releases", map[string]any{"id": 5, "tag_name": "v1", "assets": assets})
	}
	addAsset(1, "first build")

	p := newTestProvider(t, f, config.GitHubSource{Organizations: []string{"example-org"}}, nil)
	u := model.Unit{Type: model.UnitRepo, Provider: Kind, Owner: "example-org", Name: "widgets", Repo: &model.RepoInfo{}}
	kinds := model.NewArtifactSet(model.ArtifactIssues, model.ArtifactPullRequests, model.ArtifactReleases, model.ArtifactReleaseAssets)
	perItem := func() int {
		n := 0
		for _, c := range f.allCalls() {
			if strings.HasSuffix(c.Path, "/reviews") || strings.HasSuffix(c.Path, "/commits") || strings.Contains(c.Path, "/releases/assets/") {
				n++
			}
		}
		return n
	}

	ws := t.TempDir()
	exportInto(t, p, ws, u, kinds, true)
	if n := perItem(); n != 2*pulls+1 {
		t.Fatalf("first export: %d requests for single items, want %d", n, 2*pulls+1)
	}

	// One pull request gets a review, another is gone, and a release gets
	// another asset.
	updated[2] = "2026-01-02T00:00:00Z"
	setDetails(2, "please fix")
	listPulls(4)
	addAsset(2, "second build")
	before := perItem()
	got := exportInto(t, p, ws, u, kinds, true)
	if n := perItem() - before; n != 2+1 {
		t.Errorf("second export: %d requests for single items, want 3 (one pull request, one asset)", n)
	}
	want := exportInto(t, p, t.TempDir(), u, kinds, false)
	for name := range want {
		if got[name] != want[name] {
			t.Errorf("%s differs from a full export\n got: %s\nwant: %s", name, got[name], want[name])
		}
	}
	if len(got) != len(want) || !strings.Contains(got["pull_request_reviews.jsonl"], "please fix") || strings.Contains(got["pull_request_reviews.jsonl"], `"pull_number":4`) {
		t.Errorf("files %d, want %d; reviews: %s", len(got), len(want), got["pull_request_reviews.jsonl"])
	}
}
