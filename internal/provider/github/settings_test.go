package github

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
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
