package kopia

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/maintenance"

	"github.com/bogware/bilge-pump/internal/config"
	bformat "github.com/bogware/bilge-pump/internal/format"
	"github.com/bogware/bilge-pump/internal/storage"
	_ "github.com/bogware/bilge-pump/internal/storage/filesystem"
)

// Several tasks may be the first to use a destination. All of them must end
// up in the same repository, or some would write data no one can decrypt.
func TestConcurrentInitialization(t *testing.T) {
	ctx := context.Background()
	dir := tempDir(t)
	d := destination(dir, false)
	const n = 6
	formats := make([]bformat.Format, n)
	for i := range formats {
		b, err := storage.Open(ctx, d.Name, d.Storage, nil)
		if err != nil {
			t.Fatal(err)
		}
		f, err := bformat.Open(ctx, bformat.Options{
			Destination: d, Storage: b, CacheDir: tempDir(t), TempDir: tempDir(t),
			Logger: slog.New(slog.DiscardHandler), Hostname: fmt.Sprintf("task-%d", i), ToolVersion: "test",
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close(); _ = b.Close() })
		formats[i] = f
	}
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i, f := range formats {
		wg.Go(func() { errs[i] = f.Init(ctx) })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	for i, f := range formats {
		u := unit(fmt.Sprintf("repo%d", i))
		write(t, f, makeWorkspace(t, u), time.Now(), nil)
	}
	rep, err := open(t, dir, nil).Verify(ctx, bformat.VerifyOptions{ReadDataPercent: 100})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Snapshots != n || len(rep.Errors) > 0 {
		t.Fatalf("read %d of %d snapshots, errors %v", rep.Snapshots, n, rep.Errors)
	}
}

func TestMaintenanceRunsWhatIsDue(t *testing.T) {
	ctx := context.Background()
	f := open(t, tempDir(t), nil).(*Format)
	write(t, f, makeWorkspace(t, unit("widgets")), time.Now(), nil)
	runs := func() (full int, next time.Time) {
		t.Helper()
		s, err := maintenance.GetSchedule(ctx, f.rep.(repo.DirectRepository))
		if err != nil {
			t.Fatal(err)
		}
		return len(s.Runs[maintenance.TaskSnapshotGarbageCollection]), s.NextFullMaintenanceTime
	}
	if err := f.Maintenance(ctx, false); err != nil {
		t.Fatal(err)
	}
	full, next := runs()
	if full != 1 || time.Until(next) < 23*time.Hour {
		t.Fatalf("a new repository had %d garbage collections, next %s; want 1, a day from now", full, next)
	}
	if err := f.Maintenance(ctx, false); err != nil {
		t.Fatal(err)
	}
	if full, _ := runs(); full != 1 {
		t.Fatalf("garbage collection ran again before it was due (%d runs)", full)
	}
	if err := f.Maintenance(ctx, true); err != nil {
		t.Fatal(err)
	}
	if full, _ := runs(); full != 2 {
		t.Fatalf("forced maintenance: %d garbage collections, want 2", full)
	}
}

func TestObjectLocksAreExtended(t *testing.T) {
	ctx := context.Background()
	const day = 24 * time.Hour
	for _, c := range []struct {
		mode   string
		period time.Duration
		full   time.Duration
		want   bool
	}{
		{"none", 0, 0, false},
		{"governance", 30 * day, 0, true},
		{"compliance", 2 * day, 0, true},
		{"compliance", day, 0, false}, // locks would end before the next full maintenance
		{"compliance", 7 * day, 7 * day, false},
	} {
		f := open(t, tempDir(t), nil).(*Format)
		f.dest.Immutability = config.Immutability{Mode: c.mode, Period: config.Duration(c.period)}
		f.dest.Kopia.FullMaintenance = config.Duration(c.full)
		dr := f.rep.(repo.DirectRepository)
		if err := f.ensureMaintenanceParams(ctx, dr); err != nil {
			t.Fatal(err)
		}
		p, err := maintenance.GetParams(ctx, dr)
		if err != nil {
			t.Fatal(err)
		}
		if p.ExtendObjectLocks != c.want {
			t.Errorf("%s, locked for %s, maintenance every %s: extend locks = %v, want %v", c.mode, c.period, p.FullCycle.Interval, p.ExtendObjectLocks, c.want)
		}
	}
}
