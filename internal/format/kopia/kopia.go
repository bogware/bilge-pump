// Package kopia implements bilge-pump's default backup format on top of a Kopia
// repository (https://kopia.io), used as a Go library.
//
// # Layout
//
// Kopia blobs live under "<destination prefix>/kopia/". The destination
// prefix also holds bilge-pump's keyring at "<prefix>/bilge-pump/keyring.json", which
// the engine manages. Every unit is a kopia snapshot source
// {host: "bilge-pump", user: "bilge-pump", path: "/<unit key>"}; a snapshot's kopia
// manifest ID is the bilge-pump snapshot ID. A compact JSON summary (unit, refs,
// artifact counts, tags) is stored in the manifest description so snapshots
// can be listed without reading content, and the repository remains readable
// with the stock kopia CLI.
//
// # Encryption
//
// Kopia always encrypts. With bilge-pump encryption enabled the repository
// password is derived from the destination keyring
// (keyring.DerivedSecret("kopia-repository")). With `encryption: none` the
// password is the public constant UnencryptedPassword, which means the data
// is effectively unencrypted: anyone with storage access can read it.
//
// # Immutability
//
// When the destination's immutability mode is governance or compliance,
// kopia blob retention (S3 Object Lock; Azure version-level immutability, which
// kopia always applies in "Locked" mode) is configured at repository creation
// and kopia maintains rolling retention of its blobs. With
// immutability.extendOnRetain, full maintenance extends object locks. GCS and
// filesystem storage do not support kopia blob retention.
//
// Legal hold and per-snapshot retain-until are tracked logically in small
// "bilge-pump-snapshot-state" manifests: Delete refuses to remove snapshots that
// are on hold or within their retain-until date (format.ErrLocked). They do
// not add storage-level WORM locks beyond kopia's rolling blob retention.
//
// # Credentials
//
// Kopia's connection config (which contains resolved storage credentials) is
// written to a per-process file only for as long as it takes to open the
// repository and is removed immediately afterwards; caches persist under
// Options.CacheDir.
package kopia

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/repo/content"
	"github.com/kopia/kopia/repo/format"
	"github.com/kopia/kopia/snapshot/policy"

	"github.com/bogware/bilge-pump/internal/config"
	bformat "github.com/bogware/bilge-pump/internal/format"
	"github.com/bogware/bilge-pump/internal/format/internal/common"
	"github.com/bogware/bilge-pump/internal/lock"
	"github.com/bogware/bilge-pump/internal/redact"
)

// Kind is the format name.
const Kind = "kopia"

// UnencryptedPassword is the documented repository password used when bilge-pump
// encryption is disabled (`encryption: none`). Kopia always encrypts, but with
// a public password the data is effectively unencrypted.
const UnencryptedPassword = "bilge-pump-unencrypted-repository-v1" //nolint:gosec // G101: intentionally public, documented password for encryption: none

// Kopia client identity. All bilge-pump instances share it so that any instance
// may run maintenance; the engine serializes maintenance per destination.
const (
	clientHost = "bilge-pump"
	clientUser = "bilge-pump"
)

// Cache sizes for kopia's local content/metadata caches. File data is not
// cached: backups never read it (deduplication uses the index), and a local
// copy would let verification and restores succeed from the cache while
// the stored pack blob is corrupt or missing.
const (
	contentCacheBytes  = 0
	metadataCacheBytes = 512 << 20
)

func init() {
	bformat.Register(Kind, New)
}

// Format is a kopia-backed bilge-pump format. It is safe for concurrent use.
type Format struct {
	opts     bformat.Options
	dest     config.Destination
	log      *slog.Logger
	password string
	policy   *policy.Tree

	mu  sync.Mutex
	rep repo.Repository
}

