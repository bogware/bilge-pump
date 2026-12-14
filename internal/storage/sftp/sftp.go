// Package sftp implements storage.Backend over SFTP.
//
// Host keys are verified against a known_hosts file; skipping verification
// requires insecureIgnoreHostKey and logs a warning. Writes go to a temp file
// that is renamed into place (posix-rename@openssh.com when available).
// Exclusive creates use hard links (hardlink@openssh.com) and are only
// advertised when the server supports them. Broken connections are
// re-established transparently between operations.
package sftp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/storage"
	"github.com/bogware/bilge-pump/internal/storage/internal/objkey"
	"github.com/bogware/bilge-pump/internal/storage/internal/vfs"
)

const kind = "sftp"

func init() {
	storage.Register(kind, func(ctx context.Context, name string, cfg config.Storage, secrets storage.SecretLookup) (storage.Backend, error) {
		if cfg.SFTP == nil {
			return nil, errors.New("sftp storage: sftp section is required")
		}
		return New(ctx, name, cfg.Prefix, *cfg.SFTP, secrets)
	})
}

// New connects to the SFTP server and returns a backend.
func New(ctx context.Context, name, prefix string, cfg config.SFTPStorage, secrets storage.SecretLookup) (storage.Backend, error) {
	d, err := newDriver(ctx, prefix, cfg, secrets)
	if err != nil {
		return nil, err
	}
	return vfs.New(kind, name, d, storage.Capabilities{RangeRead: true}), nil
}

type driver struct {
	addr   string
	ssh    *ssh.ClientConfig
	root   string
	dialTO time.Duration

	mu        sync.Mutex
	conn      *ssh.Client
	client    *sftp.Client
	posixRen  bool
	hardlinks bool
}

// SSHConfig builds the client configuration (exported for tests).
func SSHConfig(ctx context.Context, cfg config.SFTPStorage, secrets storage.SecretLookup) (*ssh.ClientConfig, error) {
	get := func(r config.SecretRef) (string, error) {
		if r == "" || secrets == nil {
			return "", nil
		}
		return secrets(ctx, string(r))
	}
	var auths []ssh.AuthMethod
	if cfg.PrivateKey != "" {
		pem, err := get(cfg.PrivateKey)
		if err != nil {
			return nil, fmt.Errorf("private key: %w", err)
		}
		pass, err := get(cfg.PrivateKeyPassphrase)
		if err != nil {
			return nil, fmt.Errorf("private key passphrase: %w", err)
		}
		var signer ssh.Signer
		if pass != "" {
			signer, err = ssh.ParsePrivateKeyWithPassphrase([]byte(pem), []byte(pass))
		} else {
			signer, err = ssh.ParsePrivateKey([]byte(pem))
		}
		if err != nil {
			return nil, fmt.Errorf("parsing private key: %w", err)
		}
		auths = append(auths, ssh.PublicKeys(signer))
	}
	if cfg.Password != "" {
		pw, err := get(cfg.Password)
		if err != nil {
			return nil, fmt.Errorf("password: %w", err)
		}
		auths = append(auths, ssh.Password(pw), ssh.KeyboardInteractive(func(_, _ string, qs []string, _ []bool) ([]string, error) {
			ans := make([]string, len(qs))
			for i := range ans {
				ans[i] = pw
			}
			return ans, nil
		}))
	}
	if len(auths) == 0 {
		return nil, errors.New("password or privateKey is required")
	}
	var hk ssh.HostKeyCallback
	switch {
	case cfg.KnownHosts != "":
		cb, err := knownhosts.New(cfg.KnownHosts)
		if err != nil {
			return nil, fmt.Errorf("loading known_hosts: %w", err)
		}
		hk = cb
	case cfg.InsecureIgnoreHostKey:
		slog.Warn("sftp storage: host key verification is disabled (insecureIgnoreHostKey); use only for testing", "host", cfg.Host)
		hk = ssh.InsecureIgnoreHostKey() //nolint:gosec // explicitly requested by configuration
	default:
		return nil, errors.New("knownHosts is required (or insecureIgnoreHostKey: true for testing)")
	}
	return &ssh.ClientConfig{User: cfg.Username, Auth: auths, HostKeyCallback: hk, Timeout: 30 * time.Second, ClientVersion: "SSH-2.0-bilge-pump"}, nil
}

