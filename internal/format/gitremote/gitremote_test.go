package gitremote_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/format"
	"github.com/bogware/bilge-pump/internal/format/gitremote"
	"github.com/bogware/bilge-pump/internal/format/internal/formattest"
	"github.com/bogware/bilge-pump/internal/guard"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/storage"
)

func TestGitRemoteReplica(t *testing.T) {
	ctx := guard.WithGuard(context.Background(), guard.New(guard.Write, nil, "test"))
	fx := formattest.NewFixture(t)
	head := fx.Run("rev-parse", "HEAD")
	fx.Run("update-ref", "refs/pull/3/head", head)
	fx.Run("tag", "v1")

	targetRoot := t.TempDir()
	tmpl := "file:///" + strings.TrimPrefix(filepath.ToSlash(targetRoot), "/") + "/{owner}/{name}.git"
	created := 0
	format.EnsureRepoHook = func(_ context.Context, _ config.Destination, u model.Unit) (bool, error) {
		p := filepath.Join(targetRoot, u.Owner, u.Name+".git")
		if _, err := os.Stat(p); err == nil {
			return false, nil
		}
		created++
		return false, exec.Command("git", "init", "-q", "--bare", p).Run()
	}
	defer func() { format.EnsureRepoHook = nil }()

	opts := formattest.Options(t, gitremote.Kind, nil, nil, fx.Git)
	opts.Destination.GitRemote = &config.GitRemote{URLTemplate: tmpl, CreateWith: "example-target", IncludePullRefs: true}
	fm, err := format.Open(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := fm.Init(ctx); err != nil {
		t.Fatal(err)
	}
	c1 := fx.Capture(map[string]string{"issues.jsonl": "{}\n"}, nil)
	info, err := fm.Write(ctx, fx.Request(c1, time.Now()))
	if err != nil {
		t.Fatal(err)
	}
	if created != 1 {
		t.Fatalf("hook called %d times", created)
	}
	target := filepath.Join(targetRoot, "example-org", "widgets.git")
	out, err := exec.Command("git", "-C", target, "for-each-ref", "--format=%(refname)").Output()
	if err != nil {
		t.Fatal(err)
	}
	got := string(out)
	if !strings.Contains(got, "refs/heads/main") || !strings.Contains(got, "refs/tags/v1") || !strings.Contains(got, "refs/bilge-pump/pull/3/head") || strings.Contains(got, "refs/pull/3/head\n") {
		t.Fatalf("target refs:\n%s", got)
	}

	// Branch deletion propagates (mirror semantics).
	fx.Run("branch", "-q", "doomed")
	if _, err := fm.Write(ctx, fx.Request(fx.Capture(nil, nil), time.Now())); err != nil {
		t.Fatal(err)
	}
	fx.Run("branch", "-q", "-D", "doomed")
	if _, err := fm.Write(ctx, fx.Request(fx.Capture(nil, nil), time.Now())); err != nil {
		t.Fatal(err)
	}
	out, _ = exec.Command("git", "-C", target, "for-each-ref", "--format=%(refname)").Output()
	if strings.Contains(string(out), "doomed") {
		t.Fatal("deleted branch not pruned on replica")
	}

	list, err := fm.List(ctx, model.SnapshotFilter{})
	if err != nil || len(list) != 1 || list[0].ID != info.ID {
		t.Fatalf("list: %v %v", list, err)
	}
	rep, err := fm.Verify(ctx, format.VerifyOptions{ReadDataPercent: 0})
	if err != nil || !rep.OK() {
		t.Fatalf("verify (ls-remote): %+v %v", rep, err)
	}
	rep, err = fm.Verify(ctx, format.VerifyOptions{ReadDataPercent: 100})
	if err != nil || !rep.OK() {
		t.Fatalf("verify (deep): %+v %v", rep, err)
	}

	dir := filepath.Join(t.TempDir(), "restore")
	if err := fm.Materialize(ctx, info.ID, dir, nil); err != nil {
		t.Fatal(err)
	}
	m, err := model.ReadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if m.Refs["refs/heads/main"] != head || len(m.Skipped) == 0 {
		t.Fatalf("materialized manifest: %+v", m)
	}

	// Divergence on the replica is detected.
	if err := exec.Command("git", "-C", target, "update-ref", "-d", "refs/tags/v1").Run(); err != nil {
		t.Fatal(err)
	}
	rep, _ = fm.Verify(ctx, format.VerifyOptions{})
	if rep.OK() {
		t.Fatal("verify did not detect replica divergence")
	}

	if err := fm.Delete(ctx, info.ID); !errors.Is(err, storage.ErrNotSupported) {
		t.Fatalf("delete: %v", err)
	}
	if _, err := fm.Get(ctx, "git-remote:nope"); !errors.Is(err, format.ErrSnapshotNotFound) {
		t.Fatalf("get missing: %v", err)
	}
	org := *c1.Manifest
	org.Unit.Type = model.UnitOrg
	if _, err := fm.Write(ctx, format.WriteRequest{Workspace: fx.WS, Manifest: &org}); !errors.Is(err, storage.ErrNotSupported) {
		t.Fatalf("org unit: %v", err)
	}
}

func TestTargetURL(t *testing.T) {
	u := model.Unit{Provider: "azuredevops", Host: "dev.azure.com", Owner: "contoso/fabrikam", Name: "app"}
	got := gitremote.TargetURL("https://git.example.com/{owner_path}/{name}.git", u)
	if got != "https://git.example.com/contoso-fabrikam/app.git" {
		t.Fatal(got)
	}
}

// TestReplicaWriteGuard: a replica may only be a repository bilge-pump created or
// an empty one it claims; never a populated repository it did not create,
// never a protected backup source, and never without a write guard.
func TestReplicaWriteGuard(t *testing.T) {
	fx := formattest.NewFixture(t)
	targetRoot := t.TempDir()
	tmpl := "file:///" + strings.TrimPrefix(filepath.ToSlash(targetRoot), "/") + "/{owner}/{name}.git"
	// The fixture unit's replica path, pre-populated by "someone else".
	m := fx.Capture(nil, nil)
	target := filepath.Join(targetRoot, m.Manifest.Unit.Owner, m.Manifest.Unit.Name+".git")
	if err := exec.Command("git", "clone", "-q", "--bare", filepath.Join(fx.WS, "repo.git"), target).Run(); err != nil {
		t.Fatal(err)
	}
	opts := formattest.Options(t, gitremote.Kind, nil, nil, fx.Git)
	opts.Destination.GitRemote = &config.GitRemote{URLTemplate: tmpl}
	fm, err := format.Open(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := fm.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	req := fx.Request(m, time.Now())
	if _, err := fm.Write(context.Background(), req); !errors.Is(err, guard.ErrDenied) {
		t.Fatalf("write without guard: %v", err)
	}
	ledger := guard.NewMemoryLedger()
	w := guard.WithGuard(context.Background(), guard.New(guard.Write, ledger, "r"))
	if _, err := fm.Write(w, req); !errors.Is(err, guard.ErrDenied) {
		t.Fatalf("write into populated, unowned replica: %v", err)
	}
	// Empty but protected (a backup source): refused.
	if err := os.RemoveAll(target); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command("git", "init", "-q", "--bare", target).Run(); err != nil {
		t.Fatal(err)
	}
	url := gitremote.TargetURL(tmpl, m.Manifest.Unit)
	if err := guard.NewCapture(ledger, "b").ProtectURL(url); err != nil {
		t.Fatal(err)
	}
	if _, err := fm.Write(w, req); !errors.Is(err, guard.ErrDenied) {
		t.Fatalf("write into protected replica: %v", err)
	}
	// Empty and not protected: claimed, then owned on later writes.
	fresh := guard.NewMemoryLedger()
	w2 := guard.WithGuard(context.Background(), guard.New(guard.Write, fresh, "r2"))
	for i := 0; i < 2; i++ {
		if _, err := fm.Write(w2, fx.Request(fx.Capture(nil, nil), time.Now())); err != nil {
			t.Fatalf("write %d into empty replica: %v", i, err)
		}
	}
}

func TestRepoNameFromURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://dev.azure.com/contoso/standby/_git/example-org-widgets": "example-org-widgets",
		"https://github.com/example-org/widgets.git":                     "widgets",
		"git@github.com:example-org/widgets.git":                         "widgets",
		"https://dev.azure.com/contoso/standby/_git/my%20repo":           "my repo",
		"file:///C:/replicas/example-org/widgets.git":                    "widgets",
	} {
		if got := gitremote.RepoNameFromURL(in, "fallback"); got != want {
			t.Errorf("RepoNameFromURL(%q) = %q, want %q", in, got, want)
		}
	}
}

