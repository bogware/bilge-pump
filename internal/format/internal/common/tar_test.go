package common

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestSafeRel(t *testing.T) {
	for _, bad := range []string{"", "/etc/passwd", "../x", "a/../../x", `a\b`, "C:/x", "..", "."} {
		if _, err := SafeRel(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	for in, want := range map[string]string{"a/b": "a/b", "a/./b": "a/b", "a//b/": "a/b"} {
		if got, err := SafeRel(in); err != nil || got != want {
			t.Errorf("%q -> %q %v", in, got, err)
		}
	}
}

func tarOf(t *testing.T, hdrs ...*tar.Header) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, h := range hdrs {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg && h.Size > 0 {
			_, _ = tw.Write(bytes.Repeat([]byte("x"), int(h.Size)))
		}
	}
	_ = tw.Close()
	return buf.Bytes()
}

func TestExtractRejectsTraversal(t *testing.T) {
	dst := t.TempDir()
	evil := tarOf(t, &tar.Header{Typeflag: tar.TypeReg, Name: "../escape.txt", Size: 1, Mode: 0o644})
	if err := Extract(bytes.NewReader(evil), dst, nil); err == nil {
		t.Fatal("traversal accepted")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dst), "escape.txt")); err == nil {
		t.Fatal("file written outside destination")
	}
	if runtime.GOOS != "windows" {
		link := tarOf(t, &tar.Header{Typeflag: tar.TypeSymlink, Name: "l", Linkname: "../../etc"})
		if err := Extract(bytes.NewReader(link), t.TempDir(), nil); err == nil {
			t.Fatal("escaping symlink accepted")
		}
	}
}

func TestTarRoundTrip(t *testing.T) {
	src := t.TempDir()
	for _, p := range []string{"repo.git/HEAD", "repo.git/objects/ab/cdef", "metadata/issues.jsonl", "repo.git/x.lock"} {
		full := filepath.Join(src, filepath.FromSlash(p))
		_ = os.MkdirAll(filepath.Dir(full), 0o755)
		if err := os.WriteFile(full, []byte(p), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := TarDir(tw, src, "", func(rel string) bool { return filepath.Ext(rel) != ".lock" }); err != nil {
		t.Fatal(err)
	}
	_ = tw.Close()
	dst := t.TempDir()
	if err := Extract(&buf, dst, func(rel string) bool { return rel != "metadata/" }); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "repo.git", "objects", "ab", "cdef")); err != nil || string(b) != "repo.git/objects/ab/cdef" {
		t.Fatalf("content: %q %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(dst, "repo.git", "x.lock")); err == nil {
		t.Fatal("filtered file archived")
	}
	if _, err := os.Stat(filepath.Join(dst, "metadata")); err == nil {
		t.Fatal("filtered directory extracted")
	}
}

func TestSampled(t *testing.T) {
	if Sampled("k", 0) || !Sampled("k", 100) {
		t.Fatal("bounds")
	}
	n := 0
	for i := 0; i < 10000; i++ {
		if Sampled(string(rune(i))+"key", 10) {
			n++
		}
	}
	if n < 700 || n > 1300 {
		t.Fatalf("10%% sample selected %d of 10000", n)
	}
}
