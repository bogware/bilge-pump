// Package mirror implements the "mirror" backup format: the unit's bare
// repository is stored file-by-file so the destination holds a browsable git
// mirror, and every snapshot records which files and refs it consists of.
//
// Layout:
//
//	units/<unitKey>/mirror/repo/<path>                    bare repository files
//	units/<unitKey>/mirror/wiki/<path>                    bare wiki repository files
//	units/<unitKey>/mirror/lfs/objects/aa/bb/<oid>        LFS objects
//	units/<unitKey>/snapshots/<id>/files.json<ext>        file index of the snapshot
//	units/<unitKey>/snapshots/<id>/metadata.tar<ext>      exported metadata
//	units/<unitKey>/snapshots/<id>/manifest.json<ext>     manifest (encrypted destinations only)
//	units/<unitKey>/snapshots/<id>/snapshot.json          snapshot document
//
// Git object files (packs, loose objects) are immutable and shared by all
// snapshots; they are only removed by a full Maintenance run once no
// remaining snapshot references them, so point-in-time restore works for
// every retained snapshot. A restore rebuilds the repository from the
// snapshot's object files and sets refs from its manifest.
//
// Mutable repository files (refs, packed-refs, HEAD, config) are written
// only when no immutability is configured; they make the mirror browsable
// (e.g. `git clone` from a mounted filesystem destination) but are not used
// for restore.
//
// Encryption: when enabled, every file is sealed with age individually and
// the mirror is no longer browsable. Mirror files are never compressed (git
// data is already compressed); metadata archives use the destination's
// compression setting.
package mirror

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/format"
	"github.com/bogware/bilge-pump/internal/format/internal/common"
	"github.com/bogware/bilge-pump/internal/gitx"
	"github.com/bogware/bilge-pump/internal/lock"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/storage"
)

// Kind is the format name.
const Kind = "mirror"

const (
	objFiles    = "files.json"
	objMetadata = "metadata.tar"
	partRepo    = "repo"
	partWiki    = "wiki"
	partLFS     = "lfs"
)

func init() { format.Register(Kind, New) }

// FileEntry describes one mirrored file.
type FileEntry struct {
	Key         string    `json:"key"`
	Size        int64     `json:"size"`   // local (plaintext) size
	SHA256      string    `json:"sha256"` // local (plaintext) digest
	Stored      int64     `json:"stored"` // stored size
	StoredSHA   string    `json:"storedSha256"`
	Codec       string    `json:"codec"`
	RetainUntil time.Time `json:"retainUntil,omitzero"`
}

// FileIndex lists the files making up a snapshot, per part.
type FileIndex struct {
	FormatVersion int                             `json:"formatVersion"`
	Parts         map[string]map[string]FileEntry `json:"parts"`
}

// Format is the mirror format.
type Format struct {
	*common.Base
	git   gitx.Engine
	files *common.Store // raw (uncompressed) sealing for mirror files
}

// New constructs the mirror format.
func New(_ context.Context, opts format.Options) (format.Format, error) {
	if opts.Git == nil {
		return nil, errors.New("mirror format requires a git engine")
	}
	b, err := common.NewBase(opts, Kind)
	if err != nil {
		return nil, err
	}
	raw, err := format.NewSealer(config.Compression{Algorithm: format.StageNone}, b.Store.Keyring)
	if err != nil {
		return nil, err
	}
	files := *b.Store
	files.Sealer = raw
	return &Format{Base: b, git: opts.Git, files: &files}, nil
}

// Kind implements format.Format.
func (f *Format) Kind() string { return Kind }

var immutablePath = regexp.MustCompile(`^objects/(pack/pack-[0-9a-f]+\.(pack|idx|rev|bitmap|mtimes)|[0-9a-f]{2}/[0-9a-f]{38,62})$`)

