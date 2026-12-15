package kopia

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"testing"
	"time"

	bformat "github.com/bogware/bilge-pump/internal/format"
	"github.com/bogware/bilge-pump/internal/model"
)

// Every write session costs several round trips, so retention must not use
// one per snapshot.
func TestBatchesUseOneSession(t *testing.T) {
	ctx := context.Background()
	dir := tempDir(t)
	f := open(t, dir, nil).(*Format)
	var ids []string
	for i := range 12 {
		ids = append(ids, write(t, f, makeWorkspace(t, unit(fmt.Sprintf("repo%d", i))), time.Now(), nil).ID)
	}
	files := func() (n int) {
		t.Helper()
		if err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				n++
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return n
	}

	before := files()
	until := time.Now().Add(time.Hour).UTC()
	if errs := f.ExtendRetentionBatch(ctx, append([]string{"missing"}, ids[:10]...), until); len(errs) != 1 || !errors.Is(errs["missing"], bformat.ErrSnapshotNotFound) {
		t.Fatalf("extend: %v", errs)
	}
	if n := files() - before; n > 5 {
		t.Errorf("10 lock renewals wrote %d blobs", n)
	}

	errs := f.DeleteBatch(ctx, ids)
	if len(errs) != 10 {
		t.Fatalf("delete: %v", errs)
	}
	for _, id := range ids[:10] {
		if !errors.Is(errs[id], bformat.ErrLocked) {
			t.Errorf("deleting locked %s: %v", id, errs[id])
		}
	}
	// A fresh connection sees the same.
	list, err := open(t, dir, nil).List(ctx, model.SnapshotFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 10 {
		t.Fatalf("%d snapshots left, want 10", len(list))
	}
	for _, s := range list {
		if !s.RetainUntil.Equal(until) {
			t.Errorf("%s is locked until %v, want %v", s.ID, s.RetainUntil, until)
		}
	}
}
