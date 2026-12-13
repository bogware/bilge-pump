package engine

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/gitx"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
)

type emailProvider struct {
	provider.Provider
	emails []string
	err    error
}

func (p emailProvider) PrivateEmails(context.Context, string) ([]string, error) {
	return p.emails, p.err
}

func TestCheckPrivateEmails(t *testing.T) {
	git, err := gitx.NewSystem(config.Git{})
	if err != nil {
		t.Skip("git not available")
	}
	ws := t.TempDir()
	src := filepath.Join(t.TempDir(), "src")
	commit := func(email string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Octo", "GIT_AUTHOR_EMAIL="+email,
			"GIT_COMMITTER_NAME=Octo", "GIT_COMMITTER_EMAIL="+email, "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	commit("octo@example.com", "init", "-q", "-b", "main", src)
	commit("octo@example.com", "-C", src, "commit", "-q", "--allow-empty", "-m", "one")
	commit("x@example.com", "-C", src, "tag", "v1") // tip authored with the private address
	commit("other@example.com", "-C", src, "commit", "-q", "--allow-empty", "-m", "two")
	commit("x@example.com", "-C", src, "branch", "side") // tip authored with another address
	commit("Octo@Example.com", "-C", src, "commit", "-q", "--allow-empty", "-m", "three")
	commit("x@example.com", "clone", "-q", "--mirror", src, filepath.Join(ws, model.WorkspaceRepoDir))

	e := &Engine{git: git, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	m := &model.UnitManifest{Refs: map[string]string{"refs/heads/main": "x"}}
	kinds := model.ArtifactSet{model.ArtifactGit: true}
	ctx := context.Background()

	res := &RestoreResult{}
	e.checkPrivateEmails(ctx, emailProvider{emails: []string{"octo@example.com"}}, "example-sandbox", ws, m, kinds, res)
	if len(res.Warnings) != 1 || !strings.HasPrefix(res.Warnings[0], "2 branch(es) or tag(s)") || !strings.Contains(res.Warnings[0], "GH007") ||
		strings.Contains(res.Warnings[0], "octo@") {
		t.Fatalf("warnings %q", res.Warnings)
	}
	for name, p := range map[string]provider.Provider{
		"none private":      emailProvider{},
		"unknown":           emailProvider{err: errors.New("403")},
		"no matching email": emailProvider{emails: []string{"someone@example.com"}},
	} {
		res := &RestoreResult{}
		e.checkPrivateEmails(ctx, p, "example-sandbox", ws, m, kinds, res)
		if len(res.Warnings) != 0 {
			t.Errorf("%s: warnings %q", name, res.Warnings)
		}
	}
}