// skipPath reports repository files never mirrored.
func skipPath(rel string) bool {
	if strings.HasPrefix(rel, "hooks/") || strings.HasPrefix(rel, "logs/") || strings.HasSuffix(rel, ".lock") ||
		strings.HasSuffix(rel, ".tmp") || rel == "FETCH_HEAD" || strings.HasPrefix(rel, "objects/pack/tmp_") ||
		strings.HasPrefix(rel, "objects/incoming-") || strings.HasPrefix(rel, "lfs/") {
		return true
	}
	return false
}

func (f *Format) mirrorKey(unitKey, part, rel string) string {
	return common.UnitsPrefix + unitKey + "/mirror/" + part + "/" + rel
}

func hashFile(p string) (string, int64, error) {
	fh, err := os.Open(p)
	if err != nil {
		return "", 0, err
	}
	defer fh.Close()
	h := sha256.New()
	n, err := io.Copy(h, fh)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

type syncer struct {
	f        *Format
	ctx      context.Context
	unitKey  string
	prev     *FileIndex
	ret      common.Retention
	locked   bool // retention requested: shared files get (extended) retention
	progress func(int64)
}

// fileRetention is the retention given to shared files: the snapshot's
// retain-until plus 25% slack so locks are not extended on every run.
func (s *syncer) fileRetention() time.Time {
	if s.ret.Until.IsZero() {
		return time.Time{}
	}
	slack := time.Until(s.ret.Until) / 4
	if slack < 0 {
		slack = 0
	}
	return s.ret.Until.Add(slack)
}

func (s *syncer) syncDir(part, root string, mutable bool) (map[string]FileEntry, error) {
	out := map[string]FileEntry{}
	if !common.DirExists(root) {
		return out, nil
	}
	var prev map[string]FileEntry
	if s.prev != nil {
		prev = s.prev.Parts[part]
	}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := s.ctx.Err(); err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		relOS, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(relOS)
		if part != partLFS && skipPath(rel) {
			return nil
		}
		if part == partLFS && !strings.HasPrefix(rel, "objects/") {
			return nil // git-lfs scratch files (tmp/, incomplete/)
		}
		isImmutable := part == partLFS || immutablePath.MatchString(rel)
		if !isImmutable && !mutable {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if pe, ok := prev[rel]; ok && isImmutable && pe.Size == info.Size() {
			e, err := s.ensureRetention(pe)
			if err != nil {
				return err
			}
			out[rel] = e
			return nil
		}
		sum, size, err := hashFile(p)
		if err != nil {
			return err
		}
		if pe, ok := prev[rel]; ok && pe.SHA256 == sum {
			e, err := s.ensureRetention(pe)
			if err != nil {
				return err
			}
			out[rel] = e
			return nil
		}
		e, err := s.upload(part, rel, p, sum, size, isImmutable)
		if err != nil {
			return err
		}
		if isImmutable {
			// Mutable files are rewritten in place by later runs, so they are
			// not part of the (point-in-time) snapshot index.
			out[rel] = e
		}
		return nil
	})
	return out, err
}

// ensureRetention gives a file shared with earlier snapshots the
// protection this snapshot asks for: retention until at least the
// snapshot's retain-until, and a legal hold.
func (s *syncer) ensureRetention(e FileEntry) (FileEntry, error) {
	needLock := s.locked && e.RetainUntil.Before(s.ret.Until)
	if !needLock && !s.ret.LegalHold {
		return e, nil
	}
	imm, ok := s.f.Store.B.(storage.Immutable)
	if !ok {
		return e, fmt.Errorf("storage %q cannot extend retention or set legal holds: %w", s.f.Store.B.Name(), storage.ErrNotSupported)
	}
	if s.ret.LegalHold {
		if err := imm.SetLegalHold(s.ctx, e.Key, true); err != nil {
			return e, fmt.Errorf("legal hold on %s: %w", e.Key, err)
		}
	}
	if !needLock {
		return e, nil
	}
	// A later snapshot or ExtendRetention may already have locked it longer.
	if st, err := s.f.Store.B.Stat(s.ctx, e.Key); err == nil && !st.RetainUntil.Before(s.ret.Until) {
		e.RetainUntil = st.RetainUntil
		return e, nil
	}
	until := s.fileRetention()
	mode := s.ret.Mode
	if mode == storage.RetentionNone {
		mode = storage.RetentionGovernance
	}
	if err := imm.SetRetention(s.ctx, e.Key, mode, until); err != nil {
		return e, fmt.Errorf("extending retention of %s: %w", e.Key, err)
	}
	e.RetainUntil = until
	return e, nil
}

