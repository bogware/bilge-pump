// Package rclone implements storage.Backend by delegating to the rclone
// binary (https://rclone.org), giving access to its 70+ storage services
// (Google Drive, OneDrive, Dropbox, Box, pCloud, Swift, ...).
//
// Commands used: rcat (upload from stdin), cat (download, with --offset /
// --count for ranges), lsjson (stat and recursive listing) and deletefile.
// Configuration comes from the rclone config file (storage.rclone.configFile)
// and RCLONE_* environment variables; bilge-pump never puts secrets on the command
// line. Atomicity of uploads follows the remote's semantics (object stores
// are atomic; rclone uses partial files + rename for file-based remotes).
// Exclusive creates are not supported.
package rclone

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/storage"
	"github.com/bogware/bilge-pump/internal/storage/internal/objkey"
	"github.com/bogware/bilge-pump/internal/storage/internal/vfs"
)

const kind = "rclone"

// rclone exit codes (https://rclone.org/docs/#exit-code).
const (
	exitDirNotFound  = 3
	exitFileNotFound = 4
)

func init() {
	storage.Register(kind, func(ctx context.Context, name string, cfg config.Storage, _ storage.SecretLookup) (storage.Backend, error) {
		if cfg.Rclone == nil {
			return nil, errors.New("rclone storage: rclone section is required")
		}
		return New(ctx, name, cfg.Prefix, *cfg.Rclone)
	})
}

// New returns an rclone-backed storage.
func New(ctx context.Context, name, prefix string, cfg config.RcloneStorage) (storage.Backend, error) {
	if cfg.Remote == "" {
		return nil, errors.New("rclone storage: remote is required")
	}
	if strings.HasPrefix(strings.TrimSpace(cfg.Remote), "-") {
		// rclone would read it as a flag.
		return nil, fmt.Errorf("rclone storage: remote %q must not start with \"-\"", cfg.Remote)
	}
	if !strings.Contains(cfg.Remote, ":") {
		return nil, fmt.Errorf("rclone storage: remote %q must be an rclone path such as \"myremote:bucket/path\"", cfg.Remote)
	}
	bin := cfg.Binary
	if bin == "" {
		bin = "rclone"
	}
	resolved, err := exec.LookPath(bin)
	if err != nil {
		return nil, fmt.Errorf("rclone storage: rclone binary %q not found; install it from https://rclone.org/install/ or set storage.rclone.binary: %w", bin, err)
	}
	p, err := objkey.NormalizePrefix(prefix)
	if err != nil {
		return nil, err
	}
	root := cfg.Remote
	if p != "" {
		root = JoinRemote(root, objkey.EncodePath(strings.TrimSuffix(p, "/")))
	}
	d := &driver{bin: resolved, root: root}
	if cfg.ConfigFile != "" {
		d.base = append(d.base, "--config", cfg.ConfigFile)
	}
	d.base = append(d.base, cfg.ExtraArgs...)
	if _, err := d.run(ctx, nil, "version"); err != nil {
		return nil, fmt.Errorf("rclone storage: running %s version: %w", resolved, err)
	}
	return vfs.New(kind, name, d, storage.Capabilities{RangeRead: true}), nil
}

// JoinRemote appends a relative path to an rclone remote path, handling
// bare remotes ("drive:") and nested paths ("drive:a/b").
func JoinRemote(remote, rel string) string {
	if rel == "" {
		return remote
	}
	if strings.HasSuffix(remote, ":") || strings.HasSuffix(remote, "/") {
		return remote + rel
	}
	return remote + "/" + rel
}

type driver struct {
	bin  string
	base []string
	root string
}

func (d *driver) remote(rel string) string { return JoinRemote(d.root, rel) }

// cmdError is a failed rclone invocation.
type cmdError struct {
	args   string
	code   int
	stderr string
}

func (e *cmdError) Error() string {
	msg := strings.TrimSpace(e.stderr)
	if len(msg) > 2000 {
		msg = msg[len(msg)-2000:]
	}
	return fmt.Sprintf("rclone %s: exit status %d: %s", e.args, e.code, msg)
}

func (e *cmdError) Is(target error) bool {
	if target != fs.ErrNotExist {
		return false
	}
	if e.code == exitDirNotFound || e.code == exitFileNotFound {
		return true
	}
	s := strings.ToLower(e.stderr)
	return strings.Contains(s, "not found") || strings.Contains(s, "doesn't exist") || strings.Contains(s, "no such file")
}

func (d *driver) command(ctx context.Context, args ...string) *exec.Cmd {
	all := append(append([]string{}, d.base...), args...)
	cmd := exec.CommandContext(ctx, d.bin, all...)
	cmd.WaitDelay = 10 * time.Second
	return cmd
}

