package engine

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/gitrefs"
	"github.com/bogware/bilge-pump/internal/gitx"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
)

func TestCheckCommitReferences(t *testing.T) {
	git, err := gitx.NewSystem(config.Git{})
	if err != nil {
		t.Skip("git not available")
	}
	ws := t.TempDir()
	repo := filepath.Join(ws, model.WorkspaceRepoDir)
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Octo User", "GIT_AUTHOR_EMAIL=user@example.com",
			"GIT_COMMITTER_NAME=Octo User", "GIT_COMMITTER_EMAIL=user@example.com", "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	src := filepath.Join(t.TempDir(), "src")
	run("init", "-q", "-b", "main", src)
	run("-C", src, "commit", "-q", "--allow-empty", "-m", "initial, see #4")
	run("-C", src, "commit", "-q", "--allow-empty", "-m", "Fixes example-org/widgets#90")
	run("clone", "-q", "--mirror", src, repo)

	e := &Engine{git: git}
	m := &model.UnitManifest{Refs: map[string]string{"refs/heads/main": "x"}}
	kinds := model.ArtifactSet{model.ArtifactGit: true}
	scan := func(owner, name string) func(string) []string {
		return func(msg string) []string { return gitrefs.GitHub("github.com", owner, name, msg) }
	}
	ctx := context.Background()

	// Restoring to another repository must not push the reference.
	req := RestoreRequest{Target: RestoreTarget{Type: TargetProvider}}
	err = e.checkCommitReferences(ctx, req, ws, m, kinds, scan("example-org-restore", "widgets"), "", &RestoreResult{})
	if !errors.Is(err, ErrCommitReferences) || !strings.Contains(err.Error(), "example-org/widgets#90") {
		t.Fatalf("want ErrCommitReferences naming the reference, got %v", err)
	}
	// A dry run warns instead.
	res := &RestoreResult{}
	req.DryRun = true
	if err := e.checkCommitReferences(ctx, req, ws, m, kinds, scan("example-org-restore", "widgets"), "", res); err != nil || len(res.Warnings) != 1 {
		t.Fatalf("dry run: err %v, warnings %q", err, res.Warnings)
	}
	// Explicitly allowed, or referencing only the target itself: no error.
	req = RestoreRequest{Target: RestoreTarget{Type: TargetProvider, AllowCommitReferences: true}}
	if err := e.checkCommitReferences(ctx, req, ws, m, kinds, scan("example-org-restore", "widgets"), "", &RestoreResult{}); err != nil {
		t.Fatalf("allowed: %v", err)
	}
	req.Target.AllowCommitReferences = false
	if err := e.checkCommitReferences(ctx, req, ws, m, kinds, scan("example-org", "widgets"), "", &RestoreResult{}); err != nil {
		t.Fatalf("self references: %v", err)
	}
}

func TestGitRemoteRepo(t *testing.T) {
	for raw, want := range map[string]string{
		"https://github.com/example-org/widgets.git":        "github.com example-org widgets",
		"https://user@github.com:443/example-org/widgets":   "github.com example-org widgets",
		"git@github.com:example-org/widgets.git":            "github.com example-org widgets",
		"ssh://git@contoso.ghe.com/example-org/widgets.git": "contoso.ghe.com example-org widgets",
		"https://dev.azure.com/contoso/proj/_git/repo":      "dev.azure.com _git repo",
	} {
		h, o, n, ok := gitRemoteRepo(raw)
		if got := h + " " + o + " " + n; !ok || got != want {
			t.Errorf("gitRemoteRepo(%q) = %q %v, want %q", raw, got, ok, want)
		}
	}
	for _, bad := range []string{"/srv/git/repo.git", "file:///srv/repo.git", "https://github.com/only-owner"} {
		if _, _, _, ok := gitRemoteRepo(bad); ok {
			t.Errorf("gitRemoteRepo(%q) ok", bad)
		}
	}
}

func TestPushRefusalHint(t *testing.T) {
	for msg, want := range map[string]string{
		"remote: error: GH007: Your push would publish a private email address.": "GitHub App",
		"remote: error: GH013: Repository rule violations found":                 "push protection",
		"remote: error: GH006: Protected branch update failed":                   "branch protection",
		"error: failed to push some refs":                                        "",
	} {
		got := pushRefusalHint(errors.New(msg))
		if (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Errorf("pushRefusalHint(%q) = %q, want mention of %q", msg, got, want)
		}
	}
}