func (s *syncer) upload(part, rel, path, sum string, size int64, immutable bool) (FileEntry, error) {
	key := s.f.mirrorKey(s.unitKey, part, rel)
	r := common.Retention{}
	if immutable && s.locked {
		r = common.Retention{Until: s.fileRetention(), Mode: s.ret.Mode}
		if r.Mode == storage.RetentionNone {
			r.Mode = storage.RetentionGovernance
		}
	}
	if immutable {
		r.LegalHold = s.ret.LegalHold
	}
	ref, err := s.f.files.PutSealedFile(s.ctx, rel, key, path, r)
	if err != nil {
		if errors.Is(err, storage.ErrImmutable) && immutable {
			// Uploaded by an interrupted earlier run and already locked; the
			// path is content addressed, so the stored copy should be
			// identical. Check that, and record its stored hash.
			if e, aerr := s.adopt(key, sum, size); aerr == nil {
				return s.ensureRetention(e)
			}
		}
		return FileEntry{}, err
	}
	if s.progress != nil {
		s.progress(ref.Size)
	}
	return FileEntry{Key: key, Size: size, SHA256: sum, Stored: ref.Size, StoredSHA: ref.SHA256, Codec: ref.Codec, RetainUntil: r.Until}, nil
}

// adopt returns the entry for a mirror file that already exists (and is
// locked), after checking that it decodes to the expected content.
func (s *syncer) adopt(key, sum string, size int64) (FileEntry, error) {
	st, err := s.f.Store.B.Stat(s.ctx, key)
	if err != nil {
		return FileEntry{}, err
	}
	codec := s.f.files.Sealer.Codec()
	if c := st.Metadata[format.MetadataCodec]; c != "" {
		codec = c
	}
	tmp, err := s.f.files.Spool(s.ctx, common.ObjectRef{Key: key, Size: st.Size, Codec: codec})
	if err != nil {
		return FileEntry{}, err
	}
	defer func() { tmp.Close(); os.Remove(tmp.Name()) }()
	stored := sha256.New()
	n, err := io.Copy(stored, tmp)
	if err != nil {
		return FileEntry{}, err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return FileEntry{}, err
	}
	plain, err := format.OpenCodec(tmp, codec, s.f.files.Keyring)
	if err != nil {
		return FileEntry{}, err
	}
	defer plain.Close()
	h := sha256.New()
	if _, err := io.Copy(h, plain); err != nil {
		return FileEntry{}, err
	}
	if hex.EncodeToString(h.Sum(nil)) != sum {
		return FileEntry{}, fmt.Errorf("existing %s: %w", key, common.ErrChecksum)
	}
	return FileEntry{Key: key, Size: size, SHA256: sum, Stored: n, StoredSHA: hex.EncodeToString(stored.Sum(nil)), Codec: codec, RetainUntil: st.RetainUntil}, nil
}

func (f *Format) loadIndex(ctx context.Context, doc *common.SnapshotDoc) (*FileIndex, error) {
	ref, ok := doc.Object(objFiles)
	if !ok {
		return nil, fmt.Errorf("snapshot %s has no file index", doc.ID)
	}
	rc, err := f.Store.Open(ctx, ref)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	var idx FileIndex
	if err := json.NewDecoder(rc).Decode(&idx); err != nil {
		return nil, fmt.Errorf("reading file index of %s: %w", doc.ID, err)
	}
	if _, err := io.Copy(io.Discard, rc); err != nil {
		return nil, err
	}
	return &idx, nil
}

