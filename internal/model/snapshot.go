package model

import (
	"crypto/rand"
	"encoding/hex"
	"strings"
	"time"
)

// Well-known snapshot tag keys.
const (
	TagRun         = "run"
	TagPolicy      = "policy"
	TagSource      = "source"
	TagTrigger     = "trigger" // schedule | manual | api | drill
	TagHost        = "host"
	TagToolVersion = "tool-version"
	// TagSourceState is a digest of everything bilge-pump can cheaply observe
	// about the source just before the snapshot was captured. A later run
	// that observes the same digest may keep this snapshot instead of
	// writing another one. Absent when the capture was incomplete.
	TagSourceState = "source-state"
	TagUser        = "user" // custom user tags are prefixed "user." by convention
)

// SnapshotInfo is the format-independent description of a stored snapshot.
type SnapshotInfo struct {
	// ID is unique within a destination. Formats choose the ID scheme; bilge-pump
	// generated IDs are sortable (time prefix + random suffix).
	ID          string            `json:"id"`
	Destination string            `json:"destination"`
	Format      string            `json:"format"`
	UnitKey     string            `json:"unitKey"`
	Unit        Unit              `json:"unit"`
	Time        time.Time         `json:"time"`
	Size        int64             `json:"size,omitempty"`
	Tags        map[string]string `json:"tags,omitempty"`
	Encrypted   bool              `json:"encrypted"`
	RetainUntil time.Time         `json:"retainUntil,omitzero"`
	LegalHold   bool              `json:"legalHold,omitempty"`
	// Parent is the snapshot this one is incremental to (bundle format).
	Parent string `json:"parent,omitempty"`
	// Refs is a copy of the manifest refs for quick comparisons without
	// materializing.
	Refs map[string]string `json:"refs,omitempty"`
	// ArtifactCounts summarises the manifest (kind -> count).
	ArtifactCounts map[ArtifactKind]int `json:"artifactCounts,omitempty"`
}

// RunID returns the run tag.
func (s SnapshotInfo) RunID() string { return s.Tags[TagRun] }

// Locked reports whether the snapshot is protected from deletion at now.
func (s SnapshotInfo) Locked(now time.Time) bool {
	return s.LegalHold || (!s.RetainUntil.IsZero() && s.RetainUntil.After(now))
}

// NewID returns a sortable unique identifier: 20060102T150405Z-<8 hex>.
func NewID(t time.Time) string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return t.UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(b[:])
}

// SnapshotFilter selects snapshots.
type SnapshotFilter struct {
	UnitKey       string    // exact unit key
	UnitKeyPrefix string    // unit key prefix (e.g. a whole org)
	Before        time.Time // snapshot time <= Before (inclusive)
	After         time.Time // snapshot time >= After
	Tags          map[string]string
}

// Match reports whether s matches the filter.
func (f SnapshotFilter) Match(s SnapshotInfo) bool {
	if f.UnitKey != "" && s.UnitKey != f.UnitKey {
		return false
	}
	if f.UnitKeyPrefix != "" && !strings.HasPrefix(s.UnitKey, f.UnitKeyPrefix) {
		return false
	}
	if !f.Before.IsZero() && s.Time.After(f.Before) {
		return false
	}
	if !f.After.IsZero() && s.Time.Before(f.After) {
		return false
	}
	for k, v := range f.Tags {
		if s.Tags[k] != v {
			return false
		}
	}
	return true
}
