package keyring_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bogware/bilge-pump/internal/crypto/keyring"
	"github.com/bogware/bilge-pump/internal/storage"
	"github.com/bogware/bilge-pump/internal/storage/memory"
)

func TestLockHistory(t *testing.T) {
	ctx := context.Background()
	b := memory.New("mem")
	w, err := keyring.NewPassphraseWrapper("correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	k, _, err := keyring.OpenOrCreate(ctx, b, []keyring.Wrapper{w})
	if err != nil {
		t.Fatal(err)
	}
	history := func() (out []storage.ObjectInfo) {
		t.Helper()
		if err := b.List(ctx, "bilge-pump/keyring-history/", func(o storage.ObjectInfo) error {
			st, err := b.Stat(ctx, o.Key)
			out = append(out, st)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return out
	}
	lockAt := func(now time.Time) {
		t.Helper()
		if err := keyring.LockHistory(ctx, b, storage.RetentionGovernance, now.Add(6*24*time.Hour), now.Add(7*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	week := 7 * 24 * time.Hour
	now := time.Now().UTC().Truncate(time.Second)

	lockAt(now)
	h := history()
	if len(h) != 1 || !h[0].RetainUntil.Equal(now.Add(week)) {
		t.Fatalf("the copy is not locked for a week: %+v", h)
	}
	if err := b.Delete(ctx, h[0].Key); !errors.Is(err, storage.ErrImmutable) {
		t.Fatalf("deleting the locked copy: %v, want ErrImmutable", err)
	}

	lockAt(now.Add(time.Hour)) // still long enough
	if h = history(); !h[0].RetainUntil.Equal(now.Add(week)) {
		t.Fatalf("renewed too early: %v", h[0].RetainUntil)
	}
	lockAt(now.Add(30 * time.Hour))
	if h = history(); len(h) != 1 || !h[0].RetainUntil.Equal(now.Add(30*time.Hour+week)) {
		t.Fatalf("not renewed: %+v", h)
	}

	// Without a copy of the current keyring, one is written. The keyring
	// itself can still be changed.
	if err := k.Rotate(ctx, []keyring.Wrapper{w}); err != nil {
		t.Fatal(err)
	}
	if err := keyring.Save(ctx, b, k.File(), false); err != nil {
		t.Fatal(err)
	}
	h = history()
	if len(h) != 2 {
		t.Fatalf("got %d copies, want 2", len(h))
	}
	if err := b.Delete(ctx, h[1].Key); err != nil {
		t.Fatal(err)
	}
	lockAt(now)
	if h = history(); len(h) != 2 || h[1].RetainUntil.IsZero() {
		t.Fatalf("the missing copy was not written and locked: %+v", h)
	}
}
