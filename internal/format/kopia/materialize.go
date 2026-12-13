package kopia

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"

	"github.com/kopia/kopia/fs"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/snapshot/restore"
	"github.com/kopia/kopia/snapshot/snapshotfs"

	"github.com/bogware/bilge-pump/internal/format/internal/common"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/redact"
)

// Materialize implements format.Format. When kinds is non-nil, top-level
// workspace entries for excluded git kinds (repo.git, wiki.git, lfs) and the
// metadata directory (when no metadata kind is requested) are skipped.
// manifest.json is always restored.
func (f *Format) Materialize(ctx context.Context, id, dir string, kinds model.ArtifactSet) error {
	rep, err := f.repository(ctx)
	if err != nil {
		return err
	}
	m, _, err := f.load(ctx, rep, id)
	if err != nil {
		return err
	}
	if err := ensureEmptyDir(dir); err != nil {
		return err
	}
	root, err := snapshotfs.SnapshotRoot(rep, m)
	if err != nil {
		return fmt.Errorf("opening snapshot root: %s", redact.Error(err))
	}
	rootDir, ok := root.(fs.Directory)
	if !ok {
		return fmt.Errorf("snapshot %s root is not a directory", id)
	}

	if kinds == nil {
		err = f.restoreEntry(ctx, rep, rootDir, dir)
	} else {
		err = fs.IterateEntries(ctx, rootDir, func(ctx context.Context, e fs.Entry) error {
			if !wantEntry(e.Name(), kinds) {
				return nil
			}
			return f.restoreEntry(ctx, rep, e, filepath.Join(dir, e.Name()))
		})
	}
	if err != nil {
		return err
	}
	return sanitize(dir)
}

// sanitize makes the restored workspace safe to run git in: kopia restores
// whatever the snapshot holds, including repository configuration, hooks
// and symlinks.
func sanitize(dir string) error {
	if err := common.RejectLinks(dir); err != nil {
		return fmt.Errorf("restored workspace: %w", err)
	}
	objectFormat := ""
	if m, err := model.ReadManifest(dir); err == nil {
		objectFormat = m.GitObjectFormat
	}
	if err := common.SanitizeWorkspace(dir, objectFormat); err != nil {
		return fmt.Errorf("restored workspace: %w", err)
	}
	return nil
}

// wantEntry decides whether a top-level workspace entry is restored.
func wantEntry(name string, kinds model.ArtifactSet) bool {
	switch name {
	case model.WorkspaceRepoDir:
		return kinds.Has(model.ArtifactGit)
	case model.WorkspaceWikiDir:
		return kinds.Has(model.ArtifactWiki)
	case model.WorkspaceLFSDir:
		return kinds.Has(model.ArtifactLFS)
	case model.WorkspaceMetadataDir:
		for k := range kinds {
			switch k {
			case model.ArtifactGit, model.ArtifactPullRefs, model.ArtifactLFS, model.ArtifactWiki:
			default:
				return true
			}
		}
		return false
	default:
		return true
	}
}

func (f *Format) restoreEntry(ctx context.Context, rep repo.Repository, e fs.Entry, target string) error {
	out := &restore.FilesystemOutput{
		TargetPath:             target,
		OverwriteDirectories:   true,
		OverwriteFiles:         true,
		OverwriteSymlinks:      true,
		IgnorePermissionErrors: runtime.GOOS == "windows",
		WriteFilesAtomically:   true,
		SkipOwners:             true,
	}
	if err := out.Init(ctx); err != nil {
		return fmt.Errorf("preparing restore output: %w", err)
	}
	cancel := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { close(cancel) })
	defer stop()
	_, err := restore.Entry(ctx, rep, out, e, restore.Options{Parallel: 8, Cancel: cancel, RestoreDirEntryAtDepth: math.MaxInt32})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("restoring %s: %s", e.Name(), redact.Error(err))
	}
	return nil
}

// ensureEmptyDir creates dir, failing if it exists and is not empty.
func ensureEmptyDir(dir string) error {
	entries, err := os.ReadDir(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return os.MkdirAll(dir, 0o700)
	case err != nil:
		return err
	case len(entries) > 0:
		return fmt.Errorf("materialize target %s is not empty", dir)
	}
	return nil
}
