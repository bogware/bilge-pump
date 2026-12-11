package server

import (
	"context"
	"io"
	"net/http"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/engine"
	"github.com/bogware/bilge-pump/internal/model"
)

// Engine is the subset of *engine.Engine used by the server. Tests inject
// fakes; production uses engine.New.
type Engine interface {
	Backup(ctx context.Context, req engine.BackupRequest) (*engine.RunResult, error)
	Restore(ctx context.Context, req engine.RestoreRequest) (*engine.RestoreResult, error)
	RestoreFile(ctx context.Context, destination, snapshotID, ref, path string, w io.Writer) error
	Verify(ctx context.Context, req engine.VerifyRequest) ([]engine.VerifyResult, error)
	Drill(ctx context.Context, req engine.DrillRequest) (*engine.DrillResult, error)
	Prune(ctx context.Context, req engine.PruneRequest) ([]engine.PruneResult, error)
	Snapshots(ctx context.Context, destination string, f model.SnapshotFilter) ([]model.SnapshotInfo, error)
	Snapshot(ctx context.Context, destination, id string) (model.SnapshotInfo, error)
	Forget(ctx context.Context, destination, id string) error
	SetLegalHold(ctx context.Context, destination, id string, on bool) error
	Discover(ctx context.Context, policy string, sources []string) ([]model.Unit, error)
	Doctor(ctx context.Context) *engine.DoctorReport
	KeyringStatus(ctx context.Context, destination string) (*engine.KeyringStatus, error)
	RotateKey(ctx context.Context, destination string) error
	ExportIdentities(ctx context.Context, destination string) (string, error)
	Close() error
}

var _ Engine = (*engine.Engine)(nil)

// EngineFactory builds an engine for a configuration version. events must
// be passed to the engine so job progress is captured.
type EngineFactory func(ctx context.Context, cfg *config.Config, events engine.EventSink) (Engine, error)

// Telemetry is implemented by *telemetry.Telemetry. It is optional.
type Telemetry interface {
	Sink() engine.EventSink
	MetricsHandler() http.Handler
}
