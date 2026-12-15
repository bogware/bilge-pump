package gitx

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/bogware/bilge-pump/internal/config"
)

// TestLsRemoteIgnoresCurrentRepository lists refs from a directory whose
// repository is damaged or redirects remotes elsewhere.
func TestLsRemoteIgnoresCurrentRepository(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	src := filepath.Join(t.TempDir(), "src")
	if err := os.MkdirAll(src, 0o700); err != nil {
		t.Fatal(err)
	}
	git(src, "init", "-q", "-b", "main")
	git(src, "commit", "-q", "--allow-empty", "-m", "one")

	damaged := t.TempDir()
	if err := os.WriteFile(filepath.Join(damaged, ".git"), []byte("gitdir: /nonexistent/repository\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	redirecting := t.TempDir()
	git(redirecting, "init", "-q")
	git(redirecting, "config", "url.https://elsewhere.invalid/.insteadOf", src)

	s, err := NewSystem(config.Git{})
	if err != nil {
		t.Fatal(err)
	}
	for name, dir := range map[string]string{"damaged": damaged, "redirecting": redirecting} {
		t.Chdir(dir)
		refs, err := s.LsRemote(context.Background(), src, Credentials{})
		if err != nil || len(refs) != 1 || refs[0].Name != "refs/heads/main" {
			t.Errorf("%s: refs %v, error %v", name, refs, err)
		}
	}
}
