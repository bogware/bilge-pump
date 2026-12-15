package model

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// ManifestFormatVersion is the current unit manifest version. Readers must
// accept every version <= this value.
const ManifestFormatVersion = 1

// Workspace layout names inside a unit workspace directory.
const (
	WorkspaceRepoDir     = "repo.git"
	WorkspaceWikiDir     = "wiki.git"
	WorkspaceLFSDir      = "lfs"
	WorkspaceMetadataDir = "metadata"
	WorkspaceAttachDir   = "metadata/attachments"
	WorkspaceManifest    = "manifest.json"
)

// UnitManifest describes the content of a unit workspace at snapshot time.
// It is stored inside every snapshot.
type UnitManifest struct {
	FormatVersion int       `json:"formatVersion"`
	Unit          Unit      `json:"unit"`
	CapturedAt    time.Time `json:"capturedAt"`
	ToolVersion   string    `json:"toolVersion"`
	RunID         string    `json:"runId,omitempty"`
	// MetadataFullAt is when every metadata item was last read from the
	// platform. Later captures may have reused details of items whose
	// revision had not changed.
	MetadataFullAt time.Time `json:"metadataFullAt,omitzero"`

	// Refs maps full ref names to object IDs for the main repository.
	Refs map[string]string `json:"refs,omitempty"`
	// HeadRef is the symbolic HEAD target, e.g. "refs/heads/main".
	HeadRef string `json:"headRef,omitempty"`
	// WikiRefs maps wiki refs to object IDs.
	WikiRefs map[string]string `json:"wikiRefs,omitempty"`
	// LFSObjects is the number of LFS objects and their total size.
	LFSObjects int   `json:"lfsObjects,omitempty"`
	LFSBytes   int64 `json:"lfsBytes,omitempty"`

	// Artifacts lists every artifact captured with counts and checksums.
	Artifacts []ArtifactEntry `json:"artifacts"`
	// Skipped lists requested artifacts that were not captured, with reasons
	// (unsupported, permission denied, plan limitation, ...).
	Skipped []SkippedArtifact `json:"skipped,omitempty"`
	// Warnings are non-fatal problems encountered during capture.
	Warnings []string `json:"warnings,omitempty"`
	// Unavailable lists parts not captured because the feature is disabled
	// or not offered for the unit (e.g. code scanning not set up): nothing
	// was lost, so they are not warnings.
	Unavailable []string `json:"unavailable,omitempty"`

	// GitObjectFormat is "sha1" or "sha256".
	GitObjectFormat string `json:"gitObjectFormat,omitempty"`
	// FsckPassed is set when git fsck succeeded at capture time.
	FsckPassed *bool `json:"fsckPassed,omitempty"`
}

// ArtifactEntry describes one captured artifact.
type ArtifactEntry struct {
	Kind ArtifactKind `json:"kind"`
	// Path is relative to the workspace root (file or directory).
	Path string `json:"path"`
	// Count is the number of records / objects, when meaningful.
	Count int `json:"count,omitempty"`
	// Bytes is the total size on disk.
	Bytes int64 `json:"bytes,omitempty"`
	// SHA256 is the hex digest of the file (for single files).
	SHA256 string `json:"sha256,omitempty"`
}

// SkippedArtifact records why a requested artifact was not captured.
type SkippedArtifact struct {
	Kind   ArtifactKind `json:"kind"`
	Reason string       `json:"reason"`
}

// ReadManifest loads manifest.json from a workspace directory.
func ReadManifest(workspace string) (*UnitManifest, error) {
	b, err := os.ReadFile(filepath.Join(workspace, WorkspaceManifest))
	if err != nil {
		return nil, err
	}
	var m UnitManifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("parsing manifest: %w", err)
	}
	if m.FormatVersion > ManifestFormatVersion {
		return nil, fmt.Errorf("manifest format version %d is newer than supported version %d; upgrade bilge-pump", m.FormatVersion, ManifestFormatVersion)
	}
	return &m, nil
}

// WriteManifest writes manifest.json atomically into a workspace directory.
func WriteManifest(workspace string, m *UnitManifest) error {
	if m.FormatVersion == 0 {
		m.FormatVersion = ManifestFormatVersion
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(workspace, WorkspaceManifest+".tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(workspace, WorkspaceManifest))
}

// Artifact returns the entry for kind, if present.
func (m *UnitManifest) Artifact(kind ArtifactKind) (ArtifactEntry, bool) {
	for _, a := range m.Artifacts {
		if a.Kind == kind {
			return a, true
		}
	}
	return ArtifactEntry{}, false
}
