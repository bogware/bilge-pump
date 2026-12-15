package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bogware/bilge-pump/internal/config"
)

func TestMain(m *testing.M) {
	// The test binary doubles as the askpass helper, like the real bilge-pump binary.
	if AskpassMain() {
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func requireGit(t *testing.T) *System {
	t.Helper()
	s, err := NewSystem(config.Git{})
	if err != nil {
		t.Skip("git not available:", err)
	}
	return s
}

// sh runs git in dir with a fixed identity.
func sh(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Octo User", "GIT_AUTHOR_EMAIL=user@example.com",
		"GIT_COMMITTER_NAME=Octo User", "GIT_COMMITTER_EMAIL=user@example.com",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// newSource creates a non-bare repository with one commit on main.
func newSource(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "src")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	sh(t, dir, "init", "-q", "-b", "main")
	commitFile(t, dir, "README.md", "hello\n")
	return dir
}

func commitFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	sh(t, dir, "add", "-A")
	sh(t, dir, "commit", "-q", "-m", "update "+name)
	return sh(t, dir, "rev-parse", "HEAD")
}

func fileURL(p string) string {
	return "file:///" + strings.TrimPrefix(filepath.ToSlash(p), "/")
}

func refMap(t *testing.T, e Engine, dir string) map[string]string {
	t.Helper()
	refs, err := e.ListRefs(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]string{}
	for _, r := range refs {
		m[r.Name] = r.Target
	}
	return m
}

func TestNewSelection(t *testing.T) {
	e, err := New(config.Git{Engine: "builtin"})
	if err != nil || e.Name() != "builtin" {
		t.Fatalf("builtin: %v %v", e, err)
	}
	if _, err := New(config.Git{Engine: "bogus"}); err == nil {
		t.Fatal("expected error for unknown engine")
	}
	if _, err := New(config.Git{Engine: "system", Binary: "definitely-not-git-xyz"}); err == nil {
		t.Fatal("expected error for missing binary")
	}
	e, err = New(config.Git{Engine: "auto", Binary: "definitely-not-git-xyz"})
	if err != nil || e.Name() != "builtin" {
		t.Fatalf("auto fallback: %v %v", e, err)
	}
}

func TestMirrorIncremental(t *testing.T) {
	s := requireGit(t)
	ctx := context.Background()
	src := newSource(t)
	dst := filepath.Join(t.TempDir(), "units", "repo.git")
	if err := s.Mirror(ctx, fileURL(src), dst, MirrorOptions{}); err != nil {
		t.Fatal(err)
	}
	refs := refMap(t, s, dst)
	if refs["refs/heads/main"] == "" {
		t.Fatalf("main missing: %v", refs)
	}
	if h, _ := s.Head(ctx, dst); h != "refs/heads/main" {
		t.Fatalf("HEAD = %q", h)
	}
	sh(t, src, "checkout", "-q", "-b", "feature")
	c2 := commitFile(t, src, "a.txt", "a\n")
	sh(t, src, "tag", "-a", "v1", "-m", "v1")
	if err := s.Mirror(ctx, fileURL(src), dst, MirrorOptions{}); err != nil {
		t.Fatal(err)
	}
	refs = refMap(t, s, dst)
	if refs["refs/heads/feature"] != c2 || refs["refs/tags/v1"] == "" {
		t.Fatalf("incremental fetch missing refs: %v", refs)
	}
	sh(t, src, "checkout", "-q", "main")
	sh(t, src, "branch", "-q", "-D", "feature")
	if err := s.Mirror(ctx, fileURL(src), dst, MirrorOptions{}); err != nil {
		t.Fatal(err)
	}
	refs = refMap(t, s, dst)
	if _, ok := refs["refs/heads/feature"]; ok {
		t.Fatal("deleted branch was not pruned")
	}
	// Objects of the pruned branch survive (gc disabled) for point-in-time restore.
	if err := s.UpdateRefs(ctx, dst, []Ref{{Name: "refs/heads/feature", Target: c2}}, false); err != nil {
		t.Fatalf("old object should still exist: %v", err)
	}
	fsck, err := s.Fsck(ctx, dst)
	if err != nil || !fsck.OK {
		t.Fatalf("fsck: %+v %v", fsck, err)
	}
	if f, _ := s.ObjectFormat(ctx, dst); f != "sha1" {
		t.Fatalf("object format %q", f)
	}
	if v, err := s.Version(ctx); err != nil || !strings.Contains(v, "git version") {
		t.Fatalf("version %q %v", v, err)
	}
}

func TestMirrorEmpty(t *testing.T) {
	s := requireGit(t)
	ctx := context.Background()
	src := filepath.Join(t.TempDir(), "empty.git")
	sh(t, t.TempDir(), "init", "-q", "--bare", src)
	dst := filepath.Join(t.TempDir(), "m.git")
	err := s.Mirror(ctx, fileURL(src), dst, MirrorOptions{})
	if !errors.Is(err, ErrEmptyRepository) {
		t.Fatalf("expected ErrEmptyRepository, got %v", err)
	}
	if !isBareRepo(dst) {
		t.Fatal("mirror dir should be an initialized bare repo")
	}
	// Second run on the empty mirror behaves the same.
	if err := s.Mirror(ctx, fileURL(src), dst, MirrorOptions{}); !errors.Is(err, ErrEmptyRepository) {
		t.Fatalf("rerun: %v", err)
	}
	if err := s.BundleCreate(ctx, dst, nil, &bytes.Buffer{}); !errors.Is(err, ErrEmptyBundle) {
		t.Fatalf("bundle of empty repo: %v", err)
	}
}

func TestMirrorExcludeRefs(t *testing.T) {
	s := requireGit(t)
	ctx := context.Background()
	src := newSource(t)
	head := sh(t, src, "rev-parse", "HEAD")
	sh(t, src, "update-ref", "refs/pull/1/head", head)
	dst := filepath.Join(t.TempDir(), "m.git")
	excl := MirrorOptions{ExcludeRefPrefixes: []string{"refs/pull/"}}
	if err := s.Mirror(ctx, fileURL(src), dst, excl); err != nil {
		t.Fatal(err)
	}
	if _, ok := refMap(t, s, dst)["refs/pull/1/head"]; ok {
		t.Fatal("excluded ref was cloned")
	}
	if err := s.Mirror(ctx, fileURL(src), dst, MirrorOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, ok := refMap(t, s, dst)["refs/pull/1/head"]; !ok {
		t.Fatal("pull ref missing when not excluded")
	}
	if err := s.Mirror(ctx, fileURL(src), dst, excl); err != nil {
		t.Fatal(err)
	}
	if _, ok := refMap(t, s, dst)["refs/pull/1/head"]; ok {
		t.Fatal("excluded ref not removed on later run")
	}
}

func TestBundleRoundTrip(t *testing.T) {
	s := requireGit(t)
	ctx := context.Background()
	src := newSource(t)
	m := filepath.Join(t.TempDir(), "m.git")
	if err := s.Mirror(ctx, fileURL(src), m, MirrorOptions{}); err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	full := filepath.Join(tmp, "full.bundle")
	writeBundle(t, s, m, nil, full)

	restored := filepath.Join(tmp, "restored.git")
	if err := s.InitBare(ctx, restored, "sha1"); err != nil {
		t.Fatal(err)
	}
	if err := s.BundleVerify(ctx, restored, full); err != nil {
		t.Fatal(err)
	}
	if err := s.BundleUnbundle(ctx, restored, full); err != nil {
		t.Fatal(err)
	}
	assertSameRefs(t, refMap(t, s, m), refMap(t, s, restored))

	var basis []string
	for _, v := range refMap(t, s, m) {
		basis = append(basis, v)
	}
	// Nothing changed: incremental is empty.
	if err := s.BundleCreate(ctx, m, basis, &bytes.Buffer{}); !errors.Is(err, ErrEmptyBundle) {
		t.Fatalf("expected ErrEmptyBundle, got %v", err)
	}
	commitFile(t, src, "b.txt", "b\n")
	sh(t, src, "tag", "v2")
	if err := s.Mirror(ctx, fileURL(src), m, MirrorOptions{}); err != nil {
		t.Fatal(err)
	}
	inc := filepath.Join(tmp, "inc.bundle")
	writeBundle(t, s, m, append(basis, "0000000000000000000000000000000000000001"), inc)
	// An incremental bundle does not verify in an empty repository.
	empty := filepath.Join(tmp, "empty.git")
	_ = s.InitBare(ctx, empty, "")
	if err := s.BundleVerify(ctx, empty, inc); err == nil {
		t.Fatal("incremental bundle should need prerequisites")
	}
	if err := s.BundleUnbundle(ctx, restored, inc); err != nil {
		t.Fatal(err)
	}
	assertSameRefs(t, refMap(t, s, m), refMap(t, s, restored))
}

func writeBundle(t *testing.T, s *System, dir string, basis []string, path string) {
	t.Helper()
	var buf bytes.Buffer
	if err := s.BundleCreate(context.Background(), dir, basis, &buf); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertSameRefs(t *testing.T, want, got map[string]string) {
	t.Helper()
	if len(want) != len(got) {
		t.Fatalf("ref count: want %v got %v", want, got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("ref %s: want %s got %s", k, v, got[k])
		}
	}
}

func TestPushRenameUpdateRefsCatFile(t *testing.T) {
	s := requireGit(t)
	ctx := context.Background()
	src := newSource(t)
	sh(t, src, "tag", "v1")
	head := sh(t, src, "rev-parse", "HEAD")
	sh(t, src, "update-ref", "refs/pull/7/head", head)
	m := filepath.Join(t.TempDir(), "m.git")
	if err := s.Mirror(ctx, fileURL(src), m, MirrorOptions{}); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "target.git")
	if err := s.InitBare(ctx, target, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.Push(ctx, m, fileURL(target), PushOptions{RefPrefixes: []string{"refs/pull/"}}); err == nil {
		t.Fatal("pushing refs/pull/ without rename must fail")
	}
	err := s.Push(ctx, m, fileURL(target), PushOptions{Rename: map[string]string{"refs/pull/": "refs/bilge-pump/pull/"}, Prune: true})
	if err != nil {
		t.Fatal(err)
	}
	got := refMap(t, s, target)
	if got["refs/heads/main"] != head || got["refs/tags/v1"] == "" || got["refs/bilge-pump/pull/7/head"] != head {
		t.Fatalf("pushed refs: %v", got)
	}
	if _, ok := got["refs/pull/7/head"]; ok {
		t.Fatal("refs/pull pushed verbatim")
	}

	var buf bytes.Buffer
	if err := s.CatFile(ctx, m, "refs/heads/main", "README.md", &buf); err != nil || buf.String() != "hello\n" {
		t.Fatalf("cat-file: %q %v", buf.String(), err)
	}
	var tarBuf bytes.Buffer
	if err := s.Archive(ctx, m, "main", nil, &tarBuf); err != nil || tarBuf.Len() == 0 {
		t.Fatalf("archive: %v", err)
	}

	// Point-in-time: move main back and drop other refs.
	c2 := commitFile(t, src, "x.txt", "x\n")
	if err := s.Mirror(ctx, fileURL(src), m, MirrorOptions{}); err != nil {
		t.Fatal(err)
	}
	if refMap(t, s, m)["refs/heads/main"] != c2 {
		t.Fatal("mirror not updated")
	}
	if err := s.UpdateRefs(ctx, m, []Ref{{Name: "refs/heads/main", Target: head}}, true); err != nil {
		t.Fatal(err)
	}
	after := refMap(t, s, m)
	if len(after) != 1 || after["refs/heads/main"] != head {
		t.Fatalf("update-refs prune: %v", after)
	}

	wt := filepath.Join(t.TempDir(), "wt")
	if err := s.Checkout(ctx, m, wt, ""); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(wt, "README.md")); err != nil || string(b) != "hello\n" {
		t.Fatalf("checkout content: %q %v", b, err)
	}
	wt2 := filepath.Join(t.TempDir(), "wt2")
	if err := s.Checkout(ctx, m, wt2, head); err != nil {
		t.Fatalf("detached checkout: %v", err)
	}
}

func TestFsckDetectsCorruption(t *testing.T) {
	s := requireGit(t)
	ctx := context.Background()
	src := newSource(t)
	target := filepath.Join(t.TempDir(), "t.git")
	if err := s.InitBare(ctx, target, ""); err != nil {
		t.Fatal(err)
	}
	// Few objects are received as loose objects.
	if err := s.Push(ctx, src, fileURL(target), PushOptions{}); err != nil {
		t.Fatal(err)
	}
	res, err := s.Fsck(ctx, target)
	if err != nil || !res.OK {
		t.Fatalf("clean fsck: %+v %v", res, err)
	}
	removed := false
	_ = filepath.WalkDir(filepath.Join(target, "objects"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !removed && d.Type().IsRegular() && len(filepath.Base(filepath.Dir(p))) == 2 {
			_ = os.Chmod(p, 0o644)
			if os.Remove(p) == nil {
				removed = true
			}
		}
		return nil
	})
	if !removed {
		t.Skip("no loose objects to corrupt")
	}
	res, err = s.Fsck(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	if res.OK || len(res.Problems) == 0 {
		t.Fatalf("fsck should fail: %+v", res)
	}
}

func TestAnswerAskpass(t *testing.T) {
	var b bytes.Buffer
	answerAskpass(&b, "Username for 'https://example.com': ", "octo-user", "pw-example", "example.com")
	answerAskpass(&b, "Password for 'https://octo-user@example.com': ", "octo-user", "pw-example", "example.com")
	answerAskpass(&b, "Enter passphrase for key '/tmp/k': ", "", "pw-example", "")
	answerAskpass(&b, "Password for 'https://octo-user@Example.COM:443': ", "octo-user", "pw-example", "example.com")
	if b.String() != "octo-user\npw-example\npw-example\npw-example\n" {
		t.Fatalf("got %q", b.String())
	}
	// Prompts for any other host, or with no expected host, get nothing.
	for _, tc := range []struct{ prompt, host string }{
		{"Password for 'https://octo-user@attacker.example': ", "example.com"},
		{"Username for 'https://example.com.attacker.example': ", "example.com"},
		{"Password for 'https://example.com:8443': ", "example.com"},
		{"Password for 'https://example.com': ", ""},
	} {
		b.Reset()
		answerAskpass(&b, tc.prompt, "octo-user", "pw-example", tc.host)
		if b.String() != "\n" {
			t.Errorf("prompt %q (host %q) answered %q", tc.prompt, tc.host, b.String())
		}
	}
	t.Setenv(envAskpass, "")
	if AskpassMain() {
		t.Fatal("AskpassMain must be inert without BILGE_PUMP_ASKPASS")
	}
}

// httpGitServer serves repositories under root with git http-backend,
// guarded by check.
func httpGitServer(t *testing.T, root string, check func(r *http.Request) bool) *httptest.Server {
	t.Helper()
	execPath, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Skip("git --exec-path:", err)
	}
	backend := filepath.Join(strings.TrimSpace(string(execPath)), "git-http-backend")
	if _, err := os.Stat(backend); err != nil {
		if _, err2 := os.Stat(backend + ".exe"); err2 != nil {
			t.Skip("git-http-backend not available")
		}
		backend += ".exe"
	}
	h := &cgi.Handler{
		Path: backend,
		Env:  []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "REMOTE_USER=octo-user"},
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !check(r) {
			w.Header().Set("WWW-Authenticate", `Basic realm="example"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	}))
}

func TestCredentialsOverHTTP(t *testing.T) {
	s := requireGit(t)
	ctx := context.Background()
	root := t.TempDir()
	src := newSource(t)
	bare := filepath.Join(root, "example-org", "widgets.git")
	sh(t, root, "clone", "-q", "--bare", src, bare)

	t.Run("basic via askpass", func(t *testing.T) {
		srv := httpGitServer(t, root, func(r *http.Request) bool {
			u, p, ok := r.BasicAuth()
			return ok && u == "octo-user" && p == "example-token-123"
		})
		defer srv.Close()
		url := srv.URL + "/example-org/widgets.git"
		dst := filepath.Join(t.TempDir(), "m.git")
		err := s.Mirror(ctx, url, dst, MirrorOptions{Credentials: Credentials{Username: "octo-user", Password: "wrong-token-000"}})
		if err == nil {
			t.Fatal("wrong password must fail")
		}
		if strings.Contains(err.Error(), "wrong-token-000") {
			t.Fatal("error leaks password")
		}
		if err := s.Mirror(ctx, url, dst, MirrorOptions{Credentials: Credentials{Username: "octo-user", Password: "example-token-123"}}); err != nil {
			t.Fatal(err)
		}
		cfg, _ := os.ReadFile(filepath.Join(dst, "config"))
		if strings.Contains(string(cfg), "example-token-123") {
			t.Fatal("token persisted in repo config")
		}
		for _, e := range []Engine{s, NewBuiltin(config.Git{})} {
			l := e.(RemoteLister)
			if _, err := l.LsRemote(ctx, url, Credentials{Username: "octo-user", Password: "wrong-token-000"}); err == nil || strings.Contains(err.Error(), "wrong-token-000") {
				t.Fatalf("%s: LsRemote with a wrong password: %v", e.Name(), err)
			}
			refs, err := l.LsRemote(ctx, url, Credentials{Username: "octo-user", Password: "example-token-123"})
			if err != nil || len(refs) == 0 {
				t.Fatalf("%s: LsRemote = %v, %v", e.Name(), refs, err)
			}
		}
	})
	t.Run("bearer via env config", func(t *testing.T) {
		srv := httpGitServer(t, root, func(r *http.Request) bool {
			return r.Header.Get("Authorization") == "Bearer example-bearer-456"
		})
		defer srv.Close()
		dst := filepath.Join(t.TempDir(), "m.git")
		if err := s.Mirror(ctx, srv.URL+"/example-org/widgets.git", dst, MirrorOptions{Credentials: Credentials{Bearer: "example-bearer-456"}}); err != nil {
			t.Fatal(err)
		}
		if refs, err := s.LsRemote(ctx, srv.URL+"/example-org/widgets.git", Credentials{Bearer: "example-bearer-456"}); err != nil || len(refs) == 0 {
			t.Fatalf("LsRemote = %v, %v", refs, err)
		}
	})
}

func TestBuiltinEngine(t *testing.T) {
	requireGit(t) // to create fixtures
	b := NewBuiltin(config.Git{})
	ctx := context.Background()
	src := newSource(t)
	sh(t, src, "tag", "-a", "v1", "-m", "release")
	head := sh(t, src, "rev-parse", "HEAD")
	sh(t, src, "update-ref", "refs/pull/1/head", head)
	dst := filepath.Join(t.TempDir(), "m.git")
	if err := b.Mirror(ctx, src, dst, MirrorOptions{ExcludeRefPrefixes: []string{"refs/pull/"}}); err != nil {
		t.Fatal(err)
	}
	refs := refMap(t, b, dst)
	if refs["refs/heads/main"] != head || refs["refs/tags/v1"] == "" {
		t.Fatalf("refs: %v", refs)
	}
	if _, ok := refs["refs/pull/1/head"]; ok {
		t.Fatal("excluded ref present")
	}
	commitFile(t, src, "n.txt", "n\n")
	if err := b.Mirror(ctx, src, dst, MirrorOptions{}); err != nil {
		t.Fatal(err)
	}
	res, err := b.Fsck(ctx, dst)
	if err != nil || !res.OK {
		t.Fatalf("fsck: %+v %v", res, err)
	}
	var buf bytes.Buffer
	if err := b.CatFile(ctx, dst, "v1", "README.md", &buf); err != nil || buf.String() != "hello\n" {
		t.Fatalf("cat: %q %v", buf.String(), err)
	}
	if err := b.SetHead(ctx, dst, "refs/heads/main"); err != nil {
		t.Fatal(err)
	}
	if h, _ := b.Head(ctx, dst); h != "refs/heads/main" {
		t.Fatalf("head %q", h)
	}
	target := filepath.Join(t.TempDir(), "t.git")
	if err := b.InitBare(ctx, target, ""); err != nil {
		t.Fatal(err)
	}
	if err := b.Push(ctx, dst, target, PushOptions{}); err != nil {
		t.Fatal(err)
	}
	if refMap(t, b, target)["refs/heads/main"] == "" {
		t.Fatal("push failed")
	}
	if err := b.UpdateRefs(ctx, dst, []Ref{{Name: "refs/heads/main", Target: head}}, true); err != nil {
		t.Fatal(err)
	}
	if got := refMap(t, b, dst); len(got) != 1 {
		t.Fatalf("prune: %v", got)
	}
	wt := filepath.Join(t.TempDir(), "wt")
	if err := b.Checkout(ctx, dst, wt, "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(wt, "README.md")); err != nil {
		t.Fatal(err)
	}
	var tb bytes.Buffer
	if err := b.Archive(ctx, dst, "main", nil, &tb); err != nil || tb.Len() == 0 {
		t.Fatalf("archive %v", err)
	}
	if err := b.BundleCreate(ctx, dst, nil, &tb); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("bundle should be unsupported: %v", err)
	}
	if b.Capabilities().LFS || b.Capabilities().Bundle {
		t.Fatal("capabilities")
	}

	// Corrupt: remove a loose object from the pushed target.
	removed := false
	_ = filepath.WalkDir(filepath.Join(target, "objects"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !removed && d.Type().IsRegular() && len(filepath.Base(filepath.Dir(p))) == 2 {
			_ = os.Chmod(p, 0o644)
			removed = os.Remove(p) == nil
		}
		return nil
	})
	if removed {
		res, err := b.Fsck(ctx, target)
		if err != nil {
			t.Fatal(err)
		}
		if res.OK {
			t.Fatal("builtin fsck should detect missing object")
		}
	}
	_ = fmt.Sprint
}

func TestPushRefSpecs(t *testing.T) {
	specs, err := pushRefSpecs(PushOptions{Force: true})
	if err != nil || len(specs) != 3 || specs[0] != "+refs/heads/*:refs/heads/*" {
		t.Fatalf("%v %v", specs, err)
	}
	if _, err := pushRefSpecs(PushOptions{RefPrefixes: []string{"heads"}}); err == nil {
		t.Fatal("invalid prefix accepted")
	}
	if _, err := pushRefSpecs(PushOptions{Rename: map[string]string{"refs/x/": "refs/pull/"}}); err == nil {
		t.Fatal("rename into refs/pull accepted")
	}
}

func TestShellQuote(t *testing.T) {
	cases := map[string]string{
		`/home/o'k/.ssh/id_ed25519`: `'/home/o'\''k/.ssh/id_ed25519'`,
		`/tmp/a b/$HOME/key`:        `'/tmp/a b/$HOME/key'`,
	}
	// A backslash is a path separator only on Windows; elsewhere it is an
	// ordinary file name character and must survive quoting unchanged.
	if runtime.GOOS == "windows" {
		cases[`C:\Users\o'k\key`] = `'C:/Users/o'\''k/key'`
	} else {
		cases[`/srv/keys/o'k\key`] = `'/srv/keys/o'\''k\key'`
	}
	for in, want := range cases {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestLFSRoundTrip(t *testing.T) {
	s := requireGit(t)
	if !s.Capabilities().LFS {
		t.Skip("git-lfs not available")
	}
	ctx := context.Background()
	src := filepath.Join(t.TempDir(), "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	sh(t, src, "init", "-q", "-b", "main")
	sh(t, src, "lfs", "install", "--local")
	sh(t, src, "lfs", "track", "*.bin")
	payload := strings.Repeat("large binary payload\n", 100)
	commitFile(t, src, "data.bin", payload)
	// Publish to a bare origin (git-lfs' file transfer expects bare layout).
	origin := filepath.Join(t.TempDir(), "origin.git")
	sh(t, src, "init", "-q", "--bare", origin)
	sh(t, src, "remote", "add", "origin", fileURL(origin))
	sh(t, src, "push", "-q", "origin", "main")
	src = origin

	m := filepath.Join(t.TempDir(), "ws", "repo.git")
	if err := s.Mirror(ctx, fileURL(src), m, MirrorOptions{}); err != nil {
		t.Fatal(err)
	}
	lfsDir := filepath.Join(filepath.Dir(m), "lfs")
	st, err := s.LFSFetchAll(ctx, m, fileURL(src), lfsDir, Credentials{})
	if err != nil {
		t.Fatal(err)
	}
	if st.Objects != 1 || st.Bytes != int64(len(payload)) {
		t.Fatalf("lfs stats %+v", st)
	}

	target := filepath.Join(t.TempDir(), "target.git")
	if err := s.InitBare(ctx, target, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.Push(ctx, m, fileURL(target), PushOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := s.LFSPushAll(ctx, m, fileURL(target), lfsDir, Credentials{}); err != nil {
		t.Fatal(err)
	}
	if st2, _ := lfsStats(filepath.Join(target, "lfs")); st2.Objects != 1 {
		t.Fatalf("target lfs objects: %+v", st2)
	}

	wt := filepath.Join(t.TempDir(), "wt")
	if err := s.Checkout(ctx, m, wt, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.LFSCheckout(ctx, wt, lfsDir); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(wt, "data.bin"))
	if err != nil || string(got) != payload {
		t.Fatalf("lfs checkout content mismatch (%d bytes): %v", len(got), err)
	}
}

func TestCommits(t *testing.T) {
	s := requireGit(t)
	ctx := context.Background()
	src := newSource(t)
	sh(t, src, "commit", "-q", "--allow-empty", "-m", "Fixes example-org/other#3\n\nbody line")
	sh(t, src, "tag", "-a", "v1", "-m", "release")
	sh(t, src, "checkout", "-q", "-b", "side")
	cmd := exec.Command("git", "commit", "-q", "--allow-empty", "-m", "on side")
	cmd.Dir = src
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Author", "GIT_AUTHOR_EMAIL=author@example.com",
		"GIT_COMMITTER_NAME=Committer", "GIT_COMMITTER_EMAIL=committer@example.com", "GIT_CONFIG_NOSYSTEM=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("commit: %v\n%s", err, out)
	}
	sh(t, src, "checkout", "-q", "main")
	sh(t, src, "update-ref", "refs/pull/1/head", "side")
	blob := sh(t, src, "hash-object", "-w", "README.md")
	sh(t, src, "tag", "blobtag", blob) // a tag of a blob must not break the walk
	// A commit reachable only through a tag of a tag, and one whose message
	// holds the old record separator.
	sh(t, src, "checkout", "-q", "-b", "hidden")
	sh(t, src, "commit", "-q", "--allow-empty", "-m", "Closes example-org/other#9 \x1e via nested tag")
	sh(t, src, "tag", "-a", "inner", "-m", "inner")
	sh(t, src, "tag", "-a", "outer", "inner", "-m", "outer")
	sh(t, src, "tag", "-d", "inner")
	sh(t, src, "checkout", "-q", "main")
	sh(t, src, "branch", "-q", "-D", "hidden")
	dst := filepath.Join(t.TempDir(), "repo.git")
	if err := s.Mirror(ctx, fileURL(src), dst, MirrorOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, e := range []Engine{s, NewBuiltin(config.Git{})} {
		got := map[string]int{}
		idents := map[string]string{}
		collect := func(prefixes ...string) {
			clear(got)
			err := e.Commits(ctx, dst, prefixes, func(c Commit) error {
				if len(c.OID) != 40 {
					t.Errorf("%s: oid %q", e.Name(), c.OID)
				}
				msg := strings.TrimSpace(c.Message)
				got[msg]++
				idents[msg] = c.AuthorEmail + " " + c.CommitterEmail
				return nil
			})
			if err != nil {
				t.Fatalf("%s: %v", e.Name(), err)
			}
		}
		collect("refs/heads/", "refs/tags/")
		want := []string{"update README.md", "Fixes example-org/other#3\n\nbody line", "on side", "Closes example-org/other#9 \x1e via nested tag"}
		for _, w := range want {
			if got[w] != 1 {
				t.Errorf("%s: message %q seen %d times; all: %v", e.Name(), w, got[w], got)
			}
		}
		if len(got) != len(want) {
			t.Errorf("%s: got %d messages, want %d: %v", e.Name(), len(got), len(want), got)
		}
		if idents["on side"] != "author@example.com committer@example.com" {
			t.Errorf("%s: identities %q", e.Name(), idents["on side"])
		}
		if a, c, _ := strings.Cut(idents["update README.md"], " "); a == "" || a != c {
			t.Errorf("%s: identities %q", e.Name(), idents["update README.md"])
		}
		collect("refs/tags/")
		if len(got) != 3 || got["on side"] != 0 || got["Closes example-org/other#9 \x1e via nested tag"] != 1 {
			t.Errorf("%s: tags only: %v", e.Name(), got)
		}
		stop := errors.New("stop")
		if err := e.Commits(ctx, dst, []string{"refs/"}, func(Commit) error { return stop }); !errors.Is(err, stop) {
			t.Errorf("%s: callback error not returned: %v", e.Name(), err)
		}
	}
}

func TestCompactStderr(t *testing.T) {
	in := "remote: error: GH007: blocked.        \nremote: see settings\nremote: error: GH007: blocked.\nremote: see settings\nerror: failed to push some refs\n"
	want := "remote: error: GH007: blocked. (x2)\nremote: see settings (x2)\nerror: failed to push some refs"
	if got := compactStderr(in); got != want {
		t.Fatalf("compactStderr =\n%s\nwant\n%s", got, want)
	}
}
