// Package bundle implements the "bundle" backup format: portable git
// bundles plus tarred metadata, stored per unit and snapshot.
//
// Layout (see internal/format/internal/common for the shared keys):
//
//	units/<unitKey>/snapshots/<id>/repo.bundle<ext>     git bundle (full or differential)
//	units/<unitKey>/snapshots/<id>/wiki.bundle<ext>     wiki git bundle
//	units/<unitKey>/snapshots/<id>/lfs.tar<ext>         LFS objects not already in the base
//	units/<unitKey>/snapshots/<id>/lfs.idx<ext>         JSON list of all LFS oids in the snapshot
//	units/<unitKey>/snapshots/<id>/metadata.tar<ext>    exported metadata
//	units/<unitKey>/snapshots/<id>/manifest.json<ext>   manifest (encrypted destinations only)
//	units/<unitKey>/snapshots/<id>/snapshot.json        snapshot document
//
// <ext> reflects the codec, e.g. ".zst.age". With the keyring identity a
// full snapshot can be restored with standard tools:
//
//	age -d -i identity.txt repo.bundle.zst.age | zstd -d > repo.bundle
//	git clone --mirror repo.bundle restored.git
//
// Snapshots are either full or differential. A differential snapshot is
// relative to the most recent full snapshot (not to the previous snapshot),
// so restoring needs at most two bundles and any differential can be deleted
// independently. A full snapshot cannot be deleted while differentials based
// on it remain: Delete returns an error wrapping format.ErrLocked, and
// retention converges once the dependents have been pruned. A new full is
// written after BundleFormat.FullEvery differentials or when the last full
// is older than BundleFormat.FullInterval.
package bundle

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/bogware/bilge-pump/internal/format"
	"github.com/bogware/bilge-pump/internal/format/internal/common"
	"github.com/bogware/bilge-pump/internal/gitx"
	"github.com/bogware/bilge-pump/internal/model"
)

// Kind is the format name.
const Kind = "bundle"

// Object names.
const (
	objRepo     = "repo.bundle"
	objWiki     = "wiki.bundle"
	objLFS      = "lfs.tar"
	objLFSIndex = "lfs.idx"
	objMetadata = "metadata.tar"
)

func init() { format.Register(Kind, New) }

// Format is the bundle format.
type Format struct {
	*common.Base
	git gitx.Engine
}

// New constructs the bundle format.
func New(_ context.Context, opts format.Options) (format.Format, error) {
	if opts.Git == nil {
		return nil, errors.New("bundle format requires a git engine")
	}
	if !opts.Git.Capabilities().Bundle {
		return nil, fmt.Errorf("bundle format requires git bundle support, which the %s git engine lacks (install git or use another format)", opts.Git.Name())
	}
	b, err := common.NewBase(opts, Kind)
	if err != nil {
		return nil, err
	}
	return &Format{Base: b, git: opts.Git}, nil
}

// Kind implements format.Format.
func (f *Format) Kind() string { return Kind }

func (f *Format) key(doc *common.SnapshotDoc, name string) string {
	return common.SnapshotPrefix(doc.UnitKey, doc.ID) + name + format.CodecExt(f.Store.Sealer.Codec())
}

