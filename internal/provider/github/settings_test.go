package github

import (
	"encoding/json"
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

// An organization that forbids forking private repositories rejects the
// whole settings update; the rest is applied and the difference reported.
func TestRepoSettingsForkingForbidden(t *testing.T) {
	f := newFakeGitHub(t)
	p := newTestProvider(t, f, config.GitHubSource{Organizations: []string{"example-org"}}, nil)
	ctx := writeCtx(guard.NewMemoryLedger())
	tu := createTarget(t, p, f, ctx)
	var patches []map[string]any
	f.handle(http.MethodPatch, "/repos/example-org/widgets-restore", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		patches = append(patches, body)
		if _, ok := body["allow_forking"]; ok {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"message": "This organization does not allow private repository forking"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{})
	})
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "metadata"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "metadata", "repository.json"), []byte(`{"description":"Widgets","allow_forking":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	rep, err := p.Import(ctx, tu, model.NewArtifactSet(model.ArtifactSettings), provider.NewWorkspaceReader(dir), provider.ImportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(patches) != 2 || patches[1]["description"] != "Widgets" || rep.Created[model.ArtifactSettings] != 1 || len(rep.Warnings) != 0 {
		t.Fatalf("patches %v, report %+v", patches, rep)
	}
	if !strings.Contains(strings.Join(rep.ManualSteps, "\n"), "forking") {
		t.Errorf("manual steps = %q", rep.ManualSteps)
	}
}

// GitHub answers 409 when the organization's Actions policy decides a
// repository setting; the restore reports a manual step, not a failure.
func TestActionsSettingsOrgPolicy(t *testing.T) {
	f := newFakeGitHub(t)
	p := newTestProvider(t, f, config.GitHubSource{Organizations: []string{"example-org"}}, nil)
	ctx := writeCtx(guard.NewMemoryLedger())
	tu := createTarget(t, p, f, ctx)
	f.handle(http.MethodPut, "/repos/example-org/widgets-restore/actions/permissions", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	f.handle(http.MethodPut, "/repos/example-org/widgets-restore/actions/permissions/workflow", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
	})
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "metadata"), 0o700); err != nil {
		t.Fatal(err)
	}
	perms := `{"permissions":{"enabled":true,"allowed_actions":"all"},"workflow":{"default_workflow_permissions":"write","can_approve_pull_request_reviews":true}}`
	if err := os.WriteFile(filepath.Join(dir, "metadata", "actions_permissions.json"), []byte(perms), 0o600); err != nil {
		t.Fatal(err)
	}
	rep, err := p.Import(ctx, tu, model.NewArtifactSet(model.ArtifactPipelines), provider.NewWorkspaceReader(dir), provider.ImportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Warnings) != 0 || len(rep.ManualSteps) != 1 || !strings.Contains(rep.ManualSteps[0], "default: write, can approve pull requests: true") {
		t.Fatalf("warnings %q, manual steps %q", rep.Warnings, rep.ManualSteps)
	}
}

// A single select field without options (GitHub lets every option be
// removed) cannot be created; it becomes a manual step and the rest of the
// project is restored.
func TestImportProjectEmptySingleSelect(t *testing.T) {
	f := newFakeGitHub(t)
	var mu sync.Mutex
	var fieldsCreated []string
	f.gql = func(t *testing.T, q string, vars map[string]any) any {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.Contains(q, "createProjectV2Field("):
			if opts, _ := vars["opts"].([]any); vars["type"] == "SINGLE_SELECT" && len(opts) == 0 {
				return map[string]any{"errors": []any{map[string]any{"type": "UNPROCESSABLE", "message": "At least one singleSelectOption is required"}}}
			}
			fieldsCreated = append(fieldsCreated, vars["name"].(string))
			return map[string]any{"data": map[string]any{"createProjectV2Field": map[string]any{"projectV2Field": map[string]any{"id": "F" + vars["name"].(string)}}}}
		case strings.Contains(q, "createProjectV2("):
			return map[string]any{"data": map[string]any{"createProjectV2": map[string]any{"projectV2": map[string]any{"id": "P1", "fields": map[string]any{"nodes": []any{}}}}}}
		case strings.Contains(q, "updateProjectV2("):
			return map[string]any{"data": map[string]any{"updateProjectV2": map[string]any{"projectV2": map[string]any{"id": "P1"}}}}
		case strings.Contains(q, "repositoryOwner("):
			return map[string]any{"data": map[string]any{"repositoryOwner": map[string]any{"id": "O1", "projectsV2": map[string]any{"nodes": []any{}}}}}
		default:
			return map[string]any{"data": map[string]any{"repository": map[string]any{"id": "R1"}}}
		}
	}
	p := newTestProvider(t, f, config.GitHubSource{Organizations: []string{"example-org"}}, nil)
	ctx := writeCtx(guard.NewMemoryLedger())
	tu := createTarget(t, p, f, ctx)
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "metadata"), 0o700); err != nil {
		t.Fatal(err)
	}
	project := `{"id":"PVT_1","title":"Roadmap","fields":[` +
		`{"dataType":"SINGLE_SELECT","name":"Status","options":[{"name":"Todo","color":"GREEN"}]},` +
		`{"dataType":"SINGLE_SELECT","name":"Priority","options":[]},` +
		`{"dataType":"NUMBER","name":"Estimate"}]}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "metadata", "projects_v2.jsonl"), []byte(project), 0o600); err != nil {
		t.Fatal(err)
	}
	rep, err := p.Import(ctx, tu, model.NewArtifactSet(model.ArtifactProjects), provider.NewWorkspaceReader(dir), provider.ImportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(fieldsCreated, ",") != "Status,Estimate" || len(rep.Warnings) != 0 || rep.Created[model.ArtifactProjects] != 1 {
		t.Fatalf("fields %v, warnings %q, report %+v", fieldsCreated, rep.Warnings, rep)
	}
	if len(rep.ManualSteps) != 1 || !strings.Contains(rep.ManualSteps[0], `"Priority"`) {
		t.Errorf("manual steps %q", rep.ManualSteps)
	}
}
