package engine

import (
	"testing"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/guard"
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
