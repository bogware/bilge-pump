package cli

import (
	"context"
	"io"
	"log/slog"
	"net/http"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/engine"
	"github.com/bogware/bilge-pump/internal/guard"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
	"github.com/bogware/bilge-pump/internal/redact"
	"github.com/bogware/bilge-pump/internal/secret"
)

// Telemetry is the subset of telemetry.Telemetry used by the CLI.
type Telemetry interface {
	Logger() *slog.Logger
	// Sink converts engine events into metrics / traces.
	Sink() engine.EventSink
	// MetricsHandler serves Prometheus metrics.
	MetricsHandler() http.Handler
	// PushMetrics pushes to the configured Pushgateway (no-op if unset).
	PushMetrics(ctx context.Context) error
	// WriteTextfile writes node_exporter textfile output (no-op if unset).
	WriteTextfile() error
	Shutdown(ctx context.Context) error
}

// TelemetryOptions are passed to Hooks.SetupTelemetry.
type TelemetryOptions struct {
	Service        string
	Stderr         io.Writer
	LevelOverride  string
	FormatOverride string
	Secrets        *secret.Resolver
}

// ServerOptions are passed to Hooks.RunServer.
type ServerOptions struct {
	Config     *config.Config
	ConfigPath string
	Logger     *slog.Logger
	Telemetry  Telemetry
	Secrets    *secret.Resolver
	Notifier   engine.Notifier
}

// EngineAPI is the engine surface used by the CLI. *engine.Engine
// implements it; tests substitute fakes.
type EngineAPI interface {
	Config() *config.Config
	Close() error
	Discover(ctx context.Context, policy string, sources []string) ([]model.Unit, error)
	Backup(ctx context.Context, req engine.BackupRequest) (*engine.RunResult, error)
	Snapshots(ctx context.Context, destination string, f model.SnapshotFilter) ([]model.SnapshotInfo, error)
	Snapshot(ctx context.Context, destination, id string) (model.SnapshotInfo, error)
	Forget(ctx context.Context, destination, id string) error
	SetLegalHold(ctx context.Context, destination, id string, on bool) error
	Prune(ctx context.Context, req engine.PruneRequest) ([]engine.PruneResult, error)
	Restore(ctx context.Context, req engine.RestoreRequest) (*engine.RestoreResult, error)
	RestoreFile(ctx context.Context, destination, snapshotID, ref, path string, w io.Writer) error
	Verify(ctx context.Context, req engine.VerifyRequest) ([]engine.VerifyResult, error)
	Drill(ctx context.Context, req engine.DrillRequest) (*engine.DrillResult, error)
	Doctor(ctx context.Context) *engine.DoctorReport
	CheckSource(ctx context.Context, name string) (provider.CheckResult, error)
	CheckDestination(ctx context.Context, name string) error
	KeyringStatus(ctx context.Context, destination string) (*engine.KeyringStatus, error)
	RotateKey(ctx context.Context, destination string) error
	ExportIdentities(ctx context.Context, destination string) (string, error)
	GuardEntries() []guard.Entry
	GuardAdopt(spec, note string) (guard.Resource, error)
	GuardForget(spec string) (guard.Resource, error)
	GuardProtect(spec string) (guard.Resource, error)
}

var _ EngineAPI = (*engine.Engine)(nil)

// Hooks inject implementations that live outside the CLI package (and are
// heavy or platform specific). cmd/bilge-pump wires the real implementations;
// nil hooks fall back to minimal built-ins or report the feature as
// unavailable.
type Hooks struct {
	SetupTelemetry func(ctx context.Context, cfg config.Telemetry, opts TelemetryOptions) (Telemetry, error)
	NewNotifier    func(ctx context.Context, cfg *config.Config, secrets func(context.Context, config.SecretRef) (string, error), log *slog.Logger) (engine.Notifier, error)
	NewEngine      func(ctx context.Context, opts engine.Options) (EngineAPI, error)
	RunServer      func(ctx context.Context, opts ServerOptions) error
	// DeviceLogin performs the GitHub OAuth device flow and returns a token.
	DeviceLogin func(ctx context.Context, apiBaseURL, clientID string, scopes []string, prompt func(verificationURI, userCode string)) (string, error)
	// StoreSecret saves a value in the OS keychain.
	StoreSecret func(service, account, value string) error
}

func (h Hooks) withDefaults() Hooks {
	if h.SetupTelemetry == nil {
		h.SetupTelemetry = fallbackTelemetry
	}
	if h.NewEngine == nil {
		h.NewEngine = func(ctx context.Context, opts engine.Options) (EngineAPI, error) {
			return engine.New(ctx, opts)
		}
	}
	return h
}

// basicTelemetry is used when no telemetry hook is wired: redacted slog
// output, no metrics.
type basicTelemetry struct{ log *slog.Logger }

func fallbackTelemetry(_ context.Context, cfg config.Telemetry, opts TelemetryOptions) (Telemetry, error) {
	level := cfg.Log.Level
	if opts.LevelOverride != "" {
		level = opts.LevelOverride
	}
	format := cfg.Log.Format
	if opts.FormatOverride != "" {
		format = opts.FormatOverride
	}
	var lv slog.Level
	if err := lv.UnmarshalText([]byte(level)); err != nil {
		lv = slog.LevelInfo
	}
	ho := &slog.HandlerOptions{Level: lv}
	var h slog.Handler
	if format == "json" {
		h = slog.NewJSONHandler(opts.Stderr, ho)
	} else {
		h = slog.NewTextHandler(opts.Stderr, ho)
	}
	return &basicTelemetry{log: slog.New(redact.Handler(h))}, nil
}

func (b *basicTelemetry) Logger() *slog.Logger              { return b.log }
func (b *basicTelemetry) Sink() engine.EventSink            { return nil }
func (b *basicTelemetry) MetricsHandler() http.Handler      { return http.NotFoundHandler() }
func (b *basicTelemetry) PushMetrics(context.Context) error { return nil }
func (b *basicTelemetry) WriteTextfile() error              { return nil }
func (b *basicTelemetry) Shutdown(context.Context) error    { return nil }
