package common

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bogware/bilge-pump/internal/crypto/keyring"
	"github.com/bogware/bilge-pump/internal/format"
	"github.com/bogware/bilge-pump/internal/lock"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/storage"
)

// Retention carries immutability settings for a write.
type Retention struct {
	Until     time.Time
	Mode      storage.RetentionMode
	LegalHold bool
}

// FromRequest extracts retention from a write request.
func FromRequest(r format.WriteRequest) Retention {
	return Retention{Until: r.RetainUntil, Mode: r.Retention, LegalHold: r.LegalHold}
}

// Store wraps a backend with sealing, hashing and retention handling.
type Store struct {
	B        storage.Backend
	Sealer   format.Sealer
	Keyring  *keyring.Keyring
	TempDir  string
	CacheDir string
	Format   string
	Dest     string
}

// CheckRetention validates that the backend can honour r.
func (s *Store) CheckRetention(r Retention) error {
	caps := s.B.Capabilities()
	if (!r.Until.IsZero() || r.Mode != storage.RetentionNone) && !caps.ObjectLock {
		return fmt.Errorf("immutability requested but storage %q (%s) does not support object lock: %w", s.B.Name(), s.B.Kind(), storage.ErrNotSupported)
	}
	if r.LegalHold && !caps.LegalHold {
		return fmt.Errorf("legal hold requested but storage %q (%s) does not support it: %w", s.B.Name(), s.B.Kind(), storage.ErrNotSupported)
	}
	return nil
}

func (s *Store) putOpts(r Retention, contentType, codec string) storage.PutOptions {
	o := storage.PutOptions{ContentType: contentType, RetainUntil: r.Until, Retention: r.Mode, LegalHold: r.LegalHold}
	if codec != "" {
		o.Metadata = map[string]string{format.MetadataCodec: codec}
	}
	return o
}

func (s *Store) tempFile(pattern string) (*os.File, error) {
	if s.TempDir != "" {
		if err := os.MkdirAll(s.TempDir, 0o700); err != nil {
			return nil, err
		}
	}
	return os.CreateTemp(s.TempDir, pattern)
}

// PutSealed seals the content produced by fill into a temporary file and
// uploads it under key. The returned ref describes the stored bytes.
func (s *Store) PutSealed(ctx context.Context, name, key string, r Retention, fill func(w io.Writer) error) (ObjectRef, error) {
	f, err := s.tempFile("bilge-pump-seal-*")
	if err != nil {
		return ObjectRef{}, err
	}
	defer func() { f.Close(); os.Remove(f.Name()) }()
	h := sha256.New()
	cw := &countWriter{w: io.MultiWriter(f, h)}
	sw, err := s.Sealer.Seal(cw)
	if err != nil {
		return ObjectRef{}, err
	}
	if err := fill(sw); err != nil {
		sw.Close()
		return ObjectRef{}, fmt.Errorf("producing %s: %w", name, err)
	}
	if err := sw.Close(); err != nil {
		return ObjectRef{}, fmt.Errorf("sealing %s: %w", name, err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return ObjectRef{}, err
	}
	codec := s.Sealer.Codec()
	if err := s.B.Put(ctx, key, f, cw.n, s.putOpts(r, "application/octet-stream", codec)); err != nil {
		return ObjectRef{}, fmt.Errorf("uploading %s: %w", key, err)
	}
	return ObjectRef{Name: name, Key: key, Size: cw.n, SHA256: hex.EncodeToString(h.Sum(nil)), Codec: codec}, nil
}

// PutSealedFile uploads a local file sealed.
func (s *Store) PutSealedFile(ctx context.Context, name, key, path string, r Retention) (ObjectRef, error) {
	return s.PutSealed(ctx, name, key, r, func(w io.Writer) error {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(w, f)
		return err
	})
}

// PutJSON uploads v as plaintext JSON.
func (s *Store) PutJSON(ctx context.Context, key string, v any, r Retention) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return s.B.Put(ctx, key, bytes.NewReader(b), int64(len(b)), s.putOpts(r, "application/json", ""))
}

