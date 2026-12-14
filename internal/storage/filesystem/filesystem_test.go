package filesystem

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/storage"
	"github.com/bogware/bilge-pump/internal/storage/storagetest"
)

func newTestBackend(t *testing.T) storage.Backend {
	t.Helper()
	b, err := storage.Open(context.Background(), "fs-test", config.Storage{
		Type:       "filesystem",
		Prefix:     "nested/prefix",
		Filesystem: &config.FilesystemStorage{Path: t.TempDir()},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestConformance(t *testing.T) {
	storagetest.Run(t, newTestBackend)
}

func TestImmutable(t *testing.T) {
	storagetest.RunImmutable(t, newTestBackend, 2*time.Second)
}

func TestConformanceNoFsyncReadOnly(t *testing.T) {
	storagetest.Run(t, func(t *testing.T) storage.Backend {
		b, err := New("fs-ro", "", config.FilesystemStorage{Path: t.TempDir(), Fsync: config.Bool(false), ReadOnlyFiles: true})
		if err != nil {
			t.Fatal(err)
		}
		return b
	})
}

func TestLayoutIsPortableAndHidesInternals(t *testing.T) {
	dir := t.TempDir()
	b, err := New("fs", "pre", config.FilesystemStorage{Path: dir})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := b.Put(ctx, "a/x:y*z", strings.NewReader("1"), 1, storage.PutOptions{Metadata: map[string]string{"k": "v"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "pre", "a", "x%3Ay%2Az")); err != nil {
		t.Fatalf("expected escaped file name on disk: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "pre", ".bilge-pump-meta")); err != nil {
		t.Fatalf("expected sidecar dir: %v", err)
	}
	var keys []string
	_ = b.List(ctx, "", func(oi storage.ObjectInfo) error { keys = append(keys, oi.Key); return nil })
	if len(keys) != 1 || keys[0] != "a/x:y*z" {
		t.Fatalf("List = %v", keys)
	}
}

func TestComplianceCannotBeShortened(t *testing.T) {
	b, err := New("fs", "", config.FilesystemStorage{Path: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	until := time.Now().Add(time.Hour)
	if err := b.Put(ctx, "k", strings.NewReader("x"), 1, storage.PutOptions{Retention: storage.RetentionCompliance, RetainUntil: until}); err != nil {
		t.Fatal(err)
	}
	if err := b.SetRetention(ctx, "k", storage.RetentionCompliance, until.Add(-time.Minute)); !errors.Is(err, storage.ErrImmutable) {
		t.Fatalf("shorten compliance: %v", err)
	}
	if err := b.SetRetention(ctx, "k", storage.RetentionGovernance, until.Add(time.Hour)); !errors.Is(err, storage.ErrImmutable) {
		t.Fatalf("downgrade compliance: %v", err)
	}
	if err := b.SetRetention(ctx, "k", storage.RetentionCompliance, until.Add(time.Hour)); err != nil {
		t.Fatalf("extend compliance: %v", err)
	}
	if err := b.Put(ctx, "k", strings.NewReader("y"), 1, storage.PutOptions{}); !errors.Is(err, storage.ErrImmutable) {
		t.Fatalf("overwrite locked: %v", err)
	}
	// Advance the clock beyond the lock.
	b.now = func() time.Time { return until.Add(3 * time.Hour) }
	if err := b.Delete(ctx, "k"); err != nil {
		t.Fatalf("delete after expiry: %v", err)
	}
}

// TestSweepsStaleTempFiles: a writer killed mid-upload leaves its partial
// temp file behind; opening the backend later removes old ones and keeps
// recent ones (possibly in use by a concurrent writer).
func TestSweepsStaleTempFiles(t *testing.T) {
	dir := t.TempDir()
	cfg := config.FilesystemStorage{Path: dir}
	b, err := New("fs", "", cfg)
	if err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(b.Root(), ".bilge-pump-tmp")
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	stale, fresh := filepath.Join(tmp, "stale"), filepath.Join(tmp, "fresh")
	for _, p := range []string{stale, fresh} {
		if err := os.WriteFile(p, []byte("partial"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := New("fs", "", cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stale temp file not removed: %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Errorf("recent temp file removed: %v", err)
	}
}
