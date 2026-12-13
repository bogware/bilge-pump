package common

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/bogware/bilge-pump/internal/format"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/storage"
)

// Base implements the snapshot catalogue operations shared by the
// object-storage formats.
type Base struct {
	Store *Store
	Opts  format.Options
}

// NewBase validates options and builds the store.
func NewBase(opts format.Options, kind string) (*Base, error) {
	if opts.Storage == nil {
		return nil, fmt.Errorf("%s format requires object storage", kind)
	}
	if opts.Destination.Encrypted() && opts.Keyring == nil {
		return nil, fmt.Errorf("destination %q is configured for encryption but no keyring was provided", opts.Destination.Name)
	}
	k := opts.Keyring
	if !opts.Destination.Encrypted() {
		k = nil
	}
	sealer, err := format.NewSealer(opts.Destination.Compression, k)
	if err != nil {
		return nil, err
	}
	cache := ""
	if opts.CacheDir != "" {
		cache = filepath.Join(opts.CacheDir, kind)
	}
	return &Base{
		Store: &Store{B: opts.Storage, Sealer: sealer, Keyring: k, TempDir: opts.TempDir, CacheDir: cache, Format: kind, Dest: opts.Destination.Name},
		Opts:  opts,
	}, nil
}

// Init checks the keyring against this host's trust record (see
// format.CheckKeyringTrust) and that the storage is reachable.
func (b *Base) Init(ctx context.Context) error {
	if b.Store.Keyring != nil {
		if err := format.CheckKeyringTrust(b.Opts); err != nil {
			return err
		}
	}
	err := b.Store.B.List(ctx, IndexPrefix, func(storage.ObjectInfo) error { return errStop })
	if err != nil && !errors.Is(err, errStop) {
		return fmt.Errorf("accessing storage %q: %w", b.Store.B.Name(), err)
	}
	return nil
}

var errStop = errors.New("stop")

// List implements format.Format.
func (b *Base) List(ctx context.Context, f model.SnapshotFilter) ([]model.SnapshotInfo, error) {
	docs, err := b.Store.ListDocs(ctx, f)
	if err != nil {
		return nil, err
	}
	out := make([]model.SnapshotInfo, 0, len(docs))
	for _, d := range docs {
		out = append(out, b.Store.Info(d))
	}
	return out, nil
}

// Get implements format.Format.
func (b *Base) Get(ctx context.Context, id string) (model.SnapshotInfo, error) {
	d, err := b.Store.LoadDoc(ctx, id)
	if err != nil {
		return model.SnapshotInfo{}, err
	}
	return b.Store.Info(d), nil
}

// SetLegalHold implements format.Format.
func (b *Base) SetLegalHold(ctx context.Context, id string, on bool) error {
	d, err := b.Store.LoadDoc(ctx, id)
	if err != nil {
		return err
	}
	return b.Store.SetLegalHold(ctx, d, on)
}

// ExtendRetention implements format.Format.
func (b *Base) ExtendRetention(ctx context.Context, id string, until time.Time) error {
	d, err := b.Store.LoadDoc(ctx, id)
	if err != nil {
		return err
	}
	return b.Store.ExtendRetention(ctx, d, until)
}

// Close implements format.Format.
func (b *Base) Close() error { return nil }

// NewDoc builds a snapshot document for a write request.
func (b *Base) NewDoc(req format.WriteRequest) *SnapshotDoc {
	t := req.Time
	if t.IsZero() {
		t = time.Now()
	}
	t = t.UTC()
	tags := map[string]string{}
	for k, v := range req.Tags {
		tags[k] = v
	}
	return &SnapshotDoc{
		ID: model.NewID(t), UnitKey: req.Manifest.Unit.Key(), Unit: MinimalUnit(req.Manifest.Unit),
		Time: t, Tags: tags, Encrypted: b.Store.Keyring != nil, Codec: b.Store.Sealer.Codec(),
		RetainUntil: req.RetainUntil, Retention: string(req.Retention), LegalHold: req.LegalHold,
		Hostname: b.Opts.Hostname, ToolVersion: b.Opts.ToolVersion,
	}
}

// Kinds answers which parts of a workspace a restore wants.
type Kinds struct{ set model.ArtifactSet }

// NewKinds wraps a kind set; nil means everything.
func NewKinds(set model.ArtifactSet) Kinds { return Kinds{set: set} }

func (k Kinds) has(kind model.ArtifactKind) bool { return k.set == nil || k.set[kind] }

// Git reports whether repository git data is wanted.
func (k Kinds) Git() bool { return k.has(model.ArtifactGit) }

// Wiki reports whether wiki data is wanted.
func (k Kinds) Wiki() bool { return k.has(model.ArtifactWiki) }

// LFS reports whether LFS objects are wanted.
func (k Kinds) LFS() bool { return k.has(model.ArtifactLFS) }

// Metadata reports whether any non-git artifact is wanted.
func (k Kinds) Metadata() bool {
	if k.set == nil {
		return true
	}
	for kind := range k.set {
		switch kind {
		case model.ArtifactGit, model.ArtifactWiki, model.ArtifactLFS, model.ArtifactPullRefs:
		default:
			return true
		}
	}
	return false
}

// PrepareTarget ensures dir is absent or empty and creates it.
func PrepareTarget(dir string) error {
	if DirExists(dir) && HasEntries(dir) {
		return fmt.Errorf("materialize target %s is not empty", dir)
	}
	return mkdirAll(dir)
}
