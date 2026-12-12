package lock

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"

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