// Write implements format.Format.
func (f *Format) Write(ctx context.Context, req format.WriteRequest) (model.SnapshotInfo, error) {
	if req.Manifest == nil {
		return model.SnapshotInfo{}, errors.New("write request has no manifest")
	}
	ret := common.FromRequest(req)
	if err := f.Store.CheckRetention(ret); err != nil {
		return model.SnapshotInfo{}, err
	}
	doc := f.NewDoc(req)
	doc.Full = true
	release, err := f.Store.AcquireUnitLease(ctx, doc.UnitKey, common.Owner(f.Opts.Hostname))
	if err != nil {
		return model.SnapshotInfo{}, err
	}
	defer release()

	var prev *FileIndex
	if docs, err := f.Store.ListDocs(ctx, model.SnapshotFilter{UnitKey: doc.UnitKey}); err != nil {
		return model.SnapshotInfo{}, err
	} else if len(docs) > 0 {
		if prev, err = f.loadIndex(ctx, docs[len(docs)-1]); err != nil {
			prev = nil // fall back to re-uploading changed files
		}
	}
	s := &syncer{f: f, ctx: ctx, unitKey: doc.UnitKey, prev: prev, ret: ret, locked: !ret.Until.IsZero(), progress: req.Progress}
	mutable := !s.locked && !req.LegalHold
	idx := &FileIndex{FormatVersion: 1, Parts: map[string]map[string]FileEntry{}}
	for _, p := range []struct{ part, dir string }{
		{partRepo, model.WorkspaceRepoDir}, {partWiki, model.WorkspaceWikiDir}, {partLFS, model.WorkspaceLFSDir},
	} {
		entries, err := s.syncDir(p.part, filepath.Join(req.Workspace, p.dir), mutable)
		if err != nil {
			return model.SnapshotInfo{}, fmt.Errorf("mirroring %s: %w", p.part, err)
		}
		if len(entries) > 0 {
			idx.Parts[p.part] = entries
		}
		for _, e := range entries {
			doc.Size += e.Stored
		}
	}
	prefix := common.SnapshotPrefix(doc.UnitKey, doc.ID)
	ext := format.CodecExt(f.Store.Sealer.Codec())
	ref, err := f.Store.PutSealed(ctx, objFiles, prefix+objFiles+ext, ret, func(w io.Writer) error {
		return json.NewEncoder(w).Encode(idx)
	})
	if err != nil {
		return model.SnapshotInfo{}, err
	}
	doc.Objects = append(doc.Objects, ref)
	ref, err = f.Store.PutSealed(ctx, objMetadata, prefix+objMetadata+ext, ret, func(w io.Writer) error {
		return common.WriteMetadataTar(w, req.Workspace)
	})
	if err != nil {
		return model.SnapshotInfo{}, err
	}
	doc.Objects = append(doc.Objects, ref)
	doc.Size += ref.Size
	if err := f.Store.SaveManifest(ctx, doc, req.Manifest, ret); err != nil {
		return model.SnapshotInfo{}, err
	}
	if err := f.Store.CommitDoc(ctx, doc, ret); err != nil {
		return model.SnapshotInfo{}, err
	}
	info := f.Store.Info(doc)
	info.Refs = req.Manifest.Refs
	if info.Unit.Repo == nil {
		info.Unit = req.Manifest.Unit
	}
	return info, nil
}

// download restores one mirror file. It is written under a temporary name
// and moved into place only once its plaintext hash matches the index.
func (f *Format) download(ctx context.Context, e FileEntry, dst string) error {
	ref := common.ObjectRef{Key: e.Key, Size: e.Stored, SHA256: e.StoredSHA, Codec: e.Codec}
	tmp := dst + ".bilge-pump-download"
	if err := f.files.DownloadTo(ctx, ref, tmp); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if e.SHA256 != "" {
		sum, _, err := hashFile(tmp)
		if err != nil {
			_ = os.Remove(tmp)
			return err
		}
		if sum != e.SHA256 {
			_ = os.Remove(tmp)
			return fmt.Errorf("%s: %w", e.Key, common.ErrChecksum)
		}
	}
	return os.Rename(tmp, dst)
}

