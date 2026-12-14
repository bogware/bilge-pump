package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/crypto/keyring"
	"github.com/bogware/bilge-pump/internal/crypto/kms"
	"github.com/bogware/bilge-pump/internal/format"
	"github.com/bogware/bilge-pump/internal/gitx"
	"github.com/bogware/bilge-pump/internal/guard"
	"github.com/bogware/bilge-pump/internal/lock"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
	"github.com/bogware/bilge-pump/internal/redact"
	"github.com/bogware/bilge-pump/internal/storage"
	"github.com/bogware/bilge-pump/internal/version"
)

// engineState caches opened providers and destinations.
type engineState struct {
	mu        sync.Mutex
	providers map[string]provider.Provider
	dests     map[string]*destination
}

// destination is an opened destination.
type destination struct {
	cfg     config.Destination
	storage storage.Backend // nil for git-remote
	keyring *keyring.Keyring
	format  format.Format
}

func (e *Engine) init(_ context.Context) error {
	e.impl = &engineState{providers: map[string]provider.Provider{}, dests: map[string]*destination{}}
	if e.git == nil {
		g, err := gitx.New(e.cfg.Git)
		if err != nil {
			return fmt.Errorf("initializing git engine: %w", err)
		}
		e.git = g
	}
	// Every git operation goes through the write guard: pushes need an
	// owned target and fetched sources are recorded as protected.
	e.git = guard.Git(e.git)
	for _, dir := range []string{e.cfg.Workspace.CacheDir, e.cfg.Workspace.TempDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("creating %s: %w", dir, err)
		}
	}
	if e.ledger == nil {
		l, err := guard.OpenLedger(filepath.Join(e.cfg.Workspace.CacheDir, "guard", "ledger.json"))
		if err != nil {
			return fmt.Errorf("opening write-guard ledger: %w", err)
		}
		e.ledger = l
	}
	format.EnsureRepoHook = e.ensureReplicaRepo
	return nil
}

func (e *Engine) close() error {
	e.impl.mu.Lock()
	defer e.impl.mu.Unlock()
	var errs []error
	for name, d := range e.impl.dests {
		if d.format != nil {
			if err := d.format.Close(); err != nil {
				errs = append(errs, fmt.Errorf("closing destination %s format: %w", name, err))
			}
		}
		if d.storage != nil {
			if err := d.storage.Close(); err != nil {
				errs = append(errs, fmt.Errorf("closing destination %s storage: %w", name, err))
			}
		}
	}
	e.impl.dests = map[string]*destination{}
	e.impl.providers = map[string]provider.Provider{}
	return errors.Join(errs...)
}

// provider returns the cached provider for a source.
func (e *Engine) provider(ctx context.Context, name string) (provider.Provider, error) {
	e.impl.mu.Lock()
	defer e.impl.mu.Unlock()
	if p, ok := e.impl.providers[name]; ok {
		return p, nil
	}
	src, ok := e.cfg.Source(name)
	if !ok {
		return nil, fmt.Errorf("unknown source %q", name)
	}
	p, err := provider.New(ctx, *src, provider.Options{Secrets: e.secrets.Func(), UserAgent: version.UserAgent(), Logger: e.log.With("source", name)})
	if err != nil {
		return nil, fmt.Errorf("source %s: %w", name, err)
	}
	e.impl.providers[name] = p
	return p, nil
}

// destination opens (and caches) a destination: storage, keyring, format.
func (e *Engine) destination(ctx context.Context, name string) (*destination, error) {
	e.impl.mu.Lock()
	if d, ok := e.impl.dests[name]; ok {
		e.impl.mu.Unlock()
		return d, nil
	}
	e.impl.mu.Unlock()

	cfg, ok := e.cfg.Destination(name)
	if !ok {
		return nil, fmt.Errorf("unknown destination %q", name)
	}
	d := &destination{cfg: *cfg}
	cacheDir := filepath.Join(e.cfg.Workspace.CacheDir, "destinations", model.SanitizeKeySegment(name))
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return nil, err
	}
	if cfg.Format != "git-remote" {
		b, err := storage.Open(ctx, name, cfg.Storage, e.secrets.Lookup)
		if err != nil {
			return nil, fmt.Errorf("destination %s: opening storage: %w", name, err)
		}
		d.storage = b
		if cfg.Encrypted() {
			wrappers, err := kms.Wrappers(ctx, cfg.Encryption, e.secrets.Func())
			if err != nil {
				b.Close()
				return nil, fmt.Errorf("destination %s: key wrappers: %w", name, err)
			}
			k, created, err := e.openKeyring(ctx, b, wrappers)
			if err != nil {
				b.Close()
				return nil, fmt.Errorf("destination %s: keyring: %w", name, err)
			}
			if created {
				e.log.Warn("created new encryption keyring for destination; make sure the configured key wrappers are backed up",
					"destination", name, "recipient", shortKey(k.Recipient()))
			}
			d.keyring = k
		} else {
			e.log.Warn("destination stores backups WITHOUT client-side encryption", "destination", name)
		}
	}
	f, err := format.Open(ctx, format.Options{
		Destination:      *cfg,
		Storage:          d.storage,
		Keyring:          d.keyring,
		Git:              e.git,
		CacheDir:         cacheDir,
		TempDir:          e.cfg.Workspace.TempDir,
		Logger:           e.log.With("destination", name),
		Secrets:          e.secrets.Func(),
		CommitReferences: e.commitRefScanner,
		Hostname:         e.hostname,
		ToolVersion:      version.Current(),
	})
	if err != nil {
		if d.storage != nil {
			d.storage.Close()
		}
		return nil, fmt.Errorf("destination %s: %w", name, err)
	}
	if err := f.Init(ctx); err != nil {
		f.Close()
		if d.storage != nil {
			d.storage.Close()
		}
		return nil, fmt.Errorf("destination %s: initializing %s format: %w", name, cfg.Format, err)
	}
	d.format = f

	e.impl.mu.Lock()
	defer e.impl.mu.Unlock()
	if existing, ok := e.impl.dests[name]; ok {
		// Lost a race; keep the first one.
		f.Close()
		if d.storage != nil {
			d.storage.Close()
		}
		return existing, nil
	}
	e.impl.dests[name] = d
	return d, nil
}

