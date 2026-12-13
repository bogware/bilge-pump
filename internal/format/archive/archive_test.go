package archive_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bogware/bilge-pump/internal/storage/memory"

	"github.com/bogware/bilge-pump/internal/format/archive"
	"github.com/bogware/bilge-pump/internal/format/internal/formattest"
)

func TestConformance(t *testing.T) { formattest.Conformance(t, archive.Kind) }

func TestTamper(t *testing.T) { formattest.Tamper(t, archive.Kind) }

// Repository hooks and configuration in an archive are never restored: a
// tampered archive could otherwise make git run programs.
func TestMaterializeDropsHooksAndConfig(t *testing.T) {
	ctx := context.Background()
	fx := formattest.NewFixture(t)
	b := memory.New("mem")
	fm := formattest.Reopen(t, archive.Kind, b, nil, fx.Git)
	c := fx.Capture(nil, nil)
	repo := filepath.Join(fx.WS, "repo.git")
	for rel, body := range map[string]string{
		"hooks/pre-push":          "#!/bin/sh\necho pwned\n",
		"config":                  "[core]\n\tbare = true\n\tfsmonitor = /tmp/evil\n",
		"objects/info/alternates": "/srv/other.git/objects\n",
		"commondir":               "/srv/other.git\n",
	} {
		p := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	info, err := fm.Write(ctx, fx.Request(c, time.Now()))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "r")
	if err := formattest.Reopen(t, archive.Kind, b, nil, fx.Git).Materialize(ctx, info.ID, dir, nil); err != nil {
		t.Fatal(err)
	}
	formattest.AssertMaterialized(t, fx.Git, dir, c)
	got := filepath.Join(dir, "repo.git")
	for _, rel := range []string{"hooks", "objects/info/alternates", "commondir"} {
		if _, err := os.Stat(filepath.Join(got, filepath.FromSlash(rel))); err == nil {
			t.Fatalf("%s restored from the archive", rel)
		}
	}
	if b, err := os.ReadFile(filepath.Join(got, "config")); err != nil || strings.Contains(string(b), "fsmonitor") {
		t.Fatalf("configuration restored from the archive: %q %v", b, err)
	}
}
