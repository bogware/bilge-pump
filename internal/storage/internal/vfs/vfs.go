// Package vfs implements storage.Backend on top of a minimal remote
// filesystem driver (SFTP, WebDAV, rclone). It provides key validation and
// portable encoding, sidecar metadata (ContentType / Metadata are stored as
// JSON under .bilge-pump-meta/), hidden temp/meta directories and lexically
// sorted listing, so drivers only implement plain file operations.
//
// These backends do not support WORM retention or legal holds.
package vfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
	"time"

	"github.com/bogware/bilge-pump/internal/storage"
	"github.com/bogware/bilge-pump/internal/storage/internal/objkey"
)

// ErrUnsupported is returned by drivers that cannot perform exclusive writes.
var ErrUnsupported = errors.New("unsupported by driver")

// FileInfo describes a remote file. Path is root-relative and encoded.
type FileInfo struct {
	Path    string
	Size    int64
	ModTime time.Time
	ETag    string
}

// Driver performs file operations relative to the backend root. All paths
// are slash-separated, root-relative and already encoded. Missing files
// must be reported with errors matching fs.ErrNotExist.
type Driver interface {
	// WriteAtomic writes r to path, replacing any existing file. Readers
	// must never observe partial content.
	WriteAtomic(ctx context.Context, path string, r io.Reader, size int64) error
	// WriteExclusive writes r to path only if it does not exist, returning
	// storage.ErrAlreadyExists otherwise, or ErrUnsupported.
	WriteExclusive(ctx context.Context, path string, r io.Reader, size int64) error
	// Read opens path at offset; length < 0 reads to the end.
	Read(ctx context.Context, path string, offset, length int64) (io.ReadCloser, error)
	// Stat describes a regular file.
	Stat(ctx context.Context, path string) (FileInfo, error)
	// Walk calls fn for every regular file below dir ("" = root), in any
	// order. A missing dir is not an error.
	Walk(ctx context.Context, dir string, fn func(FileInfo) error) error
	// Remove deletes a file; missing files are not an error.
	Remove(ctx context.Context, path string) error
	// AtomicCreate reports whether WriteExclusive is supported.
	AtomicCreate() bool
	Close() error
}

// Backend adapts a Driver to storage.Backend.
type Backend struct {
	name, kind string
	d          Driver
	caps       storage.Capabilities
}

var _ storage.Backend = (*Backend)(nil)

// New wraps a driver.
func New(kind, name string, d Driver, caps storage.Capabilities) *Backend {
	caps.AtomicCreate = d.AtomicCreate()
	caps.ObjectLock, caps.LegalHold = false, false
	return &Backend{name: name, kind: kind, d: d, caps: caps}
}

// Name implements storage.Backend.
func (b *Backend) Name() string { return b.name }

// Kind implements storage.Backend.
func (b *Backend) Kind() string { return b.kind }

// Capabilities implements storage.Backend.
func (b *Backend) Capabilities() storage.Capabilities { return b.caps }

// Driver returns the underlying driver.
func (b *Backend) Driver() Driver { return b.d }

func encode(key string) (string, error) {
	if err := objkey.Validate(key); err != nil {
		return "", err
	}
	return objkey.EncodePath(key), nil
}

func sidecarPath(enc string) string { return objkey.MetaDir + "/" + enc + ".json" }

func notFound(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return objkey.Mark(storage.ErrNotFound, err)
	}
	return err
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// Put implements storage.Backend.
func (b *Backend) Put(ctx context.Context, key string, r io.Reader, size int64, opts storage.PutOptions) error {
	enc, err := encode(key)
	if err != nil {
		return objkey.Wrap(b.kind, "put", key, err)
	}
	if err := ctx.Err(); err != nil {
		return objkey.Wrap(b.kind, "put", key, err)
	}
	if !opts.RetainUntil.IsZero() || opts.LegalHold {
		return objkey.Wrap(b.kind, "put", key, fmt.Errorf("retention and legal hold: %w", storage.ErrNotSupported))
	}
	body := ctxReader{ctx, r}
	if opts.IfNotExists {
		if !b.d.AtomicCreate() {
			return objkey.Wrap(b.kind, "put", key, storage.ErrNotSupported)
		}
		err = b.d.WriteExclusive(ctx, enc, body, size)
	} else {
		err = b.d.WriteAtomic(ctx, enc, body, size)
	}
	if err != nil {
		if errors.Is(err, ErrUnsupported) {
			err = objkey.Mark(storage.ErrNotSupported, err)
		}
		return objkey.Wrap(b.kind, "put", key, err)
	}
	sc := objkey.SidecarFromPut(opts)
	if sc.Empty() {
		if err := b.d.Remove(ctx, sidecarPath(enc)); err != nil {
			return objkey.Wrap(b.kind, "put", key, fmt.Errorf("removing stale metadata: %w", err))
		}
		return nil
	}
	data, err := objkey.MarshalSidecar(sc)
	if err != nil {
		return objkey.Wrap(b.kind, "put", key, err)
	}
	if err := b.d.WriteAtomic(ctx, sidecarPath(enc), bytes.NewReader(data), int64(len(data))); err != nil {
		return objkey.Wrap(b.kind, "put", key, fmt.Errorf("writing metadata: %w", err))
	}
	return nil
}

