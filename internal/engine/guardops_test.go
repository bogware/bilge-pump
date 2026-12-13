package engine

import (
	"strings"
	"testing"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/guard"
	"github.com/bogware/bilge-pump/internal/model"
)

// TestConfiguredScopes: a whole organization that is backed up is off
// limits, but backing up some projects of an organization leaves the rest
// of it (e.g. a new restore project) writable.
func TestConfiguredScopes(t *testing.T) {
	e := &Engine{cfg: &config.Config{Sources: []config.Source{{
		Name: "ado", Type: "azuredevops",
		AzureDevOps: &config.AzureDevOpsSource{
			Organizations: []string{"fabrikam"},
			Projects:      []string{"contoso/prod"},
			Repositories:  []string{"tailspin/web/site"},
		},
	}}}}
	l := guard.NewMemoryLedger()
	g := guard.New(guard.Write, l, "r")
	if err := g.Protect(false, e.configuredScopes()...); err != nil {
		t.Fatal(err)
	}
	ado := func(kind guard.Kind, owner, name string) guard.Resource {
		return guard.Resource{Provider: "azuredevops", Host: "dev.azure.com", Kind: kind, Owner: owner, Name: name}
	}
	for _, tc := range []struct {
		r     guard.Resource
		allow bool
	}{
		{ado(guard.KindProject, "fabrikam", "restore-test"), false}, // whole org backed up
		{ado(guard.KindRepo, "fabrikam/any", "new"), false},
		{ado(guard.KindRepo, "contoso/prod", "new"), false}, // backed-up project
		{ado(guard.KindProject, "contoso", "restore-test"), true},
		{ado(guard.KindRepo, "contoso/restore-test", "widgets"), true},
		{ado(guard.KindRepo, "tailspin/web", "site"), false}, // backed-up repo
		{ado(guard.KindRepo, "tailspin/web", "site-restored"), true},
	} {
		err := g.CheckCreate(tc.r)
		if (err == nil) != tc.allow {
			t.Errorf("CheckCreate(%s) = %v, want allow=%v", tc.r, err, tc.allow)
		}
	}
}

// Organizations a GitHub enterprise source discovers are inputs like
// configured ones: a repository unit protects the organization it is in.
func TestUnitScopesEnterpriseOrg(t *testing.T) {
	e := &Engine{cfg: &config.Config{Sources: []config.Source{
		{Name: "ent", Type: "github", GitHub: &config.GitHubSource{Enterprises: []string{"contoso"}}},
		{Name: "orgs", Type: "github", GitHub: &config.GitHubSource{Organizations: []string{"example-org"}}},
	}}}
	repo := model.Unit{Type: model.UnitRepo, Provider: "github", Host: "github.com", Source: "ent", Owner: "contoso-eng", Name: "widgets"}
	rs := e.unitScopes(repo)
	if len(rs) != 2 || rs[1].Kind != guard.KindOrg || rs[1].Owner != "contoso-eng" {
		t.Fatalf("enterprise unit scopes = %+v", rs)
	}
	repo.Source = "orgs"
	if rs := e.unitScopes(repo); len(rs) != 1 {
		t.Fatalf("configured-org unit scopes = %+v", rs)
	}
}

// The token's own account (authenticatedUser) and gist owners are discovered,
// not configured: on a fresh disaster-recovery host the stored units must
// still protect those accounts.
func TestUnitScopesDiscoveredAccounts(t *testing.T) {
	e := &Engine{cfg: &config.Config{Sources: []config.Source{
		{Name: "me", Type: "github", GitHub: &config.GitHubSource{AuthenticatedUser: true}},
		{Name: "gists", Type: "github", GitHub: &config.GitHubSource{Users: []string{"octo-user"}, Gists: true}},
	}}}
	for _, u := range []model.Unit{
		{Type: model.UnitRepo, Provider: "github", Host: "github.com", Source: "me", Owner: "octo-user", Name: "dotfiles"},
		{Type: model.UnitGist, Provider: "github", Host: "github.com", Source: "gists", Owner: "octo-user", Name: "f00d", ID: "f00d"},
	} {
		rs := e.unitScopes(u)
		if len(rs) != 2 || rs[1].Kind != guard.KindOrg || rs[1].Owner != "octo-user" {
			t.Fatalf("%s unit scopes = %+v", u.Source, rs)
		}
	}
}

// A restore-only source covers nothing itself and weakens nothing: the
// write guard is keyed by provider and host, not by the source that
// writes, so what another source backs up stays off limits to it.
func TestRestoreOnlySourceProtectsInputs(t *testing.T) {
	e := &Engine{cfg: &config.Config{Sources: []config.Source{
		{Name: "gh", Type: "github", GitHub: &config.GitHubSource{Organizations: []string{"example-org"}}},
		{Name: "gh-restore", Type: "github", RestoreOnly: true, GitHub: &config.GitHubSource{}},
	}}}
	scopes := e.configuredScopes()
	if len(scopes) != 1 || scopes[0].Owner != "example-org" {
		t.Fatalf("scopes = %+v", scopes)
	}
	g := guard.New(guard.Write, guard.NewMemoryLedger(), "r")
	if err := g.Protect(false, scopes...); err != nil {
		t.Fatal(err)
	}
	gh := func(owner, name string) guard.Resource {
		return guard.Resource{Provider: "github", Host: "github.com", Kind: guard.KindRepo, Owner: owner, Name: name}
	}
	if err := g.CheckCreate(gh("example-org", "widgets-copy")); err == nil {
		t.Error("creating a repository in a backed-up organization was allowed")
	}
	if err := g.CheckWrite(gh("example-org", "widgets")); err == nil {
		t.Error("writing to a backed-up repository was allowed")
	}
	if err := g.CheckCreate(gh("example-sandbox", "widgets")); err != nil {
		t.Errorf("creating in a sandbox organization: %v", err)
	}
}

// The guard knows sources by host: a restore-only source that reaches a
// GitHub host no backup source uses is flagged, in case it is the same
// server under another name.
func TestGuardHostWarnings(t *testing.T) {
	e := &Engine{cfg: &config.Config{Sources: []config.Source{
		{Name: "gh", Type: "github", GitHub: &config.GitHubSource{Organizations: []string{"example-org"}}},
		{Name: "gh-restore", Type: "github", RestoreOnly: true, GitHub: &config.GitHubSource{APIURL: "https://api.github.com"}},
		{Name: "gh-proxy", Type: "github", RestoreOnly: true, GitHub: &config.GitHubSource{APIURL: "https://proxy.example.com/github"}},
	}}}
	w := e.guardHostWarnings()
	if len(w) != 1 || !strings.Contains(w[0], "gh-proxy") || !strings.Contains(w[0], "proxy.example.com") {
		t.Fatalf("warnings = %q", w)
	}
}
