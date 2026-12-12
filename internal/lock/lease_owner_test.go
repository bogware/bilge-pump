package lock

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/bogware/bilge-pump/internal/storage"
	"github.com/bogware/bilge-pump/internal/storage/memory"
)

func TestOwnerGone(t *testing.T) {
	origAlive, origHost, origScope := processAlive, localHostname, localScope
	t.Cleanup(func() { processAlive, localHostname, localScope = origAlive, origHost, origScope })
	localHostname = func() (string, error) { return "host-a", nil }
	localScope = func() string { return "ns-1" }
	dead := map[int]bool{4242: true}
	processAlive = func(pid int) bool { return !dead[pid] }

	for _, tc := range []struct {
		owner string
		want  bool
	}{
		{"host-a/4242", true},
		{"host-a/4243", false},                         // running
		{"host-b/4242", false},                         // other host: cannot tell
		{fmt.Sprintf("host-a/%d", os.Getpid()), false}, // this process
		{"host-a", false},
		{"/4242", false},
		{"host-a/", false},
		{"host-a/0", false},
		{"host-a/-1", false},
		{"host-a/x", false},
		{"", false},
		{"org/host-a/4242", false}, // host must match exactly
	} {
		if got := ownerGone(tc.owner, "ns-1"); got != tc.want {
			t.Errorf("ownerGone(%q) = %v, want %v", tc.owner, got, tc.want)
		}
	}
	// Same host name, dead PID, but another (or unknown) PID namespace:
	// e.g. a replica container with the same hostname. Never taken over.
	for _, scope := range []string{"ns-2", ""} {
		if ownerGone("host-a/4242", scope) {
			t.Errorf("ownerGone with scope %q = true, want false", scope)
		}
	}
	localScope = func() string { return "" }
	if ownerGone("host-a/4242", "") {
		t.Error("ownerGone with no local scope = true, want false")
	}
}

// TestLeaseTakeoverFromDeadProcess: a writer killed mid-run leaves a live
// (unexpired) lease behind; the next run on the same host must not have to
// wait for it to expire.
func TestLeaseTakeoverFromDeadProcess(t *testing.T) {
	host, err := os.Hostname()
	if err != nil || host == "" {
		t.Skip("no hostname")
	}
	// A PID that has certainly exited: run a child and wait for it.
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	deadPID := cmd.Process.Pid
	if processRunning(deadPID) {
		t.Skipf("pid %d was reused", deadPID)
	}
	if !processRunning(os.Getpid()) {
		t.Fatal("processRunning(self) = false")
	}

	for _, b := range []*memory.Backend{memory.New("m"), memory.New("m", memory.WithoutAtomicCreate())} {
		ctx := context.Background()
		if _, err := AcquireLease(ctx, b, "locks/u", fmt.Sprintf("%s/%d", host, deadPID), time.Hour); err != nil {
			t.Fatal(err)
		}
		self := fmt.Sprintf("%s/%d", host, os.Getpid())
		l, err := AcquireLease(ctx, b, "locks/u", self, time.Hour)
		if err != nil {
			t.Fatalf("lease of a dead process on this host was not taken over: %v", err)
		}
		// A live lease of a running process (here: this one) must still block.
		if _, err := AcquireLease(ctx, b, "locks/u", "other-host/7", time.Hour); !errors.Is(err, ErrLeaseHeld) {
			t.Fatalf("expected ErrLeaseHeld, got %v", err)
		}
		_ = l.Release(ctx)
		if _, err := AcquireLease(ctx, b, "locks/v", self, time.Hour); err != nil {
			t.Fatal(err)
		}
		if _, err := AcquireLease(ctx, b, "locks/v", host+"/1", time.Hour); !errors.Is(err, ErrLeaseHeld) {
			t.Fatalf("lease of a running process was taken over: %v", err)
		}
	}
}

// undeletable simulates a versioned bucket with a default retention rule:
// objects can be overwritten (new versions) but never deleted.
type undeletable struct{ *memory.Backend }

func (u undeletable) Delete(context.Context, string) error {
	return fmt.Errorf("delete: %w", storage.ErrImmutable)
}

func TestLeaseOnDefaultRetentionBucket(t *testing.T) {
	for _, mb := range []*memory.Backend{memory.New("m"), memory.New("m", memory.WithoutAtomicCreate())} {
		ctx := context.Background()
		b := undeletable{mb}
		l, err := AcquireLease(ctx, b, "locks/u", "host-a/1", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := AcquireLease(ctx, b, "locks/u", "host-b/2", time.Hour); !errors.Is(err, ErrLeaseHeld) {
			t.Fatalf("live lease not held: %v", err)
		}
		if err := l.Release(ctx); err != nil {
			t.Fatalf("release on undeletable lease: %v", err)
		}
		// Released: the next writer gets it without waiting for the TTL.
		l2, err := AcquireLease(ctx, b, "locks/u", "host-b/2", time.Hour)
		if err != nil {
			t.Fatalf("acquire after release: %v", err)
		}
		// And it is exclusive again.
		if _, err := AcquireLease(ctx, b, "locks/u", "host-c/3", time.Hour); !errors.Is(err, ErrLeaseHeld) {
			t.Fatalf("re-acquired lease not held: %v", err)
		}
		_ = l2.Release(ctx)
		// Expired lease, undeletable: taken over by overwriting.
		if _, err := AcquireLease(ctx, b, "locks/u", "host-d/4", time.Millisecond); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
		if _, err := AcquireLease(ctx, b, "locks/u", "host-e/5", time.Hour); err != nil {
			t.Fatalf("takeover of expired undeletable lease: %v", err)
		}
	}
}
