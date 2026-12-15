package mirror_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/bogware/bilge-pump/internal/format"
	"github.com/bogware/bilge-pump/internal/lock"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/storage"
	"github.com/bogware/bilge-pump/internal/storage/memory"

	"github.com/bogware/bilge-pump/internal/format/internal/common"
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
	// A write in progress may be about to reuse the file.
	writer, err := lock.AcquireLease(ctx, b, common.LockKey(fx.Unit.Key()), "other-host/1", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := fm.Maintenance(ctx, true); err != nil {
		t.Fatal(err)
	}
	if !lfsKey() {
		t.Fatal("swept a unit that is being written to")
	}
	if err := writer.Release(ctx); err != nil {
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

func TestTamper(t *testing.T) { formattest.Tamper(t, mirror.Kind) }

// A tampered file index must not write outside the object store of the
// restored repository: "objects/../config" passes a prefix check but
// cleans to the repository configuration, which git would act on.
func TestFileIndexCannotWriteOutsideObjects(t *testing.T) {
	ctx := context.Background()
	fx := formattest.NewFixture(t)
	b := memory.New("mem")
	fm := formattest.Reopen(t, mirror.Kind, b, nil, fx.Git)
	info, err := fm.Write(ctx, fx.Request(fx.Capture(nil, nil), time.Now()))
	if err != nil {
		t.Fatal(err)
	}
	evil := []byte("[core]\n\tfsmonitor = /tmp/evil\n")
	evilKey := "units/evil/config"
	formattest.PutRaw(t, b, evilKey, evil)
	sum := sha256.Sum256(evil)
	for _, c := range []struct{ part, rel string }{
		{"repo", "objects/../config"},
		{"repo", "objects/pack/../../config"},
		{"repo", "hooks/pre-push"},
		{"repo", "objects/info/alternates"},
		{"lfs", "objects/../../repo.git/config"},
		{"lfs", "../repo.git/config"},
	} {
		t.Run(c.part+"/"+c.rel, func(t *testing.T) {
			key, d := formattest.ReadDoc(t, b, info.ID)
			obj := d.Object(t, "files.json")
			plain := decodeZstd(t, formattest.ReadRaw(t, b, obj["key"].(string)))
			var idx map[string]any
			if err := json.Unmarshal(plain, &idx); err != nil {
				t.Fatal(err)
			}
			parts := idx["parts"].(map[string]any)
			if parts[c.part] == nil {
				parts[c.part] = map[string]any{}
			}
			parts[c.part].(map[string]any)[c.rel] = map[string]any{
				"key": evilKey, "size": len(evil), "sha256": hex.EncodeToString(sum[:]),
				"stored": len(evil), "storedSha256": hex.EncodeToString(sum[:]), "codec": "none",
			}
			raw, err := json.Marshal(idx)
			if err != nil {
				t.Fatal(err)
			}
			formattest.ReplaceObject(t, b, obj, formattest.Zstd(t, raw), "zstd")
			formattest.WriteDoc(t, b, key, d)
			dir := filepath.Join(t.TempDir(), "r")
			if err := formattest.Reopen(t, mirror.Kind, b, nil, fx.Git).Materialize(ctx, info.ID, dir, nil); err == nil {
				t.Fatal("restore with a tampered file index succeeded")
			}
			got, _ := os.ReadFile(filepath.Join(dir, "repo.git", "config"))
			if strings.Contains(string(got), "evil") {
				t.Fatal("repository configuration written from storage")
			}
		})
	}
}

func decodeZstd(t *testing.T, b []byte) []byte {
	t.Helper()
	zr, err := zstd.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// Unit keys can contain "snapshots" (a repository of that name) or
// "mirror" (an owner of that name); full maintenance must not mistake
// their mirror files or snapshots for orphans.
func TestMaintenanceWithAmbiguousUnitKeys(t *testing.T) {
	for name, set := range map[string]func(u *model.Unit){
		"repo named snapshots": func(u *model.Unit) { u.Name = "snapshots" },
		"owner named mirror":   func(u *model.Unit) { u.Owner = "mirror" },
		"repo named mirror":    func(u *model.Unit) { u.Name = "mirror" },
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			fx := formattest.NewFixture(t)
			set(&fx.Unit)
			b := memory.New("mem")
			b.Now = func() time.Time { return time.Now().Add(-48 * time.Hour) } // past the sweep grace period
			fm := formattest.Reopen(t, mirror.Kind, b, nil, fx.Git)
			c := fx.Capture(map[string]string{"issues.jsonl": "{}\n"}, map[string]string{"ee55" + strings.Repeat("0", 60): "lfs"})
			info, err := fm.Write(ctx, fx.Request(c, time.Now().Add(-time.Hour)))
			if err != nil {
				t.Fatal(err)
			}
			before := len(b.Keys())
			if err := fm.Maintenance(ctx, true); err != nil {
				t.Fatal(err)
			}
			if after := len(b.Keys()); after != before {
				t.Fatalf("maintenance deleted %d of %d objects of a live snapshot", before-after, before)
			}
			dir := filepath.Join(t.TempDir(), "r")
			if err := formattest.Reopen(t, mirror.Kind, b, nil, fx.Git).Materialize(ctx, info.ID, dir, nil); err != nil {
				t.Fatal(err)
			}
			formattest.AssertMaterialized(t, fx.Git, dir, c)
			// Once the snapshot is gone, its files are swept.
			if err := fm.Delete(ctx, info.ID); err != nil {
				t.Fatal(err)
			}
			if err := fm.Maintenance(ctx, true); err != nil {
				t.Fatal(err)
			}
			for _, k := range b.Keys() {
				if strings.Contains(k, "/mirror/") && strings.HasPrefix(k, "units/"+fx.Unit.Key()+"/") {
					t.Fatalf("unreferenced mirror file %s kept", k)
				}
			}
		})
	}
}

// Legal hold and retention cover the shared mirror files (packs, loose
// objects, LFS objects) a snapshot consists of, and releasing one
// snapshot's hold keeps the files another held snapshot needs on hold.
func TestLegalHoldAndRetentionCoverSharedFiles(t *testing.T) {
	ctx := context.Background()
	fx := formattest.NewFixture(t)
	b := memory.New("mem")
	fm := formattest.Reopen(t, mirror.Kind, b, nil, fx.Git)
	shared := func() []string {
		var out []string
		for _, k := range b.Keys() {
			if strings.Contains(k, "/mirror/") && (strings.Contains(k, "/objects/")) {
				out = append(out, k)
			}
		}
		if len(out) == 0 {
			t.Fatal("no shared mirror files")
		}
		return out
	}
	held := func(keys []string) (n int) {
		for _, k := range keys {
			if st, _ := b.Stat(ctx, k); st.LegalHold {
				n++
			}
		}
		return n
	}
	c := fx.Capture(nil, map[string]string{"ff66" + strings.Repeat("0", 60): "lfs"})
	s1, err := fm.Write(ctx, fx.Request(c, time.Now().Add(-time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	files := shared()
	if held(files) != 0 {
		t.Fatal("files held without a hold")
	}
	// A hold placed later covers the shared files.
	if err := fm.SetLegalHold(ctx, s1.ID, true); err != nil {
		t.Fatal(err)
	}
	if n := held(files); n != len(files) {
		t.Fatalf("hold covers %d of %d shared files", n, len(files))
	}
	// A second snapshot written with a hold reuses (and holds) them.
	req := fx.Request(fx.Capture(nil, nil), time.Now())
	req.LegalHold = true
	s2, err := fm.Write(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if n := held(shared()); n != len(shared()) {
		t.Fatalf("hold at write covers %d of %d shared files", n, len(shared()))
	}
	// Releasing s1 keeps what s2 still needs.
	if err := fm.SetLegalHold(ctx, s1.ID, false); err != nil {
		t.Fatal(err)
	}
	if n := held(files); n != len(files) {
		t.Fatalf("releasing one snapshot released %d files another held snapshot needs", len(files)-n)
	}
	if err := fm.SetLegalHold(ctx, s2.ID, false); err != nil {
		t.Fatal(err)
	}
	if n := held(shared()); n != 0 {
		t.Fatalf("%d files still held after every hold was released", n)
	}
	// Retention extension covers shared files and never shortens a lock.
	until := time.Now().Add(2 * time.Hour)
	if err := fm.ExtendRetention(ctx, s2.ID, until); err != nil {
		t.Fatal(err)
	}
	for _, k := range shared() {
		if st, _ := b.Stat(ctx, k); st.RetainUntil.Before(until) {
			t.Fatalf("%s retained until %v, want %v", k, st.RetainUntil, until)
		}
	}
	if err := fm.ExtendRetention(ctx, s1.ID, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	for _, k := range shared() {
		if st, _ := b.Stat(ctx, k); st.RetainUntil.Before(until) {
			t.Fatalf("%s retention shortened to %v", k, st.RetainUntil)
		}
	}
}