// GetJSON downloads and decodes a plaintext JSON object.
func (s *Store) GetJSON(ctx context.Context, key string, v any) error {
	rc, err := s.B.Get(ctx, key)
	if err != nil {
		return err
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, 256<<20))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("decoding %s: %w", key, err)
	}
	return nil
}

// ErrChecksum reports a stored object whose bytes do not match its hash.
var ErrChecksum = errors.New("checksum mismatch")

type verifyReader struct {
	r    io.Reader
	h    hash.Hash
	n    int64
	want string
	size int64
	key  string
}

func (v *verifyReader) Read(p []byte) (int, error) {
	n, err := v.r.Read(p)
	v.h.Write(p[:n])
	v.n += int64(n)
	if errors.Is(err, io.EOF) {
		if v.size >= 0 && v.n != v.size {
			return n, fmt.Errorf("%s: size %d, expected %d: %w", v.key, v.n, v.size, ErrChecksum)
		}
		if v.want != "" && hex.EncodeToString(v.h.Sum(nil)) != v.want {
			return n, fmt.Errorf("%s: %w", v.key, ErrChecksum)
		}
	}
	return n, err
}

// OpenRaw opens the stored bytes of ref, verifying size and hash at EOF.
func (s *Store) OpenRaw(ctx context.Context, ref ObjectRef) (io.ReadCloser, error) {
	rc, err := s.B.Get(ctx, ref.Key)
	if err != nil {
		return nil, err
	}
	size := ref.Size
	if ref.SHA256 == "" {
		size = -1
	}
	return readCloser{Reader: &verifyReader{r: rc, h: sha256.New(), want: ref.SHA256, size: size, key: ref.Key}, close: rc.Close}, nil
}

type readCloser struct {
	io.Reader
	close func() error
}

func (r readCloser) Close() error { return r.close() }

// Open returns the unsealed content of ref.
//
// On encrypted destinations the stored bytes are downloaded to a temporary
// file and checked against the (authenticated) hash in the snapshot
// document before anything is decoded, so tampered data is never handed to
// a caller. Elsewhere integrity is verified as the stream is consumed;
// callers must read to EOF to detect corruption.
func (s *Store) Open(ctx context.Context, ref ObjectRef) (io.ReadCloser, error) {
	if s.Keyring != nil {
		return s.openVerified(ctx, ref)
	}
	raw, err := s.OpenRaw(ctx, ref)
	if err != nil {
		return nil, err
	}
	codec := ref.Codec
	plain, err := format.OpenCodec(raw, codec, s.Keyring)
	if err != nil {
		raw.Close()
		return nil, fmt.Errorf("opening %s: %w", ref.Key, err)
	}
	return readCloser{Reader: plain, close: func() error { plain.Close(); return raw.Close() }}, nil
}

func (s *Store) openVerified(ctx context.Context, ref ObjectRef) (io.ReadCloser, error) {
	if !format.CodecEncrypted(ref.Codec) {
		return nil, fmt.Errorf("opening %s: codec %q: %w", ref.Key, ref.Codec, format.ErrNotEncrypted)
	}
	if ref.SHA256 == "" {
		return nil, fmt.Errorf("opening %s: no checksum recorded: %w", ref.Key, ErrUnauthenticated)
	}
	f, err := s.Spool(ctx, ref)
	if err != nil {
		return nil, err
	}
	cleanup := func() error { err := f.Close(); _ = os.Remove(f.Name()); return err }
	plain, err := format.OpenCodec(f, ref.Codec, s.Keyring)
	if err != nil {
		_ = cleanup()
		return nil, fmt.Errorf("opening %s: %w", ref.Key, err)
	}
	return readCloser{Reader: plain, close: func() error { plain.Close(); return cleanup() }}, nil
}

