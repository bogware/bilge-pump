package provider

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/bogware/bilge-pump/internal/model"
)

// WorkspaceWriter implements MetadataWriter on a unit workspace directory.
// It is safe for concurrent use.
type WorkspaceWriter struct {
	root     string
	previous *Previous // last completed capture, when it may be reused

	mu       sync.Mutex
	entries  map[string]*model.ArtifactEntry // by relative path
	skipped  []model.SkippedArtifact
	warnings []string
	notes    []string
}

// NewWorkspaceWriter prepares metadata/ inside workspace, removing metadata
// from previous runs so the directory reflects exactly this capture.
func NewWorkspaceWriter(workspace string) (*WorkspaceWriter, error) {
	md := filepath.Join(workspace, model.WorkspaceMetadataDir)
	if err := os.RemoveAll(md); err != nil {
		return nil, fmt.Errorf("clearing metadata dir: %w", err)
	}
	if err := os.MkdirAll(md, 0o700); err != nil {
		return nil, err
	}
	return &WorkspaceWriter{root: workspace, entries: map[string]*model.ArtifactEntry{}}, nil
}

// safeName validates a workspace-relative name. Absolute paths, drive
// letters and ".." segments are rejected rather than silently clamped.
func safeName(name string) (string, error) {
	n := strings.ReplaceAll(name, "\\", "/")
	if n == "" || strings.HasPrefix(n, "/") || strings.Contains(n, ":") {
		return "", fmt.Errorf("invalid metadata name %q", name)
	}
	for _, seg := range strings.Split(n, "/") {
		if seg == ".." {
			return "", fmt.Errorf("invalid metadata name %q: parent directory references are not allowed", name)
		}
	}
	clean := path.Clean(n)
	if clean == "." {
		return "", fmt.Errorf("invalid metadata name %q", name)
	}
	return clean, nil
}

type jsonlWriter struct {
	ww    *WorkspaceWriter
	kind  model.ArtifactKind
	rel   string
	f     *os.File
	bw    *bufio.Writer
	h     hashWriter
	count int
	enc   *json.Encoder
}

type hashWriter struct {
	w io.Writer
	h interface {
		io.Writer
		Sum([]byte) []byte
	}
	n int64
}

func (h *hashWriter) Write(p []byte) (int, error) {
	n, err := h.w.Write(p)
	_, _ = h.h.Write(p[:n]) // hash.Hash.Write never returns an error
	h.n += int64(n)
	return n, err
}

// Records implements MetadataWriter.
func (w *WorkspaceWriter) Records(kind model.ArtifactKind, name string) (RecordWriter, error) {
	n, err := safeName(name)
	if err != nil {
		return nil, err
	}
	rel := path.Join(model.WorkspaceMetadataDir, n+".jsonl")
	full := filepath.Join(w.root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(full, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	jw := &jsonlWriter{ww: w, kind: kind, rel: rel, f: f}
	jw.bw = bufio.NewWriterSize(f, 256<<10)
	jw.h = hashWriter{w: jw.bw, h: sha256.New()}
	jw.enc = json.NewEncoder(&jw.h)
	jw.enc.SetEscapeHTML(false)
	return jw, nil
}

func (j *jsonlWriter) Write(v any) error {
	if err := j.enc.Encode(v); err != nil {
		return err
	}
	j.count++
	return nil
}

func (j *jsonlWriter) Close() error {
	if err := j.bw.Flush(); err != nil {
		j.f.Close()
		return err
	}
	if err := j.f.Close(); err != nil {
		return err
	}
	j.ww.record(model.ArtifactEntry{Kind: j.kind, Path: j.rel, Count: j.count, Bytes: j.h.n, SHA256: hex.EncodeToString(j.h.h.Sum(nil))})
	return nil
}

// Document implements MetadataWriter.
func (w *WorkspaceWriter) Document(kind model.ArtifactKind, name string, v any) error {
	n, err := safeName(name)
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	rel := path.Join(model.WorkspaceMetadataDir, n+".json")
	full := filepath.Join(w.root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(full, b, 0o600); err != nil {
		return err
	}
	sum := sha256.Sum256(b)
	count := 1
	var arr []json.RawMessage
	if json.Unmarshal(b, &arr) == nil {
		count = len(arr)
	}
	w.record(model.ArtifactEntry{Kind: kind, Path: rel, Count: count, Bytes: int64(len(b)), SHA256: hex.EncodeToString(sum[:])})
	return nil
}

// Attachment implements MetadataWriter.
func (w *WorkspaceWriter) Attachment(kind model.ArtifactKind, name string, r io.Reader) (string, error) {
	n, err := safeName(name)
	if err != nil {
		return "", err
	}
	rel := path.Join(model.WorkspaceAttachDir, n)
	full := filepath.Join(w.root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		return "", err
	}
	f, err := os.OpenFile(full, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	nb, err := io.Copy(f, r)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(full) // don't leave half a file in the snapshot
		return "", err
	}
	w.countAttachment(kind, nb)
	return rel, nil
}

func (w *WorkspaceWriter) countAttachment(kind model.ArtifactKind, size int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	// Attachments are aggregated per kind under a synthetic entry.
	key := "attachments:" + string(kind)
	e, ok := w.entries[key]
	if !ok {
		e = &model.ArtifactEntry{Kind: model.ArtifactAttachments, Path: model.WorkspaceAttachDir}
		w.entries[key] = e
	}
	e.Count++
	e.Bytes += size
}

// Skip implements MetadataWriter.
func (w *WorkspaceWriter) Skip(kind model.ArtifactKind, reason string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, s := range w.skipped {
		if s.Kind == kind && s.Reason == reason {
			return
		}
	}
	w.skipped = append(w.skipped, model.SkippedArtifact{Kind: kind, Reason: reason})
}

// Warn implements MetadataWriter.
func (w *WorkspaceWriter) Warn(format string, args ...any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.warnings = append(w.warnings, fmt.Sprintf(format, args...))
}

func (w *WorkspaceWriter) record(e model.ArtifactEntry) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.entries[e.Path] = &e
}

// Unavailable implements MetadataWriter.
func (w *WorkspaceWriter) Unavailable(what, reason string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.notes = append(w.notes, what+": "+reason)
}

// UnavailableNotes returns the parts recorded as unavailable.
func (w *WorkspaceWriter) UnavailableNotes() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.notes...)
}

