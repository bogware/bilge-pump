// Package archive implements the "archive" backup format: one
// self-contained, sealed tar per unit snapshot. It favours simplicity and
// independence over storage efficiency, which suits cold storage, tape and
// legal exports.
//
// Layout:
//
//	units/<unitKey>/snapshots/<id>/archive.tar<ext>     whole workspace (repo.git, wiki.git, lfs, metadata, manifest.json)
//	units/<unitKey>/snapshots/<id>/manifest.json<ext>   manifest (encrypted destinations only)
//	units/<unitKey>/snapshots/<id>/snapshot.json        snapshot document
//
// Restoring without bilge-pump:
//
//	age -d -i identity.txt archive.tar.zst.age | zstd -d | tar -x
package archive

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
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
const Kind = "archive"

const objArchive = "archive.tar"

func init() { format.Register(Kind, New) }

// Format is the archive format.
type Format struct {
	*common.Base
	git gitx.Engine
}

// New constructs the archive format. A git engine is optional; when present
// it is used to normalise refs after extraction.
func New(_ context.Context, opts format.Options) (format.Format, error) {
	b, err := common.NewBase(opts, Kind)
	if err != nil {
		return nil, err
	}
	return &Format{Base: b, git: opts.Git}, nil
}

// Kind implements format.Format.
func (f *Format) Kind() string { return Kind }

// excluded reports workspace paths never archived (transient files).
func excluded(rel string) bool {
	base := rel
	if i := strings.LastIndex(strings.TrimSuffix(rel, "/"), "/"); i >= 0 {
		base = rel[i+1:]
	}
	return strings.HasSuffix(rel, ".lock") || strings.HasSuffix(rel, ".tmp") ||
		strings.HasSuffix(rel, ".clone-tmp/") || base == "FETCH_HEAD"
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

	key := common.SnapshotPrefix(doc.UnitKey, doc.ID) + objArchive + format.CodecExt(f.Store.Sealer.Codec())
	ref, err := f.Store.PutSealed(ctx, objArchive, key, ret, func(w io.Writer) error {
		tw := tar.NewWriter(w)
		if err := common.TarDir(tw, req.Workspace, "", func(rel string) bool { return !excluded(rel) }); err != nil {
			return err
		}
		return tw.Close()
	})
	if err != nil {
		return model.SnapshotInfo{}, err
	}
	doc.Objects = append(doc.Objects, ref)
	doc.Size = ref.Size
	if req.Progress != nil {
		req.Progress(ref.Size)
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
	ref, ok := doc.Object(objArchive)
	if !ok {
		return fmt.Errorf("snapshot %s has no archive object", id)
	}
	if err := common.PrepareTarget(dir); err != nil {
		return err
	}
	k := common.NewKinds(kinds)
	// Repository configuration and hooks are never taken from the archive
	// (SanitizeWorkspace writes a fresh configuration), and unknown
	// top-level entries are skipped.
	filter := func(rel string) bool {
		top, sub, _ := strings.Cut(rel, "/")
		switch top {
		case model.WorkspaceRepoDir:
			return k.Git() && (sub == "" || common.RepoEntryAllowed(sub))
		case model.WorkspaceWikiDir:
			return k.Wiki() && (sub == "" || common.RepoEntryAllowed(sub))
		case model.WorkspaceLFSDir:
			return k.LFS()
		case model.WorkspaceMetadataDir:
			return k.Metadata()
		default:
			// manifest.json is rewritten from the snapshot manifest below.
			return false
		}
	}
	rc, err := f.Store.Open(ctx, ref)
	if err != nil {
		return err
	}
	err = common.Extract(rc, dir, filter)
	if err == nil {
		_, err = io.Copy(io.Discard, rc) // verify checksum
	}
	rc.Close()
	if err != nil {
		return fmt.Errorf("extracting %s: %w", ref.Key, err)
	}
	// Before git runs in the extracted repositories.
	if err := common.SanitizeWorkspace(dir, m.GitObjectFormat); err != nil {
		return err
	}
	repoDir := filepath.Join(dir, model.WorkspaceRepoDir)
	if f.git != nil && k.Git() && common.DirExists(repoDir) {
		refs := make([]gitx.Ref, 0, len(m.Refs))
		for name, target := range m.Refs {
			if kinds != nil && !kinds[model.ArtifactPullRefs] && strings.HasPrefix(name, "refs/pull/") {
				continue
			}
			refs = append(refs, gitx.Ref{Name: name, Target: target})
		}
		sort.Slice(refs, func(i, j int) bool { return refs[i].Name < refs[j].Name })
		if err := f.git.UpdateRefs(ctx, repoDir, refs, true); err != nil {
			return fmt.Errorf("restoring refs: %w", err)
		}
		if m.HeadRef != "" {
			if err := f.git.SetHead(ctx, repoDir, m.HeadRef); err != nil {
				return err
			}
		}
	}
	return model.WriteManifest(dir, m)
}

// Delete implements format.Format.
func (f *Format) Delete(ctx context.Context, id string) error {
	doc, err := f.Store.LoadDoc(ctx, id)
	if err != nil {
		return err
	}
	return f.Store.DeleteDoc(ctx, doc)
}

// Verify implements format.Format. Sampled archives are fully decoded.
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
			n, err := f.decode(ctx, o)
			rep.BytesRead += n
			if err != nil {
				rep.Errors = append(rep.Errors, fmt.Sprintf("snapshot %s: object %s: %v", d.ID, o.Key, err))
			}
		}
	}
	rep.DurationSec = time.Since(start).Seconds()
	return rep, nil
}

func (f *Format) decode(ctx context.Context, o common.ObjectRef) (int64, error) {
	rc, err := f.Store.Open(ctx, o)
	if err != nil {
		return 0, err
	}
	defer rc.Close()
	if o.Name != objArchive {
		return io.Copy(io.Discard, rc)
	}
	tr := tar.NewReader(rc)
	var n int64
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return n, fmt.Errorf("corrupt archive: %w", err)
		}
		c, err := io.CopyN(io.Discard, tr, hdr.Size)
		n += c
		if err != nil {
			return n, err
		}
	}
	_, err = io.Copy(io.Discard, rc)
	return n, err
}

// Maintenance implements format.Format.
func (f *Format) Maintenance(ctx context.Context, full bool) error {
	if !full {
		return nil
	}
	_, err := common.CleanupOrphans(ctx, f.Store, 24*time.Hour)
	return err
}

var _ format.Format = (*Format)(nil)