func refTargets(refs map[string]string) []string {
	out := make([]string, 0, len(refs))
	for _, v := range refs {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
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
	release, err := f.Store.AcquireUnitLease(ctx, doc.UnitKey, common.Owner(f.Opts.Hostname))
	if err != nil {
		return model.SnapshotInfo{}, err
	}
	defer release()

	base, depth, err := f.chooseBase(ctx, doc, req.Manifest)
	if err != nil {
		return model.SnapshotInfo{}, err
	}
	var baseManifest *model.UnitManifest
	baseLFS := map[string]bool{}
	if base != nil {
		if baseManifest, err = f.Store.LoadManifest(ctx, base); err != nil {
			return model.SnapshotInfo{}, fmt.Errorf("loading base snapshot manifest: %w", err)
		}
		if baseLFS, err = f.loadLFSIndex(ctx, base); err != nil {
			return model.SnapshotInfo{}, err
		}
		doc.Parent, doc.Depth = base.ID, depth+1
	} else {
		doc.Full = true
	}

	ws := req.Workspace
	put := func(name string, fill func(io.Writer) error) error {
		ref, err := f.Store.PutSealed(ctx, name, f.key(doc, name), ret, fill)
		if err != nil {
			return err
		}
		doc.Objects = append(doc.Objects, ref)
		doc.Size += ref.Size
		if req.Progress != nil {
			req.Progress(ref.Size)
		}
		return nil
	}
	bundle := func(name, dir string, basisRefs map[string]string) error {
		if !common.DirExists(dir) {
			return nil
		}
		err := put(name, func(w io.Writer) error { return f.git.BundleCreate(ctx, dir, refTargets(basisRefs), w) })
		if errors.Is(err, gitx.ErrEmptyBundle) {
			return nil // no new objects; refs are restored from the manifest
		}
		return err
	}
	var baseRefs, baseWiki map[string]string
	if baseManifest != nil {
		baseRefs, baseWiki = baseManifest.Refs, baseManifest.WikiRefs
	}
	if err := bundle(objRepo, filepath.Join(ws, model.WorkspaceRepoDir), baseRefs); err != nil {
		return model.SnapshotInfo{}, err
	}
	if err := bundle(objWiki, filepath.Join(ws, model.WorkspaceWikiDir), baseWiki); err != nil {
		return model.SnapshotInfo{}, err
	}

	lfsDir := filepath.Join(ws, model.WorkspaceLFSDir)
	oids, err := lfsObjects(lfsDir)
	if err != nil {
		return model.SnapshotInfo{}, err
	}
	if len(oids) > 0 {
		var newOIDs []string
		for oid := range oids {
			if !baseLFS[oid] {
				newOIDs = append(newOIDs, oid)
			}
		}
		sort.Strings(newOIDs)
		if len(newOIDs) > 0 {
			if err := put(objLFS, func(w io.Writer) error { return writeLFSTar(w, lfsDir, oids, newOIDs) }); err != nil {
				return model.SnapshotInfo{}, err
			}
		}
		all := make([]string, 0, len(oids))
		for oid := range oids {
			all = append(all, oid)
		}
		sort.Strings(all)
		if err := put(objLFSIndex, func(w io.Writer) error { return json.NewEncoder(w).Encode(all) }); err != nil {
			return model.SnapshotInfo{}, err
		}
	}
	if err := put(objMetadata, func(w io.Writer) error { return common.WriteMetadataTar(w, ws) }); err != nil {
		return model.SnapshotInfo{}, err
	}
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

// chooseBase returns the full snapshot a new differential should be based
// on, or nil when a full snapshot is due.
func (f *Format) chooseBase(ctx context.Context, doc *common.SnapshotDoc, m *model.UnitManifest) (*common.SnapshotDoc, int, error) {
	docs, err := f.Store.ListDocs(ctx, model.SnapshotFilter{UnitKey: doc.UnitKey})
	if err != nil {
		return nil, 0, err
	}
	var full *common.SnapshotDoc
	for i := len(docs) - 1; i >= 0; i-- {
		if docs[i].Full {
			full = docs[i]
			break
		}
	}
	if full == nil {
		return nil, 0, nil
	}
	depth := 0
	for _, d := range docs {
		if d.Parent == full.ID && d.Depth > depth {
			depth = d.Depth
		}
	}
	cfg := f.Opts.Destination.Bundle
	fullEvery := cfg.FullEvery
	if fullEvery <= 0 {
		fullEvery = 30
	}
	interval := cfg.FullInterval.D()
	if interval <= 0 {
		interval = 30 * 24 * time.Hour
	}
	if depth >= fullEvery || doc.Time.Sub(full.Time) >= interval || full.Encrypted != doc.Encrypted {
		return nil, 0, nil
	}
	if full.Manifest != nil && m.GitObjectFormat != "" && full.Manifest.GitObjectFormat != "" && full.Manifest.GitObjectFormat != m.GitObjectFormat {
		return nil, 0, nil
	}
	if !doc.RetainUntil.IsZero() && full.RetainUntil.Before(doc.RetainUntil) {
		// The base must stay protected for as long as any differential that
		// depends on it. If its lock cannot be extended, start a new full.
		if err := f.Store.ExtendRetention(ctx, full, doc.RetainUntil); err != nil {
			return nil, 0, nil //nolint:nilerr // fall back to a full snapshot
		}
	}
	return full, depth, nil
}

func (f *Format) loadLFSIndex(ctx context.Context, doc *common.SnapshotDoc) (map[string]bool, error) {
	set := map[string]bool{}
	ref, ok := doc.Object(objLFSIndex)
	if !ok {
		return set, nil
	}
	rc, err := f.Store.Open(ctx, ref)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	var oids []string
	if err := json.NewDecoder(rc).Decode(&oids); err != nil {
		return nil, fmt.Errorf("reading LFS index of %s: %w", doc.ID, err)
	}
	if _, err := io.Copy(io.Discard, rc); err != nil {
		return nil, err
	}
	for _, o := range oids {
		set[o] = true
	}
	return set, nil
}

// lfsObjects maps oid -> slash path (relative to lfsDir) of every object.
func lfsObjects(lfsDir string) (map[string]string, error) {
	out := map[string]string{}
	root := filepath.Join(lfsDir, "objects")
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(lfsDir, p)
		if err != nil {
			return err
		}
		out[d.Name()] = filepath.ToSlash(rel)
		return nil
	})
	return out, err
}

