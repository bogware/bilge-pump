// Package format defines backup repository formats layered on top of
// storage backends, and a registry of implementations.
//
// A format stores snapshots of unit workspaces (see model.Workspace*). Every
// format must be able to Materialize a snapshot back into a workspace so that
// restore, verify and drills work identically for all formats.
package format

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/crypto/keyring"
	"github.com/bogware/bilge-pump/internal/gitx"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/storage"
)

// Errors.
var (
	ErrSnapshotNotFound = errors.New("snapshot not found")
	ErrLocked           = errors.New("snapshot is locked by retention or legal hold")
)

// WriteRequest asks a format to store a snapshot of a workspace.
type WriteRequest struct {
	// Workspace is the unit workspace directory (contains manifest.json).
	Workspace string
	Manifest  *model.UnitManifest
	Tags      map[string]string
	Time      time.Time
	// RetainUntil / Retention / LegalHold are computed from the destination's
	// immutability settings by the engine.
	RetainUntil time.Time
	Retention   storage.RetentionMode
	LegalHold   bool
	// Progress receives byte counts uploaded (may be nil).
	Progress func(bytes int64)
}

// VerifyOptions control integrity verification.
type VerifyOptions struct {
	// ReadDataPercent of content to download and check (0..100).
	ReadDataPercent float64
	// Filter restricts verification to matching snapshots.
	Filter model.SnapshotFilter
}

// VerifyReport is the outcome of Verify.
type VerifyReport struct {
	Snapshots   int      `json:"snapshots"`
	Objects     int      `json:"objects"`
	BytesRead   int64    `json:"bytesRead"`
	Errors      []string `json:"errors,omitempty"`
	Warnings    []string `json:"warnings,omitempty"`
	DurationSec float64  `json:"durationSec"`
}

// OK reports whether verification found no errors.
func (r *VerifyReport) OK() bool { return len(r.Errors) == 0 }

// Format is a backup repository on a destination.
type Format interface {
	// Kind is the format name, e.g. "bundle".
	Kind() string
	// Init prepares the repository (creating structures/keyring on first use)
	// and checks compatibility. It is idempotent.
	Init(ctx context.Context) error
	// Write stores a snapshot and returns its info.
	Write(ctx context.Context, req WriteRequest) (model.SnapshotInfo, error)
	// List returns snapshots matching filter, sorted by time ascending.
	List(ctx context.Context, filter model.SnapshotFilter) ([]model.SnapshotInfo, error)
	// Get returns one snapshot's info.
	Get(ctx context.Context, id string) (model.SnapshotInfo, error)
	// Materialize reconstructs the snapshot's workspace into dir (which must
	// be empty or not exist). kinds limits which artifacts are restored
	// (nil = all); git data is always restored when ArtifactGit is included.
	Materialize(ctx context.Context, id string, dir string, kinds model.ArtifactSet) error
	// Delete removes a snapshot. Returns ErrLocked when protected.
	Delete(ctx context.Context, id string) error
	// SetLegalHold places or releases a legal hold on all objects of a snapshot.
	SetLegalHold(ctx context.Context, id string, on bool) error
	// ExtendRetention extends a snapshot's retain-until date.
	ExtendRetention(ctx context.Context, id string, until time.Time) error
	// Verify checks repository integrity.
	Verify(ctx context.Context, opts VerifyOptions) (*VerifyReport, error)
	// Maintenance performs housekeeping (compaction, orphan cleanup). Formats
	// that keep a schedule of their own run what is due; full forces
	// everything.
	Maintenance(ctx context.Context, full bool) error
	// Close releases resources.
	Close() error
}

// Batcher is implemented by formats that change many snapshots at once much
// faster than one by one.
type Batcher interface {
	// DeleteBatch is Delete for several snapshots. It returns the error of
	// every snapshot that was not deleted.
	DeleteBatch(ctx context.Context, ids []string) map[string]error
	// ExtendRetentionBatch is ExtendRetention for several snapshots.
	ExtendRetentionBatch(ctx context.Context, ids []string, until time.Time) map[string]error
}