// ensureReplicaRepo creates git-remote replica repositories via a source.
func (e *Engine) ensureReplicaRepo(ctx context.Context, dest config.Destination, unit model.Unit) (bool, error) {
	if dest.GitRemote == nil || dest.GitRemote.CreateWith == "" {
		return false, nil
	}
	p, err := e.provider(ctx, dest.GitRemote.CreateWith)
	if err != nil {
		return false, err
	}
	owner := dest.GitRemote.TargetOwner
	if owner == "" {
		// Never default to the source owner: the replica would resolve to
		// the source repository itself.
		return false, fmt.Errorf("destination %s: gitRemote.targetOwner is required with createWith", dest.Name)
	}
	// AllowExisting only matters for repositories bilge-pump created on an
	// earlier run; the write guard refuses anything else.
	u, err := p.EnsureRepo(ctx, provider.RepoTarget{Owner: owner, Name: unit.Name, Create: true, AllowExisting: true, Visibility: "private"}, nil)
	if err != nil {
		return false, fmt.Errorf("creating replica repository %s/%s: %s", owner, unit.Name, redact.Error(err))
	}
	return u.Repo != nil && u.Repo.Extra[provider.ExtraCommitLinksDisabled] == "true", nil
}

// workspaceDir returns the persistent workspace path of a unit.
func (e *Engine) workspaceDir(u model.Unit) string {
	return filepath.Join(e.cfg.Workspace.CacheDir, "units", filepath.FromSlash(u.Key()))
}

// tempDir creates a scratch directory below the configured temp dir.
func (e *Engine) tempDir(prefix string) (string, error) {
	if err := os.MkdirAll(e.cfg.Workspace.TempDir, 0o700); err != nil {
		return "", err
	}
	return os.MkdirTemp(e.cfg.Workspace.TempDir, prefix)
}

// emit sends a redacted event.
func (e *Engine) emit(ev Event) {
	if ev.Level == "" {
		ev.Level = "info"
	}
	ev.Message = redact.String(ev.Message)
	for k, v := range ev.Fields {
		if s, ok := v.(string); ok {
			ev.Fields[k] = redact.String(s)
		}
	}
	if ev.Time.IsZero() {
		ev.Time = nowUTC()
	}
	e.events.Emit(ev)
}

// openKeyring unlocks the destination keyring, creating it under a storage
// lease when it does not exist yet. The lease matters on backends without
// atomic create (SFTP, WebDAV, rclone): without it two processes initializing
// the same destination could each write a keyring, and data encrypted to the
// losing identity would be unrecoverable.
func (e *Engine) openKeyring(ctx context.Context, b storage.Backend, wrappers []keyring.Wrapper) (*keyring.Keyring, bool, error) {
	if _, err := keyring.Load(ctx, b); err == nil {
		return keyring.OpenOrCreate(ctx, b, wrappers)
	} else if !storage.IsNotFound(err) {
		return nil, false, err
	}
	owner := e.hostname + "/" + strconv.Itoa(os.Getpid())
	deadline := time.Now().Add(2 * time.Minute)
	for {
		lease, err := lock.AcquireLease(ctx, b, "bilge-pump/locks/keyring-init.json", owner, 5*time.Minute)
		if err == nil {
			defer func() { _ = lease.Release(context.WithoutCancel(ctx)) }()
			return keyring.OpenOrCreate(ctx, b, wrappers)
		}
		if !errors.Is(err, lock.ErrLeaseHeld) || time.Now().After(deadline) {
			return nil, false, fmt.Errorf("acquiring keyring initialization lock: %w", err)
		}
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// shortKey abbreviates long public keys (post-quantum recipients are ~2 KB).
func shortKey(k string) string {
	if len(k) <= 24 {
		return k
	}
	return k[:16] + "…" + k[len(k)-6:]
}