// New constructs the kopia format. The repository is opened lazily by Init.
func New(_ context.Context, opts bformat.Options) (bformat.Format, error) {
	f := &Format{opts: opts, dest: opts.Destination, log: opts.Logger}
	if f.log == nil {
		f.log = slog.Default()
	}
	f.log = f.log.With("format", Kind) // the engine's logger already carries the destination
	if opts.CacheDir == "" {
		return nil, errors.New("kopia format: CacheDir is required")
	}
	pt, err := buildPolicyTree(f.dest.Compression)
	if err != nil {
		return nil, err
	}
	f.policy = pt
	return f, nil
}

// Kind implements format.Format.
func (f *Format) Kind() string { return Kind }

func (f *Format) repoPassword() (string, error) {
	if f.opts.Keyring != nil {
		pw, err := f.opts.Keyring.DerivedSecret("kopia-repository")
		if err != nil {
			return "", fmt.Errorf("deriving kopia repository password: %w", err)
		}
		return pw, nil
	}
	if f.dest.Encrypted() {
		return "", errors.New("destination has encryption enabled but no unlocked keyring was provided")
	}
	f.log.Warn("encryption is disabled for this destination: kopia data is protected only by a public password and is effectively unencrypted")
	return UnencryptedPassword, nil
}

// Init connects to (creating if needed) the kopia repository. Idempotent.
func (f *Format) Init(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.rep != nil {
		return nil
	}
	if err := bformat.CheckKeyringTrust(f.opts); err != nil {
		return err
	}
	pw, err := f.repoPassword()
	if err != nil {
		return err
	}
	f.password = pw
	redact.Register(pw)

	cacheDir := filepath.Join(f.opts.CacheDir, "kopia", "cache")
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return fmt.Errorf("creating kopia cache dir: %w", err)
	}
	// File data was cached by earlier versions; that cache is no longer
	// used or swept, so reclaim its space (best effort).
	_ = os.RemoveAll(filepath.Join(cacheDir, "contents"))
	rep, err := f.connect(ctx, content.CachingOptions{
		CacheDirectory:         cacheDir,
		ContentCacheSizeBytes:  contentCacheBytes,
		MetadataCacheSizeBytes: metadataCacheBytes,
	}, true)
	if err != nil {
		return err
	}
	f.rep = rep
	return nil
}

// openUncached opens an additional connection to the (existing) repository
// that bypasses all local caches, so that every read is served by storage.
// The caller must close it. Init must have succeeded.
func (f *Format) openUncached(ctx context.Context) (repo.Repository, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connect(ctx, content.CachingOptions{}, false)
}

// connect connects to the repository with the given caching options,
// creating it first when create is set and it does not exist yet. The
// password must have been derived (f.password).
func (f *Format) connect(ctx context.Context, caching content.CachingOptions, create bool) (repo.Repository, error) {
	pw := f.password
	base := filepath.Join(f.opts.CacheDir, "kopia")
	if err := os.MkdirAll(base, 0o700); err != nil {
		return nil, fmt.Errorf("creating kopia cache dir: %w", err)
	}

	sr, err := openStorage(ctx, f.dest, f.opts.Secrets, true)
	if err != nil {
		return nil, errors.New(redact.Error(err))
	}
	for _, w := range sr.warnings {
		f.log.Warn(w)
	}
	st := sr.st
	defer st.Close(ctx) //nolint:errcheck // storage is re-opened by repo.Open from the connection info

	configFile := filepath.Join(base, "repository-"+randomSuffix()+".config")
	// Never leave resolved credentials on disk.
	defer removeQuietly(configFile)

	connOpts := &repo.ConnectOptions{
		ClientOptions: repo.ClientOptions{
			Hostname:    clientHost,
			Username:    clientUser,
			Description: "bilge-pump destination " + f.dest.Name,
			// Always read the authoritative format blob when opening. The
			// cache directory is keyed by destination name, so a cached blob
			// may belong to a previous repository at that name (wiped and
			// re-created, or another config using the same name); kopia
			// would otherwise trust it for up to 15 minutes and report an
			// invalid password. Negative means "skip the cache on first
			// access" and keeps the cache for later refreshes.
			FormatBlobCacheDuration: -1,
		},
		CachingOptions: caching,
	}

	err = repo.Connect(ctx, configFile, st, pw, connOpts)
	if create && errors.Is(err, repo.ErrRepositoryNotInitialized) {
		if ierr := f.initialize(ctx, st, pw); ierr != nil {
			return nil, ierr
		}
		err = repo.Connect(ctx, configFile, st, pw, connOpts)
	}
	if err != nil {
		return nil, f.wrapOpenErr("connecting to kopia repository", err)
	}

	rep, err := repo.Open(ctx, configFile, pw, &repo.Options{
		OnFatalError: func(err error) {
			f.log.Error("kopia reported a fatal repository error", "error", redact.Error(err))
		},
	})
	if err != nil {
		return nil, f.wrapOpenErr("opening kopia repository", err)
	}
	return rep, nil
}

