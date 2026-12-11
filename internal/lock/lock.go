// Package lock provides local file locks (serializing access to unit
// workspaces between processes on one host) and storage-backed leases
// (serializing writers to the same destination prefix across hosts).
package lock

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/gofrs/flock"
)

// FileLock is an exclusive advisory lock on a file.
type FileLock struct {
	fl *flock.Flock
}

func newFlock(path string) (*flock.Flock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("creating lock directory: %w", err)
	}
	return flock.New(path), nil
}

// LockFile blocks until the lock at path is acquired or ctx is done.
func LockFile(ctx context.Context, path string) (*FileLock, error) {
	fl, err := newFlock(path)
	if err != nil {
		return nil, err
	}
	ok, err := fl.TryLockContext(ctx, 100*time.Millisecond)
	if err != nil {
		return nil, fmt.Errorf("locking %s: %w", path, err)
	}
	if !ok {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("locking %s: lock not acquired", path)
	}
	return &FileLock{fl: fl}, nil
}

// TryLockFile attempts to acquire the lock without blocking. ok is false
// when another holder has it.
func TryLockFile(path string) (*FileLock, bool, error) {
	fl, err := newFlock(path)
	if err != nil {
		return nil, false, err
	}
	ok, err := fl.TryLock()
	if err != nil {
		return nil, false, fmt.Errorf("locking %s: %w", path, err)
	}
	if !ok {
		return nil, false, nil
	}
	return &FileLock{fl: fl}, true, nil
}

// Unlock releases the lock. It is safe to call on a nil lock.
func (l *FileLock) Unlock() error {
	if l == nil || l.fl == nil {
		return nil
	}
	return l.fl.Unlock()
}

// ErrLeaseHeld is returned when another owner holds a live lease.
var ErrLeaseHeld = errors.New("lease is held by another owner")
