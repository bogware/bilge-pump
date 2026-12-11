package scheduler

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestValidateAndNextRun(t *testing.T) {
	for _, ok := range []string{"0 2 * * *", "*/5 * * * * *", "@daily", "@every 6h"} {
		if err := Validate(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	if err := Validate("not a cron"); err == nil {
		t.Error("expected error")
	}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	next, err := NextRun("0 2 * * *", "", base)
	if err != nil || !next.Equal(base.Add(2*time.Hour)) {
		t.Fatalf("next = %v, %v", next, err)
	}
	if _, err := NextRun("0 2 * * *", "Not/AZone", base); err == nil {
		t.Fatal("expected timezone error")
	}
}

func TestSchedulerRunsAndPreventsOverlap(t *testing.T) {
	s := New(nil)
	var runs atomic.Int32
	release := make(chan struct{})
	err := s.Add("job", "@every 1s", "", 0, func(ctx context.Context) {
		runs.Add(1)
		select {
		case <-release:
		case <-ctx.Done():
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	s.Start()
	time.Sleep(3500 * time.Millisecond)
	if got := runs.Load(); got != 1 {
		t.Fatalf("overlapping runs: %d", got)
	}
	if es := s.Entries(); len(es) != 1 || !es[0].Running {
		t.Fatalf("entries: %+v", es)
	}
	close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Stop(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestRemoveAll(t *testing.T) {
	s := New(nil)
	_ = s.Add("a", "@daily", "", 0, func(context.Context) {})
	_ = s.Add("b", "@hourly", "UTC", time.Minute, func(context.Context) {})
	if len(s.Entries()) != 2 {
		t.Fatal("expected 2 entries")
	}
	s.RemoveAll()
	if len(s.Entries()) != 0 {
		t.Fatal("expected 0 entries")
	}
}