func (f *Format) wrapOpenErr(what string, err error) error {
	if errors.Is(err, repo.ErrInvalidPassword) {
		return fmt.Errorf("%s: the repository password does not match — the destination keyring differs from the one used to create this kopia repository, or encryption mode changed: %w", what, err)
	}
	return fmt.Errorf("%s: %s", what, redact.Error(err))
}

// initialize creates a new kopia repository.
func (f *Format) initialize(ctx context.Context, st blob.Storage, pw string) error {
	k := f.dest.Kopia
	opt := &repo.NewRepositoryOptions{
		BlockFormat: format.ContentFormat{
			Hash:               k.Hash,
			Encryption:         k.Encryption,
			ECCOverheadPercent: k.ECCOverheadPercent,
		},
		ObjectFormat: format.ObjectFormat{Splitter: k.Splitter},
	}
	im := f.dest.Immutability
	if im.Mode == "governance" || im.Mode == "compliance" {
		switch f.dest.Storage.Type {
		case "s3", "azure":
		default:
			return fmt.Errorf("immutability mode %s is not supported by the kopia format on %s storage (supported: s3, azure); use the bundle or archive format", im.Mode, f.dest.Storage.Type)
		}
		if im.Period <= 0 {
			return errors.New("immutability.period must be set")
		}
		opt.RetentionMode = blob.Governance
		if im.Mode == "compliance" {
			opt.RetentionMode = blob.Compliance
		}
		opt.RetentionPeriod = im.Period.D()
	}
	// Kopia checks for an existing repository and then writes a new one with
	// its own random keys. Two processes doing that at the same time would
	// leave data that no one can decrypt.
	if b := f.opts.Storage; b != nil {
		lease, err := lock.WaitLease(ctx, b, "bilge-pump/locks/kopia-init.json", common.Owner(f.opts.Hostname), 5*time.Minute, 2*time.Minute)
		if err != nil {
			return fmt.Errorf("acquiring the repository initialization lock: %w", err)
		}
		defer lease.Hold(ctx)()
	}
	f.log.Info("initializing new kopia repository")
	if err := repo.Initialize(ctx, st, opt, pw); err != nil {
		if errors.Is(err, repo.ErrAlreadyInitialized) {
			// Another process won the race; connect to theirs.
			return nil
		}
		return fmt.Errorf("initializing kopia repository: %s", redact.Error(err))
	}
	return nil
}

func (f *Format) repository(ctx context.Context) (repo.Repository, error) {
	f.mu.Lock()
	r := f.rep
	f.mu.Unlock()
	if r != nil {
		return r, nil
	}
	if err := f.Init(ctx); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.rep, nil
}

// Close implements format.Format.
func (f *Format) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.rep == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if dr, ok := f.rep.(repo.DirectRepository); ok {
		defer removeQuietly(dr.ConfigFilename() + ".mlock")
	}
	err := f.rep.Close(ctx)
	f.rep = nil
	if err != nil {
		return fmt.Errorf("closing kopia repository: %s", redact.Error(err))
	}
	return nil
}

func randomSuffix() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%d-%s", os.Getpid(), hex.EncodeToString(b[:]))
}

func removeQuietly(p string) {
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Default().Warn("could not remove temporary kopia config file", "path", p, "error", err)
	}
}
