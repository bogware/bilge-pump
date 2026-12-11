// Package webdav implements storage.Backend on a WebDAV server.
//
// Uploads stream (chunked transfer when the size is unknown) into a temp
// collection and are moved into place with MOVE. Exclusive creates use
// MOVE with "Overwrite: F", which servers evaluate atomically.
package webdav

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/studio-b12/gowebdav"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/storage"
	"github.com/bogware/bilge-pump/internal/storage/internal/objkey"
	"github.com/bogware/bilge-pump/internal/storage/internal/vfs"
	"github.com/bogware/bilge-pump/internal/version"
)

const kind = "webdav"

func init() {
	storage.Register(kind, func(ctx context.Context, name string, cfg config.Storage, secrets storage.SecretLookup) (storage.Backend, error) {
		if cfg.WebDAV == nil {
			return nil, errors.New("webdav storage: webdav section is required")
		}
		return New(ctx, name, cfg.Prefix, *cfg.WebDAV, secrets)
	})
}

// New connects to a WebDAV server.
func New(ctx context.Context, name, prefix string, cfg config.WebDAVStorage, secrets storage.SecretLookup) (storage.Backend, error) {
	if cfg.URL == "" {
		return nil, errors.New("webdav storage: url is required")
	}
	p, err := objkey.NormalizePrefix(prefix)
	if err != nil {
		return nil, err
	}
	pw := ""
	if cfg.Password != "" && secrets != nil {
		if pw, err = secrets(ctx, string(cfg.Password)); err != nil {
			return nil, fmt.Errorf("webdav storage: password: %w", err)
		}
	}
	c := gowebdav.NewClient(strings.TrimRight(cfg.URL, "/"), cfg.Username, pw)
	c.SetTimeout(0) // per-request deadlines come from contexts / transport
	c.SetHeader("User-Agent", version.UserAgent())
	c.SetTransport(&http.Transport{Proxy: http.ProxyFromEnvironment, MaxIdleConnsPerHost: 16, IdleConnTimeout: 90 * time.Second, ResponseHeaderTimeout: 5 * time.Minute})
	root := "/"
	if p != "" {
		root = "/" + objkey.EncodePath(strings.TrimSuffix(p, "/"))
	}
	d := &driver{c: c, root: root}
	if err := c.MkdirAll(root, 0o750); err != nil {
		return nil, objkey.Wrap(kind, "connect", "", err)
	}
	return vfs.New(kind, name, d, storage.Capabilities{RangeRead: true}), nil
}

type driver struct {
	c    *gowebdav.Client
	root string
	dirs sync.Map // collections known to exist
}

// transient reports WebDAV errors worth retrying: 423 Locked (concurrent
// MKCOL on some servers), 409 Conflict races and 5xx responses.
func transient(err error) bool {
	for _, code := range []int{http.StatusLocked, http.StatusConflict, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout} {
		if gowebdav.IsErrCode(err, code) {
			return true
		}
	}
	return false
}

// beforeBody reports whether err happened before the request body was
// consumed (parent collection creation), so the upload can be retried.
func beforeBody(err error) bool {
	var pe *os.PathError
	return errors.As(err, &pe) && (pe.Op == "MkdirAll" || pe.Op == "Mkdir") && transient(err)
}

// ensureDir creates a collection and its parents. Some servers (rclone)
// answer MOVE into a missing collection with 403 instead of 409.
func (d *driver) ensureDir(ctx context.Context, dir string) error {
	if dir == "/" || dir == "." || dir == "" {
		return nil
	}
	if _, ok := d.dirs.Load(dir); ok {
		return nil
	}
	err := objkey.Retry(ctx, 6, transient, func() error { return d.c.MkdirAll(dir, 0o750) })
	if err != nil {
		return mapErr(err)
	}
	d.dirs.Store(dir, true)
	return nil
}

func (d *driver) abs(rel string) string {
	if rel == "" {
		return d.root
	}
	return path.Join(d.root, rel)
}

func mapErr(err error) error {
	if err == nil {
		return nil
	}
	if gowebdav.IsErrNotFound(err) {
		return objkey.Mark(fs.ErrNotExist, err)
	}
	if gowebdav.IsErrCode(err, http.StatusPreconditionFailed) {
		return objkey.Mark(storage.ErrAlreadyExists, err)
	}
	return err
}