// Spool downloads the stored bytes of ref into a temporary file, verifies
// size and hash, and returns the file positioned at its start. The caller
// closes and removes it.
func (s *Store) Spool(ctx context.Context, ref ObjectRef) (*os.File, error) {
	raw, err := s.OpenRaw(ctx, ref)
	if err != nil {
		return nil, err
	}
	defer raw.Close()
	f, err := s.tempFile("bilge-pump-get-*")
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*os.File, error) {
		f.Close()
		_ = os.Remove(f.Name())
		return nil, err
	}
	if _, err := io.Copy(f, raw); err != nil {
		return fail(fmt.Errorf("downloading %s: %w", ref.Key, err))
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return fail(err)
	}
	return f, nil
}

// DownloadTo writes the unsealed content of ref to path.
func (s *Store) DownloadTo(ctx context.Context, ref ObjectRef, path string) error {
	rc, err := s.Open(ctx, ref)
	if err != nil {
		return err
	}
	defer rc.Close()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, rc); err != nil {
		f.Close()
		return fmt.Errorf("downloading %s: %w", ref.Key, err)
	}
	return f.Close()
}

// VerifyObject downloads ref's stored bytes and checks size and hash.
func (s *Store) VerifyObject(ctx context.Context, ref ObjectRef) (int64, error) {
	rc, err := s.OpenRaw(ctx, ref)
	if err != nil {
		return 0, err
	}
	defer rc.Close()
	return io.Copy(io.Discard, rc)
}

type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// SaveManifest embeds the manifest in doc, or stores it encrypted when the
// destination is encrypted.
func (s *Store) SaveManifest(ctx context.Context, doc *SnapshotDoc, m *model.UnitManifest, r Retention) error {
	if s.Keyring == nil {
		doc.Manifest = m
		return nil
	}
	key := SnapshotPrefix(doc.UnitKey, doc.ID) + "manifest.json" + format.CodecExt(s.Sealer.Codec())
	ref, err := s.PutSealed(ctx, "manifest.json", key, r, func(w io.Writer) error {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(m)
	})
	if err != nil {
		return err
	}
	doc.ManifestObject = &ref
	return nil
}

// LoadManifest returns the snapshot's manifest. On encrypted destinations
// only an encrypted manifest object is accepted: an embedded plaintext
// manifest would let a storage writer choose the refs that are restored.
func (s *Store) LoadManifest(ctx context.Context, doc *SnapshotDoc) (*model.UnitManifest, error) {
	if doc.Manifest != nil {
		if s.Keyring != nil {
			return nil, fmt.Errorf("snapshot %s embeds a plaintext manifest, but the destination is encrypted: %w", doc.ID, ErrUnauthenticated)
		}
		return doc.Manifest, nil
	}
	if doc.ManifestObject == nil {
		return nil, fmt.Errorf("snapshot %s has no manifest", doc.ID)
	}
	rc, err := s.Open(ctx, *doc.ManifestObject)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		return nil, fmt.Errorf("reading manifest of %s: %w", doc.ID, err)
	}
	var m model.UnitManifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("decoding manifest of %s: %w", doc.ID, err)
	}
	if m.FormatVersion > model.ManifestFormatVersion {
		return nil, fmt.Errorf("manifest format version %d is newer than supported; upgrade bilge-pump", m.FormatVersion)
	}
	return &m, nil
}

// CommitDoc writes snapshot.json (the commit point) and the id index. On
// encrypted destinations the document is authenticated first (see DocMAC).
func (s *Store) CommitDoc(ctx context.Context, doc *SnapshotDoc, r Retention) error {
	doc.FormatVersion = DocFormatVersion
	doc.Format = s.Format
	if s.Keyring != nil {
		if err := signDoc(s.Keyring, doc); err != nil {
			return err
		}
	}
	if err := s.PutJSON(ctx, DocKey(doc.UnitKey, doc.ID), doc, r); err != nil {
		return fmt.Errorf("writing snapshot document: %w", err)
	}
	if err := s.PutJSON(ctx, IndexKey(doc.ID), map[string]string{"unitKey": doc.UnitKey}, Retention{}); err != nil {
		return fmt.Errorf("writing snapshot index: %w", err)
	}
	s.cachePut(DocKey(doc.UnitKey, doc.ID), doc)
	return nil
}

