package common

import (
	"archive/tar"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/bogware/bilge-pump/internal/model"
)

func mkdirAll(dir string) error { return os.MkdirAll(dir, 0o700) }

// HasEntries reports whether dir contains anything.
func HasEntries(dir string) bool {
	entries, err := os.ReadDir(dir)
	return err == nil && len(entries) > 0
}

// WriteMetadataTar streams workspace/metadata as a tar (entries prefixed
// "metadata/"). Missing metadata produces an empty archive.
func WriteMetadataTar(w io.Writer, workspace string) error {
	tw := tar.NewWriter(w)
	md := filepath.Join(workspace, model.WorkspaceMetadataDir)
	if DirExists(md) {
		if err := TarDir(tw, md, model.WorkspaceMetadataDir+"/", nil); err != nil {
			return fmt.Errorf("archiving metadata: %w", err)
		}
	}
	return tw.Close()
}

// WriteDirTar streams dir as a tar with entries prefixed by prefix.
func WriteDirTar(w io.Writer, dir, prefix string, filter TarFilter) error {
	tw := tar.NewWriter(w)
	if DirExists(dir) {
		if err := TarDir(tw, dir, prefix, filter); err != nil {
			return err
		}
	}
	return tw.Close()
}
