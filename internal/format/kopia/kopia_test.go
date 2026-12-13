package kopia

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/crypto/keyring"
	bformat "github.com/bogware/bilge-pump/internal/format"
	"github.com/bogware/bilge-pump/internal/model"
)

const testPassphrase = "example-passphrase-for-tests"

// tempDir returns a temp dir whose cleanup also handles read-only files
// (git object files) on Windows.
func tempDir(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	t.Cleanup(func() { makeWritable(d) })
	return d
}

func makeWritable(root string) {
	_ = filepath.WalkDir(root, func(p string, _ fs.DirEntry, err error) error {
		if err == nil {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
}

func testKeyring(t *testing.T) (*keyring.Keyring, keyring.File) {
	t.Helper()
	w, err := keyring.NewPassphraseWrapper(testPassphrase)
	if err != nil {
		t.Fatal(err)
	}
	w.WorkFactor = 10
	k, err := keyring.Create(context.Background(), []keyring.Wrapper{w})
	if err != nil {
		t.Fatal(err)
	}
	return k, k.File()
}

func unlock(t *testing.T, f keyring.File) *keyring.Keyring {
	t.Helper()
	w, err := keyring.NewPassphraseWrapper(testPassphrase)
	if err != nil {
		t.Fatal(err)
	}
	k, err := keyring.Unlock(context.Background(), f, []keyring.Wrapper{w})
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func destination(repoDir string, encrypted bool) config.Destination {
	d := config.Destination{
		Name:        "local-test",
		Format:      Kind,
		Storage:     config.Storage{Type: "filesystem", Prefix: "team/backups", Filesystem: &config.FilesystemStorage{Path: repoDir}},
		Compression: config.Compression{Algorithm: "zstd"},
		Encryption:  config.Encryption{Mode: "none"},
	}
	if encrypted {
		d.Encryption = config.Encryption{Mode: "age", Wrappers: []config.KeyWrapper{{Type: "passphrase", Passphrase: "env:UNUSED"}}}
	}
	return d
}

func open(t *testing.T, repoDir string, k *keyring.Keyring) bformat.Format {
	t.Helper()
	opts := bformat.Options{
		Destination: destination(repoDir, k != nil),
		Keyring:     k,
		CacheDir:    tempDir(t),
		TempDir:     tempDir(t),
		Logger:      slog.New(slog.DiscardHandler),
		Hostname:    "test-host",
		ToolVersion: "test",
	}
	f, err := bformat.Open(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	if err := f.Init(context.Background()); err != nil {
		t.Fatalf("init: %v", err)
	}
	return f
}

func unit(name string) model.Unit {
	return model.Unit{Type: model.UnitRepo, Provider: "github", Source: "gh", Host: "github.com", Owner: "example-org", Name: name}
}

func haveGit() bool {
	_, err := exec.LookPath("git")
	return err == nil
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Example User", "GIT_AUTHOR_EMAIL=user@example.com",
		"GIT_COMMITTER_NAME=Example User", "GIT_COMMITTER_EMAIL=user@example.com",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// makeWorkspace builds a synthetic unit workspace.
func makeWorkspace(t *testing.T, u model.Unit) string {
	t.Helper()
	ws := tempDir(t)
	m := &model.UnitManifest{Unit: u, CapturedAt: time.Now().UTC(), ToolVersion: "test"}
	if haveGit() {
		src := tempDir(t)
		git(t, src, "init", "-q", "-b", "main")
		if err := os.WriteFile(filepath.Join(src, "README.md"), []byte("# widgets\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		git(t, src, "add", ".")
		git(t, src, "commit", "-q", "-m", "initial")
		git(t, ws, "clone", "-q", "--mirror", src, model.WorkspaceRepoDir)
		m.Refs = map[string]string{"refs/heads/main": git(t, src, "rev-parse", "HEAD")}
		m.Artifacts = append(m.Artifacts, model.ArtifactEntry{Kind: model.ArtifactGit, Path: model.WorkspaceRepoDir})
	} else {
		mustWrite(t, filepath.Join(ws, model.WorkspaceRepoDir, "HEAD"), "ref: refs/heads/main\n")
		m.Artifacts = append(m.Artifacts, model.ArtifactEntry{Kind: model.ArtifactGit, Path: model.WorkspaceRepoDir})
	}
	mustWrite(t, filepath.Join(ws, "metadata", "issues.jsonl"), `{"number":1,"title":"Example issue"}`+"\n")
	mustWrite(t, filepath.Join(ws, "lfs", "objects", "ab", "cd", "abcd1234"), strings.Repeat("lfs-object-data ", 1000))
	m.Artifacts = append(m.Artifacts,
		model.ArtifactEntry{Kind: model.ArtifactIssues, Path: "metadata/issues.jsonl", Count: 1},
		model.ArtifactEntry{Kind: model.ArtifactLFS, Path: "lfs", Count: 1})
	if err := model.WriteManifest(ws, m); err != nil {
		t.Fatal(err)
	}
	return ws
}

func mustWrite(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

// treeHash maps relative file paths to content digests.
func treeHash(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		// Restores regenerate the repository configuration and drop hooks.
		if rel == "repo.git/config" || strings.HasPrefix(rel, "repo.git/hooks/") {
			return nil
		}
		sum := sha256.Sum256(b)
		out[rel] = hex.EncodeToString(sum[:])
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func compareTrees(t *testing.T, want, got map[string]string) {
	t.Helper()
	for p, h := range want {
		if got[p] != h {
			t.Errorf("file %s: content mismatch or missing", p)
		}
	}
	for p := range got {
		if _, ok := want[p]; !ok {
			t.Errorf("unexpected file %s", p)
		}
	}
}

func write(t *testing.T, f bformat.Format, ws string, tm time.Time, tags map[string]string) model.SnapshotInfo {
	t.Helper()
	m, err := model.ReadManifest(ws)
	if err != nil {
		t.Fatal(err)
	}
	var uploaded int64
	info, err := f.Write(context.Background(), bformat.WriteRequest{
		Workspace: ws, Manifest: m, Tags: tags, Time: tm,
		Progress: func(n int64) { uploaded += n },
	})
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	return info
}

func TestRoundTripEncrypted(t *testing.T) {
	ctx := context.Background()
	repoDir := tempDir(t)
	k, kf := testKeyring(t)
	f := open(t, repoDir, k)

	if _, err := os.Stat(filepath.Join(repoDir, "team", "backups", "kopia", "kopia.repository.f")); err != nil {
		t.Fatalf("kopia repository not created under prefix/kopia: %v", err)
	}

	u := unit("widgets")
	ws := makeWorkspace(t, u)
	before := treeHash(t, ws)
	t1 := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	s1 := write(t, f, ws, t1, map[string]string{model.TagRun: "run-1", model.TagPolicy: "nightly"})

	if s1.ID == "" || s1.UnitKey != u.Key() || !s1.Encrypted || !s1.Time.Equal(t1) || s1.Size <= 0 {
		t.Fatalf("unexpected info: %+v", s1)
	}
	if s1.ArtifactCounts[model.ArtifactIssues] != 1 || s1.RunID() != "run-1" {
		t.Fatalf("summary not preserved: %+v", s1)
	}

	// Second snapshot of the same unit after a change.
	mustWrite(t, filepath.Join(ws, "metadata", "pull_requests.jsonl"), `{"number":2}`+"\n")
	s2 := write(t, f, ws, t1.Add(time.Hour), map[string]string{model.TagRun: "run-2"})
	other := makeWorkspace(t, unit("gadgets"))
	s3 := write(t, f, other, t1.Add(2*time.Hour), map[string]string{model.TagRun: "run-2"})

	all, err := f.List(ctx, model.SnapshotFilter{})
	if err != nil || len(all) != 3 {
		t.Fatalf("list all: %d %v", len(all), err)
	}
	byUnit, err := f.List(ctx, model.SnapshotFilter{UnitKey: u.Key()})
	if err != nil || len(byUnit) != 2 || byUnit[0].ID != s1.ID || byUnit[1].ID != s2.ID {
		t.Fatalf("list by unit: %+v %v", byUnit, err)
	}
	byTag, _ := f.List(ctx, model.SnapshotFilter{Tags: map[string]string{model.TagRun: "run-2"}})
	if len(byTag) != 2 {
		t.Fatalf("list by tag: %d", len(byTag))
	}
	before2, _ := f.List(ctx, model.SnapshotFilter{Before: t1.Add(30 * time.Minute)})
	if len(before2) != 1 || before2[0].ID != s1.ID {
		t.Fatalf("list before: %+v", before2)
	}
	got, err := f.Get(ctx, s3.ID)
	if err != nil || got.UnitKey != unit("gadgets").Key() {
		t.Fatalf("get: %+v %v", got, err)
	}
	if _, err := f.Get(ctx, "kdeadbeefdeadbeefdeadbeefdeadbeef"); !errors.Is(err, bformat.ErrSnapshotNotFound) {
		t.Fatalf("get missing: %v", err)
	}

	// Materialize the first snapshot and compare byte for byte.
	out := filepath.Join(tempDir(t), "restore")
	if err := f.Materialize(ctx, s1.ID, out, nil); err != nil {
		t.Fatalf("materialize: %v", err)
	}
	compareTrees(t, before, treeHash(t, out))
	if haveGit() {
		git(t, filepath.Join(out, model.WorkspaceRepoDir), "fsck", "--full")
	}
	// Non-empty target is refused.
	if err := f.Materialize(ctx, s1.ID, out, nil); err == nil {
		t.Fatal("expected error materializing into non-empty dir")
	}

	// Kinds filter: metadata only.
	partial := filepath.Join(tempDir(t), "partial")
	if err := f.Materialize(ctx, s2.ID, partial, model.NewArtifactSet(model.ArtifactIssues)); err != nil {
		t.Fatalf("partial materialize: %v", err)
	}
	if _, err := os.Stat(filepath.Join(partial, model.WorkspaceRepoDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("repo.git should be skipped")
	}
	if _, err := os.Stat(filepath.Join(partial, model.WorkspaceLFSDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("lfs should be skipped")
	}
	for _, p := range []string{model.WorkspaceManifest, "metadata/pull_requests.jsonl"} {
		if _, err := os.Stat(filepath.Join(partial, p)); err != nil {
			t.Fatalf("%s missing: %v", p, err)
		}
	}

	// Verify everything with a full read.
	rep, err := f.Verify(ctx, bformat.VerifyOptions{ReadDataPercent: 100})
	if err != nil || !rep.OK() || rep.Snapshots != 3 || rep.Objects == 0 {
		t.Fatalf("verify: %+v %v", rep, err)
	}

	// Legal hold blocks deletion until released.
	if err := f.SetLegalHold(ctx, s1.ID, true); err != nil {
		t.Fatal(err)
	}
	if info, _ := f.Get(ctx, s1.ID); !info.LegalHold {
		t.Fatal("legal hold not recorded")
	}
	if err := f.Delete(ctx, s1.ID); !errors.Is(err, bformat.ErrLocked) {
		t.Fatalf("delete under hold: %v", err)
	}
	if err := f.SetLegalHold(ctx, s1.ID, false); err != nil {
		t.Fatal(err)
	}
	// Retain-until in the future also blocks deletion.
	if err := f.ExtendRetention(ctx, s3.ID, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := f.Delete(ctx, s3.ID); !errors.Is(err, bformat.ErrLocked) {
		t.Fatalf("delete under retention: %v", err)
	}
	if err := f.Delete(ctx, s1.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if rest, _ := f.List(ctx, model.SnapshotFilter{}); len(rest) != 2 {
		t.Fatalf("after delete: %d", len(rest))
	}

	if err := f.Maintenance(ctx, false); err != nil {
		t.Fatalf("quick maintenance: %v", err)
	}
	if err := f.Maintenance(ctx, true); err != nil {
		t.Fatalf("full maintenance: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	// A new instance (fresh cache) with the unlocked keyring sees the same data.
	f2 := open(t, repoDir, unlock(t, kf))
	list, err := f2.List(ctx, model.SnapshotFilter{})
	if err != nil || len(list) != 2 {
		t.Fatalf("reopen list: %d %v", len(list), err)
	}
	out2 := filepath.Join(tempDir(t), "restore2")
	if err := f2.Materialize(ctx, s2.ID, out2, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(out2, "metadata", "pull_requests.jsonl")); err != nil {
		t.Fatal(err)
	}

	// No credentials left behind in the cache dir.
	assertNoConfigFiles(t, filepath.Dir(filepath.Dir(out2)))
}

func assertNoConfigFiles(t *testing.T, root string) {
	t.Helper()
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, ".config") {
			t.Errorf("leftover kopia config file %s", p)
		}
		return nil
	})
}

func TestWrongKeyringFails(t *testing.T) {
	repoDir := tempDir(t)
	k, _ := testKeyring(t)
	f := open(t, repoDir, k)
	_ = f.Close()

	other, _ := testKeyring(t)
	f2, err := bformat.Open(context.Background(), bformat.Options{
		Destination: destination(repoDir, true), Keyring: other,
		CacheDir: tempDir(t), Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer f2.Close()
	if err := f2.Init(context.Background()); err == nil || !strings.Contains(err.Error(), "password") {
		t.Fatalf("expected password mismatch, got %v", err)
	}
}

func TestEncryptionNone(t *testing.T) {
	ctx := context.Background()
	repoDir := tempDir(t)
	f := open(t, repoDir, nil)
	ws := makeWorkspace(t, unit("plain"))
	want := treeHash(t, ws)
	s := write(t, f, ws, time.Time{}, nil)
	if s.Encrypted {
		t.Fatal("snapshot should not be marked encrypted")
	}
	out := filepath.Join(tempDir(t), "out")
	if err := f.Materialize(ctx, s.ID, out, nil); err != nil {
		t.Fatal(err)
	}
	compareTrees(t, want, treeHash(t, out))
}

func TestEncryptedWithoutKeyringRejected(t *testing.T) {
	f, err := bformat.Open(context.Background(), bformat.Options{
		Destination: destination(tempDir(t), true), CacheDir: tempDir(t), Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Init(context.Background()); err == nil {
		t.Fatal("expected error for encrypted destination without keyring")
	}
}

func TestImmutabilityUnsupportedOnFilesystem(t *testing.T) {
	d := destination(tempDir(t), false)
	d.Immutability = config.Immutability{Mode: "compliance", Period: config.Duration(24 * time.Hour)}
	f, err := bformat.Open(context.Background(), bformat.Options{Destination: d, CacheDir: tempDir(t), Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Init(context.Background()); err == nil || !strings.Contains(err.Error(), "immutability") {
		t.Fatalf("expected immutability error, got %v", err)
	}
}

func TestStorageMapping(t *testing.T) {
	if got := joinPrefix(""); got != "kopia/" {
		t.Errorf("joinPrefix empty = %q", got)
	}
	if got := joinPrefix("/a/b/"); got != "a/b/kopia/" {
		t.Errorf("joinPrefix = %q", got)
	}
	if got := s3Endpoint(&config.S3Storage{Endpoint: "https://minio.example.com:9000"}); got != "minio.example.com:9000" {
		t.Errorf("s3Endpoint = %q", got)
	}
	if got := azureDomain(&config.AzureStorage{AccountName: "acct", Endpoint: "https://acct.blob.core.usgovcloudapi.net"}); got != "blob.core.usgovcloudapi.net" {
		t.Errorf("azureDomain = %q", got)
	}
	if got := azureDomain(&config.AzureStorage{Auth: config.AzureAuth{Cloud: "AzureChina"}}); got != "blob.core.chinacloudapi.cn" {
		t.Errorf("azureDomain cloud = %q", got)
	}
	for _, c := range []struct {
		in   config.Compression
		want string
	}{
		{config.Compression{Algorithm: "zstd"}, "zstd"},
		{config.Compression{Algorithm: "zstd", Level: 1}, "zstd-fastest"},
		{config.Compression{Algorithm: "gzip", Level: 9}, "gzip-best-compression"},
		{config.Compression{Algorithm: "s2"}, "s2-default"},
		{config.Compression{Algorithm: "none"}, "none"},
	} {
		got, err := compressorName(c.in)
		if err != nil || string(got) != c.want {
			t.Errorf("compressorName(%+v) = %q, %v", c.in, got, err)
		}
	}
	if _, err := compressorName(config.Compression{Algorithm: "lzma"}); err == nil {
		t.Error("expected error for unknown compressor")
	}
	_, err := openStorage(context.Background(), config.Destination{Storage: config.Storage{Type: "azure", Azure: &config.AzureStorage{AccountName: "a", Container: "c", Auth: config.AzureAuth{Method: "managed-identity"}}}}, nil, false)
	if err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Errorf("expected unsupported azure auth error, got %v", err)
	}
}

// TestRecreatedRepositorySharedCache covers a destination that is wiped and
// re-created with a new keyring while the per-destination cache directory
// (keyed by destination name) still holds the previous repository's format
// blob. Kopia caches that blob for 15 minutes; using it made Init fail with
// a misleading "password does not match" error.
func TestRecreatedRepositorySharedCache(t *testing.T) {
	cacheDir := tempDir(t)
	openWith := func(repoDir string, k *keyring.Keyring) error {
		f, err := bformat.Open(context.Background(), bformat.Options{
			Destination: destination(repoDir, true), Keyring: k,
			CacheDir: cacheDir, TempDir: tempDir(t), Logger: slog.New(slog.DiscardHandler),
		})
		if err != nil {
			return err
		}
		defer f.Close()
		return f.Init(context.Background())
	}
	// A new keyring is refused until the operator removes the host's
	// record of the old one (see format.CheckKeyringTrust).
	forget := func() {
		if err := os.Remove(filepath.Join(cacheDir, bformat.KeyringTrustFile)); err != nil {
			t.Fatal(err)
		}
	}
	k1, _ := testKeyring(t)
	if err := openWith(tempDir(t), k1); err != nil {
		t.Fatalf("first repository: %v", err)
	}
	k2, _ := testKeyring(t)
	if err := openWith(tempDir(t), k2); err == nil || !errors.Is(err, keyring.ErrTampered) {
		t.Fatalf("replaced keyring accepted: %v", err)
	}
	forget()
	if err := openWith(tempDir(t), k2); err != nil {
		t.Fatalf("re-created repository with the same cache dir: %v", err)
	}
	forget()
	if err := openWith(tempDir(t), k1); err != nil {
		t.Fatalf("third repository with the same cache dir: %v", err)
	}
}

func TestMaterializeSanitizesRepository(t *testing.T) {
	if !haveGit() {
		t.Skip("git required")
	}
	ctx := context.Background()
	f := open(t, tempDir(t), nil)
	ws := makeWorkspace(t, unit("hooked"))
	repo := filepath.Join(ws, model.WorkspaceRepoDir)
	mustWrite(t, filepath.Join(repo, "hooks", "pre-push"), "#!/bin/sh\necho pwned\n")
	mustWrite(t, filepath.Join(repo, "config"), "[core]\n\tbare = true\n\tfsmonitor = /tmp/evil\n")
	mustWrite(t, filepath.Join(repo, "objects", "info", "alternates"), "/srv/other.git/objects\n")
	s := write(t, f, ws, time.Time{}, nil)
	out := filepath.Join(tempDir(t), "out")
	if err := f.Materialize(ctx, s.ID, out, nil); err != nil {
		t.Fatal(err)
	}
	got := filepath.Join(out, model.WorkspaceRepoDir)
	if _, err := os.Stat(filepath.Join(got, "hooks")); err == nil {
		t.Fatal("hooks restored from the snapshot")
	}
	if _, err := os.Stat(filepath.Join(got, "objects", "info", "alternates")); err == nil {
		t.Fatal("alternates restored from the snapshot")
	}
	if b, err := os.ReadFile(filepath.Join(got, "config")); err != nil || strings.Contains(string(b), "fsmonitor") {
		t.Fatalf("config not regenerated: %q %v", b, err)
	}
}

// TestCorruptionNotMaskedByCache: once a snapshot has been read (restore or
// deep verify), a corrupted data pack in storage must still be detected by
// Verify with data reads and must make a new restore fail, instead of both
// being served from the local cache.
func TestCorruptionNotMaskedByCache(t *testing.T) {
	ctx := context.Background()
	repoDir := tempDir(t)
	k, _ := testKeyring(t)
	f := open(t, repoDir, k)
	s := write(t, f, makeWorkspace(t, unit("widgets")), time.Now().UTC(), nil)

	if err := f.Materialize(ctx, s.ID, filepath.Join(tempDir(t), "warm"), nil); err != nil {
		t.Fatalf("materialize: %v", err)
	}
	if rep, err := f.Verify(ctx, bformat.VerifyOptions{ReadDataPercent: 100}); err != nil || len(rep.Errors) > 0 {
		t.Fatalf("verify before corruption: %+v %v", rep, err)
	}

	// Flip a byte in the middle of every data pack blob ("p" prefix).
	var packs int
	root := filepath.Join(repoDir, "team", "backups", "kopia", "p")
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil || len(data) == 0 {
			return err
		}
		data[len(data)/2] ^= 0xFF
		_ = os.Chmod(p, 0o600)
		if werr := os.WriteFile(p, data, 0o600); werr != nil {
			t.Fatal(werr)
		}
		packs++
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if packs == 0 {
		t.Fatal("no data pack blobs found to corrupt")
	}

	rep, err := f.Verify(ctx, bformat.VerifyOptions{ReadDataPercent: 100})
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if len(rep.Errors) == 0 {
		t.Fatalf("verify did not detect %d corrupted pack blob(s): %+v", packs, rep)
	}
	if err := f.Materialize(ctx, s.ID, filepath.Join(tempDir(t), "again"), nil); err == nil {
		t.Fatal("materialize succeeded from the local cache despite corrupted pack blobs")
	}
}
