package azuredevops

import (
	"context"
	"net/http"
	"testing"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/model"
)

func TestFingerprints(t *testing.T) {
	f := newFake(t)
	fabrikamProject(f)
	base := "/contoso/Fabrikam/_apis/git/repositories/r1"
	title, comment, revision, policy := "Add widget", "LGTM", 1, true
	threadCalls, broken := 0, false
	f.on("GET", base+"/pullrequests", func(w http.ResponseWriter, _ *http.Request, _ []string, _ []byte) {
		if broken {
			http.Error(w, `{"message":"bad request"}`, http.StatusBadRequest)
			return
		}
		writeJSON(w, list(
			map[string]any{"pullRequestId": 8, "title": title, "status": "active"},
			map[string]any{"pullRequestId": 7, "title": "Old", "status": "completed"}))
	})
	f.on("GET", base+"/pullRequests/(7|8)/threads", func(w http.ResponseWriter, _ *http.Request, m []string, _ []byte) {
		if m[1] == "7" {
			t.Error("threads of a closed pull request requested")
		}
		threadCalls++
		writeJSON(w, list(map[string]any{"id": 1, "comments": []any{map[string]any{"content": comment}}}))
	})
	f.on("GET", "/contoso/Fabrikam/_apis/policy/configurations", func(w http.ResponseWriter, _ *http.Request, _ []string, _ []byte) {
		writeJSON(w, list(map[string]any{"id": 1, "isEnabled": policy, "settings": map[string]any{"scope": []any{map[string]any{"repositoryId": "r1"}}}}))
	})
	f.on("GET", "/contoso/_apis/hooks/subscriptions", func(w http.ResponseWriter, _ *http.Request, _ []string, _ []byte) {
		w.WriteHeader(http.StatusForbidden) // needs an administrator
	})
	f.on("GET", "/contoso/Fabrikam/_apis/build/definitions", func(w http.ResponseWriter, _ *http.Request, _ []string, _ []byte) {
		writeJSON(w, list(map[string]any{"id": 5, "name": "ci", "revision": revision}))
	})

	p, _ := newTestProvider(t, f, config.AzureDevOpsSource{Projects: []string{"contoso/Fabrikam"}})
	u := model.Unit{Type: model.UnitRepo, Owner: "contoso/Fabrikam", Name: "widgets", Repo: &model.RepoInfo{Extra: map[string]string{extraRepoID: "r1", extraKind: kindRepo}}}
	wiki := model.Unit{Type: model.UnitRepo, Owner: "contoso/Fabrikam", Name: "Fabrikam.wiki", Repo: &model.RepoInfo{Extra: map[string]string{extraKind: "projectWiki"}}}
	all := model.NewArtifactSet(model.ArtifactPullRequests, model.ArtifactBranchPolicies, model.ArtifactWebhooks, model.ArtifactPipelines)
	take := func(kinds model.ArtifactSet) string {
		t.Helper()
		p.resetCaches() // as a new run does
		got, err := p.Fingerprints(context.Background(), []model.Unit{u, wiki}, kinds)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[u.Key()] == "" {
			t.Fatalf("fingerprints = %v", got)
		}
		return got[u.Key()]
	}
	last := take(all)
	if take(all) != last {
		t.Fatal("fingerprint changes without a change")
	}
	for _, c := range []struct {
		what   string
		change func()
	}{
		{"pull request title", func() { title = "Add widgets" }},
		{"comment on an active pull request", func() { comment = "Please rename" }},
		{"pipeline revision", func() { revision++ }},
		{"branch policy", func() { policy = false }},
	} {
		c.change()
		now := take(all)
		if now == last {
			t.Errorf("%s: fingerprint did not change", c.what)
		}
		last = now
	}

	threadCalls = 0
	take(model.NewArtifactSet(model.ArtifactPipelines))
	if threadCalls != 0 {
		t.Error("pull requests read although the policy excludes them")
	}
	broken = true
	if got, err := p.Fingerprints(context.Background(), []model.Unit{u}, all); err == nil || len(got) != 0 {
		t.Errorf("failed listing: %v, error %v; want no fingerprint and an error", got, err)
	}
}

// TestDiscoverDropsCachedListings: a daemon keeps its provider for days, so
// each run must read policies and hooks again.
func TestDiscoverDropsCachedListings(t *testing.T) {
	f := newFake(t)
	fabrikamProject(f)
	f.json("GET", "/contoso/Fabrikam/_apis/git/repositories", list())
	f.json("GET", "/contoso/Fabrikam/_apis/wiki/wikis", list())
	reads := 0
	f.on("GET", "/contoso/Fabrikam/_apis/policy/configurations", func(w http.ResponseWriter, _ *http.Request, _ []string, _ []byte) {
		reads++
		writeJSON(w, list())
	})
	p, _ := newTestProvider(t, f, config.AzureDevOpsSource{Projects: []string{"contoso/Fabrikam"}})
	ctx := context.Background()
	for range 2 {
		if err := p.Discover(ctx, func(model.Unit) error { return nil }); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			pr, err := p.getProject(ctx, "contoso", "Fabrikam")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := p.projectPolicies(ctx, "contoso", pr); err != nil {
				t.Fatal(err)
			}
		}
	}
	if reads != 2 {
		t.Errorf("policies read %d times in two runs, want once per run", reads)
	}
}
