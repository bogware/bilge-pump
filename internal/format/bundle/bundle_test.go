package bundle_test

import (
	"context"
	"errors"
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
