package common

import (
	"archive/tar"
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fuzzEntry is one archive entry decoded from a fuzz script.
type fuzzEntry struct {
	typ      byte
	name     string
	linkname string
}

// decodeTarScript turns fuzz input into tar entries. Each line is
// "<type><name>" with an optional "\x00<linkname>" suffix, where type is
// one of d (dir), f (file), l (symlink), h (hardlink); any other byte is
// passed through as a raw tar typeflag.
func decodeTarScript(data []byte) []fuzzEntry {
	var out []fuzzEntry
	for _, line := range bytes.Split(data, []byte("\n")) {
		if len(line) == 0 || len(out) >= 16 {
			continue
		}
		name, link, _ := strings.Cut(string(line[1:]), "\x00")
		var typ byte
		switch line[0] {
		case 'd':
			typ = tar.TypeDir
		case 'f':
			typ = tar.TypeReg
		case 'l':
			typ = tar.TypeSymlink
		case 'h':
			typ = tar.TypeLink
		default:
			typ = line[0]
		}
		out = append(out, fuzzEntry{typ: typ, name: name, linkname: link})
	}
	return out
}

func buildFuzzTar(entries []fuzzEntry) ([]byte, bool) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		h := &tar.Header{Typeflag: e.typ, Name: e.name, Linkname: e.linkname, Mode: 0o644, Format: tar.FormatPAX}
		var body []byte
		if e.typ == tar.TypeReg {
			body = []byte("fuzz")
			h.Size = int64(len(body))
		}
		if err := tw.WriteHeader(h); err != nil {
			return nil, false
		}
		if _, err := tw.Write(body); err != nil {
			return nil, false
		}
	}
	if err := tw.Close(); err != nil {
		return nil, false
	}
	return buf.Bytes(), true
}

// assertContained walks root (without following symlinks) and fails if
// anything other than the sentinel exists outside dst, or if a symlink
// under dst points outside dst.
func assertContained(t *testing.T, root, dst, sentinel string) {
	t.Helper()
	absDst, _ := filepath.Abs(dst)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		switch {
		case p == root, p == filepath.Dir(dst), p == sentinel, p == dst:
			return nil
		case !strings.HasPrefix(p, dst+string(filepath.Separator)):
			t.Fatalf("extraction created %s outside destination %s", p, dst)
		}
		if d.Type()&fs.ModeSymlink != 0 {
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(p), target)
			}
			target = filepath.Clean(target)
			if target != absDst && !strings.HasPrefix(target, absDst+string(filepath.Separator)) {
				t.Fatalf("symlink %s points outside destination: %s", p, target)
			}
			if real, err := filepath.EvalSymlinks(p); err == nil {
				realDst, _ := filepath.EvalSymlinks(absDst)
				if real != realDst && !strings.HasPrefix(real, realDst+string(filepath.Separator)) {
					t.Fatalf("symlink %s resolves outside destination: %s", p, real)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(sentinel); err != nil || string(b) != "sentinel" {
		t.Fatalf("sentinel outside destination modified: %q %v", b, err)
	}
}

func extractLayout(t *testing.T) (root, dst, sentinel string) {
	root = t.TempDir()
	parent := filepath.Join(root, "p")
	dst = filepath.Join(parent, "dst")
	sentinel = filepath.Join(parent, "sentinel")
	if err := os.MkdirAll(dst, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sentinel, []byte("sentinel"), 0o600); err != nil {
		t.Fatal(err)
	}
	return root, dst, sentinel
}

// FuzzExtract builds tar archives from arbitrary entry names, link targets
// and types and asserts Extract never writes outside the destination.
func FuzzExtract(f *testing.F) {
	for _, s := range []string{
		"drepo.git/\nfrepo.git/HEAD\nfrepo.git/objects/ab/cd",
		"f../escape",
		"f/abs",
		"fC:/x\nfC:x",
		`fa\..\..\x`,
		"f\\\\server\\share\\x",
		"la\x00..\nfa/x",
		"la\x00.\nla/b\x00..\nfb/x",
		"ld\x00.\nld/e\x00..\nfe/sentinel",
		"la\x00/etc\nfa/passwd",
		"la\x00\\etc\nfa/x",
		"la\x00C:\\\nfa/x",
		"ha\x00../sentinel\nfa",
		"fa\nla\x00..\nfa",
		"fNUL\nfcon.txt\nfCOM1",
		"f.. /x\nf... /x\nfa./b\nfb /c",
		"fx/./../../y",
		"d..\nd.\nd./",
		"Ka\x00b\nLc\x00d\nxpax",
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		archive, ok := buildFuzzTar(decodeTarScript(data))
		if !ok {
			return
		}
		root, dst, sentinel := extractLayout(t)
		_ = Extract(bytes.NewReader(archive), dst, nil)
		assertContained(t, root, dst, sentinel)
	})
}

