package plaingit

import (
	"context"
	"errors"
	"testing"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
)

func secrets(m map[config.SecretRef]string) func(context.Context, config.SecretRef) (string, error) {
	return func(_ context.Context, r config.SecretRef) (string, error) {
		if r == "" {
			return "", nil
		}
		v, ok := m[r]
		if !ok {
			return "", errors.New("missing")
		}
		return v, nil
	}
}

func TestSplitRemote(t *testing.T) {
	cases := []struct{ in, host, path string }{
		{"https://git.example.com/contoso/widgets.git", "git.example.com", "contoso/widgets.git"},
		{"ssh://git@git.example.com:2222/contoso/widgets.git", "git.example.com", "contoso/widgets.git"},
		{"git@git.example.com:contoso/widgets.git", "git.example.com", "contoso/widgets.git"},
		{"git.example.com:contoso/widgets", "git.example.com", "contoso/widgets"},
		{`C:\repos\widgets`, "local", "repos/widgets"},
		{"/srv/git/widgets.git", "local", "srv/git/widgets.git"},
		{"file:///srv/git/widgets.git", "local", "srv/git/widgets.git"},
	}
	for _, c := range cases {
		h, p, err := splitRemote(c.in)
		if err != nil {
			t.Fatalf("%s: %v", c.in, err)
		}
		if h != c.host || p != c.path {
			t.Errorf("%s: got %s %s, want %s %s", c.in, h, p, c.host, c.path)
		}
	}
	if _, _, err := splitRemote("ftp://example.com/x"); err == nil {
		t.Error("expected unsupported scheme error")
	}
}

func TestDiscoverAndCredentials(t *testing.T) {
	ctx := context.Background()
	src := config.Source{Name: "misc", Type: Kind, PlainGit: &config.PlainGitSource{Repositories: []config.PlainGitRepo{
		{URL: "https://git.example.com/contoso/widgets.git", Password: "env:TOKEN"},
		{URL: "git@git.example.com:fabrikam/tools.git", Name: "fabrikam/tools-mirror", SSHKey: "env:KEY", KnownHosts: ""},
		{URL: "https://git.example.org/solo.git", WikiURL: "https://git.example.org/solo.wiki.git"},
	}}}
	p, err := provider.New(ctx, src, provider.Options{Secrets: secrets(map[config.SecretRef]string{"env:TOKEN": "example-token-123", "env:KEY": "-----KEY-----"})})
	if err != nil {
		t.Fatal(err)
	}
	var units []model.Unit
	if err := p.Discover(ctx, func(u model.Unit) error { units = append(units, u); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(units) != 3 {
		t.Fatalf("got %d units", len(units))
	}
	if units[0].Owner != "contoso" || units[0].Name != "widgets" || units[0].Host != "git.example.com" {
		t.Errorf("unit0 = %+v", units[0])
	}
	if units[1].Owner != "fabrikam" || units[1].Name != "tools-mirror" || units[1].Repo.SSHURL == "" {
		t.Errorf("unit1 = %+v", units[1])
	}
	if units[2].Owner != "_" || units[2].Name != "solo" || !units[2].Repo.HasWiki {
		t.Errorf("unit2 = %+v", units[2])
	}
	if units[0].Key() != "plaingit/git.example.com/contoso/repo/widgets" {
		t.Errorf("key = %s", units[0].Key())
	}
	c, err := p.GitCredentials(ctx, units[0])
	if err != nil || c.Password != "example-token-123" || c.Username != "git" {
		t.Fatalf("creds = %+v, %v", c, err)
	}
	c, err = p.GitCredentials(ctx, units[1])
	if err != nil || string(c.SSHKey) != "-----KEY-----" {
		t.Fatalf("ssh creds = %+v, %v", c, err)
	}
	if _, err := p.Check(ctx); err != nil {
		t.Fatalf("check: %v", err)
	}
}

func TestCheckReportsUnresolvedSecrets(t *testing.T) {
	ctx := context.Background()
	src := config.Source{Name: "misc", Type: Kind, PlainGit: &config.PlainGitSource{Repositories: []config.PlainGitRepo{
		{URL: "https://git.example.com/a/b.git", Password: "env:MISSING"},
	}}}
	p, err := New(ctx, src, provider.Options{Secrets: secrets(nil)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Check(ctx); err == nil {
		t.Fatal("expected error for unresolvable secret")
	}
}

func TestDuplicateRejected(t *testing.T) {
	src := config.Source{Name: "misc", Type: Kind, PlainGit: &config.PlainGitSource{Repositories: []config.PlainGitRepo{
		{URL: "https://a.example.com/x/y.git"}, {URL: "https://a.example.com/x/y"},
	}}}
	if _, err := New(context.Background(), src, provider.Options{}); err == nil {
		t.Fatal("expected duplicate error")
	}
}

type skipRecorder struct {
	provider.MetadataWriter
	skipped []model.ArtifactKind
}

func (s *skipRecorder) Skip(k model.ArtifactKind, _ string) { s.skipped = append(s.skipped, k) }

func TestExportSkipsMetadata(t *testing.T) {
	p := &Provider{}
	w := &skipRecorder{}
	kinds := model.NewArtifactSet(model.ArtifactGit, model.ArtifactLFS, model.ArtifactIssues, model.ArtifactReleases)
	if err := p.Export(context.Background(), model.Unit{}, kinds, w); err != nil {
		t.Fatal(err)
	}
	if len(w.skipped) != 2 {
		t.Fatalf("skipped = %v", w.skipped)
	}
	if _, err := p.EnsureRepo(context.Background(), provider.RepoTarget{}, nil); !errors.Is(err, provider.ErrNotImplemented) {
		t.Fatal("EnsureRepo should be not implemented")
	}
}
