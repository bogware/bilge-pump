// Package storagetest is a conformance suite for storage.Backend
// implementations. Every backend runs Run against a real (or emulated)
// service; backends supporting WORM retention also run RunImmutable.
//
// Tests isolate themselves under a random key prefix, so the backend may
// point at a shared bucket.
package storagetest

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	mrand "math/rand/v2"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bogware/bilge-pump/internal/storage"
)

// Options tune the suite for backend limitations.
type Options struct {
	// LargeSize is the size of the large-object tests (default 12 MiB).
	LargeSize int
	// SkipMetadata skips ContentType/Metadata round-trip checks.
	SkipMetadata bool
	// SkipConcurrency skips the parallel put/get test.
	SkipConcurrency bool
}

// Run executes the conformance suite with default options.
func Run(t *testing.T, newBackend func(t *testing.T) storage.Backend) {
	RunWithOptions(t, newBackend, Options{})
}

func randomPrefix() string {
	return fmt.Sprintf("storagetest-%d-%08x/", time.Now().UnixNano(), mrand.Uint32()) //nolint:gosec // test isolation, not security
}

func ctxT(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

func put(t *testing.T, b storage.Backend, key string, data []byte, opts storage.PutOptions) {
	t.Helper()
	if err := b.Put(ctxT(t), key, bytes.NewReader(data), int64(len(data)), opts); err != nil {
		t.Fatalf("Put(%q): %v", key, err)
	}
}

func get(t *testing.T, b storage.Backend, key string) []byte {
	t.Helper()
	rc, err := b.Get(ctxT(t), key)
	if err != nil {
		t.Fatalf("Get(%q): %v", key, err)
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("reading %q: %v", key, err)
	}
	return data
}

func listKeys(t *testing.T, b storage.Backend, prefix string) []string {
	t.Helper()
	var keys []string
	if err := b.List(ctxT(t), prefix, func(oi storage.ObjectInfo) error {
		keys = append(keys, oi.Key)
		return nil
	}); err != nil {
		t.Fatalf("List(%q): %v", prefix, err)
	}
	return keys
}

func randBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

// RunWithOptions executes the conformance suite.
func RunWithOptions(t *testing.T, newBackend func(t *testing.T) storage.Backend, o Options) {
	if o.LargeSize == 0 {
		o.LargeSize = 12 << 20
	}
	b := newBackend(t)
	t.Cleanup(func() { _ = b.Close() })
	p := randomPrefix()

	t.Run("Identity", func(t *testing.T) {
		if b.Kind() == "" || b.Name() == "" {
			t.Fatalf("Kind()=%q Name()=%q must be non-empty", b.Kind(), b.Name())
		}
	})

	t.Run("PutGetOverwrite", func(t *testing.T) {
		k := p + "basic/a/b/c.txt"
		put(t, b, k, []byte("hello"), storage.PutOptions{})
		if got := get(t, b, k); string(got) != "hello" {
			t.Fatalf("got %q", got)
		}
		put(t, b, k, []byte("world!"), storage.PutOptions{})
		if got := get(t, b, k); string(got) != "world!" {
			t.Fatalf("after overwrite got %q", got)
		}
	})

	t.Run("EmptyObject", func(t *testing.T) {
		k := p + "empty/zero"
		put(t, b, k, nil, storage.PutOptions{})
		if got := get(t, b, k); len(got) != 0 {
			t.Fatalf("got %d bytes", len(got))
		}
		oi, err := b.Stat(ctxT(t), k)
		if err != nil || oi.Size != 0 {
			t.Fatalf("Stat = %+v, %v", oi, err)
		}
	})

	t.Run("NotFound", func(t *testing.T) {
		k := p + "missing/nope"
		if _, err := b.Get(ctxT(t), k); !errors.Is(err, storage.ErrNotFound) {
			t.Errorf("Get missing: want ErrNotFound, got %v", err)
		}
		if _, err := b.Stat(ctxT(t), k); !errors.Is(err, storage.ErrNotFound) {
			t.Errorf("Stat missing: want ErrNotFound, got %v", err)
		}
		if _, err := b.GetRange(ctxT(t), k, 0, 10); !errors.Is(err, storage.ErrNotFound) {
			t.Errorf("GetRange missing: want ErrNotFound, got %v", err)
		}
	})

	t.Run("Range", func(t *testing.T) {
		k := p + "range/obj"
		data := []byte("0123456789abcdefghij")
		put(t, b, k, data, storage.PutOptions{})
		cases := []struct {
			off, n int64
			want   string
		}{
			{0, 5, "01234"}, {5, 5, "56789"}, {15, -1, "fghij"}, {0, -1, string(data)}, {19, 1, "j"},
		}
		for _, c := range cases {
			rc, err := b.GetRange(ctxT(t), k, c.off, c.n)
			if err != nil {
				t.Fatalf("GetRange(%d,%d): %v", c.off, c.n, err)
			}
			got, err := io.ReadAll(rc)
			rc.Close()
			if err != nil || string(got) != c.want {
				t.Errorf("GetRange(%d,%d) = %q, %v; want %q", c.off, c.n, got, err, c.want)
			}
		}
	})

	t.Run("Stat", func(t *testing.T) {
		k := p + "stat/obj.json"
		before := time.Now().Add(-10 * time.Minute)
		opts := storage.PutOptions{ContentType: "application/json", Metadata: map[string]string{"bilge-pump-codec": "zstd+age", "unit": "abc123"}}
		put(t, b, k, []byte(`{"a":1}`), opts)
		oi, err := b.Stat(ctxT(t), k)
		if err != nil {
			t.Fatal(err)
		}
		if oi.Key != k || oi.Size != 7 {
			t.Errorf("Stat = key %q size %d", oi.Key, oi.Size)
		}
		if oi.ModTime.IsZero() || oi.ModTime.Before(before) {
			t.Errorf("ModTime %v not plausible", oi.ModTime)
		}
		if !o.SkipMetadata {
			if oi.ContentType != "application/json" {
				t.Errorf("ContentType = %q", oi.ContentType)
			}
			if oi.Metadata["bilge-pump-codec"] != "zstd+age" || oi.Metadata["unit"] != "abc123" {
				t.Errorf("Metadata = %v", oi.Metadata)
			}
		}
	})

	t.Run("ListOrderAndPrefix", func(t *testing.T) {
		lp := p + "list/"
		keys := []string{"b/2", "a1/x", "ab", "a/1", "a/2/deep/er", "c", "a-dash", "a.dot"}
		for _, k := range keys {
			put(t, b, lp+k, []byte(k), storage.PutOptions{})
		}
		want := make([]string, len(keys))
		for i, k := range keys {
			want[i] = lp + k
		}
		sort.Strings(want)
		if got := listKeys(t, b, lp); strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("List order:\n got  %v\n want %v", got, want)
		}
		// Prefix ending mid-segment.
		got := listKeys(t, b, lp+"a")
		var wantA []string
		for _, w := range want {
			if strings.HasPrefix(w, lp+"a") {
				wantA = append(wantA, w)
			}
		}
		if strings.Join(got, ",") != strings.Join(wantA, ",") {
			t.Fatalf("List(prefix a):\n got  %v\n want %v", got, wantA)
		}
		if got := listKeys(t, b, lp+"a/"); len(got) != 2 {
			t.Fatalf("List(a/) = %v", got)
		}
		if got := listKeys(t, b, lp+"zzz"); len(got) != 0 {
			t.Fatalf("List(zzz) = %v", got)
		}
		// Sizes are reported.
		_ = b.List(ctxT(t), lp+"ab", func(oi storage.ObjectInfo) error {
			if oi.Key == lp+"ab" && oi.Size != 2 {
				t.Errorf("listed size %d", oi.Size)
			}
			return nil
		})
		// Callback errors stop iteration and are returned.
		stop := errors.New("stop")
		n := 0
		err := b.List(ctxT(t), lp, func(storage.ObjectInfo) error { n++; return stop })
		if !errors.Is(err, stop) || n != 1 {
			t.Fatalf("List stop: err=%v n=%d", err, n)
		}
	})

	t.Run("Delete", func(t *testing.T) {
		k := p + "del/x/y"
		put(t, b, k, []byte("x"), storage.PutOptions{ContentType: "text/plain", Metadata: map[string]string{"k": "v"}})
		if err := b.Delete(ctxT(t), k); err != nil {
			t.Fatal(err)
		}
		if _, err := b.Stat(ctxT(t), k); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("after delete Stat err = %v", err)
		}
		if err := b.Delete(ctxT(t), k); err != nil {
			t.Fatalf("deleting missing object: %v", err)
		}
		if got := listKeys(t, b, p+"del/"); len(got) != 0 {
			t.Fatalf("List after delete = %v", got)
		}
	})

	t.Run("IfNotExists", func(t *testing.T) {
		k := p + "atomic/lock"
		err := b.Put(ctxT(t), k, strings.NewReader("first"), 5, storage.PutOptions{IfNotExists: true})
		if !b.Capabilities().AtomicCreate {
			if err != nil && !errors.Is(err, storage.ErrNotSupported) {
				t.Fatalf("non-atomic backend: want nil or ErrNotSupported, got %v", err)
			}
			return
		}
		if err != nil {
			t.Fatalf("first create: %v", err)
		}
		err = b.Put(ctxT(t), k, strings.NewReader("second"), 6, storage.PutOptions{IfNotExists: true})
		if !errors.Is(err, storage.ErrAlreadyExists) {
			t.Fatalf("second create: want ErrAlreadyExists, got %v", err)
		}
		if got := get(t, b, k); string(got) != "first" {
			t.Fatalf("content changed to %q", got)
		}
	})

	t.Run("LargeKnownSize", func(t *testing.T) {
		data := randBytes(o.LargeSize)
		k := p + "large/known"
		put(t, b, k, data, storage.PutOptions{})
		got := get(t, b, k)
		if sha256.Sum256(got) != sha256.Sum256(data) {
			t.Fatalf("large object mismatch (%d vs %d bytes)", len(got), len(data))
		}
		rc, err := b.GetRange(ctxT(t), k, int64(o.LargeSize-100), 100)
		if err != nil {
			t.Fatal(err)
		}
		tail, _ := io.ReadAll(rc)
		rc.Close()
		if !bytes.Equal(tail, data[o.LargeSize-100:]) {
			t.Fatal("range at end of large object mismatch")
		}
	})

	t.Run("LargeStreamUnknownSize", func(t *testing.T) {
		data := randBytes(o.LargeSize + 12345)
		k := p + "large/stream"
		pr, pw := io.Pipe()
		go func() {
			// Write in odd-sized chunks to exercise buffering.
			rest := data
			for len(rest) > 0 {
				n := 70001
				if n > len(rest) {
					n = len(rest)
				}
				if _, err := pw.Write(rest[:n]); err != nil {
					return
				}
				rest = rest[n:]
			}
			pw.Close()
		}()
		if err := b.Put(ctxT(t), k, pr, -1, storage.PutOptions{}); err != nil {
			t.Fatalf("streaming put: %v", err)
		}
		got := get(t, b, k)
		if sha256.Sum256(got) != sha256.Sum256(data) {
			t.Fatalf("streamed object mismatch (%d vs %d bytes)", len(got), len(data))
		}
		oi, err := b.Stat(ctxT(t), k)
		if err != nil || oi.Size != int64(len(data)) {
			t.Fatalf("Stat after stream = %+v, %v", oi, err)
		}
	})

	t.Run("UnusualKeys", func(t *testing.T) {
		keys := []string{
			"weird/sp ace/file name.txt",
			"weird/colon:star*q?/x",
			"weird/ünïcødé/ファイル",
			"weird/pct%20/plus+&=#.json",
			"weird/.hidden/x",
			"weird/trail./dot",
			"weird/CON/nul.txt",
			"weird/back\\slash",
			"weird/quote\"lt<gt>pipe|",
			"weird/.bilge-pump-meta/not-internal",
		}
		for _, k := range keys {
			put(t, b, p+k, []byte(k), storage.PutOptions{})
		}
		for _, k := range keys {
			if got := get(t, b, p+k); string(got) != k {
				t.Errorf("Get(%q) = %q", k, got)
			}
		}
		got := listKeys(t, b, p+"weird/")
		want := make([]string, len(keys))
		for i, k := range keys {
			want[i] = p + k
		}
		sort.Strings(want)
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("List unusual keys:\n got  %q\n want %q", got, want)
		}
	})

	t.Run("InvalidKeys", func(t *testing.T) {
		for _, k := range []string{"", "/abs", "../escape", p + "a/../b", p + "a//b", p + "trailing/", p + "./x"} {
			err := b.Put(ctxT(t), k, strings.NewReader("x"), 1, storage.PutOptions{})
			if err == nil {
				t.Errorf("Put(%q) succeeded; want error", k)
			}
		}
		if err := b.List(ctxT(t), "../", func(storage.ObjectInfo) error { return nil }); err == nil {
			t.Error("List(\"../\") succeeded; want error")
		}
	})

	if !o.SkipConcurrency {
		t.Run("Concurrency", func(t *testing.T) {
			var wg sync.WaitGroup
			errs := make(chan error, 32)
			for i := 0; i < 16; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					k := fmt.Sprintf("%sconc/%02d/obj", p, i)
					data := randBytes(64<<10 + i)
					if err := b.Put(ctxT(t), k, bytes.NewReader(data), int64(len(data)), storage.PutOptions{}); err != nil {
						errs <- err
						return
					}
					rc, err := b.Get(ctxT(t), k)
					if err != nil {
						errs <- err
						return
					}
					got, err := io.ReadAll(rc)
					rc.Close()
					if err != nil || !bytes.Equal(got, data) {
						errs <- fmt.Errorf("%s: mismatch (%w)", k, err)
					}
				}(i)
			}
			wg.Wait()
			close(errs)
			for err := range errs {
				t.Error(err)
			}
			if got := listKeys(t, b, p+"conc/"); len(got) != 16 {
				t.Errorf("listed %d objects", len(got))
			}
		})
	}

	t.Run("ContextCancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := b.Put(ctx, p+"cancel/x", strings.NewReader("x"), 1, storage.PutOptions{}); err == nil {
			// Some backends complete tiny writes before checking the context;
			// that's acceptable, but the object must then be readable.
			_ = get(t, b, p+"cancel/x")
		}
	})

	t.Run("Cleanup", func(t *testing.T) {
		// Remove everything we wrote (best effort; locked objects stay).
		var keys []string
		_ = b.List(ctxT(t), p, func(oi storage.ObjectInfo) error { keys = append(keys, oi.Key); return nil })
		for _, k := range keys {
			if err := b.Delete(ctxT(t), k); err != nil {
				t.Errorf("Delete(%q): %v", k, err)
			}
		}
		if got := listKeys(t, b, p); len(got) != 0 {
			t.Errorf("objects left after cleanup: %v", got)
		}
	})
}

