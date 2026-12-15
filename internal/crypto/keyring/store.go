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
	data, err := read(ctx, b, ObjectKey)
	if err != nil {
		return File{}, err
	}
	return Unmarshal(data)
}

func read(ctx context.Context, b storage.Backend, key string) ([]byte, error) {
	rc, err := b.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("reading keyring: %w", err)
	}
	return data, nil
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
	return saveHistory(ctx, b, data, storage.PutOptions{})
}

const historyPrefix = "bilge-pump/keyring-history/"

func saveHistory(ctx context.Context, b storage.Backend, data []byte, opts storage.PutOptions) error {
	opts.ContentType = "application/json"
	key := historyPrefix + time.Now().UTC().Format("20060102T150405.000000000Z") + ".json"
	if err := b.Put(ctx, key, bytes.NewReader(data), int64(len(data)), opts); err != nil {
		return fmt.Errorf("writing keyring history: %w", err)
	}
	return nil
}

// LockHistory makes sure a copy of the current keyring is locked until the
// given time, because locked backups are worthless without it. Copies whose
// lock lasts at least until enough are left alone. The keyring object itself
// stays unlocked: it is rewritten when the keys change, which some storages
// refuse for locked objects.
func LockHistory(ctx context.Context, b storage.Backend, mode storage.RetentionMode, enough, until time.Time) error {
	imm, ok := b.(storage.Immutable)
	if !ok || !b.Capabilities().ObjectLock {
		return nil
	}
	current, err := read(ctx, b, ObjectKey)
	if err != nil {
		return err
	}
	newest := ""
	if err := b.List(ctx, historyPrefix, func(o storage.ObjectInfo) error {
		newest = max(newest, o.Key)
		return nil
	}); err != nil {
		return fmt.Errorf("listing keyring history: %w", err)
	}
	if newest != "" {
		data, err := read(ctx, b, newest)
		if err != nil {
			return err
		}
		if bytes.Equal(data, current) {
			st, err := b.Stat(ctx, newest)
			if err != nil {
				return err
			}
			if !st.RetainUntil.Before(enough) {
				return nil
			}
			return imm.SetRetention(ctx, newest, mode, until)
		}
	}
	return saveHistory(ctx, b, current, storage.PutOptions{Retention: mode, RetainUntil: until})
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