func (s *Store) cachePath(key string) string {
	if s.CacheDir == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(s.CacheDir, "docs", hex.EncodeToString(sum[:])+".json")
}

func (s *Store) cachePut(key string, doc *SnapshotDoc) {
	p := s.cachePath(key)
	if p == "" {
		return
	}
	b, err := json.Marshal(doc)
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(p), 0o700)
	tmp := p + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, p)
	}
}

func (s *Store) cacheGet(key string) *SnapshotDoc {
	p := s.cachePath(key)
	if p == "" {
		return nil
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	var d SnapshotDoc
	if json.Unmarshal(b, &d) != nil || d.ID == "" {
		return nil
	}
	return &d
}

// ReadDoc loads a snapshot document by key (cached locally: documents are
// immutable once committed).
//
// On encrypted destinations every document is authenticated on every read
// (including cached ones), so a document a storage writer forged or
// altered is refused.
func (s *Store) ReadDoc(ctx context.Context, key string) (*SnapshotDoc, error) {
	if d := s.cacheGet(key); d != nil && DocKey(d.UnitKey, d.ID) == key {
		if s.Keyring != nil {
			if err := authenticateDoc(s.Keyring, d); err != nil {
				return nil, err
			}
		}
		return d, nil
	}
	var d SnapshotDoc
	if err := s.GetJSON(ctx, key, &d); err != nil {
		return nil, err
	}
	if d.FormatVersion > DocFormatVersion {
		return nil, fmt.Errorf("snapshot document %s has format version %d, newer than supported %d; upgrade bilge-pump", key, d.FormatVersion, DocFormatVersion)
	}
	// A document must describe the snapshot stored at its location;
	// otherwise state, restore and prune would act on another snapshot.
	if d.ID == "" || strings.ContainsAny(d.ID, "/\\") || DocKey(d.UnitKey, d.ID) != key {
		return nil, fmt.Errorf("snapshot document %s describes snapshot %q of unit %q, which does not match its location; the document is corrupt or was moved", key, d.ID, d.UnitKey)
	}
	if s.Keyring != nil {
		if err := authenticateDoc(s.Keyring, &d); err != nil {
			return nil, err
		}
	}
	s.cachePut(key, &d)
	return &d, nil
}

// ApplyState overlays state.json onto doc.
func (s *Store) ApplyState(ctx context.Context, doc *SnapshotDoc) error {
	var st State
	err := s.GetJSON(ctx, StateKey(doc.UnitKey, doc.ID), &st)
	switch {
	case err == nil:
		doc.LegalHold = st.LegalHold
		if st.RetainUntil.After(doc.RetainUntil) {
			doc.RetainUntil = st.RetainUntil
		}
	case storage.IsNotFound(err):
	default:
		return err
	}
	return nil
}

// LoadDoc finds a snapshot by id via the index (falling back to a scan) and
// applies its state overlay.
func (s *Store) LoadDoc(ctx context.Context, id string) (*SnapshotDoc, error) {
	if strings.ContainsAny(id, "/\\") || id == "" {
		return nil, fmt.Errorf("invalid snapshot id %q: %w", id, format.ErrSnapshotNotFound)
	}
	var idx struct {
		UnitKey string `json:"unitKey"`
	}
	var doc *SnapshotDoc
	err := s.GetJSON(ctx, IndexKey(id), &idx)
	if err == nil && idx.UnitKey != "" {
		doc, err = s.ReadDoc(ctx, DocKey(idx.UnitKey, id))
	}
	if err != nil || doc == nil {
		if err != nil && !storage.IsNotFound(err) {
			return nil, err
		}
		docs, lerr := s.ListDocs(ctx, model.SnapshotFilter{})
		if lerr != nil {
			return nil, lerr
		}
		for _, d := range docs {
			if d.ID == id {
				return d, nil
			}
		}
		return nil, fmt.Errorf("%s: %w", id, format.ErrSnapshotNotFound)
	}
	if err := s.ApplyState(ctx, doc); err != nil {
		return nil, err
	}
	return doc, nil
}

// ListDocs lists snapshot documents matching f, sorted by time, with state
// overlays applied.
func (s *Store) ListDocs(ctx context.Context, f model.SnapshotFilter) ([]*SnapshotDoc, error) {
	prefix := UnitsPrefix
	switch {
	case f.UnitKey != "":
		prefix = UnitsPrefix + f.UnitKey + "/snapshots/"
	case f.UnitKeyPrefix != "":
		prefix = UnitsPrefix + f.UnitKeyPrefix
	}
	var docKeys []string
	states := map[string]bool{}
	err := s.B.List(ctx, prefix, func(oi storage.ObjectInfo) error {
		_, _, name, ok := ParseSnapshotKey(oi.Key)
		switch {
		case !ok:
		case name == DocName:
			docKeys = append(docKeys, oi.Key)
		case name == StateName:
			states[strings.TrimSuffix(oi.Key, StateName)] = true
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("listing snapshots: %w", err)
	}
	docs := make([]*SnapshotDoc, len(docKeys))
	errs := make([]error, len(docKeys))
	sem := make(chan struct{}, 16)
	var wg sync.WaitGroup
	for i, k := range docKeys {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			d, err := s.ReadDoc(ctx, k)
			if err != nil {
				errs[i] = err
				return
			}
			if states[strings.TrimSuffix(k, DocName)] {
				if err := s.ApplyState(ctx, d); err != nil {
					errs[i] = err
					return
				}
			}
			docs[i] = d
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	out := docs[:0]
	for _, d := range docs {
		if d == nil {
			continue
		}
		if f.Match(s.Info(d)) {
			out = append(out, d)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Time.Equal(out[j].Time) {
			return out[i].ID < out[j].ID
		}
		return out[i].Time.Before(out[j].Time)
	})
	return out, nil
}

// Info converts a document to a SnapshotInfo.
func (s *Store) Info(d *SnapshotDoc) model.SnapshotInfo {
	info := model.SnapshotInfo{
		ID: d.ID, Destination: s.Dest, Format: s.Format, UnitKey: d.UnitKey, Unit: d.Unit,
		Time: d.Time, Size: d.Size, Tags: d.Tags, Encrypted: d.Encrypted,
		RetainUntil: d.RetainUntil, LegalHold: d.LegalHold, Parent: d.Parent,
	}
	if d.Manifest != nil {
		info.Refs = d.Manifest.Refs
		info.ArtifactCounts = map[model.ArtifactKind]int{}
		for _, a := range d.Manifest.Artifacts {
			info.ArtifactCounts[a.Kind] += a.Count
		}
		if d.Manifest.Unit.Repo != nil {
			info.Unit = d.Manifest.Unit
		}
	}
	return info
}

// SaveState writes the mutable state overlay.
func (s *Store) SaveState(ctx context.Context, doc *SnapshotDoc) error {
	return s.PutJSON(ctx, StateKey(doc.UnitKey, doc.ID), State{RetainUntil: doc.RetainUntil, LegalHold: doc.LegalHold, Updated: time.Now().UTC()}, Retention{})
}

// SetLegalHold applies or releases a legal hold on all snapshot objects,
// plus extra (format-specific) keys.
func (s *Store) SetLegalHold(ctx context.Context, doc *SnapshotDoc, on bool, extra ...string) error {
	keys := append(s.DocObjectKeys(doc), extra...)
	if imm, ok := s.B.(storage.Immutable); ok && s.B.Capabilities().LegalHold {
		for _, k := range keys {
			if err := imm.SetLegalHold(ctx, k, on); err != nil && !storage.IsNotFound(err) {
				return fmt.Errorf("legal hold on %s: %w", k, err)
			}
		}
	}
	// Without native support the hold is advisory: bilge-pump refuses to delete
	// held snapshots, but the storage itself does not enforce it.
	doc.LegalHold = on
	return s.SaveState(ctx, doc)
}

// ExtendRetention extends retention on all snapshot objects and on extra
// (format-specific, possibly shared) keys. A key whose lock already lasts
// longer is left alone, so a shared object's retention is never shortened.
func (s *Store) ExtendRetention(ctx context.Context, doc *SnapshotDoc, until time.Time, extra ...string) error {
	if !until.After(doc.RetainUntil) {
		return nil
	}
	if imm, ok := s.B.(storage.Immutable); ok && s.B.Capabilities().ObjectLock {
		mode := storage.RetentionMode(doc.Retention)
		if mode == storage.RetentionNone {
			mode = storage.RetentionGovernance
		}
		for _, k := range append(s.DocObjectKeys(doc), extra...) {
			if st, err := s.B.Stat(ctx, k); err == nil && !st.RetainUntil.Before(until) {
				continue
			}
			if err := imm.SetRetention(ctx, k, mode, until); err != nil && !storage.IsNotFound(err) {
				return fmt.Errorf("extending retention on %s: %w", k, err)
			}
		}
	}
	doc.RetainUntil = until
	return s.SaveState(ctx, doc)
}

// DocObjectKeys lists the objects that belong to the snapshot alone.
func (s *Store) DocObjectKeys(doc *SnapshotDoc) []string {
	keys := []string{DocKey(doc.UnitKey, doc.ID)}
	for _, o := range doc.Objects {
		keys = append(keys, o.Key)
	}
	if doc.ManifestObject != nil {
		keys = append(keys, doc.ManifestObject.Key)
	}
	return keys
}

// DeleteDoc removes all objects of a snapshot. The snapshot document is
// deleted first so a partially deleted snapshot is never listed.
func (s *Store) DeleteDoc(ctx context.Context, doc *SnapshotDoc) error {
	if (model.SnapshotInfo{RetainUntil: doc.RetainUntil, LegalHold: doc.LegalHold}).Locked(time.Now()) {
		return fmt.Errorf("snapshot %s: %w", doc.ID, format.ErrLocked)
	}
	keys := s.DocObjectKeys(doc)
	for _, k := range keys {
		if err := s.B.Delete(ctx, k); err != nil {
			if errors.Is(err, storage.ErrImmutable) {
				return fmt.Errorf("snapshot %s: %w: %w", doc.ID, format.ErrLocked, err)
			}
			return fmt.Errorf("deleting %s: %w", k, err)
		}
	}
	// Remove any leftovers under the snapshot prefix (state, partial uploads).
	var rest []string
	_ = s.B.List(ctx, SnapshotPrefix(doc.UnitKey, doc.ID), func(oi storage.ObjectInfo) error {
		rest = append(rest, oi.Key)
		return nil
	})
	for _, k := range rest {
		if err := s.B.Delete(ctx, k); err != nil && !errors.Is(err, storage.ErrImmutable) {
			return fmt.Errorf("deleting %s: %w", k, err)
		}
	}
	_ = s.B.Delete(ctx, IndexKey(doc.ID))
	if p := s.cachePath(DocKey(doc.UnitKey, doc.ID)); p != "" {
		_ = os.Remove(p)
	}
	return nil
}

// AcquireUnitLease takes the writer lease for a unit and keeps it alive
// until the returned release function is called.
func (s *Store) AcquireUnitLease(ctx context.Context, unitKey, owner string) (func(), error) {
	l, err := lock.AcquireLease(ctx, s.B, LockKey(unitKey), owner, 30*time.Minute)
	if err != nil {
		return nil, fmt.Errorf("another writer is active for %s: %w", unitKey, err)
	}
	kctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	go func() { defer close(done); l.KeepAlive(kctx, nil) }()
	return func() {
		cancel()
		<-done
		rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer rcancel()
		_ = l.Release(rctx)
	}, nil
}

// Owner returns a lease owner string.
func Owner(hostname string) string {
	return fmt.Sprintf("%s/%d", hostname, os.Getpid())
}