// Result returns the captured artifact entries (sorted by path), skipped
// kinds and warnings.
func (w *WorkspaceWriter) Result() ([]model.ArtifactEntry, []model.SkippedArtifact, []string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]model.ArtifactEntry, 0, len(w.entries))
	for _, e := range w.entries {
		out = append(out, *e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Path == out[j].Path {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Path < out[j].Path
	})
	return out, append([]model.SkippedArtifact(nil), w.skipped...), append([]string(nil), w.warnings...)
}

// WorkspaceReader implements MetadataReader on a materialized workspace.
//
// A materialized workspace comes from backup storage, so its metadata tree
// is untrusted: every file is opened through an os.Root at the metadata
// directory, which refuses paths and symlinks that lead outside it, and
// only regular files are read. Otherwise a planted symlink could make an
// import read (and upload) an arbitrary file of the host.
type WorkspaceReader struct{ root string }

// NewWorkspaceReader returns a reader for workspace.
func NewWorkspaceReader(workspace string) *WorkspaceReader { return &WorkspaceReader{root: workspace} }

// file returns the metadata-relative path of a named metadata file.
func (r *WorkspaceReader) file(name, ext string) (string, error) {
	n, err := safeName(name)
	if err != nil {
		return "", err
	}
	return n + ext, nil
}

// open opens a regular file at the slash path rel inside metadata/.
func (r *WorkspaceReader) open(rel string) (*os.File, error) {
	root, err := os.OpenRoot(filepath.Join(r.root, model.WorkspaceMetadataDir))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.Open(filepath.FromSlash(rel))
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !st.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("metadata file %s is not a regular file", rel)
	}
	return f, nil
}

// Records implements MetadataReader.
func (r *WorkspaceReader) Records(name string, fn func(decode func(v any) error) error) error {
	p, err := r.file(name, ".jsonl")
	if err != nil {
		return err
	}
	f, err := r.open(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 256<<20)
	line := 0
	for sc.Scan() {
		line++
		b := sc.Bytes()
		if len(strings.TrimSpace(string(b))) == 0 {
			continue
		}
		if err := fn(func(v any) error { return json.Unmarshal(b, v) }); err != nil {
			return fmt.Errorf("%s line %d: %w", name, line, err)
		}
	}
	return sc.Err()
}

// Document implements MetadataReader.
func (r *WorkspaceReader) Document(name string, v any) error {
	p, err := r.file(name, ".json")
	if err != nil {
		return err
	}
	f, err := r.open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// Attachment implements MetadataReader.
func (r *WorkspaceReader) Attachment(rel string) (io.ReadCloser, error) {
	clean, err := safeName(rel)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(clean, model.WorkspaceAttachDir+"/") {
		return nil, fmt.Errorf("attachment path %q is outside the attachments directory", rel)
	}
	return r.open(strings.TrimPrefix(clean, model.WorkspaceMetadataDir+"/"))
}

// Has implements MetadataReader.
func (r *WorkspaceReader) Has(name string) bool {
	for _, ext := range []string{".jsonl", ".json"} {
		if p, err := r.file(name, ext); err == nil {
			if f, err := r.open(p); err == nil {
				f.Close()
				return true
			}
		}
	}
	return false
}
