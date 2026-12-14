package keyring

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/bogware/bilge-pump/internal/storage"
)

// Load reads the keyring file from a destination. It returns
// storage.ErrNotFound (wrapped) when the destination has no keyring yet.
func Load(ctx context.Context, b storage.Backend) (File, error) {
	rc, err := b.Get(ctx, ObjectKey)
	if err != nil {
		return File{}, err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, 4<<20))
	if err != nil {
		return File{}, fmt.Errorf("reading keyring: %w", err)
	}
	return Unmarshal(data)
}

// Save writes the keyring file and a timestamped history copy. When create
// is true the write fails if a keyring already exists (protects against two
// processes initializing the same destination concurrently).
func Save(ctx context.Context, b storage.Backend, f File, create bool) error {
	data, err := Marshal(f)
	if err != nil {
		return err
	}
	opts := storage.PutOptions{ContentType: "application/json"}
	if create && b.Capabilities().AtomicCreate {
		opts.IfNotExists = true
	} else if create {
		if _, err := b.Stat(ctx, ObjectKey); err == nil {
			return fmt.Errorf("keyring already exists: %w", storage.ErrAlreadyExists)
		} else if !storage.IsNotFound(err) {
			return err
		}
	}
	if err := b.Put(ctx, ObjectKey, bytes.NewReader(data), int64(len(data)), opts); err != nil {
		return fmt.Errorf("writing keyring: %w", err)
	}
	hist := fmt.Sprintf("bilge-pump/keyring-history/%s.json", time.Now().UTC().Format("20060102T150405.000000000Z"))
	if err := b.Put(ctx, hist, bytes.NewReader(data), int64(len(data)), storage.PutOptions{ContentType: "application/json"}); err != nil {
		return fmt.Errorf("writing keyring history: %w", err)
	}
	return nil
}

// OpenOrCreate unlocks the destination keyring with wrappers, creating it
// when absent. created reports whether a new keyring was written.
func OpenOrCreate(ctx context.Context, b storage.Backend, wrappers []Wrapper) (k *Keyring, created bool, err error) {
	f, err := Load(ctx, b)
	switch {
	case err == nil:
		k, err = Unlock(ctx, f, wrappers)
		if err != nil {
			return nil, false, err
		}
		// Ensure newly configured wrappers are added to the keyring so that
		// every configured wrapper can unlock it in the future.
		changed := false
		have := map[string]bool{}
		for _, id := range k.Wrappers() {
			have[id] = true
		}
		for _, w := range wrappers {
			if !have[w.ID()] {
				if err := k.AddWrapper(ctx, w); err != nil {
					return nil, false, err
				}
				changed = true
			}
		}
		if changed {
			if err := Save(ctx, b, k.File(), false); err != nil {
				return nil, false, err
			}
		}
		return k, false, nil
	case errors.Is(err, storage.ErrNotFound):
		k, err = Create(ctx, wrappers)
		if err != nil {
			return nil, false, err
		}
		if err := Save(ctx, b, k.File(), true); err != nil {
			if errors.Is(err, storage.ErrAlreadyExists) {
				// Lost a race with another initializer: unlock theirs.
				return OpenOrCreate(ctx, b, wrappers)
			}
			return nil, false, err
		}
		return k, true, nil
	default:
		return nil, false, err
	}
}
