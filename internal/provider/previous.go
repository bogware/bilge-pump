package provider

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/bogware/bilge-pump/internal/model"
)

// previousDir holds the metadata of the last completed capture, with its
// manifest, while the next one is being written. It survives a failed
// capture and is removed once a new one is complete, so it never becomes
// part of a snapshot.
const previousDir = "metadata.previous"

// Previous gives an exporter read access to a unit's last completed capture
// in the workspace. Exporters still list every item, so deletions are never
// missed, and use it to avoid the follow-up requests for an item whose
// revision has not changed. All methods work on a nil Previous, which holds
// nothing.
type Previous struct {
	root     string // previousDir of the workspace
	manifest *model.UnitManifest
}

// PreviousOf returns the previous capture w offers, or nil.
func PreviousOf(w MetadataWriter) *Previous {
	if p, ok := w.(interface{ Previous() *Previous }); ok {
		return p.Previous()
	}
	return nil
}

// FullAt returns when every metadata item was last read from the platform.
func (p *Previous) FullAt() time.Time { return p.manifest.MetadataFullAt }

// Settled reports whether an item last changed at t was surely captured in
// its final state. An item touched around the time of the capture may have
// changed again within the platform's clock resolution.
func (p *Previous) Settled(t time.Time) bool {
	return p != nil && !t.IsZero() && p.manifest.CapturedAt.Sub(t) > time.Minute
}

// Warned reports whether the previous capture had a warning containing s.
func (p *Previous) Warned(s string) bool {
	if p == nil {
		return false
	}
	for _, w := range p.manifest.Warnings {
		if strings.Contains(w, s) {
			return true
		}
	}
	return false
}

// PreviousRecords is an index over one stream of the previous capture.
type PreviousRecords struct {
	f     *os.File
	index map[string][]span
}

type span struct {
	off int64
	n   int
}

// Records indexes the stream name by the key of each record. It returns nil
// when there is no such stream or when its content does not match the
// checksum in the manifest. The result must be closed.
func (p *Previous) Records(name string, key func(record []byte) (string, error)) *PreviousRecords {
	if p == nil {
		return nil
	}
	n, err := safeName(name)
	if err != nil {
		return nil
	}
	rel := path.Join(model.WorkspaceMetadataDir, n+".jsonl")
	want := ""
	for _, a := range p.manifest.Artifacts {
		if a.Path == rel {
			want = a.SHA256
		}
	}
	if want == "" {
		return nil
	}
	f, err := os.Open(filepath.Join(p.root, filepath.FromSlash(rel)))
	if err != nil {
		return nil
	}
	r := &PreviousRecords{f: f, index: map[string][]span{}}
	h := sha256.New()
	br := bufio.NewReaderSize(io.TeeReader(f, h), 1<<20)
	var off int64
	for {
		line, err := br.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			k, kerr := key(line)
			if kerr != nil {
				f.Close()
				return nil
			}
			r.index[k] = append(r.index[k], span{off, len(line)})
		}
		off += int64(len(line))
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			f.Close()
			return nil
		}
	}
	if hex.EncodeToString(h.Sum(nil)) != want {
		f.Close()
		return nil
	}
	return r
}

// Get returns the records with the given key, in their original order. ok
// is false when the stream is not available.
func (r *PreviousRecords) Get(key string) (recs []json.RawMessage, ok bool) {
	if r == nil {
		return nil, false
	}
	for _, s := range r.index[key] {
		b := make([]byte, s.n)
		if _, err := r.f.ReadAt(b, s.off); err != nil {
			return nil, false
		}
		recs = append(recs, bytes.TrimSpace(b))
	}
	return recs, true
}

// Close releases the stream.
func (r *PreviousRecords) Close() {
	if r != nil {
		r.f.Close()
	}
}

// NewWorkspaceWriterReusing is NewWorkspaceWriter, but makes the last
// completed capture available through Previous if usable accepts its
// manifest. Call Finish once the capture is complete.
func NewWorkspaceWriterReusing(workspace string, usable func(*model.UnitManifest) bool) (*WorkspaceWriter, error) {
	prev := filepath.Join(workspace, previousDir)
	md := filepath.Join(workspace, model.WorkspaceMetadataDir)
	manifest := filepath.Join(workspace, model.WorkspaceManifest)
	// A manifest in the workspace means its metadata is complete: that is
	// the newest capture. Without one the last attempt failed, and
	// previousDir, if any, still holds the one before.
	if _, err := os.Stat(manifest); err == nil {
		if err := os.RemoveAll(prev); err != nil {
			return nil, fmt.Errorf("clearing the previous capture: %w", err)
		}
		if err := os.MkdirAll(prev, 0o700); err != nil {
			return nil, err
		}
		if err := os.Rename(md, filepath.Join(prev, model.WorkspaceMetadataDir)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("setting the previous capture aside: %w", err)
		}
		// Last, so that a manifest in previousDir vouches for its metadata.
		if err := os.Rename(manifest, filepath.Join(prev, model.WorkspaceManifest)); err != nil {
			return nil, fmt.Errorf("setting the previous capture aside: %w", err)
		}
	}
	w, err := NewWorkspaceWriter(workspace)
	if err != nil {
		return nil, err
	}
	if m, err := model.ReadManifest(prev); err == nil && usable(m) {
		w.previous = &Previous{root: prev, manifest: m}
	}
	return w, nil
}

// Previous returns the last completed capture, or nil.
func (w *WorkspaceWriter) Previous() *Previous { return w.previous }

// Finish removes the previous capture.
func (w *WorkspaceWriter) Finish() error {
	w.previous = nil
	return os.RemoveAll(filepath.Join(w.root, previousDir))
}

// ReuseAttachment stores the attachment that the previous capture recorded
// as rel (the path returned by Attachment) again under the same path. ok is
// false if it is not there, or if size is not negative and differs.
func (w *WorkspaceWriter) ReuseAttachment(kind model.ArtifactKind, rel string, size int64) (ok bool) {
	if w.previous == nil {
		return false
	}
	name, found := strings.CutPrefix(rel, model.WorkspaceAttachDir+"/")
	if !found {
		return false
	}
	n, err := safeName(name)
	if err != nil {
		return false
	}
	rel = path.Join(model.WorkspaceAttachDir, n)
	src := filepath.Join(w.previous.root, filepath.FromSlash(rel))
	st, err := os.Lstat(src)
	if err != nil || !st.Mode().IsRegular() || (size >= 0 && st.Size() != size) {
		return false
	}
	dst := filepath.Join(w.root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return false
	}
	// Both trees live in the workspace, so a hard link normally works and
	// keeps the previous capture whole in case this one fails.
	if err := os.Link(src, dst); err != nil {
		f, err := os.Open(src)
		if err != nil {
			return false
		}
		defer f.Close()
		_, err = w.Attachment(kind, n, f)
		return err == nil
	}
	w.countAttachment(kind, st.Size())
	return true
}

// ReuseAttachment stores an attachment of the previous capture again, if w
// supports it. See WorkspaceWriter.ReuseAttachment.
func ReuseAttachment(w MetadataWriter, kind model.ArtifactKind, rel string, size int64) bool {
	r, ok := w.(interface {
		ReuseAttachment(model.ArtifactKind, string, int64) bool
	})
	return ok && r.ReuseAttachment(kind, rel, size)
}
