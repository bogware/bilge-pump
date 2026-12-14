package common

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// TarFilter decides whether a slash-separated relative path is included.
// For directories it is called with a trailing "/"; returning false skips
// the whole subtree.
type TarFilter func(rel string) bool

// TarDir writes the tree under root to w as a tar stream. Paths in the
// archive are slash separated and relative to root, prefixed with prefix
// (e.g. "repo.git/"). Only regular files and directories are stored
// (symlinks are skipped: Extract refuses them). Entries are sorted for
// reproducibility.
func TarDir(tw *tar.Writer, root, prefix string, filter TarFilter) error {
	info, err := os.Stat(root)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", root)
	}
	return walkSorted(root, "", func(rel string, d fs.DirEntry) error {
		name := prefix + rel
		if d.IsDir() {
			if filter != nil && !filter(rel+"/") {
				return filepath.SkipDir
			}
			hdr := &tar.Header{Typeflag: tar.TypeDir, Name: name + "/", Mode: 0o755, ModTime: time.Unix(0, 0)}
			return tw.WriteHeader(hdr)
		}
		if filter != nil && !filter(rel) {
			return nil
		}
		full := filepath.Join(root, filepath.FromSlash(rel))
		fi, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case fi.Mode().IsRegular():
			mode := int64(0o644)
			if fi.Mode()&0o111 != 0 {
				mode = 0o755
			}
			if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Size: fi.Size(), Mode: mode, ModTime: fi.ModTime()}); err != nil {
				return err
			}
			f, err := os.Open(full)
			if err != nil {
				return err
			}
			defer f.Close()
			n, err := io.Copy(tw, f)
			if err != nil {
				return err
			}
			if n != fi.Size() {
				return fmt.Errorf("%s changed size while archiving", full)
			}
			return nil
		default:
			return nil // symlinks, sockets, devices: ignored
		}
	})
}

func walkSorted(root, rel string, fn func(rel string, d fs.DirEntry) error) error {
	dir := filepath.Join(root, filepath.FromSlash(rel))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, e := range entries {
		r := e.Name()
		if rel != "" {
			r = rel + "/" + e.Name()
		}
		err := fn(r, e)
		if errors.Is(err, filepath.SkipDir) {
			continue
		}
		if err != nil {
			return err
		}
		if e.IsDir() {
			if err := walkSorted(root, r, fn); err != nil {
				return err
			}
		}
	}
	return nil
}

// SafeRel validates an archive entry name and returns it cleaned. It rejects
// absolute paths, drive letters, backslashes and parent traversal, and
// names that are not local on the host OS (on Windows: reserved device
// names such as NUL or COM1, and segments ending in a dot or space, which
// Windows silently rewrites).
func SafeRel(name string) (string, error) {
	if name == "" || strings.Contains(name, "\\") || strings.HasPrefix(name, "/") || strings.Contains(name, ":") {
		return "", fmt.Errorf("unsafe archive path %q", name)
	}
	clean := path.Clean(name)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("unsafe archive path %q", name)
	}
	for _, seg := range strings.Split(clean, "/") {
		if seg == ".." || (runtime.GOOS == "windows" && (strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, " "))) {
			return "", fmt.Errorf("unsafe archive path %q", name)
		}
	}
	if !filepath.IsLocal(filepath.FromSlash(clean)) {
		return "", fmt.Errorf("unsafe archive path %q", name)
	}
	return clean, nil
}

// noSymlinkOnPath fails if any existing component of rel below root
// (including rel itself) is a symlink. Extraction never follows symlinks,
// so a link planted by an earlier entry cannot redirect later writes.
func noSymlinkOnPath(root, rel string) error {
	p := root
	for _, seg := range strings.Split(rel, "/") {
		p = filepath.Join(p, seg)
		fi, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("archive entry %s would be written through a symlink", rel)
		}
	}
	return nil
}

// Extract unpacks a tar stream into dst. filter (optional) receives the
// cleaned slash path; entries it rejects are skipped.
//
// Archives are untrusted input. Entries must be relative paths inside dst;
// symbolic and hard links are refused (bilge-pump never archives them, and a
// chain of individually harmless links can point outside dst); nothing is
// ever written through an existing symlink; and every write goes through
// an os.Root at dst, which cannot reach outside it.
func Extract(r io.Reader, dst string, filter TarFilter) error {
	return extract(r, dst, filter, "")
}

// ExtractUnder is Extract for archives whose entries must all lie under the
// top-level directory top (e.g. "metadata"). Any other entry fails the
// extraction before it is written, so a tampered archive cannot place
// files elsewhere in the workspace (such as repo.git/config or hooks).
func ExtractUnder(r io.Reader, dst, top string) error {
	if top == "" || strings.Contains(top, "/") {
		return fmt.Errorf("invalid extraction prefix %q", top)
	}
	return extract(r, dst, nil, top)
}

func extract(r io.Reader, dst string, filter TarFilter, top string) error {
	tr := tar.NewReader(r)
	absDst, err := filepath.Abs(dst)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(absDst, 0o700); err != nil {
		return err
	}
	root, err := os.OpenRoot(absDst)
	if err != nil {
		return err
	}
	defer root.Close()
	var skipped []string // directory prefixes rejected by filter
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("reading archive: %w", err)
		}
		rel, err := SafeRel(strings.TrimSuffix(hdr.Name, "/"))
		if err != nil {
			return err
		}
		if top != "" && rel != top && !strings.HasPrefix(rel, top+"/") {
			return fmt.Errorf("archive entry %s is outside %s/: refusing a tampered archive", rel, top)
		}
		inSkipped := false
		for _, p := range skipped {
			if strings.HasPrefix(rel+"/", p) {
				inSkipped = true
				break
			}
		}
		if inSkipped {
			continue
		}
		check := rel
		if hdr.Typeflag == tar.TypeDir {
			check += "/"
		}
		if filter != nil && !filter(check) {
			if hdr.Typeflag == tar.TypeDir {
				skipped = append(skipped, rel+"/")
			}
			continue
		}
		if err := noSymlinkOnPath(absDst, rel); err != nil {
			return err
		}
		name := filepath.FromSlash(rel)
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(name, 0o700); err != nil {
				return err
			}
		case tar.TypeReg:
			if parent := filepath.Dir(name); parent != "." {
				if err := root.MkdirAll(parent, 0o700); err != nil {
					return err
				}
			}
			mode := os.FileMode(0o600)
			if hdr.Mode&0o111 != 0 {
				mode = 0o700
			}
			f, err := root.OpenFile(name, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
			if err != nil {
				return err
			}
			if _, err := io.CopyN(f, tr, hdr.Size); err != nil {
				f.Close()
				return fmt.Errorf("extracting %s: %w", rel, err)
			}
			if err := f.Close(); err != nil {
				return err
			}
			if !hdr.ModTime.IsZero() && hdr.ModTime.Unix() > 0 {
				_ = root.Chtimes(name, hdr.ModTime, hdr.ModTime)
			}
		case tar.TypeSymlink, tar.TypeLink:
			return fmt.Errorf("archive entry %s is a link: refusing to extract links", rel)
		default:
			// Ignore other entry types.
		}
	}
}

// DirExists reports whether p is an existing directory.
func DirExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// HasFiles reports whether the directory tree at p contains a regular file.
func HasFiles(p string) bool {
	found := false
	_ = filepath.WalkDir(p, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // unreadable entries simply do not count
		}
		if d.Type().IsRegular() {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found
}