// RunImmutable verifies WORM retention and legal hold behaviour. The backend
// must report Capabilities().ObjectLock and implement storage.Immutable.
// retention is the lock duration used (a few seconds; the test waits for it
// to expire).
func RunImmutable(t *testing.T, newBackend func(t *testing.T) storage.Backend, retention time.Duration) {
	if retention <= 0 {
		retention = 3 * time.Second
	}
	b := newBackend(t)
	t.Cleanup(func() { _ = b.Close() })
	imm, ok := b.(storage.Immutable)
	if !ok || !b.Capabilities().ObjectLock {
		t.Fatalf("backend %s does not support immutability (caps %+v)", b.Kind(), b.Capabilities())
	}
	p := randomPrefix()

	t.Run("RetentionAtPut", func(t *testing.T) {
		k := p + "worm/put"
		until := time.Now().Add(retention).Truncate(time.Second).Add(time.Second)
		put(t, b, k, []byte("locked"), storage.PutOptions{Retention: storage.RetentionGovernance, RetainUntil: until})
		oi, err := b.Stat(ctxT(t), k)
		if err != nil {
			t.Fatal(err)
		}
		if oi.RetainUntil.IsZero() || oi.RetainUntil.Sub(until).Abs() > 2*time.Second {
			t.Errorf("RetainUntil = %v, want ~%v", oi.RetainUntil, until)
		}
		if oi.Retention != storage.RetentionGovernance {
			t.Errorf("Retention = %q", oi.Retention)
		}
		if err := b.Delete(ctxT(t), k); !errors.Is(err, storage.ErrImmutable) {
			t.Fatalf("Delete locked: want ErrImmutable, got %v", err)
		}
		if got := get(t, b, k); string(got) != "locked" {
			t.Fatalf("locked object content %q", got)
		}
		time.Sleep(time.Until(until) + 1500*time.Millisecond)
		if err := b.Delete(ctxT(t), k); err != nil {
			t.Fatalf("Delete after expiry: %v", err)
		}
		if _, err := b.Stat(ctxT(t), k); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("after delete: %v", err)
		}
	})

	t.Run("SetRetention", func(t *testing.T) {
		k := p + "worm/set"
		put(t, b, k, []byte("x"), storage.PutOptions{})
		until := time.Now().Add(retention).Truncate(time.Second).Add(time.Second)
		if err := imm.SetRetention(ctxT(t), k, storage.RetentionGovernance, until); err != nil {
			t.Fatalf("SetRetention: %v", err)
		}
		if err := b.Delete(ctxT(t), k); !errors.Is(err, storage.ErrImmutable) {
			t.Fatalf("Delete after SetRetention: want ErrImmutable, got %v", err)
		}
		// Extending is always allowed.
		if err := imm.SetRetention(ctxT(t), k, storage.RetentionGovernance, until.Add(time.Second)); err != nil {
			t.Fatalf("extend retention: %v", err)
		}
		time.Sleep(time.Until(until.Add(time.Second)) + 1500*time.Millisecond)
		if err := b.Delete(ctxT(t), k); err != nil {
			t.Fatalf("Delete after expiry: %v", err)
		}
	})

	if b.Capabilities().LegalHold {
		t.Run("LegalHold", func(t *testing.T) {
			k := p + "worm/hold"
			put(t, b, k, []byte("held"), storage.PutOptions{LegalHold: true})
			oi, err := b.Stat(ctxT(t), k)
			if err != nil {
				t.Fatal(err)
			}
			if !oi.LegalHold {
				t.Error("LegalHold not reported by Stat")
			}
			if err := b.Delete(ctxT(t), k); !errors.Is(err, storage.ErrImmutable) {
				t.Fatalf("Delete held: want ErrImmutable, got %v", err)
			}
			if err := imm.SetLegalHold(ctxT(t), k, false); err != nil {
				t.Fatalf("release hold: %v", err)
			}
			if err := b.Delete(ctxT(t), k); err != nil {
				t.Fatalf("Delete after release: %v", err)
			}
			k2 := p + "worm/hold2"
			put(t, b, k2, []byte("x"), storage.PutOptions{})
			if err := imm.SetLegalHold(ctxT(t), k2, true); err != nil {
				t.Fatalf("place hold: %v", err)
			}
			if err := b.Delete(ctxT(t), k2); !errors.Is(err, storage.ErrImmutable) {
				t.Fatalf("Delete after SetLegalHold: want ErrImmutable, got %v", err)
			}
			if err := imm.SetLegalHold(ctxT(t), k2, false); err != nil {
				t.Fatal(err)
			}
			if err := b.Delete(ctxT(t), k2); err != nil {
				t.Fatal(err)
			}
		})
	}
}