func newDriver(ctx context.Context, prefix string, cfg config.SFTPStorage, secrets storage.SecretLookup) (*driver, error) {
	if cfg.Host == "" || cfg.Username == "" || cfg.Path == "" {
		return nil, errors.New("sftp storage: host, username and path are required")
	}
	p, err := objkey.NormalizePrefix(prefix)
	if err != nil {
		return nil, err
	}
	sc, err := SSHConfig(ctx, cfg, secrets)
	if err != nil {
		return nil, fmt.Errorf("sftp storage: %w", err)
	}
	port := cfg.Port
	if port == 0 {
		port = 22
	}
	root := path.Clean("/" + strings.TrimPrefix(cfg.Path, "/"))
	if !strings.HasPrefix(cfg.Path, "/") {
		root = strings.TrimPrefix(root, "/") // relative to the login directory
		if root == "" {
			root = "."
		}
	}
	if p != "" {
		root = path.Join(root, objkey.EncodePath(strings.TrimSuffix(p, "/")))
	}
	d := &driver{addr: net.JoinHostPort(cfg.Host, strconv.Itoa(port)), ssh: sc, root: root, dialTO: 30 * time.Second}
	c, err := d.get(ctx)
	if err != nil {
		return nil, objkey.Wrap(kind, "connect", d.addr, err)
	}
	if err := c.MkdirAll(root); err != nil {
		return nil, objkey.Wrap(kind, "create root", root, err)
	}
	return d, nil
}

func (d *driver) get(ctx context.Context) (*sftp.Client, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.client != nil {
		return d.client, nil
	}
	dialer := net.Dialer{Timeout: d.dialTO}
	nc, err := dialer.DialContext(ctx, "tcp", d.addr)
	if err != nil {
		return nil, err
	}
	sc, chans, reqs, err := ssh.NewClientConn(nc, d.addr, d.ssh)
	if err != nil {
		nc.Close()
		return nil, err
	}
	conn := ssh.NewClient(sc, chans, reqs)
	client, err := sftp.NewClient(conn, sftp.UseConcurrentWrites(true), sftp.UseConcurrentReads(true))
	if err != nil {
		conn.Close()
		return nil, err
	}
	d.conn, d.client = conn, client
	_, d.posixRen = client.HasExtension("posix-rename@openssh.com")
	_, d.hardlinks = client.HasExtension("hardlink@openssh.com")
	return client, nil
}

func (d *driver) reset() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.client != nil {
		d.client.Close()
	}
	if d.conn != nil {
		d.conn.Close()
	}
	d.client, d.conn = nil, nil
}

func isConnErr(err error) bool {
	if err == nil {
		return false
	}
	var ne net.Error
	return errors.Is(err, sftp.ErrSSHFxConnectionLost) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &ne) ||
		strings.Contains(err.Error(), "connection lost") || strings.Contains(err.Error(), "use of closed network connection") ||
		// pkg/sftp reports a write to a closed channel as "failed to send
		// packet[ header|payload]: EOF". A bare io.EOF is deliberately not
		// matched: it is also a normal end of file.
		strings.Contains(err.Error(), "failed to send packet")
}

// do runs fn with a live client, reconnecting once if the connection broke.
// fn must be safe to repeat (no consumed streams).
func (d *driver) do(ctx context.Context, fn func(*sftp.Client) error) error {
	for attempt := 0; ; attempt++ {
		c, err := d.get(ctx)
		if err != nil {
			return err
		}
		err = fn(c)
		if attempt == 0 && isConnErr(err) {
			d.reset()
			continue
		}
		return err
	}
}

func (d *driver) abs(rel string) string {
	if rel == "" {
		return d.root
	}
	return path.Join(d.root, rel)
}

func randName() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// writeTemp uploads r into the temp directory and returns its absolute path.
func (d *driver) writeTemp(ctx context.Context, r io.Reader) (string, error) {
	c, err := d.get(ctx)
	if err != nil {
		return "", err
	}
	tmpDir := d.abs(objkey.TmpDir)
	if err := c.MkdirAll(tmpDir); err != nil {
		if !isConnErr(err) {
			return "", err
		}
		d.reset()
		if c, err = d.get(ctx); err != nil {
			return "", err
		}
		if err := c.MkdirAll(tmpDir); err != nil {
			return "", err
		}
	}
	tmp := path.Join(tmpDir, randName())
	f, err := c.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return "", err
	}
	_, err = f.ReadFrom(r)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = c.Remove(tmp)
		if isConnErr(err) {
			d.reset()
		}
		return "", err
	}
	return tmp, nil
}

