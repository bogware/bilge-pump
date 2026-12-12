package engine

import (
	"slices"
	"testing"

	"github.com/bogware/bilge-pump/internal/model"
)

func TestUnmatchedFilters(t *testing.T) {
	units := []discovered{
		{unit: model.Unit{Type: model.UnitRepo, Provider: "github", Host: "github.com", Owner: "example-org", Name: "widgets"}},
		{unit: model.Unit{Type: model.UnitRepo, Provider: "azuredevops", Host: "dev.azure.com", Owner: "contoso/Fabrikam", Name: "Fabrikam.wiki"}},
	}
	got := unmatchedFilters(units, []string{"example-org/*", "contoso/Fabrikam/*.wiki", "*/*.wiki", "nope/*"})
	if !slices.Equal(got, []string{"*/*.wiki", "nope/*"}) {
		t.Errorf("unmatched = %q", got)
	}
	if got := unmatchedFilters(units, nil); len(got) != 0 {
		t.Errorf("no filters: %q", got)
	}
}
