// Package formattest provides fixtures and a conformance suite for backup
// formats. It builds real git workspaces with the system git engine.
package formattest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/crypto/keyring"
	"github.com/bogware/bilge-pump/internal/format"
	"github.com/bogware/bilge-pump/internal/gitx"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/storage"
	"github.com/bogware/bilge-pump/internal/storage/memory"
)

// Fixture is a source repository and a unit workspace.
type Fixture struct {
	T    *testing.T
	Git  gitx.Engine
	Src  string
	WS   string
	Unit model.Unit
	n    int
}

// Captured is the expected workspace state of one capture.
type Captured struct {
	Manifest *model.UnitManifest
	Refs     map[string]string
	Head     string
	Files    map[string]string // workspace-relative slash path -> content (metadata + lfs)
}

// Git returns the system git engine or skips the test.
func Git(t *testing.T) gitx.Engine {
	t.Helper()
	g, err := gitx.NewSystem(config.Git{})
	if err != nil {
		t.Skip("system git required:", err)
	}
	return g
}

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Octo User", "GIT_AUTHOR_EMAIL=user@example.com",
		"GIT_COMMITTER_NAME=Octo User", "GIT_COMMITTER_EMAIL=user@example.com",
		"GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// NewFixture creates a source repo with an initial commit.
func NewFixture(t *testing.T) *Fixture {
	t.Helper()
	g := Git(t)
	root := t.TempDir()
	src := filepath.Join(root, "src")
	if err := os.MkdirAll(src, 0o750); err != nil {
		t.Fatal(err)
	}
	run(t, src, "init", "-q", "-b", "main")
	f := &Fixture{T: t, Git: g, Src: src, WS: filepath.Join(root, "ws"),
		Unit: model.Unit{Type: model.UnitRepo, Provider: "plaingit", Source: "example", Host: "git.example.com", Owner: "example-org", Name: "widgets",
			Repo: &model.RepoInfo{CloneURL: "https://git.example.com/example-org/widgets.git", DefaultBranch: "main"}}}
	f.Commit("README.md", "hello\n")
	return f
}

// Commit adds a commit to the source repository.
func (f *Fixture) Commit(name, content string) string {
	p := filepath.Join(f.Src, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		f.T.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		f.T.Fatal(err)
	}
	run(f.T, f.Src, "add", "-A")
	run(f.T, f.Src, "commit", "-q", "-m", "update "+name)
	return run(f.T, f.Src, "rev-parse", "HEAD")
}

// Run executes git in the source repository.
func (f *Fixture) Run(args ...string) string { return run(f.T, f.Src, args...) }

func fileURL(p string) string { return "file:///" + strings.TrimPrefix(filepath.ToSlash(p), "/") }

// Capture mirrors the source into the workspace, writes metadata and LFS
// files, writes the manifest and returns the expected state.
func (f *Fixture) Capture(metadata map[string]string, lfs map[string]string) *Captured {
	t := f.T
	ctx := context.Background()
	f.n++
	repo := filepath.Join(f.WS, model.WorkspaceRepoDir)
	if err := f.Git.Mirror(ctx, fileURL(f.Src), repo, gitx.MirrorOptions{}); err != nil && !errors.Is(err, gitx.ErrEmptyRepository) {
		t.Fatal(err)
	}
	md := filepath.Join(f.WS, model.WorkspaceMetadataDir)
	if err := os.RemoveAll(md); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	var arts []model.ArtifactEntry
	for name, content := range metadata {
		rel := model.WorkspaceMetadataDir + "/" + name
		writeFile(t, f.WS, rel, content)
		files[rel] = content
		arts = append(arts, model.ArtifactEntry{Kind: model.ArtifactIssues, Path: rel, Count: strings.Count(content, "\n"), Bytes: int64(len(content))})
	}
	for oid, content := range lfs {
		rel := fmt.Sprintf("%s/objects/%s/%s/%s", model.WorkspaceLFSDir, oid[:2], oid[2:4], oid)
		writeFile(t, f.WS, rel, content)
	}
	// LFS objects accumulate in a workspace; record everything present.
	_ = filepath.WalkDir(filepath.Join(f.WS, model.WorkspaceLFSDir), func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			rel, _ := filepath.Rel(f.WS, p)
			b, _ := os.ReadFile(p) //nolint:gosec // test fixture inside a temp dir
			files[filepath.ToSlash(rel)] = string(b)
		}
		return nil
	})
	refs, err := f.Git.ListRefs(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	head, _ := f.Git.Head(ctx, repo)
	m := &model.UnitManifest{FormatVersion: model.ManifestFormatVersion, Unit: f.Unit, CapturedAt: time.Now().UTC(), ToolVersion: "test",
		Refs: map[string]string{}, HeadRef: head, Artifacts: arts, GitObjectFormat: "sha1"}
	for _, r := range refs {
		m.Refs[r.Name] = r.Target
	}
	sort.Slice(m.Artifacts, func(i, j int) bool { return m.Artifacts[i].Path < m.Artifacts[j].Path })
	if err := model.WriteManifest(f.WS, m); err != nil {
		t.Fatal(err)
	}
	return &Captured{Manifest: m, Refs: m.Refs, Head: head, Files: files}
}

func writeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Request builds a write request for the current workspace.
func (f *Fixture) Request(c *Captured, at time.Time) format.WriteRequest {
	return format.WriteRequest{Workspace: f.WS, Manifest: c.Manifest, Time: at, Tags: map[string]string{model.TagPolicy: "nightly"}}
}

// AssertMaterialized compares a materialized directory with a capture.
func AssertMaterialized(t *testing.T, g gitx.Engine, dir string, want *Captured) {
	t.Helper()
	ctx := context.Background()
	refs, err := g.ListRefs(ctx, filepath.Join(dir, model.WorkspaceRepoDir))
	if err != nil {
		t.Fatalf("listing materialized refs: %v", err)
	}
	got := map[string]string{}
	for _, r := range refs {
		got[r.Name] = r.Target
	}
	if len(got) != len(want.Refs) {
		t.Fatalf("refs: want %v got %v", want.Refs, got)
	}
	for k, v := range want.Refs {
		if got[k] != v {
			t.Fatalf("ref %s: want %s got %s", k, v, got[k])
		}
	}
	if want.Head != "" {
		if h, _ := g.Head(ctx, filepath.Join(dir, model.WorkspaceRepoDir)); h != want.Head {
			t.Fatalf("HEAD: want %s got %s", want.Head, h)
		}
	}
	fsck, err := g.Fsck(ctx, filepath.Join(dir, model.WorkspaceRepoDir))
	if err != nil || !fsck.OK {
		t.Fatalf("fsck of materialized repo: %+v %v", fsck, err)
	}
	for rel, content := range want.Files {
		b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("missing %s: %v", rel, err)
		}
		if string(b) != content {
			t.Fatalf("%s differs: want %q got %q (dir %s)", rel, content, b, dir)
		}
	}
	// No metadata beyond what was captured.
	_ = filepath.WalkDir(filepath.Join(dir, model.WorkspaceMetadataDir), func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			rel, _ := filepath.Rel(dir, p)
			if _, ok := want.Files[filepath.ToSlash(rel)]; !ok {
				t.Fatalf("unexpected metadata file %s", rel)
			}
		}
		return nil
	})
	m, err := model.ReadManifest(dir)
	if err != nil {
		t.Fatalf("manifest: %v", err)
	}
	if m.Unit.Key() != want.Manifest.Unit.Key() {
		t.Fatalf("manifest unit %s", m.Unit.Key())
	}
}

