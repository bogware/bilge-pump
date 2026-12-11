package lock

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/bogware/bilge-pump/internal/storage/memory"
)

func TestFileLock(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "unit.lock")
	l, err := LockFile(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := TryLockFile(p); err != nil || ok {
		t.Fatalf("second TryLock should fail: ok=%v err=%v", ok, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := LockFile(ctx, p); err == nil {
		t.Fatal("expected timeout")
	}
	if err := l.Unlock(); err != nil {
		t.Fatal(err)
	}
	l2, ok, err := TryLockFile(p)
	if err != nil || !ok {
		t.Fatalf("TryLock after unlock: %v %v", ok, err)
	}
	_ = l2.Unlock()
	var nilLock *FileLock
	if err := nilLock.Unlock(); err != nil {
		t.Fatal(err)
	}
}

func testLease(t *testing.T, b *memory.Backend) {
	ctx := context.Background()
	l, err := AcquireLease(ctx, b, "locks/unit", "host-a", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := AcquireLease(ctx, b, "locks/unit", "host-b", time.Minute); !errors.Is(err, ErrLeaseHeld) {
		t.Fatalf("expected ErrLeaseHeld, got %v", err)
	}
	if err := l.Renew(ctx); err != nil {
		t.Fatal(err)
	}
	if err := l.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if err := l.Release(ctx); err != nil {
		t.Fatal(err)
	}
	l2, err := AcquireLease(ctx, b, "locks/unit", "host-b", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	_ = l2.Release(ctx)
}

func TestLeaseAtomic(t *testing.T)    { testLease(t, memory.New("m")) }
func TestLeaseNonAtomic(t *testing.T) { testLease(t, memory.New("m", memory.WithoutAtomicCreate())) }

func TestLeaseStaleTakeover(t *testing.T) {
	ctx := context.Background()
	b := memory.New("m")
	old, err := AcquireLease(ctx, b, "locks/x", "host-a", 10*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)
	l, err := AcquireLease(ctx, b, "locks/x", "host-b", time.Minute)
	if err != nil {
		t.Fatalf("takeover: %v", err)
	}
	if err := old.Renew(ctx); !errors.Is(err, ErrLeaseHeld) {
		t.Fatalf("old owner renew should fail, got %v", err)
	}
	// Old owner release must not remove the new lease.
	_ = old.Release(ctx)
	if _, err := b.Stat(ctx, "locks/x"); err != nil {
		t.Fatalf("lease removed by stale owner: %v", err)
	}
	_ = l.Release(ctx)
}
