package bundle_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bogware/bilge-pump/internal/format"
	"github.com/bogware/bilge-pump/internal/storage/memory"

	"github.com/bogware/bilge-pump/internal/format/bundle"
	"github.com/bogware/bilge-pump/internal/format/internal/formattest"
)

func TestConformance(t *testing.T) { formattest.Conformance(t, bundle.Kind) }

func TestFullWithDependentsCannotBeDeleted(t *testing.T) {
	ctx := context.Background()
	fx := formattest.NewFixture(t)
	b := memory.New("mem")
	fm, err := format.Open(ctx, formattest.Options(t, bundle.Kind, b, nil, fx.Git))
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	full, err := fm.Write(ctx, fx.Request(fx.Capture(nil, nil), base))
	if err != nil {
		t.Fatal(err)
	}
	fx.Commit("x.txt", "x\n")
	diff, err := fm.Write(ctx, fx.Request(fx.Capture(nil, nil), base.Add(time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	if diff.Parent != full.ID {
		t.Fatalf("expected differential on %s, got parent %q", full.ID, diff.Parent)
	}
	if err := fm.Delete(ctx, full.ID); !errors.Is(err, format.ErrLocked) {
		t.Fatalf("expected ErrLocked, got %v", err)
	}
	if err := fm.Delete(ctx, diff.ID); err != nil {
		t.Fatal(err)
	}
	if err := fm.Delete(ctx, full.ID); err != nil {
		t.Fatal(err)
	}
	if keys := b.Keys(); len(keys) != 0 {
		t.Fatalf("leftover objects: %v", keys)
	}
}

func TestTamper(t *testing.T) { formattest.Tamper(t, bundle.Kind) }

// A tampered metadata or LFS archive must not place files outside its own
// directory, such as repository hooks or configuration git would run.
func TestTarObjectsCannotWriteOutsideTheirDirectory(t *testing.T) {
	ctx := context.Background()
	fx := formattest.NewFixture(t)
	b := memory.New("mem")
	fm := formattest.Reopen(t, bundle.Kind, b, nil, fx.Git)
	c := fx.Capture(map[string]string{"issues.jsonl": "{}\n"}, map[string]string{"dd44" + strings.Repeat("0", 60): "lfs"})
	info, err := fm.Write(ctx, fx.Request(c, time.Now()))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"metadata.tar", "lfs.tar"} {
		for _, evil := range []string{"repo.git/config", "repo.git/hooks/pre-push"} {
			t.Run(name+"/"+evil, func(t *testing.T) {
				key, d := formattest.ReadDoc(t, b, info.ID)
				obj := d.Object(t, name)
				top := strings.TrimSuffix(name, ".tar")
				payload := formattest.Tar(t, formattest.TarEntry{Name: top + "/x", Body: "x"},
					formattest.TarEntry{Name: evil, Body: "[core]\n\tfsmonitor = /tmp/evil\n"})
				formattest.ReplaceObject(t, b, obj, formattest.Zstd(t, payload), "zstd")
				formattest.WriteDoc(t, b, key, d)
				dir := filepath.Join(t.TempDir(), "r")
				if err := formattest.Reopen(t, bundle.Kind, b, nil, fx.Git).Materialize(ctx, info.ID, dir, nil); err == nil {
					t.Fatal("restore of a tampered archive succeeded")
				}
				got, _ := os.ReadFile(filepath.Join(dir, filepath.FromSlash(evil)))
				if strings.Contains(string(got), "evil") {
					t.Fatalf("%s written from the archive", evil)
				}
			})
		}
	}
}