// FuzzExtractRaw feeds arbitrary bytes to Extract as a tar stream.
func FuzzExtractRaw(f *testing.F) {
	for _, s := range []string{
		"fa\nfb/c",
		"f../x",
		"la\x00.\nla/b\x00..\nfb/x",
	} {
		if b, ok := buildFuzzTar(decodeTarScript([]byte(s))); ok {
			f.Add(b)
		}
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		root, dst, sentinel := extractLayout(t)
		_ = Extract(bytes.NewReader(data), dst, nil)
		assertContained(t, root, dst, sentinel)
	})
}

func symlinksSupported(t *testing.T) bool {
	t.Helper()
	d := t.TempDir()
	return os.Symlink("x", filepath.Join(d, "l")) == nil
}

func TestExtractSymlinkChainEscape(t *testing.T) {
	if !symlinksSupported(t) {
		t.Skip("symlinks not supported")
	}
	cases := map[string][]fuzzEntry{
		// d -> . (inside), then d/e -> .. which is lexically dst but
		// physically the parent of dst.
		"chain": {
			{tar.TypeSymlink, "d", "."},
			{tar.TypeSymlink, "d/e", ".."},
			{tar.TypeReg, "e/sentinel", ""},
		},
		// a symlink to an existing directory inside, then a file written
		// through it.
		"through": {
			{tar.TypeDir, "real/", ""},
			{tar.TypeSymlink, "l", "real"},
			{tar.TypeReg, "l/x", ""},
		},
		"rooted": {
			{tar.TypeSymlink, "l", "/"},
			{tar.TypeReg, "l/x", ""},
		},
	}
	for name, entries := range cases {
		t.Run(name, func(t *testing.T) {
			archive, ok := buildFuzzTar(entries)
			if !ok {
				t.Fatal("building archive")
			}
			root, dst, sentinel := extractLayout(t)
			if err := Extract(bytes.NewReader(archive), dst, nil); err == nil {
				t.Fatal("archive writing through a symlink was accepted")
			}
			assertContained(t, root, dst, sentinel)
		})
	}
}

func TestExtractRefusesLinks(t *testing.T) {
	cases := map[string][]fuzzEntry{
		// Each link is lexically inside, but b/c resolves to the root, so
		// l resolves to the root's parent; WorkspaceReader would follow it.
		"chained": {
			{tar.TypeDir, "metadata/attachments/b/", ""},
			{tar.TypeSymlink, "metadata/attachments/b/c", "../../.."},
			{tar.TypeSymlink, "metadata/attachments/l", "b/c/../sentinel"},
		},
		"inside":   {{tar.TypeReg, "a/target", ""}, {tar.TypeSymlink, "a/link", "target"}},
		"hardlink": {{tar.TypeReg, "a/target", ""}, {tar.TypeLink, "a/link", "a/target"}},
	}
	for name, entries := range cases {
		t.Run(name, func(t *testing.T) {
			archive, ok := buildFuzzTar(entries)
			if !ok {
				t.Fatal("building archive")
			}
			root, dst, sentinel := extractLayout(t)
			if err := Extract(bytes.NewReader(archive), dst, nil); err == nil {
				t.Fatal("archive with links was accepted")
			}
			assertContained(t, root, dst, sentinel)
			_ = filepath.WalkDir(dst, func(p string, d fs.DirEntry, err error) error {
				if err == nil && d.Type()&fs.ModeSymlink != 0 {
					t.Fatalf("symlink %s created", p)
				}
				return nil
			})
		})
	}
}

func TestExtractUnderRejectsOtherTopLevelEntries(t *testing.T) {
	for _, bad := range []string{"repo.git/config", "repo.git/hooks/pre-push", "manifest.json", "metadataX/a", "lfs/objects/x"} {
		t.Run(bad, func(t *testing.T) {
			archive, ok := buildFuzzTar([]fuzzEntry{{tar.TypeReg, "metadata/issues.jsonl", ""}, {tar.TypeReg, bad, ""}})
			if !ok {
				t.Fatal("building archive")
			}
			dst := t.TempDir()
			if err := ExtractUnder(bytes.NewReader(archive), dst, "metadata"); err == nil {
				t.Fatalf("%s extracted from a metadata archive", bad)
			}
			if _, err := os.Stat(filepath.Join(dst, filepath.FromSlash(bad))); err == nil {
				t.Fatalf("%s was written", bad)
			}
		})
	}
	archive, _ := buildFuzzTar([]fuzzEntry{{tar.TypeDir, "metadata/", ""}, {tar.TypeReg, "metadata/a/b.json", ""}})
	dst := t.TempDir()
	if err := ExtractUnder(bytes.NewReader(archive), dst, "metadata"); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "metadata", "a", "b.json")); err != nil || string(b) != "fuzz" {
		t.Fatalf("metadata entry: %q %v", b, err)
	}
}
