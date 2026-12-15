package github

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/guard"
	"github.com/bogware/bilge-pump/internal/model"
)

func TestFingerprints(t *testing.T) {
	f := newFakeGitHub(t)
	var batches []int
	updated := map[string]string{}
	var errs []any
	f.gql = func(t *testing.T, q string, vars map[string]any) any {
		if !strings.Contains(q, "nodes(ids:$ids)") {
			t.Errorf("unexpected query %s", q)
		}
		ids := vars["ids"].([]any)
		batches = append(batches, len(ids))
		nodes := make([]any, len(ids))
		for i, id := range ids {
			if id == "N_gone" {
				continue // null: not visible
			}
			at := updated[id.(string)]
			if at == "" {
				at = "2026-01-01T00:00:00Z"
			}
			nodes[i] = map[string]any{"id": id, "updatedAt": "2026-01-01T00:00:00Z", "issues": map[string]any{"totalCount": 3, "nodes": []any{map[string]any{"updatedAt": at}}}}
		}
		resp := map[string]any{"data": map[string]any{"nodes": nodes}}
		if errs != nil {
			resp["errors"] = errs
		}
		return resp
	}
	p := newTestProvider(t, f, config.GitHubSource{Organizations: []string{"example-org"}}, nil)
	unit := func(name, id string) model.Unit {
		return model.Unit{Type: model.UnitRepo, Provider: Kind, Host: "github.example.com", Owner: "example-org", Name: name, Repo: &model.RepoInfo{Extra: map[string]string{"nodeId": id}}}
	}
	var units []model.Unit
	for i := range 119 {
		units = append(units, unit(fmt.Sprintf("repo-%d", i), fmt.Sprintf("N_%d", i)))
	}
	units = append(units, unit("gone", "N_gone"), unit("no-id", ""))

	// Backups run read-only: the query must pass the capture guard.
	ledger, err := guard.OpenLedger(t.TempDir() + "/ledger.json")
	if err != nil {
		t.Fatal(err)
	}
	ctx := guard.WithGuard(context.Background(), guard.NewCapture(ledger, "run"))
	first, err := p.Fingerprints(ctx, units, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 119 || len(batches) != 3 {
		t.Fatalf("%d fingerprints in batches %v, want 119 in 3", len(first), batches)
	}
	updated["N_7"] = "2026-02-02T00:00:00Z"
	second, err := p.Fingerprints(ctx, units, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k := range first {
		if changed := first[k] != second[k]; changed != strings.HasSuffix(k, "/repo-7") {
			t.Errorf("%s: changed = %v", k, changed)
		}
	}

	// Data the token may not read is no obstacle; a server fault is.
	errs = []any{map[string]any{"type": "FORBIDDEN", "message": "Resource not accessible by personal access token", "path": []any{"nodes", 0, "discussions"}}}
	if got, err := p.Fingerprints(ctx, units, nil); err != nil || len(got) != 119 {
		t.Errorf("partly forbidden: %d fingerprints, error %v", len(got), err)
	}
	errs = []any{map[string]any{"message": "Something went wrong while executing your query"}}
	if got, err := p.Fingerprints(ctx, units, nil); err == nil || len(got) != 0 {
		t.Errorf("server error: %d fingerprints, error %v; want none and an error", len(got), err)
	}
}