// Materialize implements format.Format.
func (f *Format) Materialize(ctx context.Context, id string, dir string, kinds model.ArtifactSet) error {
	doc, err := f.Store.LoadDoc(ctx, id)
	if err != nil {
		return err
	}
	m, err := f.Store.LoadManifest(ctx, doc)
	if err != nil {
		return err
	}
	idx, err := f.loadIndex(ctx, doc)
	if err != nil {
		return err
	}
	if err := common.PrepareTarget(dir); err != nil {
		return err
	}
	k := common.NewKinds(kinds)
	restoreRepo := func(part, sub string, refs map[string]string, head string) error {
		files := idx.Parts[part]
		if len(files) == 0 && len(refs) == 0 && (part != partRepo || m.Unit.Type != model.UnitRepo) {
			return nil
		}
		repoDir := filepath.Join(dir, sub)
		if err := f.git.InitBare(ctx, repoDir, m.GitObjectFormat); err != nil {
			return err
		}
		// Only git object files are restored from the index; anything else
		// (such as "objects/../config" or "hooks/pre-push") means the index
		// was tampered with.
		rels := make([]string, 0, len(files))
		for rel := range files {
			if _, err := common.CleanRel(rel, "objects/"); err != nil || !immutablePath.MatchString(rel) {
				return fmt.Errorf("snapshot %s: %s file index entry %q is not a git object file", doc.ID, part, rel)
			}
			rels = append(rels, rel)
		}
		sort.Strings(rels)
		for _, rel := range rels {
			if err := f.download(ctx, files[rel], filepath.Join(repoDir, filepath.FromSlash(rel))); err != nil {
				return err
			}
		}
		want := make([]gitx.Ref, 0, len(refs))
		for name, target := range refs {
			if kinds != nil && !kinds[model.ArtifactPullRefs] && strings.HasPrefix(name, "refs/pull/") {
				continue
			}
			want = append(want, gitx.Ref{Name: name, Target: target})
		}
		sort.Slice(want, func(i, j int) bool { return want[i].Name < want[j].Name })
		if err := f.git.UpdateRefs(ctx, repoDir, want, true); err != nil {
			return fmt.Errorf("restoring refs: %w", err)
		}
		if head != "" {
			return f.git.SetHead(ctx, repoDir, head)
		}
		return nil
	}
	if k.Git() {
		if err := restoreRepo(partRepo, model.WorkspaceRepoDir, m.Refs, m.HeadRef); err != nil {
			return err
		}
	}
	if k.Wiki() {
		if err := restoreRepo(partWiki, model.WorkspaceWikiDir, m.WikiRefs, ""); err != nil {
			return err
		}
	}
	if k.LFS() {
		for rel, e := range idx.Parts[partLFS] {
			if _, err := common.CleanRel(rel, "objects/"); err != nil {
				return fmt.Errorf("snapshot %s: %w", doc.ID, err)
			}
			if err := f.download(ctx, e, filepath.Join(dir, model.WorkspaceLFSDir, filepath.FromSlash(rel))); err != nil {
				return err
			}
		}
	}
	if k.Metadata() {
		if ref, ok := doc.Object(objMetadata); ok {
			rc, err := f.Store.Open(ctx, ref)
			if err != nil {
				return err
			}
			err = common.ExtractUnder(rc, dir, model.WorkspaceMetadataDir)
			if err == nil {
				_, err = io.Copy(io.Discard, rc)
			}
			rc.Close()
			if err != nil {
				return fmt.Errorf("extracting metadata: %w", err)
			}
		}
	}
	if err := common.SanitizeWorkspace(dir, m.GitObjectFormat); err != nil {
		return err
	}
	return model.WriteManifest(dir, m)
}