func (d *driver) run(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	cmd := d.command(ctx, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return nil, &cmdError{args: args[0], code: ee.ExitCode(), stderr: stderr.String()}
		}
		return nil, err
	}
	return stdout.Bytes(), nil
}

func (d *driver) WriteAtomic(ctx context.Context, rel string, r io.Reader, size int64) error {
	args := []string{"rcat"}
	if size >= 0 {
		args = append(args, "--size", strconv.FormatInt(size, 10))
	}
	_, err := d.run(ctx, r, append(args, d.remote(rel))...)
	return err
}

func (d *driver) WriteExclusive(context.Context, string, io.Reader, int64) error {
	return vfs.ErrUnsupported
}

// streamReader returns rclone's stdout and turns a non-zero exit into a read
// error, so truncated downloads are never mistaken for complete ones.
type streamReader struct {
	cmd    *exec.Cmd
	r      *bufio.Reader
	stderr *bytes.Buffer
	args   string

	once    sync.Once
	waitErr error
	done    bool
}

func (s *streamReader) wait() error {
	s.once.Do(func() {
		if err := s.cmd.Wait(); err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				s.waitErr = &cmdError{args: s.args, code: ee.ExitCode(), stderr: s.stderr.String()}
			} else {
				s.waitErr = err
			}
		}
	})
	return s.waitErr
}

func (s *streamReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if errors.Is(err, io.EOF) {
		s.done = true
		if werr := s.wait(); werr != nil {
			return n, werr
		}
	}
	return n, err
}

func (s *streamReader) Close() error {
	if !s.done && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
	}
	err := s.wait()
	if !s.done {
		return nil // killed on purpose
	}
	return err
}

func (d *driver) Read(ctx context.Context, rel string, offset, length int64) (io.ReadCloser, error) {
	args := []string{"cat"}
	if offset > 0 {
		args = append(args, "--offset", strconv.FormatInt(offset, 10))
	}
	if length >= 0 {
		args = append(args, "--count", strconv.FormatInt(length, 10))
	}
	cmd := d.command(ctx, append(args, d.remote(rel))...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	s := &streamReader{cmd: cmd, r: bufio.NewReaderSize(stdout, 256<<10), stderr: &stderr, args: "cat"}
	// Peek so that a missing object surfaces as an error from Read's caller
	// (Get) rather than as an empty stream.
	if _, perr := s.r.Peek(1); errors.Is(perr, io.EOF) {
		s.done = true
		if werr := s.wait(); werr != nil {
			return nil, werr
		}
		return io.NopCloser(strings.NewReader("")), nil // empty object
	}
	return s, nil
}

type lsEntry struct {
	Path    string    `json:"Path"`
	Name    string    `json:"Name"`
	Size    int64     `json:"Size"`
	ModTime time.Time `json:"ModTime"`
	IsDir   bool      `json:"IsDir"`
}

func (d *driver) Stat(ctx context.Context, rel string) (vfs.FileInfo, error) {
	out, err := d.run(ctx, nil, "lsjson", "--stat", "--no-mimetype", d.remote(rel))
	if err != nil {
		return vfs.FileInfo{}, err
	}
	var e lsEntry
	if err := json.Unmarshal(out, &e); err != nil {
		return vfs.FileInfo{}, fmt.Errorf("parsing rclone lsjson output: %w", err)
	}
	if e.IsDir {
		return vfs.FileInfo{}, fs.ErrNotExist
	}
	return vfs.FileInfo{Path: rel, Size: e.Size, ModTime: e.ModTime}, nil
}

func (d *driver) Walk(ctx context.Context, dir string, fn func(vfs.FileInfo) error) error {
	out, err := d.run(ctx, nil, "lsjson", "-R", "--files-only", "--no-mimetype", d.remote(dir))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	var entries []lsEntry
	if err := json.Unmarshal(out, &entries); err != nil {
		return fmt.Errorf("parsing rclone lsjson output: %w", err)
	}
	for _, e := range entries {
		if e.IsDir {
			continue
		}
		p := e.Path
		if dir != "" {
			p = dir + "/" + e.Path
		}
		if err := fn(vfs.FileInfo{Path: p, Size: e.Size, ModTime: e.ModTime}); err != nil {
			return err
		}
	}
	return nil
}

func (d *driver) Remove(ctx context.Context, rel string) error {
	_, err := d.run(ctx, nil, "deletefile", d.remote(rel))
	if err != nil && errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func (d *driver) AtomicCreate() bool { return false }

func (d *driver) Close() error { return nil }
