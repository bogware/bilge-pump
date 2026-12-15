// Package filesystem implements storage.Backend on a local or network
// filesystem (local disks, NAS mounts, SMB/UNC paths).
//
// Layout: each key maps to a file below <path>/<prefix>. Key segments are
// encoded with a reversible, platform-independent escaping (see
// objkey.EncodeSegment) so the same directory can be read on Windows, macOS
// and Linux. Writes are atomic: data goes to a temp file under .bilge-pump-tmp,
// is fsynced and renamed into place.
//
// Immutability is best-effort: retention and legal holds are recorded in
// sidecar files under .bilge-pump-meta and enforced by this backend, optionally
// combined with read-only file permissions. Anyone with filesystem access can
// bypass this; use object storage with Object Lock for tamper-proof WORM.
package filesystem

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/storage"
	"github.com/bogware/bilge-pump/internal/storage/internal/objkey"
)

const kind = "filesystem"

func init() {
	storage.Register(kind, func(_ context.Context, name string, cfg config.Storage, _ storage.SecretLookup) (storage.Backend, error) {
		if cfg.Filesystem == nil || cfg.Filesystem.Path == "" {
			return nil, errors.New("filesystem storage: path is required")
		}
		return New(name, cfg.Prefix, *cfg.Filesystem)
	})
}

// Backend stores objects as files.
type Backend struct {
	name     string
	root     string // absolute, includes prefix
	fsync    bool
	readOnly bool
	now      func() time.Time
}

var (
	_ storage.Backend   = (*Backend)(nil)
	_ storage.Immutable = (*Backend)(nil)
)

// New creates a filesystem backend rooted at cfg.Path/prefix. The directory
// is created if needed.
func New(name, prefix string, cfg config.FilesystemStorage) (*Backend, error) {
	p, err := objkey.NormalizePrefix(prefix)
	if err != nil {
		return nil, err
	}
	base, err := filepath.Abs(cfg.Path)
	if err != nil {
		return nil, fmt.Errorf("filesystem storage: %w", err)
	}
	root := base
	if p != "" {
		root = filepath.Join(base, filepath.FromSlash(objkey.EncodePath(strings.TrimSuffix(p, "/"))))
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, fmt.Errorf("filesystem storage: creating %s: %w", root, err)
	}
	b := &Backend{name: name, root: root, fsync: config.BoolOr(cfg.Fsync, true), readOnly: cfg.ReadOnlyFiles, now: time.Now}
	b.sweepTemp(staleTempAge)
	return b, nil
}

// staleTempAge is how old a temp file must be before sweepTemp removes it.
// It is far longer than any single object write, so files of writes still
// in progress in other processes are never touched.
const staleTempAge = 24 * time.Hour