func (d *driver) WriteAtomic(ctx context.Context, rel string, r io.Reader, _ int64) error {
	tmp, err := d.writeTemp(ctx, r)
	if err != nil {
		return err
	}
	dst := d.abs(rel)
	return d.do(ctx, func(c *sftp.Client) error {
		if err := c.MkdirAll(path.Dir(dst)); err != nil {
			return err
		}
		if d.posixRen {
			if err := c.PosixRename(tmp, dst); err != nil {
				_ = c.Remove(tmp)
				return err
			}
			return nil
		}
		_ = c.Remove(dst)
		if err := c.Rename(tmp, dst); err != nil {
			_ = c.Remove(tmp)
			return err
		}
		return nil
	})
}

func (d *driver) WriteExclusive(ctx context.Context, rel string, r io.Reader, _ int64) error {
	if !d.hardlinks {
		return vfs.ErrUnsupported
	}
	tmp, err := d.writeTemp(ctx, r)
	if err != nil {
		return err
	}
	dst := d.abs(rel)
	return d.do(ctx, func(c *sftp.Client) error {
		defer func() { _ = c.Remove(tmp) }()
		if err := c.MkdirAll(path.Dir(dst)); err != nil {
			return err
		}
		if err := c.Link(tmp, dst); err != nil {
			if _, serr := c.Stat(dst); serr == nil {
				return storage.ErrAlreadyExists
			}
			return err
		}
		return nil
	})
}

type rc struct {
	io.Reader
	f *sftp.File
}

func (r rc) Close() error { return r.f.Close() }

func (d *driver) Read(ctx context.Context, rel string, offset, length int64) (io.ReadCloser, error) {
	var out io.ReadCloser
	err := d.do(ctx, func(c *sftp.Client) error {
		f, err := c.Open(d.abs(rel))
		if err != nil {
			return err
		}
		if st, err := f.Stat(); err == nil && st.IsDir() {
			f.Close()
			return fs.ErrNotExist
		}
		if offset > 0 {
			if _, err := f.Seek(offset, io.SeekStart); err != nil {
				f.Close()
				return err
			}
		}
		var r io.Reader = f
		if length >= 0 {
			r = io.LimitReader(f, length)
		}
		out = rc{r, f}
		return nil
	})
	return out, err
}

func (d *driver) Stat(ctx context.Context, rel string) (vfs.FileInfo, error) {
	var fi vfs.FileInfo
	err := d.do(ctx, func(c *sftp.Client) error {
		st, err := c.Stat(d.abs(rel))
		if err != nil {
			return err
		}
		if st.IsDir() {
			return fs.ErrNotExist
		}
		fi = vfs.FileInfo{Path: rel, Size: st.Size(), ModTime: st.ModTime()}
		return nil
	})
	return fi, err
}

func (d *driver) Walk(ctx context.Context, dir string, fn func(vfs.FileInfo) error) error {
	start := d.abs(dir)
	var files []vfs.FileInfo
	err := d.do(ctx, func(c *sftp.Client) error {
		files = files[:0]
		w := c.Walk(start)
		for w.Step() {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := w.Err(); err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}
				return err
			}
			st := w.Stat()
			if st.IsDir() {
				continue
			}
			rel := strings.TrimPrefix(strings.TrimPrefix(w.Path(), d.root), "/")
			if d.root == "." {
				rel = strings.TrimPrefix(w.Path(), "./")
			}
			files = append(files, vfs.FileInfo{Path: rel, Size: st.Size(), ModTime: st.ModTime()})
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, f := range files {
		if err := fn(f); err != nil {
			return err
		}
	}
	return nil
}

func (d *driver) Remove(ctx context.Context, rel string) error {
	p := d.abs(rel)
	return d.do(ctx, func(c *sftp.Client) error {
		if err := c.Remove(p); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil //nolint:nilerr // deleting a missing file succeeds
			}
			return err
		}
		d.removeEmptyParents(c, p)
		return nil
	})
}

// removeEmptyParents deletes now-empty parent directories up to the root
// (best effort: a non-empty directory stops the walk).
func (d *driver) removeEmptyParents(c *sftp.Client, p string) {
	for dir := path.Dir(p); dir != d.root && strings.HasPrefix(dir, d.root+"/"); dir = path.Dir(dir) {
		if c.RemoveDirectory(dir) != nil {
			return
		}
	}
}

func (d *driver) AtomicCreate() bool { return d.hardlinks }

func (d *driver) Close() error {
	d.reset()
	return nil
}