func randName() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (d *driver) upload(ctx context.Context, r io.Reader, size int64) (string, error) {
	tmpDir := path.Join(d.root, objkey.TmpDir)
	if err := d.ensureDir(ctx, tmpDir); err != nil {
		return "", err
	}
	tmp := path.Join(tmpDir, randName())
	if size < 0 {
		size = -1 // chunked transfer encoding
	}
	err := objkey.Retry(ctx, 6, beforeBody, func() error { return d.c.WriteStreamWithLength(tmp, r, size, 0o640) })
	if err != nil {
		return "", mapErr(err)
	}
	return tmp, nil
}

func (d *driver) move(ctx context.Context, rel string, r io.Reader, size int64, overwrite bool) error {
	dst := d.abs(rel)
	if err := d.ensureDir(ctx, path.Dir(dst)); err != nil {
		return err
	}
	tmp, err := d.upload(ctx, r, size)
	if err != nil {
		return err
	}
	err = d.c.Rename(tmp, dst, overwrite)
	if err != nil && gowebdav.IsErrCode(err, http.StatusForbidden) {
		// The collection may have been removed concurrently; recreate once.
		d.dirs.Delete(path.Dir(dst))
		if derr := d.ensureDir(ctx, path.Dir(dst)); derr == nil {
			err = d.c.Rename(tmp, dst, overwrite)
		}
	}
	if err != nil {
		_ = d.c.Remove(tmp)
		return mapErr(err)
	}
	return nil
}

func (d *driver) WriteAtomic(ctx context.Context, rel string, r io.Reader, size int64) error {
	return d.move(ctx, rel, r, size, true)
}

func (d *driver) WriteExclusive(ctx context.Context, rel string, r io.Reader, size int64) error {
	return d.move(ctx, rel, r, size, false)
}

func (d *driver) Read(ctx context.Context, rel string, offset, length int64) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p := d.abs(rel)
	if offset == 0 && length < 0 {
		rc, err := d.c.ReadStream(p)
		return rc, mapErr(err)
	}
	if length < 0 {
		// gowebdav's fallback for servers ignoring Range needs a length.
		fi, err := d.Stat(ctx, rel)
		if err != nil {
			return nil, err
		}
		length = fi.Size - offset
		if length <= 0 {
			return io.NopCloser(strings.NewReader("")), nil
		}
	}
	rc, err := d.c.ReadStreamRange(p, offset, length)
	return rc, mapErr(err)
}

func (d *driver) Stat(ctx context.Context, rel string) (vfs.FileInfo, error) {
	if err := ctx.Err(); err != nil {
		return vfs.FileInfo{}, err
	}
	st, err := d.c.Stat(d.abs(rel))
	if err != nil {
		return vfs.FileInfo{}, mapErr(err)
	}
	if st.IsDir() {
		return vfs.FileInfo{}, fs.ErrNotExist
	}
	fi := vfs.FileInfo{Path: rel, Size: st.Size(), ModTime: st.ModTime()}
	if f, ok := st.(gowebdav.File); ok {
		fi.ETag = strings.Trim(f.ETag(), `"`)
	}
	return fi, nil
}

func (d *driver) Walk(ctx context.Context, dir string, fn func(vfs.FileInfo) error) error {
	var walk func(rel string) error
	walk = func(rel string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := d.c.ReadDir(d.abs(rel))
		if err != nil {
			if errors.Is(mapErr(err), fs.ErrNotExist) {
				return nil
			}
			return err
		}
		for _, e := range entries {
			child := e.Name()
			if rel != "" {
				child = rel + "/" + e.Name()
			}
			if e.IsDir() {
				if err := walk(child); err != nil {
					return err
				}
				continue
			}
			fi := vfs.FileInfo{Path: child, Size: e.Size(), ModTime: e.ModTime()}
			if f, ok := e.(gowebdav.File); ok {
				fi.ETag = strings.Trim(f.ETag(), `"`)
			}
			if err := fn(fi); err != nil {
				return err
			}
		}
		return nil
	}
	return walk(dir)
}

func (d *driver) Remove(ctx context.Context, rel string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	err := d.c.Remove(d.abs(rel))
	if err != nil && errors.Is(mapErr(err), fs.ErrNotExist) {
		return nil
	}
	return mapErr(err)
}

func (d *driver) AtomicCreate() bool { return true }

func (d *driver) Close() error { return nil }

var _ os.FileInfo = gowebdav.File{}