// sweepTemp removes temp files left under .bilge-pump-tmp by writers that were
// killed or crashed mid-write. Best effort: errors are ignored.
func (b *Backend) sweepTemp(olderThan time.Duration) {
	dir := filepath.Join(b.root, objkey.TmpDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := b.now().Add(-olderThan)
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		if fi, err := e.Info(); err == nil && fi.ModTime().Before(cutoff) {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// Name implements storage.Backend.
func (b *Backend) Name() string { return b.name }

// Kind implements storage.Backend.
func (b *Backend) Kind() string { return kind }

// Root returns the absolute directory holding objects.
func (b *Backend) Root() string { return b.root }

// Capabilities implements storage.Backend.
func (b *Backend) Capabilities() storage.Capabilities {
	return storage.Capabilities{ObjectLock: true, LegalHold: true, AtomicCreate: true, RangeRead: true}
}

func (b *Backend) path(key string) (string, error) {
	if err := objkey.Validate(key); err != nil {
		return "", err
	}
	return filepath.Join(b.root, filepath.FromSlash(objkey.EncodePath(key))), nil
}

func (b *Backend) sidecarPath(key string) string {
	return filepath.Join(b.root, objkey.MetaDir, filepath.FromSlash(objkey.EncodePath(key))+".json")
}

func (b *Backend) readSidecar(key string) (objkey.Sidecar, error) {
	var data []byte
	err := retry(beingRemoved, func() (err error) {
		data, err = os.ReadFile(b.sidecarPath(key))
		return err
	})
	if errors.Is(err, fs.ErrNotExist) {
		return objkey.Sidecar{}, nil
	}
	if err != nil {
		return objkey.Sidecar{}, err
	}
	return objkey.UnmarshalSidecar(data)
}

func (b *Backend) writeSidecar(key string, sc objkey.Sidecar) error {
	p := b.sidecarPath(key)
	if sc.Empty() {
		return remove(p)
	}
	data, err := objkey.MarshalSidecar(sc)
	if err != nil {
		return err
	}
	tmp, err := b.writeTemp(strings.NewReader(string(data)))
	if err != nil {
		return err
	}
	return b.commit(tmp, p)
}

func randName() string {
	var r [12]byte
	_, _ = rand.Read(r[:])
	return hex.EncodeToString(r[:])
}

// writeTemp writes r to a new temp file under .bilge-pump-tmp and returns its path.
func (b *Backend) writeTemp(r io.Reader) (string, error) {
	dir := filepath.Join(b.root, objkey.TmpDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	tmp := filepath.Join(dir, randName())
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	_, err = io.Copy(f, r)
	if err == nil && b.fsync {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return tmp, nil
}

// commit renames tmp onto dst, replacing it.
func (b *Backend) commit(tmp, dst string) error {
	err := retry(interrupted, func() error {
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return err
		}
		err := os.Rename(tmp, dst)
		if err != nil {
			// Windows refuses to replace read-only files.
			if fi, statErr := os.Stat(dst); statErr == nil && fi.Mode().Perm()&0o200 == 0 {
				_ = os.Chmod(dst, 0o600)
				err = os.Rename(tmp, dst)
			}
		}
		return err
	})
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	b.syncDir(filepath.Dir(dst))
	return nil
}

// commitExclusive links tmp to dst only if dst does not exist.
func (b *Backend) commitExclusive(tmp, dst string) error {
	defer os.Remove(tmp)
	return retry(interrupted, func() error { return b.linkExclusive(tmp, dst) })
}

func (b *Backend) linkExclusive(tmp, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	err := os.Link(tmp, dst)
	if err == nil {
		b.syncDir(filepath.Dir(dst))
		return nil
	}
	if errors.Is(err, fs.ErrExist) {
		return storage.ErrAlreadyExists
	}
	// Filesystems without hard links (FAT, some SMB shares): fall back to an
	// exclusive create and copy. Existence is still decided atomically.
	in, oerr := os.Open(tmp)
	if oerr != nil {
		return oerr
	}
	defer in.Close()
	out, cerr := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(cerr, fs.ErrExist) {
		return storage.ErrAlreadyExists
	}
	if cerr != nil {
		return cerr
	}
	_, err = io.Copy(out, in)
	if err == nil && b.fsync {
		err = out.Sync()
	}
	if c := out.Close(); err == nil {
		err = c
	}
	if err != nil {
		_ = os.Remove(dst)
	}
	return err
}

func (b *Backend) syncDir(dir string) {
	if !b.fsync || runtime.GOOS == "windows" {
		return
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

// Put implements storage.Backend.
func (b *Backend) Put(ctx context.Context, key string, r io.Reader, _ int64, opts storage.PutOptions) error {
	dst, err := b.path(key)
	if err != nil {
		return objkey.Wrap(kind, "put", key, err)
	}
	if err := ctx.Err(); err != nil {
		return objkey.Wrap(kind, "put", key, err)
	}
	cur, err := b.readSidecar(key)
	if err != nil {
		return objkey.Wrap(kind, "put", key, err)
	}
	if cur.Locked(b.now()) && !opts.IfNotExists {
		if _, statErr := os.Stat(dst); statErr == nil {
			return objkey.Wrap(kind, "put", key, storage.ErrImmutable)
		}
	}
	tmp, err := b.writeTemp(ctxReader{ctx: ctx, r: r})
	if err != nil {
		return objkey.Wrap(kind, "put", key, err)
	}
	if opts.IfNotExists {
		err = b.commitExclusive(tmp, dst)
	} else {
		err = b.commit(tmp, dst)
	}
	if err != nil {
		return objkey.Wrap(kind, "put", key, err)
	}
	if err := b.writeSidecar(key, objkey.SidecarFromPut(opts)); err != nil {
		return objkey.Wrap(kind, "put", key, fmt.Errorf("writing metadata: %w", err))
	}
	if b.readOnly {
		_ = os.Chmod(dst, 0o400)
	}
	return nil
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

func notFound(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return objkey.Mark(storage.ErrNotFound, err)
	}
	return err
}

// Get implements storage.Backend.
func (b *Backend) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	return b.GetRange(ctx, key, 0, -1)
}

// GetRange implements storage.Backend.
func (b *Backend) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	p, err := b.path(key)
	if err != nil {
		return nil, objkey.Wrap(kind, "get", key, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, objkey.Wrap(kind, "get", key, err)
	}
	var f *os.File
	err = retry(beingRemoved, func() (err error) {
		f, err = os.Open(p)
		return err
	})
	if err != nil {
		return nil, objkey.Wrap(kind, "get", key, notFound(err))
	}
	if fi, err := f.Stat(); err == nil && fi.IsDir() {
		f.Close()
		return nil, objkey.Wrap(kind, "get", key, storage.ErrNotFound)
	}
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			f.Close()
			return nil, objkey.Wrap(kind, "get", key, err)
		}
	}
	if length < 0 {
		return f, nil
	}
	return struct {
		io.Reader
		io.Closer
	}{io.LimitReader(f, length), f}, nil
}

// Stat implements storage.Backend.
func (b *Backend) Stat(ctx context.Context, key string) (storage.ObjectInfo, error) {
	p, err := b.path(key)
	if err != nil {
		return storage.ObjectInfo{}, objkey.Wrap(kind, "stat", key, err)
	}
	if err := ctx.Err(); err != nil {
		return storage.ObjectInfo{}, objkey.Wrap(kind, "stat", key, err)
	}
	fi, err := os.Stat(p)
	if err != nil {
		return storage.ObjectInfo{}, objkey.Wrap(kind, "stat", key, notFound(err))
	}
	if fi.IsDir() {
		return storage.ObjectInfo{}, objkey.Wrap(kind, "stat", key, storage.ErrNotFound)
	}
	info := storage.ObjectInfo{Key: key, Size: fi.Size(), ModTime: fi.ModTime()}
	sc, err := b.readSidecar(key)
	if err != nil {
		return storage.ObjectInfo{}, objkey.Wrap(kind, "stat", key, err)
	}
	sc.Apply(&info)
	return info, nil
}

// List implements storage.Backend.
func (b *Backend) List(ctx context.Context, prefix string, fn func(storage.ObjectInfo) error) error {
	if err := objkey.ValidatePrefix(prefix); err != nil {
		return objkey.Wrap(kind, "list", prefix, err)
	}
	start := b.root
	if dir := objkey.ListDir(prefix); dir != "" {
		start = filepath.Join(b.root, filepath.FromSlash(objkey.EncodePath(dir)))
	}
	var items []storage.ObjectInfo
	err := retry(beingRemoved, func() (err error) {
		items, err = b.walk(ctx, start, prefix)
		return err
	})
	if err != nil {
		return objkey.Wrap(kind, "list", prefix, err)
	}
	return objkey.EmitSorted(items, fn)
}

// beingRemoved reports whether err can be the result of another process
// using or deleting a file or directory at this moment. Windows refuses to
// open or delete it until that is over (sharing violation or access denied).
func beingRemoved(err error) bool {
	return runtime.GOOS == "windows" && (errors.Is(err, syscall.Errno(32)) || errors.Is(err, fs.ErrPermission))
}

// interrupted is beingRemoved for creating a file, which also fails when
// another process removes the empty directory just before (see pruneDirs).
// os.MkdirAll reports that as "file exists" when it happens during the call,
// and renaming on macOS as "invalid argument".
func interrupted(err error) bool {
	return beingRemoved(err) || errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrExist) ||
		runtime.GOOS == "darwin" && errors.Is(err, syscall.EINVAL)
}

// retry repeats op for up to about a second while temporary says that its
// error can go away by itself.
func retry(temporary func(error) bool, op func() error) error {
	for wait := 5 * time.Millisecond; ; wait *= 2 {
		err := op()
		if err == nil || !temporary(err) || wait > 640*time.Millisecond {
			return err
		}
		time.Sleep(wait)
	}
}

// remove deletes a file. A missing one is not an error.
func remove(p string) error {
	err := retry(beingRemoved, func() error {
		err := os.Remove(p)
		if err != nil && runtime.GOOS == "windows" {
			_ = os.Chmod(p, 0o600) // read-only files can't be deleted
			err = os.Remove(p)
		}
		return err
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func (b *Backend) walk(ctx context.Context, start, prefix string) ([]storage.ObjectInfo, error) {
	var items []storage.ObjectInfo
	err := filepath.WalkDir(start, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		rel, rerr := filepath.Rel(b.root, p)
		if rerr != nil {
			return rerr
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel != "." && objkey.IsInternal(rel) {
				return filepath.SkipDir
			}
			return nil
		}
		key, derr := objkey.DecodePath(rel)
		if derr != nil || !strings.HasPrefix(key, prefix) {
			return nil //nolint:nilerr // foreign files are ignored
		}
		fi, ierr := d.Info()
		if ierr != nil {
			return nil //nolint:nilerr // removed concurrently
		}
		items = append(items, storage.ObjectInfo{Key: key, Size: fi.Size(), ModTime: fi.ModTime()})
		return nil
	})
	return items, err
}

// Delete implements storage.Backend.
func (b *Backend) Delete(ctx context.Context, key string) error {
	p, err := b.path(key)
	if err != nil {
		return objkey.Wrap(kind, "delete", key, err)
	}
	if err := ctx.Err(); err != nil {
		return objkey.Wrap(kind, "delete", key, err)
	}
	sc, err := b.readSidecar(key)
	if err != nil {
		return objkey.Wrap(kind, "delete", key, err)
	}
	if _, statErr := os.Stat(p); statErr == nil && sc.Locked(b.now()) {
		return objkey.Wrap(kind, "delete", key, storage.ErrImmutable)
	}
	if err := remove(p); err != nil {
		return objkey.Wrap(kind, "delete", key, err)
	}
	if err := remove(b.sidecarPath(key)); err != nil {
		return objkey.Wrap(kind, "delete", key, err)
	}
	b.pruneDirs(filepath.Dir(p))
	b.pruneDirs(filepath.Dir(b.sidecarPath(key)))
	return nil
}

// pruneDirs removes empty parent directories up to the root.
func (b *Backend) pruneDirs(dir string) {
	for dir != b.root && strings.HasPrefix(dir, b.root) {
		if err := os.Remove(dir); err != nil {
			return
		}
		dir = filepath.Dir(dir)
	}
}

// SetRetention implements storage.Immutable.
func (b *Backend) SetRetention(ctx context.Context, key string, mode storage.RetentionMode, until time.Time) error {
	return b.updateSidecar(ctx, "set retention", key, func(sc *objkey.Sidecar) error {
		if err := objkey.CheckRetentionChange(*sc, mode, until, b.now()); err != nil {
			return err
		}
		sc.Retention, sc.RetainUntil = mode, until
		return nil
	})
}

// SetLegalHold implements storage.Immutable.
func (b *Backend) SetLegalHold(ctx context.Context, key string, on bool) error {
	return b.updateSidecar(ctx, "set legal hold", key, func(sc *objkey.Sidecar) error {
		sc.LegalHold = on
		return nil
	})
}

func (b *Backend) updateSidecar(ctx context.Context, op, key string, mut func(*objkey.Sidecar) error) error {
	p, err := b.path(key)
	if err != nil {
		return objkey.Wrap(kind, op, key, err)
	}
	if err := ctx.Err(); err != nil {
		return objkey.Wrap(kind, op, key, err)
	}
	if _, err := os.Stat(p); err != nil {
		return objkey.Wrap(kind, op, key, notFound(err))
	}
	sc, err := b.readSidecar(key)
	if err != nil {
		return objkey.Wrap(kind, op, key, err)
	}
	if err := mut(&sc); err != nil {
		return objkey.Wrap(kind, op, key, err)
	}
	return objkey.Wrap(kind, op, key, b.writeSidecar(key, sc))
}

// Close implements storage.Backend.
func (b *Backend) Close() error { return nil }