// sharedKeys lists the mirror files a snapshot consists of.
func sharedKeys(idx *FileIndex) []string {
	var keys []string
	for _, part := range idx.Parts {
		for _, e := range part {
			keys = append(keys, e.Key)
		}
	}
	sort.Strings(keys)
	return keys
}

// SetLegalHold implements format.Format. The hold covers the snapshot's own
// objects and every mirror file in its index. Mirror files are shared, so
// releasing a hold leaves files that another held snapshot of the unit
// still references on hold.
func (f *Format) SetLegalHold(ctx context.Context, id string, on bool) error {
	doc, err := f.Store.LoadDoc(ctx, id)
	if err != nil {
		return err
	}
	idx, err := f.loadIndex(ctx, doc)
	if err != nil {
		return err
	}
	keys := sharedKeys(idx)
	if !on {
		stillHeld, err := f.heldByOthers(ctx, doc)
		if err != nil {
			return err
		}
		kept := keys[:0]
		for _, k := range keys {
			if !stillHeld[k] {
				kept = append(kept, k)
			}
		}
		keys = kept
	}
	return f.Store.SetLegalHold(ctx, doc, on, keys...)
}

// heldByOthers returns the mirror files referenced by other snapshots of
// the unit that are on legal hold. An unreadable index of a held snapshot
// is an error: releasing anything could then drop a hold it relies on.
func (f *Format) heldByOthers(ctx context.Context, doc *common.SnapshotDoc) (map[string]bool, error) {
	docs, err := f.Store.ListDocs(ctx, model.SnapshotFilter{UnitKey: doc.UnitKey})
	if err != nil {
		return nil, err
	}
	held := map[string]bool{}
	for _, d := range docs {
		if d.ID == doc.ID || !d.LegalHold {
			continue
		}
		idx, err := f.loadIndex(ctx, d)
		if err != nil {
			return nil, fmt.Errorf("snapshot %s is on legal hold but its file index is unreadable, so shared files cannot be released safely: %w", d.ID, err)
		}
		for _, k := range sharedKeys(idx) {
			held[k] = true
		}
	}
	return held, nil
}

// ExtendRetention implements format.Format: the snapshot's own objects and
// every mirror file in its index are locked until at least until.
func (f *Format) ExtendRetention(ctx context.Context, id string, until time.Time) error {
	doc, err := f.Store.LoadDoc(ctx, id)
	if err != nil {
		return err
	}
	if !until.After(doc.RetainUntil) {
		return nil
	}
	idx, err := f.loadIndex(ctx, doc)
	if err != nil {
		return err
	}
	return f.Store.ExtendRetention(ctx, doc, until, sharedKeys(idx)...)
}

// Delete implements format.Format. Shared mirror files are reclaimed by a
// full Maintenance run.
func (f *Format) Delete(ctx context.Context, id string) error {
	doc, err := f.Store.LoadDoc(ctx, id)
	if err != nil {
		return err
	}
	return f.Store.DeleteDoc(ctx, doc)
}