// Options are passed to format factories.
type Options struct {
	Destination config.Destination
	// Storage is nil for formats that do not use object storage (git-remote).
	Storage storage.Backend
	// Keyring provides encryption; nil when encryption is disabled.
	Keyring *keyring.Keyring
	Git     gitx.Engine
	// CacheDir is a per-destination local cache directory.
	CacheDir string
	// TempDir for scratch files.
	TempDir string
	Logger  *slog.Logger
	// CommitReferences returns the scanner for commit messages pushed to a
	// git URL whose server acts on references in them ("fixes
	// example-org/widgets#12" on GitHub, "#12" on Azure Repos unless
	// linksOff), or nil (git-remote replicas).
	CommitReferences func(url string, linksOff bool) func(message string) []string
	// Secrets resolves secret references (git-remote credentials).
	Secrets func(ctx context.Context, ref config.SecretRef) (string, error)
	// Hostname / ToolVersion recorded in snapshots.
	Hostname    string
	ToolVersion string
}

// KeyringTrustFile is the name of the per-destination file (in the
// destination's cache directory) recording the keyring identities this
// host trusts.
const KeyringTrustFile = "keyring-trust.json"

// CheckKeyringTrust compares the destination keyring with what this host
// recorded on earlier runs (see keyring.CheckTrust): a replaced or
// rolled-back keyring is refused, and new identities are logged. It does
// nothing for unencrypted destinations or without a cache directory.
func CheckKeyringTrust(opts Options) error {
	if opts.Keyring == nil || opts.CacheDir == "" {
		return nil
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	ch, err := opts.Keyring.CheckTrust(filepath.Join(opts.CacheDir, KeyringTrustFile))
	if err != nil {
		return fmt.Errorf("destination %q: %w", opts.Destination.Name, err)
	}
	switch {
	case ch.First:
		log.Info("recorded the destination keyring identities as trusted on this host", "identities", ch.Added, "current", opts.Keyring.CurrentID())
	case len(ch.Added) > 0:
		log.Warn("the destination keyring has new identities (key rotation); new data is encrypted to the newest", "added", ch.Added, "current", opts.Keyring.CurrentID())
	}
	return nil
}

// Factory builds a format.
type Factory func(ctx context.Context, opts Options) (Format, error)

var (
	mu        sync.RWMutex
	factories = map[string]Factory{}
)

// Register makes a format available. Called from init functions.
func Register(kind string, f Factory) {
	mu.Lock()
	defer mu.Unlock()
	if _, dup := factories[kind]; dup {
		panic("format: duplicate registration of " + kind)
	}
	factories[kind] = f
}

// Kinds returns registered format kinds.
func Kinds() []string {
	mu.RLock()
	defer mu.RUnlock()
	out := make([]string, 0, len(factories))
	for k := range factories {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Open builds the format for a destination.
func Open(ctx context.Context, opts Options) (Format, error) {
	mu.RLock()
	f, ok := factories[opts.Destination.Format]
	mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("unknown format %q (available: %v)", opts.Destination.Format, Kinds())
	}
	return f(ctx, opts)
}

// Sealer wraps payload streams with compression and (optional) encryption.
// Shared by the bundle, archive and mirror formats so they produce
// identically structured objects:
//
//	plaintext -> compress (zstd|gzip|s2|none) -> age encrypt (optional)
//
// Object metadata records the codec chain ("bilge-pump-codec": "zstd+age").
type Sealer interface {
	// Seal returns a writer that encodes into w; Close flushes everything.
	Seal(w io.Writer) (io.WriteCloser, error)
	// Open returns a reader that decodes r according to codec.
	Open(r io.Reader, codec string) (io.ReadCloser, error)
	// Codec describes the chain used by Seal, e.g. "zstd+age".
	Codec() string
}
