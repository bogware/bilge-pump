package rclone

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/storage"
	"github.com/bogware/bilge-pump/internal/storage/storagetest"
)

// The test binary doubles as a fake rclone: when BILGE_PUMP_FAKE_RCLONE_ROOT is
// set (by the parent test process) it implements the subset of rclone used
// by the driver against a local directory, including rclone's exit codes.
const fakeEnv = "BILGE_PUMP_FAKE_RCLONE_ROOT"

func TestMain(m *testing.M) {
	if root := os.Getenv(fakeEnv); root != "" {
		os.Exit(fakeRclone(root, os.Args[1:]))
	}
	os.Exit(m.Run())
}

func fakeRclone(root string, args []string) int {
	flags := map[string]string{}
	var pos []string
	for i := 0; i < len(args); i++ {
		switch a := args[i]; a {
		case "--config", "--size", "--offset", "--count":
			flags[a] = args[i+1]
			i++
		default:
			if strings.HasPrefix(a, "-") {
				flags[a] = "1"
			} else {
				pos = append(pos, a)
			}
		}
	}
	if len(pos) == 0 {
		fmt.Fprintln(os.Stderr, "no command")
		return 1
	}
	if flags["--fake-extra"] == "" {
		fmt.Fprintln(os.Stderr, "extra args were not passed")
		return 1
	}
	cmd, target := pos[0], ""
	if len(pos) > 1 {
		target = pos[1]
	}
	local := root
	if _, p, ok := strings.Cut(target, ":"); ok && p != "" {
		local = filepath.Join(root, filepath.FromSlash(p))
	}
	switch cmd {
	case "version":
		fmt.Println("rclone v1.71.0-fake")
		return 0
	case "rcat":
		if err := os.MkdirAll(filepath.Dir(local), 0o750); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		tmp := local + ".partial"
		f, err := os.Create(tmp)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		n, err := io.Copy(f, os.Stdin)
		f.Close()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if s, ok := flags["--size"]; ok {
			if want, _ := strconv.ParseInt(s, 10, 64); want != n {
				fmt.Fprintf(os.Stderr, "size mismatch %d != %d\n", n, want)
				return 1
			}
		}
		if err := os.Rename(tmp, local); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	case "cat":
		f, err := os.Open(local)
		if err != nil {
			fmt.Fprintln(os.Stderr, "ERROR : object not found")
			return exitDirNotFound
		}
		defer f.Close()
		if o, ok := flags["--offset"]; ok {
			off, _ := strconv.ParseInt(o, 10, 64)
			_, _ = f.Seek(off, io.SeekStart)
		}
		var r io.Reader = f
		if c, ok := flags["--count"]; ok {
			n, _ := strconv.ParseInt(c, 10, 64)
			r = io.LimitReader(f, n)
		}
		_, _ = io.Copy(os.Stdout, r)
		return 0
	case "lsjson":
		type entry struct {
			Path    string
			Name    string
			Size    int64
			ModTime time.Time
			IsDir   bool
		}
		if flags["--stat"] != "" {
			st, err := os.Stat(local)
			if err != nil {
				fmt.Fprintln(os.Stderr, "ERROR : error listing: object not found")
				return exitDirNotFound
			}
			_ = json.NewEncoder(os.Stdout).Encode(entry{Path: filepath.Base(local), Name: filepath.Base(local), Size: st.Size(), ModTime: st.ModTime(), IsDir: st.IsDir()})
			return 0
		}
		if _, err := os.Stat(local); err != nil {
			fmt.Fprintln(os.Stderr, "ERROR : error listing: directory not found")
			return exitDirNotFound
		}
		var out []entry
		_ = filepath.WalkDir(local, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || strings.HasSuffix(p, ".partial") {
				return nil //nolint:nilerr // fake listing skips unreadable entries
			}
			fi, _ := d.Info()
			rel, _ := filepath.Rel(local, p)
			out = append(out, entry{Path: filepath.ToSlash(rel), Name: d.Name(), Size: fi.Size(), ModTime: fi.ModTime()})
			return nil
		})
		if out == nil {
			out = []entry{}
		}
		_ = json.NewEncoder(os.Stdout).Encode(out)
		return 0
	case "deletefile":
		if err := os.Remove(local); err != nil {
			fmt.Fprintln(os.Stderr, "ERROR : object not found")
			return exitFileNotFound
		}
		return 0
	}
	fmt.Fprintln(os.Stderr, "unknown command", cmd)
	return 1
}

func fakeBackend(t *testing.T) storage.Backend {
	t.Helper()
	root := t.TempDir()
	t.Setenv(fakeEnv, root)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	b, err := storage.Open(context.Background(), "rclone-fake", config.Storage{Type: "rclone", Prefix: "pre/fix", Rclone: &config.RcloneStorage{
		Remote: "fake:", Binary: exe, ConfigFile: filepath.Join(root, "rclone.conf"), ExtraArgs: []string{"--fake-extra"},
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestConformanceWithFakeRclone(t *testing.T) {
	storagetest.RunWithOptions(t, fakeBackend, storagetest.Options{LargeSize: 3 << 20})
}

func TestMissingBinary(t *testing.T) {
	_, err := New(context.Background(), "x", "", config.RcloneStorage{Remote: "r:", Binary: "definitely-not-rclone-binary"})
	if err == nil || !strings.Contains(err.Error(), "rclone.org/install") {
		t.Fatalf("expected install hint, got %v", err)
	}
	if _, err := New(context.Background(), "x", "", config.RcloneStorage{Remote: "no-colon"}); err == nil {
		t.Fatal("expected remote validation error")
	}
	if _, err := New(context.Background(), "x", "", config.RcloneStorage{Remote: "--config=/tmp/x:bucket"}); err == nil || !strings.Contains(err.Error(), "must not start") {
		t.Fatalf("a remote that looks like a flag must be refused, got %v", err)
	}
}

func TestJoinRemote(t *testing.T) {
	for _, c := range [][3]string{{"drive:", "a/b", "drive:a/b"}, {"drive:x", "a", "drive:x/a"}, {"drive:x/", "a", "drive:x/a"}, {"drive:x", "", "drive:x"}} {
		if got := JoinRemote(c[0], c[1]); got != c[2] {
			t.Errorf("JoinRemote(%q,%q) = %q", c[0], c[1], got)
		}
	}
}

func TestCmdErrorNotFound(t *testing.T) {
	for _, e := range []*cmdError{{code: 3}, {code: 4}, {code: 1, stderr: "ERROR: object not found"}} {
		if !errors.Is(e, fs.ErrNotExist) {
			t.Errorf("%+v should be not-exist", e)
		}
	}
	if errors.Is(&cmdError{code: 1, stderr: "permission denied"}, fs.ErrNotExist) {
		t.Error("permission errors are not not-exist")
	}
}
