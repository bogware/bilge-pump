package filesystem

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/storage"
)

// Several processes can share a destination. Deleting an object removes its
// empty directory, which another one may be about to write to; and Windows
// doesn't delete a file that another one is reading.
func TestConcurrentProcesses(t *testing.T) {
	ctx := context.Background()
	b, err := New("fs", "", config.FilesystemStorage{Path: t.TempDir(), Fsync: config.Bool(false)})
	if err != nil {
		t.Fatal(err)
	}
	put := func(key string, exclusive bool) error {
		return b.Put(ctx, key, strings.NewReader("x"), 1, storage.PutOptions{IfNotExists: exclusive})
	}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			own := fmt.Sprintf("locks/own-%d", i)
			for range 60 {
				if err := put(own, i%2 == 0); err != nil {
					t.Errorf("put: %v", err)
				}
				if err := b.Delete(ctx, own); err != nil {
					t.Errorf("delete: %v", err)
				}
				if err := put("locks/shared", true); err != nil && !errors.Is(err, storage.ErrAlreadyExists) {
					t.Errorf("put shared: %v", err)
				}
				if rc, err := b.Get(ctx, "locks/shared"); err == nil {
					_ = rc.Close()
				} else if !storage.IsNotFound(err) {
					t.Errorf("get shared: %v", err)
				}
				if err := b.Delete(ctx, "locks/shared"); err != nil {
					t.Errorf("delete shared: %v", err)
				}
			}
		})
	}
	wg.Wait()
}

func TestDeleteWhileBeingRead(t *testing.T) {
	ctx := context.Background()
	b := newTestBackend(t)
	if err := b.Put(ctx, "locks/a", strings.NewReader("x"), 1, storage.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	rc, err := b.Get(ctx, "locks/a")
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(100*time.Millisecond, func() { _ = rc.Close() })
	if err := b.Delete(ctx, "locks/a"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Stat(ctx, "locks/a"); !storage.IsNotFound(err) {
		t.Fatalf("after deletion: %v", err)
	}
}