// Get implements storage.Backend.
func (b *Backend) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	return b.GetRange(ctx, key, 0, -1)
}

// GetRange implements storage.Backend.
func (b *Backend) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	enc, err := encode(key)
	if err != nil {
		return nil, objkey.Wrap(b.kind, "get", key, err)
	}
	if length == 0 {
		if _, err := b.d.Stat(ctx, enc); err != nil {
			return nil, objkey.Wrap(b.kind, "get", key, notFound(err))
		}
		return io.NopCloser(strings.NewReader("")), nil
	}
	rc, err := b.d.Read(ctx, enc, offset, length)
	if err != nil {
		return nil, objkey.Wrap(b.kind, "get", key, notFound(err))
	}
	return rc, nil
}

// Stat implements storage.Backend.
func (b *Backend) Stat(ctx context.Context, key string) (storage.ObjectInfo, error) {
	enc, err := encode(key)
	if err != nil {
		return storage.ObjectInfo{}, objkey.Wrap(b.kind, "stat", key, err)
	}
	fi, err := b.d.Stat(ctx, enc)
	if err != nil {
		return storage.ObjectInfo{}, objkey.Wrap(b.kind, "stat", key, notFound(err))
	}
	info := storage.ObjectInfo{Key: key, Size: fi.Size, ModTime: fi.ModTime, ETag: fi.ETag}
	rc, err := b.d.Read(ctx, sidecarPath(enc), 0, -1)
	switch {
	case err == nil:
		data, rerr := io.ReadAll(io.LimitReader(rc, 1<<20))
		rc.Close()
		if rerr != nil {
			return storage.ObjectInfo{}, objkey.Wrap(b.kind, "stat", key, rerr)
		}
		if sc, perr := objkey.UnmarshalSidecar(data); perr == nil {
			sc.Apply(&info)
		}
	case errors.Is(err, fs.ErrNotExist):
	default:
		return storage.ObjectInfo{}, objkey.Wrap(b.kind, "stat", key, err)
	}
	return info, nil
}

// List implements storage.Backend.
func (b *Backend) List(ctx context.Context, prefix string, fn func(storage.ObjectInfo) error) error {
	if err := objkey.ValidatePrefix(prefix); err != nil {
		return objkey.Wrap(b.kind, "list", prefix, err)
	}
	dir := ""
	if d := objkey.ListDir(prefix); d != "" {
		dir = objkey.EncodePath(d)
	}
	var items []storage.ObjectInfo
	err := b.d.Walk(ctx, dir, func(fi FileInfo) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if objkey.IsInternal(fi.Path) {
			return nil
		}
		key, err := objkey.DecodePath(fi.Path)
		if err != nil || !strings.HasPrefix(key, prefix) {
			return nil //nolint:nilerr // foreign files are ignored
		}
		items = append(items, storage.ObjectInfo{Key: key, Size: fi.Size, ModTime: fi.ModTime, ETag: fi.ETag})
		return nil
	})
	if err != nil {
		return objkey.Wrap(b.kind, "list", prefix, err)
	}
	return objkey.EmitSorted(items, fn)
}

// Delete implements storage.Backend.
func (b *Backend) Delete(ctx context.Context, key string) error {
	enc, err := encode(key)
	if err != nil {
		return objkey.Wrap(b.kind, "delete", key, err)
	}
	if err := b.d.Remove(ctx, enc); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return objkey.Wrap(b.kind, "delete", key, err)
	}
	if err := b.d.Remove(ctx, sidecarPath(enc)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return objkey.Wrap(b.kind, "delete", key, err)
	}
	return nil
}

// Close implements storage.Backend.
func (b *Backend) Close() error { return b.d.Close() }