func writeLFSTar(w io.Writer, lfsDir string, all map[string]string, oids []string) error {
	tw := tar.NewWriter(w)
	for _, oid := range oids {
		rel := all[oid]
		full := filepath.Join(lfsDir, filepath.FromSlash(rel))
		st, err := os.Stat(full)
		if err != nil {
			return err
		}
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: path.Join(model.WorkspaceLFSDir, rel), Size: st.Size(), Mode: 0o644, ModTime: st.ModTime()}); err != nil {
			return err
		}
		fh, err := os.Open(full)
		if err != nil {
			return err
		}
		_, err = io.Copy(tw, fh)
		fh.Close()
		if err != nil {
			return err
		}
	}
	return tw.Close()
}

func (f *Format) chain(ctx context.Context, doc *common.SnapshotDoc) ([]*common.SnapshotDoc, error) {
	if doc.Parent == "" {
		return []*common.SnapshotDoc{doc}, nil
	}
	base, err := f.Store.LoadDoc(ctx, doc.Parent)
	if err != nil {
		return nil, fmt.Errorf("snapshot %s depends on missing base %s: %w", doc.ID, doc.Parent, err)
	}
	if base.Parent != "" {
		return nil, fmt.Errorf("snapshot %s: base %s is not a full snapshot", doc.ID, base.ID)
	}
	return []*common.SnapshotDoc{base, doc}, nil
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
	chain, err := f.chain(ctx, doc)
	if err != nil {
		return err
	}
	if err := common.PrepareTarget(dir); err != nil {
		return err
	}
	k := common.NewKinds(kinds)
	tmp, err := os.MkdirTemp(f.Opts.TempDir, "bilge-pump-materialize-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)

	restoreGit := func(objName, sub string, refs map[string]string, head string) error {
		has := false
		for _, c := range chain {
			if _, ok := c.Object(objName); ok {
				has = true
			}
		}
		if !has && len(refs) == 0 && (objName != objRepo || m.Unit.Type != model.UnitRepo) {
			return nil
		}
		repoDir := filepath.Join(dir, sub)
		if err := f.git.InitBare(ctx, repoDir, m.GitObjectFormat); err != nil {
			return err
		}
		for _, c := range chain {
			ref, ok := c.Object(objName)
			if !ok {
				continue
			}
			p := filepath.Join(tmp, c.ID+"-"+objName)
			if err := f.Store.DownloadTo(ctx, ref, p); err != nil {
				return err
			}
			if err := f.git.BundleUnbundle(ctx, repoDir, p); err != nil {
				return fmt.Errorf("applying %s of %s: %w", objName, c.ID, err)
			}
			_ = os.Remove(p)
		}
		want := make([]gitx.Ref, 0, len(refs))
		for name, target := range refs {
			if !k.Git() || (kinds != nil && !kinds[model.ArtifactPullRefs] && strings.HasPrefix(name, "refs/pull/")) {
				continue
			}
			want = append(want, gitx.Ref{Name: name, Target: target})
		}
		sort.Slice(want, func(i, j int) bool { return want[i].Name < want[j].Name })
		if err := f.git.UpdateRefs(ctx, repoDir, want, true); err != nil {
			return fmt.Errorf("restoring refs: %w", err)
		}
		if head != "" {
			if err := f.git.SetHead(ctx, repoDir, head); err != nil {
				return err
			}
		}
		return nil
	}
	if k.Git() {
		if err := restoreGit(objRepo, model.WorkspaceRepoDir, m.Refs, m.HeadRef); err != nil {
			return err
		}
	}
	if k.Wiki() {
		if err := restoreGit(objWiki, model.WorkspaceWikiDir, m.WikiRefs, ""); err != nil {
			return err
		}
	}
	if k.LFS() {
		for _, c := range chain {
			if ref, ok := c.Object(objLFS); ok {
				if err := f.extract(ctx, ref, dir, model.WorkspaceLFSDir); err != nil {
					return err
				}
			}
		}
	}
	if k.Metadata() {
		if ref, ok := doc.Object(objMetadata); ok {
			if err := f.extract(ctx, ref, dir, model.WorkspaceMetadataDir); err != nil {
				return err
			}
		}
	}
	if err := common.SanitizeWorkspace(dir, m.GitObjectFormat); err != nil {
		return err
	}
	return model.WriteManifest(dir, m)
}

// extract unpacks a tar object whose entries must all lie under the
// workspace directory top ("lfs" or "metadata").
func (f *Format) extract(ctx context.Context, ref common.ObjectRef, dir, top string) error {
	rc, err := f.Store.Open(ctx, ref)
	if err != nil {
		return err
	}
	defer rc.Close()
	if err := common.ExtractUnder(rc, dir, top); err != nil {
		return fmt.Errorf("extracting %s: %w", ref.Key, err)
	}
	// Drain to EOF so the checksum is verified.
	if _, err := io.Copy(io.Discard, rc); err != nil {
		return err
	}
	return nil
}

// Delete implements format.Format.
func (f *Format) Delete(ctx context.Context, id string) error {
	doc, err := f.Store.LoadDoc(ctx, id)
	if err != nil {
		return err
	}
	if doc.Full {
		docs, err := f.Store.ListDocs(ctx, model.SnapshotFilter{UnitKey: doc.UnitKey})
		if err != nil {
			return err
		}
		var deps []string
		for _, d := range docs {
			if d.Parent == id {
				deps = append(deps, d.ID)
			}
		}
		if len(deps) > 0 {
			return fmt.Errorf("%w: full snapshot %s is the base of %d differential snapshot(s) (%s); they must be deleted first", format.ErrLocked, id, len(deps), strings.Join(deps, ", "))
		}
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
	for _, d := range docs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		rep.Snapshots++
		if d.Parent != "" {
			if _, err := f.Store.LoadDoc(ctx, d.Parent); err != nil {
				rep.Errors = append(rep.Errors, fmt.Sprintf("snapshot %s: base %s missing: %v", d.ID, d.Parent, err))
			}
		}
		objs := append([]common.ObjectRef(nil), d.Objects...)
		if d.ManifestObject != nil {
			objs = append(objs, *d.ManifestObject)
		}
		for _, o := range objs {
			rep.Objects++
			st, err := f.Store.B.Stat(ctx, o.Key)
			if err != nil {
				rep.Errors = append(rep.Errors, fmt.Sprintf("snapshot %s: object %s: %v", d.ID, o.Key, err))
				continue
			}
			if st.Size != o.Size {
				rep.Errors = append(rep.Errors, fmt.Sprintf("snapshot %s: object %s has size %d, expected %d", d.ID, o.Key, st.Size, o.Size))
				continue
			}
			if !common.Sampled(o.Key, opts.ReadDataPercent) {
				continue
			}
			n, err := f.Store.VerifyObject(ctx, o)
			rep.BytesRead += n
			if err != nil {
				rep.Errors = append(rep.Errors, fmt.Sprintf("snapshot %s: object %s: %v", d.ID, o.Key, err))
				continue
			}
			if o.Name == objRepo && d.Full {
				if err := f.verifyBundle(ctx, o); err != nil {
					rep.Errors = append(rep.Errors, fmt.Sprintf("snapshot %s: %v", d.ID, err))
				}
			}
		}
		if d.ManifestObject != nil && common.Sampled(d.ManifestObject.Key, opts.ReadDataPercent) {
			if _, err := f.Store.LoadManifest(ctx, d); err != nil {
				rep.Errors = append(rep.Errors, fmt.Sprintf("snapshot %s: manifest unreadable: %v", d.ID, err))
			}
		}
	}
	rep.DurationSec = time.Since(start).Seconds()
	return rep, nil
}

func (f *Format) verifyBundle(ctx context.Context, ref common.ObjectRef) error {
	tmp, err := os.MkdirTemp(f.Opts.TempDir, "bilge-pump-verify-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	p := filepath.Join(tmp, "repo.bundle")
	if err := f.Store.DownloadTo(ctx, ref, p); err != nil {
		return fmt.Errorf("decoding %s: %w", ref.Key, err)
	}
	repo := filepath.Join(tmp, "verify.git")
	if err := f.git.InitBare(ctx, repo, ""); err != nil {
		return err
	}
	if err := f.git.BundleVerify(ctx, repo, p); err != nil {
		return fmt.Errorf("bundle %s: %w", ref.Key, err)
	}
	return nil
}

// Maintenance implements format.Format. A full run removes leftovers of
// interrupted writes older than 24 hours.
func (f *Format) Maintenance(ctx context.Context, full bool) error {
	if !full {
		return nil
	}
	_, err := common.CleanupOrphans(ctx, f.Store, 24*time.Hour)
	return err
}

var _ format.Format = (*Format)(nil)
