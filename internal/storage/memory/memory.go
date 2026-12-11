// Package memory provides an in-memory storage.Backend for tests. It
// implements storage.Immutable so retention and legal-hold logic can be
// exercised without a cloud provider. It is intentionally not registered in
// the storage registry.
package memory

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // ETag only, not a security boundary
	"encoding/hex"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bogware/bilge-pump/internal/storage"
)

type object struct {
	data []byte
	info storage.ObjectInfo
}

// Backend is an in-memory object store.
type Backend struct {
	name string
	caps storage.Capabilities

	mu      sync.RWMutex
	objects map[string]*object
	// Now is used for retention checks (overridable in tests).
	Now func() time.Time
}

// Option configures a Backend.
type Option func(*Backend)

// WithoutObjectLock disables ObjectLock/LegalHold capabilities.
func WithoutObjectLock() Option {
	return func(b *Backend) { b.caps.ObjectLock, b.caps.LegalHold = false, false }
}

// WithoutAtomicCreate disables the AtomicCreate capability.
func WithoutAtomicCreate() Option {
	return func(b *Backend) { b.caps.AtomicCreate = false }
}

// New returns an empty backend.
func New(name string, opts ...Option) *Backend {
	b := &Backend{
		name:    name,
		caps:    storage.Capabilities{ObjectLock: true, LegalHold: true, AtomicCreate: true, RangeRead: true},
		objects: map[string]*object{},
		Now:     time.Now,
	}
	for _, o := range opts {
		o(b)
	}
	return b
}

// Name implements storage.Backend.
func (b *Backend) Name() string { return b.name }

// Kind implements storage.Backend.
func (b *Backend) Kind() string { return "memory" }

// Capabilities implements storage.Backend.
func (b *Backend) Capabilities() storage.Capabilities { return b.caps }

func validKey(key string) error {
	if key == "" || strings.HasPrefix(key, "/") || strings.Contains(key, "\\") {
		return fmt.Errorf("invalid key %q", key)
	}
	for _, seg := range strings.Split(key, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("invalid key %q", key)
		}
	}
	return nil
}

func (b *Backend) locked(o *object) bool {
	return o.info.LegalHold || (!o.info.RetainUntil.IsZero() && o.info.RetainUntil.After(b.Now()))
}

// Put implements storage.Backend.
func (b *Backend) Put(ctx context.Context, key string, r io.Reader, _ int64, opts storage.PutOptions) error {
	if err := validKey(key); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if (!opts.RetainUntil.IsZero() || opts.Retention != storage.RetentionNone) && !b.caps.ObjectLock {
		return fmt.Errorf("put %s: retention: %w", key, storage.ErrNotSupported)
	}
	if opts.LegalHold && !b.caps.LegalHold {
		return fmt.Errorf("put %s: legal hold: %w", key, storage.ErrNotSupported)
	}
	if opts.IfNotExists && !b.caps.AtomicCreate {
		return fmt.Errorf("put %s: if-not-exists: %w", key, storage.ErrNotSupported)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return fmt.Errorf("put %s: %w", key, err)
	}
	sum := md5.Sum(data) //nolint:gosec
	md := map[string]string{}
	for k, v := range opts.Metadata {
		md[k] = v
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if old, ok := b.objects[key]; ok {
		if opts.IfNotExists {
			return fmt.Errorf("put %s: %w", key, storage.ErrAlreadyExists)
		}
		if b.locked(old) {
			return fmt.Errorf("put %s: %w", key, storage.ErrImmutable)
		}
	}
	b.objects[key] = &object{data: data, info: storage.ObjectInfo{
		Key: key, Size: int64(len(data)), ModTime: b.Now(), ETag: hex.EncodeToString(sum[:]),
		ContentType: opts.ContentType, Metadata: md, RetainUntil: opts.RetainUntil,
		Retention: opts.Retention, LegalHold: opts.LegalHold, StorageClass: opts.StorageClass,
	}}
	return nil
}

// Get implements storage.Backend.
func (b *Backend) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	return b.GetRange(ctx, key, 0, -1)
}

// GetRange implements storage.Backend.
func (b *Backend) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b.mu.RLock()
	o, ok := b.objects[key]
	b.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("get %s: %w", key, storage.ErrNotFound)
	}
	data := o.data
	if offset > int64(len(data)) {
		offset = int64(len(data))
	}
	data = data[offset:]
	if length >= 0 && length < int64(len(data)) {
		data = data[:length]
	}
	return io.NopCloser(bytes.NewReader(append([]byte(nil), data...))), nil
}

// Stat implements storage.Backend.
func (b *Backend) Stat(ctx context.Context, key string) (storage.ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return storage.ObjectInfo{}, err
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	o, ok := b.objects[key]
	if !ok {
		return storage.ObjectInfo{}, fmt.Errorf("stat %s: %w", key, storage.ErrNotFound)
	}
	return o.info, nil
}

// List implements storage.Backend.
func (b *Backend) List(ctx context.Context, prefix string, fn func(storage.ObjectInfo) error) error {
	b.mu.RLock()
	infos := make([]storage.ObjectInfo, 0)
	for k, o := range b.objects {
		if strings.HasPrefix(k, prefix) {
			infos = append(infos, o.info)
		}
	}
	b.mu.RUnlock()
	sort.Slice(infos, func(i, j int) bool { return infos[i].Key < infos[j].Key })
	for _, i := range infos {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(i); err != nil {
			return err
		}
	}
	return nil
}

// Delete implements storage.Backend.
func (b *Backend) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	o, ok := b.objects[key]
	if !ok {
		return nil
	}
	if b.locked(o) {
		return fmt.Errorf("delete %s: %w", key, storage.ErrImmutable)
	}
	delete(b.objects, key)
	return nil
}

// Close implements storage.Backend.
func (b *Backend) Close() error { return nil }

// SetRetention implements storage.Immutable. Compliance-mode retention can
// only be extended, never shortened.
func (b *Backend) SetRetention(ctx context.Context, key string, mode storage.RetentionMode, until time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !b.caps.ObjectLock {
		return storage.ErrNotSupported
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	o, ok := b.objects[key]
	if !ok {
		return fmt.Errorf("set retention %s: %w", key, storage.ErrNotFound)
	}
	if o.info.Retention == storage.RetentionCompliance && until.Before(o.info.RetainUntil) {
		return fmt.Errorf("set retention %s: cannot shorten compliance retention: %w", key, storage.ErrImmutable)
	}
	o.info.Retention = mode
	o.info.RetainUntil = until
	return nil
}

// SetLegalHold implements storage.Immutable.
func (b *Backend) SetLegalHold(ctx context.Context, key string, on bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !b.caps.LegalHold {
		return storage.ErrNotSupported
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	o, ok := b.objects[key]
	if !ok {
		return fmt.Errorf("legal hold %s: %w", key, storage.ErrNotFound)
	}
	o.info.LegalHold = on
	return nil
}

// Corrupt flips a byte of an object (tests).
func (b *Backend) Corrupt(key string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	o, ok := b.objects[key]
	if !ok || len(o.data) == 0 {
		return false
	}
	o.data = append([]byte(nil), o.data...)
	o.data[len(o.data)/2] ^= 0xFF
	return true
}

// Remove deletes an object ignoring retention (tests).
func (b *Backend) Remove(key string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.objects, key)
}

// Keys returns all keys sorted (tests).
func (b *Backend) Keys() []string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make([]string, 0, len(b.objects))
	for k := range b.objects {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

var (
	_ storage.Backend   = (*Backend)(nil)
	_ storage.Immutable = (*Backend)(nil)
)
