package github

import (
	"net/http"
	"strings"
	"testing"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/guard"
	"github.com/bogware/bilge-pump/internal/model"
)

func TestSetDefaultBranch(t *testing.T) {
	f := newFakeGitHub(t)
	f.json(http.MethodGet, "/repos/example-org/restored", 200, map[string]any{"id": 5, "name": "restored", "owner": map[string]any{"login": "example-org"}, "default_branch": "master"})
	f.json(http.MethodPatch, "/repos/example-org/restored", 200, map[string]any{"id": 5})
	f.json(http.MethodGet, "/repos/example-org/widgets", 200, map[string]any{"id": 6, "name": "widgets", "owner": map[string]any{"login": "example-org"}, "default_branch": "main"})
	f.json(http.MethodPatch, "/repos/example-org/widgets", 200, map[string]any{"id": 6})
	p := newTestProvider(t, f, config.GitHubSource{Organizations: []string{"example-org"}}, nil)
	ctx := writeCtx(guard.NewMemoryLedger())
	if err := guard.FromContext(ctx).Created(repoRes("example-org", "restored", "5")); err != nil {
		t.Fatal(err)
	}
	if err := p.SetDefaultBranch(ctx, model.Unit{Type: model.UnitRepo, Owner: "example-org", Name: "restored"}, "refs/heads/main"); err != nil {
		t.Fatal(err)
	}
	var patched []string
	for _, c := range f.allCalls() {
		if c.Method == http.MethodPatch {
			patched = append(patched, c.Path+" "+string(c.Body))
		}
	}
	if len(patched) != 1 || !strings.Contains(patched[0], `"default_branch":"main"`) {
		t.Fatalf("patches = %q", patched)
	}
	// Already right: nothing changed. Not owned: refused by the guard.
	if err := p.SetDefaultBranch(ctx, model.Unit{Type: model.UnitRepo, Owner: "example-org", Name: "widgets"}, "refs/heads/main"); err != nil {
		t.Fatal(err)
	}
	mustDeny(t, p.SetDefaultBranch(ctx, model.Unit{Type: model.UnitRepo, Owner: "example-org", Name: "widgets"}, "refs/heads/dev"))
}