// Verify implements format.Format.
func (f *Format) Verify(ctx context.Context, opts format.VerifyOptions) (*format.VerifyReport, error) {
	start := time.Now()
	rep := &format.VerifyReport{}
	docs, err := f.Store.ListDocs(ctx, opts.Filter)
	if err != nil {
		return nil, err
	}
	checked := map[string]bool{}
	for _, d := range docs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		rep.Snapshots++
		objs := append([]common.ObjectRef(nil), d.Objects...)
		if d.ManifestObject != nil {
			objs = append(objs, *d.ManifestObject)
		}
		for _, o := range objs {
			rep.Objects++
			if st, err := f.Store.B.Stat(ctx, o.Key); err != nil {
				rep.Errors = append(rep.Errors, fmt.Sprintf("snapshot %s: object %s: %v", d.ID, o.Key, err))
				continue
			} else if st.Size != o.Size {
				rep.Errors = append(rep.Errors, fmt.Sprintf("snapshot %s: object %s has size %d, expected %d", d.ID, o.Key, st.Size, o.Size))
				continue
			}
			if common.Sampled(o.Key, opts.ReadDataPercent) {
				n, err := f.Store.VerifyObject(ctx, o)
				rep.BytesRead += n
				if err != nil {
					rep.Errors = append(rep.Errors, fmt.Sprintf("snapshot %s: object %s: %v", d.ID, o.Key, err))
				}
			}
		}
		idx, err := f.loadIndex(ctx, d)
		if err != nil {
			rep.Errors = append(rep.Errors, fmt.Sprintf("snapshot %s: %v", d.ID, err))
			continue
		}
		for _, part := range idx.Parts {
			for _, e := range part {
				if checked[e.Key] {
					continue
				}
				checked[e.Key] = true
				rep.Objects++
				st, err := f.Store.B.Stat(ctx, e.Key)
				if err != nil {
					rep.Errors = append(rep.Errors, fmt.Sprintf("snapshot %s: mirror file %s: %v", d.ID, e.Key, err))
					continue
				}
				if e.Stored > 0 && st.Size != e.Stored {
					rep.Errors = append(rep.Errors, fmt.Sprintf("snapshot %s: mirror file %s has size %d, expected %d", d.ID, e.Key, st.Size, e.Stored))
					continue
				}
				if common.Sampled(e.Key, opts.ReadDataPercent) {
					n, err := f.verifyFile(ctx, e)
					rep.BytesRead += n
					if err != nil {
						rep.Errors = append(rep.Errors, fmt.Sprintf("snapshot %s: mirror file %s: %v", d.ID, e.Key, err))
					}
				}
			}
		}
	}
	rep.DurationSec = time.Since(start).Seconds()
	return rep, nil
}

func (f *Format) verifyFile(ctx context.Context, e FileEntry) (int64, error) {
	ref := common.ObjectRef{Key: e.Key, Size: e.Stored, SHA256: e.StoredSHA, Codec: e.Codec}
	rc, err := f.files.Open(ctx, ref)
	if err != nil {
		return 0, err
	}
	defer rc.Close()
	h := sha256.New()
	n, err := io.Copy(h, rc)
	if err != nil {
		return n, err
	}
	if e.SHA256 != "" && hex.EncodeToString(h.Sum(nil)) != e.SHA256 {
		return n, common.ErrChecksum
	}
	return n, nil
}

