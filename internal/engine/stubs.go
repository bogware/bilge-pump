package engine

// Temporary stubs. Replaced as the engine implementation lands.

import (
	"context"
	"io"

	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
)

type engineState struct{}

func (e *Engine) init(context.Context) error { e.impl = &engineState{}; return nil }
func (e *Engine) close() error               { return nil }
func (e *Engine) discover(context.Context, string, []string) ([]model.Unit, error) {
	return nil, ErrNotImplemented
}
func (e *Engine) backup(context.Context, BackupRequest) (*RunResult, error) {
	return nil, ErrNotImplemented
}
func (e *Engine) snapshots(context.Context, string, model.SnapshotFilter) ([]model.SnapshotInfo, error) {
	return nil, ErrNotImplemented
}
func (e *Engine) snapshot(context.Context, string, string) (model.SnapshotInfo, error) {
	return model.SnapshotInfo{}, ErrNotImplemented
}
func (e *Engine) forget(context.Context, string, string) error { return ErrNotImplemented }
func (e *Engine) setLegalHold(context.Context, string, string, bool) error {
	return ErrNotImplemented
}
func (e *Engine) prune(context.Context, PruneRequest) ([]PruneResult, error) {
	return nil, ErrNotImplemented
}
func (e *Engine) restore(context.Context, RestoreRequest) (*RestoreResult, error) {
	return nil, ErrNotImplemented
}
func (e *Engine) restoreFile(context.Context, string, string, string, string, io.Writer) error {
	return ErrNotImplemented
}
func (e *Engine) verify(context.Context, VerifyRequest) ([]VerifyResult, error) {
	return nil, ErrNotImplemented
}
func (e *Engine) drill(context.Context, DrillRequest) (*DrillResult, error) {
	return nil, ErrNotImplemented
}
func (e *Engine) doctor(context.Context) *DoctorReport { return &DoctorReport{} }
func (e *Engine) checkSource(context.Context, string) (provider.CheckResult, error) {
	return provider.CheckResult{}, ErrNotImplemented
}
func (e *Engine) checkDestination(context.Context, string) error { return ErrNotImplemented }
func (e *Engine) keyringStatus(context.Context, string) (*KeyringStatus, error) {
	return nil, ErrNotImplemented
}
func (e *Engine) rotateKey(context.Context, string) error { return ErrNotImplemented }
func (e *Engine) exportIdentities(context.Context, string) (string, error) {
	return "", ErrNotImplemented
}