// A replica on a server that acts on commit references is refused when the
// history references items outside it, unless the destination allows it.
func TestGitRemoteReplicaCommitReferences(t *testing.T) {
	ctx := guard.WithGuard(context.Background(), guard.New(guard.Write, nil, "test"))
	fx := formattest.NewFixture(t)
	fx.Run("commit", "-q", "--allow-empty", "-m", "Fixes example-org/widgets#12")
	targetRoot := t.TempDir()
	tmpl := "file:///" + strings.TrimPrefix(filepath.ToSlash(targetRoot), "/") + "/replicas/{name}.git"
	format.EnsureRepoHook = func(_ context.Context, _ config.Destination, u model.Unit) (bool, error) {
		p := filepath.Join(targetRoot, u.Owner, u.Name+".git")
		if _, err := os.Stat(p); err == nil {
			return false, nil
		}
		return false, exec.Command("git", "init", "-q", "--bare", p).Run()
	}
	defer func() { format.EnsureRepoHook = nil }()

	var scannedURL string
	open := func(allow bool) format.Format {
		opts := formattest.Options(t, gitremote.Kind, nil, nil, fx.Git)
		opts.Destination.GitRemote = &config.GitRemote{URLTemplate: tmpl, CreateWith: "example-target", TargetOwner: "replicas", AllowCommitReferences: allow}
		opts.CommitReferences = func(url string, _ bool) func(string) []string {
			scannedURL = url
			return func(msg string) []string {
				if strings.Contains(msg, "example-org/widgets#12") {
					return []string{"example-org/widgets#12"}
				}
				return nil
			}
		}
		fm, err := format.Open(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		return fm
	}
	c := fx.Capture(nil, nil)
	_, err := open(false).Write(ctx, fx.Request(c, time.Now()))
	if !errors.Is(err, gitremote.ErrCommitReferences) || !strings.Contains(err.Error(), "example-org/widgets#12") {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(scannedURL, "/replicas/widgets.git") {
		t.Errorf("scanned URL %q", scannedURL)
	}
	out, _ := exec.Command("git", "-C", filepath.Join(targetRoot, "replicas", "widgets.git"), "for-each-ref").Output()
	if len(out) != 0 {
		t.Fatalf("refs pushed despite the refusal:\n%s", out)
	}
	if _, err := open(true).Write(ctx, fx.Request(c, time.Now())); err != nil {
		t.Fatalf("allowed: %v", err)
	}
}