// Maintenance implements format.Format. A full run deletes mirror files no
// longer referenced by any snapshot (older than 24h, so files uploaded by a
// write still in progress are kept) and leftovers of interrupted writes.
func (f *Format) Maintenance(ctx context.Context, full bool) error {
	if !full {
		return nil
	}
	if _, err := common.CleanupOrphans(ctx, f.Store, 24*time.Hour); err != nil {
		return err
	}
	all, err := f.references(ctx, model.SnapshotFilter{})
	if err != nil {
		return err
	}
	cutoff := time.Now().Add(-24 * time.Hour)
	garbage := map[string][]string{} // unit key -> keys
	err = f.Store.B.List(ctx, common.UnitsPrefix, func(oi storage.ObjectInfo) error {
		if all.files[oi.Key] || oi.ModTime.After(cutoff) {
			return nil
		}
		if mf, ok := mirrorFile(oi.Key, all.units); ok && !all.unsafe[mf.unitKey] {
			garbage[mf.unitKey] = append(garbage[mf.unitKey], oi.Key)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for unitKey, keys := range garbage {
		if err := f.sweepUnit(ctx, unitKey, keys); err != nil {
			return err
		}
	}
	return nil
}

// sweepUnit deletes those of keys that no snapshot of the unit uses. A write
// reuses files that are already there, whatever their age, so the unit is
// locked against writers and its references are read again.
func (f *Format) sweepUnit(ctx context.Context, unitKey string, keys []string) error {
	release, err := f.Store.AcquireUnitLease(ctx, unitKey, common.Owner(f.Opts.Hostname))
	if errors.Is(err, lock.ErrLeaseHeld) {
		return nil // being written to; the next run gets it
	}
	if err != nil {
		return err
	}
	defer release()
	now, err := f.references(ctx, model.SnapshotFilter{UnitKey: unitKey})
	if err != nil {
		return err
	}
	if now.unsafe[unitKey] {
		return nil
	}
	for _, k := range keys {
		mf, ok := mirrorFile(k, map[string]bool{unitKey: true})
		if !ok || now.files[k] {
			continue
		}
		// Mutable browsable files of units that still have snapshots are kept.
		if now.units[unitKey] && (mf.part == partRepo || mf.part == partWiki) && !immutablePath.MatchString(mf.rel) {
			continue
		}
		if err := f.Store.B.Delete(ctx, k); err != nil && !errors.Is(err, storage.ErrImmutable) {
			return fmt.Errorf("deleting %s: %w", k, err)
		}
	}
	return nil
}

// refSet holds what the snapshots of some units refer to.
type refSet struct {
	files, units map[string]bool
	// unsafe units have an unreadable snapshot index. They are not swept at
	// all: their references are unknown, so deleting anything could break a
	// restore.
	unsafe map[string]bool
}

func (f *Format) references(ctx context.Context, filter model.SnapshotFilter) (refSet, error) {
	r := refSet{files: map[string]bool{}, units: map[string]bool{}, unsafe: map[string]bool{}}
	docs, err := f.Store.ListDocs(ctx, filter)
	if err != nil {
		return r, err
	}
	for _, d := range docs {
		r.units[d.UnitKey] = true
		idx, err := f.loadIndex(ctx, d)
		if err != nil {
			r.unsafe[d.UnitKey] = true
			continue
		}
		for _, part := range idx.Parts {
			for _, e := range part {
				r.files[e.Key] = true
			}
		}
	}
	return r, nil
}

type mirrorKey struct {
	unitKey, part, rel string
}

// mirrorFile reports whether key is a mirror file
// ("units/<unitKey>/mirror/<part>/<rel>") and splits it. Unit keys have a
// variable number of segments and may contain "mirror" or "snapshots"
// themselves, so a key below a unit that has snapshots is attributed to
// the longest such unit key; other keys are matched on the first
// "/mirror/<part>/" and must not be snapshot objects of any unit.
func mirrorFile(key string, units map[string]bool) (mirrorKey, bool) {
	best := ""
	for u := range units {
		if len(u) > len(best) && strings.HasPrefix(key, common.UnitsPrefix+u+"/") {
			best = u
		}
	}
	if best != "" {
		rest := strings.TrimPrefix(key, common.UnitsPrefix+best+"/")
		if mk, ok := splitMirrorRest(best, rest); ok {
			return mk, true
		}
		return mirrorKey{}, false // the unit's snapshots, lease, ...
	}
	if _, _, _, ok := common.ParseSnapshotKey(key); ok {
		return mirrorKey{}, false
	}
	rest := strings.TrimPrefix(key, common.UnitsPrefix)
	for i := 0; ; {
		j := strings.Index(rest[i:], "/mirror/")
		if j < 0 {
			return mirrorKey{}, false
		}
		i += j
		if mk, ok := splitMirrorRest(rest[:i], rest[i+1:]); ok {
			return mk, true
		}
		i++
	}
}

// splitMirrorRest parses "mirror/<part>/<rel>" below a unit.
func splitMirrorRest(unitKey, rest string) (mirrorKey, bool) {
	rest, ok := strings.CutPrefix(rest, "mirror/")
	if !ok {
		return mirrorKey{}, false
	}
	part, rel, ok := strings.Cut(rest, "/")
	if !ok || rel == "" || (part != partRepo && part != partWiki && part != partLFS) {
		return mirrorKey{}, false
	}
	return mirrorKey{unitKey: unitKey, part: part, rel: rel}, true
}

var _ format.Format = (*Format)(nil)
