package engine

import (
	"sync"
	"time"
)

// Event types emitted by the engine.
const (
	EvRunStart      = "run.start"
	EvRunDone       = "run.done"
	EvDiscover      = "discover"
	EvUnitStart     = "unit.start"
	EvUnitPhase     = "unit.phase" // Fields["phase"]: fetch | lfs | wiki | metadata | fsck | write
	EvUnitProgress  = "unit.progress"
	EvUnitDone      = "unit.done"
	EvSnapshot      = "snapshot.written"
	EvPrune         = "prune"
	EvVerifyStart   = "verify.start"
	EvVerifyDone    = "verify.done"
	EvDrillStart    = "drill.start"
	EvDrillCheck    = "drill.check"
	EvDrillDone     = "drill.done"
	EvRestoreStart  = "restore.start"
	EvRestorePhase  = "restore.phase"
	EvRestoreDone   = "restore.done"
	EvLog           = "log"
	EvWarning       = "warning"
	EvError         = "error"
)

// Event is a progress / audit event. Messages and fields are redacted
// before emission.
type Event struct {
	Time        time.Time      `json:"time"`
	Type        string         `json:"type"`
	Level       string         `json:"level"` // debug | info | warn | error
	RunID       string         `json:"runId,omitempty"`
	Policy      string         `json:"policy,omitempty"`
	UnitKey     string         `json:"unitKey,omitempty"`
	Destination string         `json:"destination,omitempty"`
	Message     string         `json:"message"`
	Fields      map[string]any `json:"fields,omitempty"`
}

// EventSink receives events. Implementations must be fast and non-blocking
// (buffer internally if needed) and safe for concurrent use.
type EventSink interface {
	Emit(Event)
}

// EventSinkFunc adapts a function.
type EventSinkFunc func(Event)

// Emit implements EventSink.
func (f EventSinkFunc) Emit(e Event) { f(e) }

// MultiSink fans out to several sinks.
type MultiSink []EventSink

// Emit implements EventSink.
func (m MultiSink) Emit(e Event) {
	for _, s := range m {
		if s != nil {
			s.Emit(e)
		}
	}
}

// Recorder is an EventSink that keeps events in memory (tests, reports).
type Recorder struct {
	mu     sync.Mutex
	Events []Event
}

// Emit implements EventSink.
func (r *Recorder) Emit(e Event) {
	r.mu.Lock()
	r.Events = append(r.Events, e)
	r.mu.Unlock()
}

// Snapshot returns a copy of recorded events.
func (r *Recorder) Snapshot() []Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Event(nil), r.Events...)
}