// A target whose provider turned commit links off skips the commit message
// check; one where that failed (or was not reported) is checked.
func TestLateCommitCheck(t *testing.T) {
	repo := func(extra map[string]string) model.Unit {
		return model.Unit{Repo: &model.RepoInfo{Extra: extra}}
	}
	if check, _ := lateCommitCheck(repo(map[string]string{provider.ExtraCommitLinksDisabled: "true"})); check {
		t.Error("checked a target with commit links off")
	}
	if check, note := lateCommitCheck(repo(map[string]string{provider.ExtraCommitLinksError: "404 not found"})); !check || !strings.Contains(note, "404 not found") {
		t.Errorf("failed disable: check=%v note=%q", check, note)
	}
	if check, _ := lateCommitCheck(repo(nil)); !check {
		t.Error("unreported state not checked")
	}
}

// Azure DevOps mentions ("#4") are found by the provider's scanner and
// refused like GitHub references.
func TestCheckCommitReferencesAzureDevOps(t *testing.T) {
	git, err := gitx.NewSystem(config.Git{})
	if err != nil {
		t.Skip("git not available")
	}
	ws := t.TempDir()
	src := filepath.Join(t.TempDir(), "src")
	for _, args := range [][]string{
		{"init", "-q", "-b", "main", src},
		{"-C", src, "commit", "-q", "--allow-empty", "-m", "Fixes #4"},
		{"clone", "-q", "--mirror", src, filepath.Join(ws, model.WorkspaceRepoDir)},
	} {
		cmd := exec.Command("git", args...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Octo User", "GIT_AUTHOR_EMAIL=user@example.com",
			"GIT_COMMITTER_NAME=Octo User", "GIT_COMMITTER_EMAIL=user@example.com", "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	e := &Engine{git: git}
	m := &model.UnitManifest{Refs: map[string]string{"refs/heads/main": "x"}}
	kinds := model.NewArtifactSet(model.ArtifactGit)
	err = e.checkCommitReferences(context.Background(), RestoreRequest{}, ws, m, kinds, gitrefs.AzureDevOps, "; why", &RestoreResult{})
	if !errors.Is(err, ErrCommitReferences) || !strings.Contains(err.Error(), "#4") || !strings.Contains(err.Error(), "; why") {
		t.Fatalf("err = %v", err)
	}
}

func TestCommitRefScanner(t *testing.T) {
	e := &Engine{cfg: &config.Config{Sources: []config.Source{
		{Name: "ghes", Type: "github", GitHub: &config.GitHubSource{APIURL: "https://git.contoso.com/api/v3"}},
		{Name: "ados", Type: "azuredevops", AzureDevOps: &config.AzureDevOpsSource{URL: "https://tfs.contoso.com/tfs"}},
	}}}
	msg := "Fixes example-org/widgets#12 and #7"
	for _, c := range []struct {
		url      string
		linksOff bool
		want     string // joined references, "-" for no scanner
	}{
		{"https://github.com/example-org-restore/widgets.git", false, "example-org/widgets#12"},
		{"ssh://git@ssh.github.com:443/example-org-restore/widgets.git", false, "example-org/widgets#12"},
		{"https://git.contoso.com/example-org-restore/widgets.git", false, "example-org/widgets#12"},
		{"https://dev.azure.com/fabrikam/Proj/_git/widgets", false, "#7"},
		{"https://dev.azure.com/fabrikam/Proj/_git/widgets", true, "-"},
		{"https://tfs.contoso.com/tfs/Coll/Proj/_git/widgets", false, "#7"},
		{"https://git.example.com/srv/widgets.git", false, "-"},
	} {
		scan := e.commitRefScanner(c.url, c.linksOff)
		got := "-"
		if scan != nil {
			got = strings.Join(scan(msg), " ")
		}
		if got != c.want {
			t.Errorf("%s (linksOff %v): %q, want %q", c.url, c.linksOff, got, c.want)
		}
	}
}
