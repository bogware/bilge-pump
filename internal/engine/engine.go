package engine

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/gitx"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/notify"
	"github.com/bogware/bilge-pump/internal/provider"
	"github.com/bogware/bilge-pump/internal/secret"
)

// ErrNotImplemented marks engine operations that are not available yet.
var ErrNotImplemented = errors.New("not implemented")

// Notifier dispatches notification events to named notifiers. Implemented
// by notify.Dispatcher.
type Notifier interface {
	Notify(ctx context.Context, names []string, ev notify.Event) []error
}

// Options configure an Engine.
type Options struct {
	Config  *config.Config
	Logger  *slog.Logger
	Events  EventSink
	Secrets *secret.Resolver
	// Git overrides engine selection (tests).
	Git gitx.Engine
	// Notifier sends policy notifications (optional).
	Notifier Notifier
	// Hostname recorded in snapshots (default os.Hostname).
	Hostname string
	// PublicURL of the web console, used for links in notifications.
	PublicURL string
}

// Engine runs bilge operations. It is safe for concurrent use; concurrent
// operations on the same unit workspace are serialized with file locks.
type Engine struct {
	cfg      *config.Config
	log      *slog.Logger
	events   EventSink
	secrets  *secret.Resolver
	git      gitx.Engine
	notifier Notifier
	hostname string
	pubURL   string

	impl *engineState
}

// New constructs an engine.
func New(ctx context.Context, opts Options) (*Engine, error) {
	if opts.Config == nil {
		return nil, errors.New("engine: config is required")
	}
	e := &Engine{
		cfg:      opts.Config,
		log:      opts.Logger,
		events:   opts.Events,
		secrets:  opts.Secrets,
		git:      opts.Git,
		notifier: opts.Notifier,
		hostname: opts.Hostname,
		pubURL:   opts.PublicURL,
	}
	if e.log == nil {
		e.log = slog.Default()
	}
	if e.events == nil {
		e.events = EventSinkFunc(func(Event) {})
	}
	if e.secrets == nil {
		e.secrets = secret.NewResolver()
	}
	if e.hostname == "" {
		e.hostname, _ = os.Hostname()
	}
	if err := e.init(ctx); err != nil {
		return nil, err
	}
	return e, nil
}

// Config returns the engine configuration.
func (e *Engine) Config() *config.Config { return e.cfg }

// GitEngine returns the git engine in use.
func (e *Engine) GitEngine() gitx.Engine { return e.git }

// Close releases cached destinations and providers.
func (e *Engine) Close() error { return e.close() }

// Discover lists units in scope for a policy (or explicit sources).
func (e *Engine) Discover(ctx context.Context, policy string, sources []string) ([]model.Unit, error) {
	return e.discover(ctx, policy, sources)
}

// Backup executes a backup run.
func (e *Engine) Backup(ctx context.Context, req BackupRequest) (*RunResult, error) {
	return e.backup(ctx, req)
}

// Snapshots lists snapshots on a destination.
func (e *Engine) Snapshots(ctx context.Context, destination string, f model.SnapshotFilter) ([]model.SnapshotInfo, error) {
	return e.snapshots(ctx, destination, f)
}

// Snapshot returns one snapshot.
func (e *Engine) Snapshot(ctx context.Context, destination, id string) (model.SnapshotInfo, error) {
	return e.snapshot(ctx, destination, id)
}

// Forget deletes one snapshot (honouring immutability).
func (e *Engine) Forget(ctx context.Context, destination, id string) error {
	return e.forget(ctx, destination, id)
}

// SetLegalHold places or releases a legal hold.
func (e *Engine) SetLegalHold(ctx context.Context, destination, id string, on bool) error {
	return e.setLegalHold(ctx, destination, id, on)
}

// Prune applies a policy's retention rules.
func (e *Engine) Prune(ctx context.Context, req PruneRequest) ([]PruneResult, error) {
	return e.prune(ctx, req)
}

// Restore restores a snapshot to a target.
func (e *Engine) Restore(ctx context.Context, req RestoreRequest) (*RestoreResult, error) {
	return e.restore(ctx, req)
}

// RestoreFile streams a single file at ref from a snapshot.
func (e *Engine) RestoreFile(ctx context.Context, destination, snapshotID, ref, path string, w io.Writer) error {
	return e.restoreFile(ctx, destination, snapshotID, ref, path, w)
}

// Verify checks destination integrity.
func (e *Engine) Verify(ctx context.Context, req VerifyRequest) ([]VerifyResult, error) {
	return e.verify(ctx, req)
}

// Drill runs a restore drill.
func (e *Engine) Drill(ctx context.Context, req DrillRequest) (*DrillResult, error) {
	return e.drill(ctx, req)
}

// Doctor diagnoses tooling, configuration, sources and destinations.
func (e *Engine) Doctor(ctx context.Context) *DoctorReport { return e.doctor(ctx) }

// CheckSource verifies a source's connectivity and credentials.
func (e *Engine) CheckSource(ctx context.Context, name string) (provider.CheckResult, error) {
	return e.checkSource(ctx, name)
}

// CheckDestination verifies a destination is reachable, writable and its
// keyring unlockable (initializing it if needed).
func (e *Engine) CheckDestination(ctx context.Context, name string) error {
	return e.checkDestination(ctx, name)
}

// KeyringStatus describes a destination keyring.
func (e *Engine) KeyringStatus(ctx context.Context, destination string) (*KeyringStatus, error) {
	return e.keyringStatus(ctx, destination)
}

// RotateKey adds a new data identity to a destination keyring.
func (e *Engine) RotateKey(ctx context.Context, destination string) error {
	return e.rotateKey(ctx, destination)
}

// ExportIdentities returns the unwrapped identities of a destination in age
// identity-file format (break-glass recovery). Callers must audit this.
func (e *Engine) ExportIdentities(ctx context.Context, destination string) (string, error) {
	return e.exportIdentities(ctx, destination)
}