// Keyring returns a passphrase-protected test keyring.
func Keyring(t *testing.T) *keyring.Keyring {
	t.Helper()
	w, err := keyring.NewPassphraseWrapper("example-passphrase-for-tests")
	if err != nil {
		t.Fatal(err)
	}
	k, err := keyring.Create(context.Background(), []keyring.Wrapper{w})
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// Options builds format options for a backend.
func Options(t *testing.T, kind string, b storage.Backend, k *keyring.Keyring, g gitx.Engine) format.Options {
	mode := "none"
	if k != nil {
		mode = "age"
	}
	return format.Options{
		Destination: config.Destination{Name: "test-dest", Format: kind, Encryption: config.Encryption{Mode: mode},
			Compression: config.Compression{Algorithm: "zstd"}, Bundle: config.BundleFormat{FullEvery: 2, FullInterval: config.Duration(24 * time.Hour)}},
		Storage: b, Keyring: k, Git: g, CacheDir: t.TempDir(), TempDir: t.TempDir(), Hostname: "test-host", ToolVersion: "test",
	}
}

// Conformance runs the shared behavioural suite for an object-store format.
func Conformance(t *testing.T, kind string) {
	for _, enc := range []bool{false, true} {
		t.Run(fmt.Sprintf("encrypted=%v", enc), func(t *testing.T) {
			ctx := context.Background()
			fx := NewFixture(t)
			b := memory.New("mem")
			var k *keyring.Keyring
			if enc {
				k = Keyring(t)
			}
			fm, err := format.Open(ctx, Options(t, kind, b, k, fx.Git))
			if err != nil {
				t.Fatal(err)
			}
			defer fm.Close()
			if fm.Kind() != kind {
				t.Fatalf("kind %s", fm.Kind())
			}
			if err := fm.Init(ctx); err != nil {
				t.Fatal(err)
			}

			base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			var caps []*Captured
			var ids []string
			write := func(c *Captured) {
				t.Helper()
				i := len(caps)
				info, err := fm.Write(ctx, fx.Request(c, base.Add(time.Duration(i)*time.Hour)))
				if err != nil {
					t.Fatalf("write %d: %v", i, err)
				}
				if info.UnitKey != fx.Unit.Key() || info.ID == "" || info.Encrypted != enc {
					t.Fatalf("info %d: %+v", i, info)
				}
				caps = append(caps, c)
				ids = append(ids, info.ID)
			}
			// 1: initial
			write(fx.Capture(map[string]string{"issues.jsonl": "{\"n\":1}\n"}, map[string]string{"aa11" + strings.Repeat("0", 60): "lfs-one"}))
			// 2: new branch, tag, more metadata and LFS
			fx.Run("checkout", "-q", "-b", "feature")
			fx.Commit("a.txt", "a\n")
			fx.Run("tag", "-a", "v1", "-m", "v1")
			write(fx.Capture(map[string]string{"issues.jsonl": "{\"n\":1}\n{\"n\":2}\n", "labels.json": "[]"}, map[string]string{"bb22" + strings.Repeat("0", 60): "lfs-two"}))
			// 3: unchanged git (empty incremental), changed metadata
			write(fx.Capture(map[string]string{"issues.jsonl": "{\"n\":3}\n"}, nil))
			// 4: deleted branch, ref moved backwards
			fx.Run("checkout", "-q", "main")
			fx.Run("branch", "-q", "-D", "feature")
			write(fx.Capture(map[string]string{"issues.jsonl": "{\"n\":4}\n"}, nil))
			// 5: new commits after a full rollover
			fx.Commit("b.txt", "b\n")
			write(fx.Capture(map[string]string{"issues.jsonl": "{\"n\":5}\n"}, nil))

			list, err := fm.List(ctx, model.SnapshotFilter{UnitKey: fx.Unit.Key()})
			if err != nil {
				t.Fatal(err)
			}
			if len(list) != len(caps) {
				t.Fatalf("list: %d snapshots", len(list))
			}
			for i := 1; i < len(list); i++ {
				if list[i].Time.Before(list[i-1].Time) {
					t.Fatal("list not sorted by time")
				}
			}
			if l, _ := fm.List(ctx, model.SnapshotFilter{Before: base.Add(90 * time.Minute)}); len(l) != 2 {
				t.Fatalf("time filter: %d", len(l))
			}
			if enc {
				for _, key := range b.Keys() {
					if strings.HasSuffix(key, "snapshot.json") {
						rc, _ := b.Get(ctx, key)
						var sb strings.Builder
						buf := make([]byte, 4096)
						for {
							n, err := rc.Read(buf)
							sb.Write(buf[:n])
							if err != nil {
								break
							}
						}
						rc.Close()
						if strings.Contains(sb.String(), caps[0].Refs["refs/heads/main"]) {
							t.Fatalf("encrypted snapshot.json leaks refs: %s", key)
						}
					}
				}
			}

			for i, id := range ids {
				dir := filepath.Join(t.TempDir(), "restore")
				if err := fm.Materialize(ctx, id, dir, nil); err != nil {
					t.Fatalf("materialize %d: %v", i, err)
				}
				AssertMaterialized(t, fx.Git, dir, caps[i])
				got, err := fm.Get(ctx, id)
				if err != nil || got.ID != id {
					t.Fatalf("get %s: %v", id, err)
				}
			}
			// Git-only materialization skips metadata.
			dir := filepath.Join(t.TempDir(), "gitonly")
			if err := fm.Materialize(ctx, ids[1], dir, model.NewArtifactSet(model.ArtifactGit)); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(dir, model.WorkspaceMetadataDir)); err == nil {
				t.Fatal("metadata restored although only git was requested")
			}
			if err := fm.Materialize(ctx, ids[1], dir, nil); err == nil {
				t.Fatal("materialize into non-empty dir must fail")
			}
			if err := fm.Materialize(ctx, "20990101T000000Z-deadbeef", filepath.Join(t.TempDir(), "x"), nil); !errors.Is(err, format.ErrSnapshotNotFound) {
				t.Fatalf("missing snapshot: %v", err)
			}

			rep, err := fm.Verify(ctx, format.VerifyOptions{ReadDataPercent: 100})
			if err != nil {
				t.Fatal(err)
			}
			if !rep.OK() || rep.Snapshots != len(caps) {
				t.Fatalf("verify clean: %+v", rep)
			}

			// Legal hold blocks deletion (newest snapshot: never a base).
			last := len(ids) - 1
			if err := fm.SetLegalHold(ctx, ids[last], true); err != nil {
				t.Fatal(err)
			}
			if err := fm.Delete(ctx, ids[last]); !errors.Is(err, format.ErrLocked) {
				t.Fatalf("delete held snapshot: %v", err)
			}
			if info, _ := fm.Get(ctx, ids[last]); !info.LegalHold {
				t.Fatal("legal hold not reported")
			}
			if err := fm.SetLegalHold(ctx, ids[last], false); err != nil {
				t.Fatal(err)
			}
			if err := fm.Delete(ctx, ids[last]); err != nil {
				t.Fatalf("delete after release: %v", err)
			}
			if _, err := fm.Get(ctx, ids[last]); !errors.Is(err, format.ErrSnapshotNotFound) {
				t.Fatalf("deleted snapshot still present: %v", err)
			}
			// Remaining snapshots still restore.
			dir = filepath.Join(t.TempDir(), "after-delete")
			if err := fm.Materialize(ctx, ids[2], dir, nil); err != nil {
				t.Fatal(err)
			}
			AssertMaterialized(t, fx.Git, dir, caps[2])

			// Retention lock.
			c5 := fx.Capture(map[string]string{"issues.jsonl": "{\"n\":6}\n"}, nil)
			req := fx.Request(c5, base.Add(10*time.Hour))
			req.RetainUntil = time.Now().Add(time.Hour)
			req.Retention = storage.RetentionGovernance
			info, err := fm.Write(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			if err := fm.Delete(ctx, info.ID); !errors.Is(err, format.ErrLocked) {
				t.Fatalf("delete retained snapshot: %v", err)
			}
			if err := fm.ExtendRetention(ctx, info.ID, time.Now().Add(2*time.Hour)); err != nil {
				t.Fatal(err)
			}

			// Corruption is detected by verify.
			corrupted := false
			for _, key := range b.Keys() {
				if strings.Contains(key, ids[2]) && !strings.HasSuffix(key, ".json") {
					corrupted = b.Corrupt(key)
					break
				}
			}
			if !corrupted {
				t.Fatal("nothing to corrupt")
			}
			rep, err = fm.Verify(ctx, format.VerifyOptions{ReadDataPercent: 100})
			if err != nil {
				t.Fatal(err)
			}
			if rep.OK() {
				t.Fatal("verify did not detect corruption")
			}
			// A missing object is detected even without reading data.
			for _, key := range b.Keys() {
				if strings.Contains(key, ids[1]) && !strings.HasSuffix(key, ".json") {
					b.Remove(key)
					break
				}
			}
			rep, err = fm.Verify(ctx, format.VerifyOptions{ReadDataPercent: 0, Filter: model.SnapshotFilter{UnitKey: fx.Unit.Key()}})
			if err != nil {
				t.Fatal(err)
			}
			if rep.OK() {
				t.Fatal("verify did not detect missing object")
			}
			if err := fm.Maintenance(ctx, true); err != nil {
				t.Fatal(err)
			}
		})
	}
}
