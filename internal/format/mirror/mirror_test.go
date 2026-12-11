package mirror_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bogware/bilge-pump/internal/format"
	"github.com/bogware/bilge-pump/internal/storage"
	"github.com/bogware/bilge-pump/internal/storage/memory"

	"github.com/bogware/bilge-pump/internal/format/internal/formattest"
	"github.com/bogware/bilge-pump/internal/format/mirror"
)

func TestConformance(t *testing.T) { formattest.Conformance(t, mirror.Kind) }

func TestMaintenanceSweepsUnreferencedFiles(t *testing.T) {
	ctx := context.Background()
	fx := formattest.NewFixture(t)
	b := memory.New("mem")
	b.Now = func() time.Time { return time.Now().Add(-48 * time.Hour) } // age uploads past the sweep grace period
	fm, err := format.Open(ctx, formattest.Options(t, mirror.Kind, b, nil, fx.Git))
	if err != nil {
		t.Fatal(err)
	}
	oid := "cc33" + strings.Repeat("0", 60)
	c1 := fx.Capture(nil, map[string]string{oid: "lfs-gone-later"})
	s1, err := fm.Write(ctx, fx.Request(c1, time.Now().Add(-2*time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(fx.WS, "lfs")); err != nil {
		t.Fatal(err)
	}
	fx.Commit("more.txt", "more\n")
	c2 := fx.Capture(nil, nil)
	s2, err := fm.Write(ctx, fx.Request(c2, time.Now().Add(-time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	lfsKey := func() bool {
		for _, k := range b.Keys() {
			if strings.HasSuffix(k, oid) {
				return true
			}
		}
		return false
	}
	if !lfsKey() {
		t.Fatal("lfs object not mirrored")
	}
	if err := fm.Maintenance(ctx, true); err != nil {
		t.Fatal(err)
	}
	if !lfsKey() {
		t.Fatal("referenced lfs object swept")
	}
	if err := fm.Delete(ctx, s1.ID); err != nil {
		t.Fatal(err)
	}
	if err := fm.Maintenance(ctx, true); err != nil {
		t.Fatal(err)
	}
	if lfsKey() {
		t.Fatal("unreferenced lfs object not swept")
	}
	dir := filepath.Join(t.TempDir(), "r")
	if err := fm.Materialize(ctx, s2.ID, dir, nil); err != nil {
		t.Fatal(err)
	}
	formattest.AssertMaterialized(t, fx.Git, dir, c2)
}

func TestImmutableFilesGetRetention(t *testing.T) {
	ctx := context.Background()
	fx := formattest.NewFixture(t)
	b := memory.New("mem")
	fm, err := format.Open(ctx, formattest.Options(t, mirror.Kind, b, nil, fx.Git))
	if err != nil {
		t.Fatal(err)
	}
	req := fx.Request(fx.Capture(nil, nil), time.Now())
	req.RetainUntil = time.Now().Add(time.Hour)
	req.Retention = storage.RetentionCompliance
	if _, err := fm.Write(ctx, req); err != nil {
		t.Fatal(err)
	}
	sawPack := false
	for _, k := range b.Keys() {
		if strings.Contains(k, "/mirror/repo/") {
			if !strings.Contains(k, "/objects/") {
				t.Fatalf("mutable file %s written under retention", k)
			}
			st, _ := b.Stat(ctx, k)
			if !st.RetainUntil.After(req.RetainUntil.Add(-time.Second)) {
				t.Fatalf("%s retain-until %v < snapshot %v", k, st.RetainUntil, req.RetainUntil)
			}
			sawPack = true
		}
	}
	if !sawPack {
		t.Fatal("no object files mirrored")
	}
	// Backends without object lock reject immutable writes.
	nolock := memory.New("nolock", memory.WithoutObjectLock())
	fm2, err := format.Open(ctx, formattest.Options(t, mirror.Kind, nolock, nil, fx.Git))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fm2.Write(ctx, req); !errors.Is(err, storage.ErrNotSupported) {
		t.Fatalf("expected ErrNotSupported, got %v", err)
	}
}
