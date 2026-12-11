package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bogware/bilge-pump/internal/engine"
	"github.com/bogware/bilge-pump/internal/redact"
	"github.com/bogware/bilge-pump/internal/server/store"
)

// hub wakes SSE streams when new events for a job are persisted.
type hub struct {
	mu   sync.Mutex
	subs map[string]map[chan struct{}]struct{}
}

func newHub() *hub { return &hub{subs: map[string]map[chan struct{}]struct{}{}} }

func (h *hub) subscribe(jobID string) (chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	h.mu.Lock()
	if h.subs[jobID] == nil {
		h.subs[jobID] = map[chan struct{}]struct{}{}
	}
	h.subs[jobID][ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		delete(h.subs[jobID], ch)
		if len(h.subs[jobID]) == 0 {
			delete(h.subs, jobID)
		}
		h.mu.Unlock()
	}
}

func (h *hub) notify(jobID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs[jobID] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

type routedEvent struct {
	ev    store.JobEvent
	flush chan struct{} // non-nil: flush marker
}

// eventRouter implements engine.EventSink. Events carrying the RunID of a
// job executing on this instance are numbered and persisted asynchronously
// (Emit never blocks the engine); others are ignored here.
type eventRouter struct {
	st      store.Store
	hub     *hub
	log     *slog.Logger
	ch      chan routedEvent
	mu      sync.Mutex
	seqs    map[string]int64
	dropped atomic.Int64
	done    chan struct{}
	closeMu sync.Once
	closed  atomic.Bool
}

func newEventRouter(st store.Store, h *hub, log *slog.Logger) *eventRouter {
	return &eventRouter{st: st, hub: h, log: log, ch: make(chan routedEvent, 8192), seqs: map[string]int64{}, done: make(chan struct{})}
}

// register starts capturing events for a job, continuing after lastSeq.
func (r *eventRouter) register(jobID string, lastSeq int64) {
	r.mu.Lock()
	r.seqs[jobID] = lastSeq
	r.mu.Unlock()
}

func (r *eventRouter) unregister(jobID string) {
	r.mu.Lock()
	delete(r.seqs, jobID)
	r.mu.Unlock()
}

// Emit implements engine.EventSink.
func (r *eventRouter) Emit(e engine.Event) {
	if e.RunID == "" || r.closed.Load() {
		return
	}
	// A late event racing shutdown must never crash the process.
	defer func() { _ = recover() }()
	r.mu.Lock()
	seq, ok := r.seqs[e.RunID]
	if ok {
		seq++
		r.seqs[e.RunID] = seq
	}
	r.mu.Unlock()
	if !ok {
		return
	}
	if e.Time.IsZero() {
		e.Time = time.Now().UTC()
	}
	fields := ""
	if len(e.Fields) > 0 {
		if b, err := json.Marshal(e.Fields); err == nil {
			fields = redact.String(string(b))
		}
	}
	level := e.Level
	if level == "" {
		level = "info"
	}
	je := store.JobEvent{JobID: e.RunID, Seq: seq, Time: e.Time, Level: level, Type: e.Type, Message: redact.String(e.Message), UnitKey: e.UnitKey, Destination: e.Destination, Fields: fields}
	select {
	case r.ch <- routedEvent{ev: je}:
	default:
		if r.dropped.Add(1)%1000 == 1 {
			r.log.Warn("job event buffer full; dropping events", "dropped", r.dropped.Load())
		}
	}
}

// flush blocks until every event emitted before the call is persisted.
func (r *eventRouter) flush(timeout time.Duration) {
	if r.closed.Load() {
		return
	}
	defer func() { _ = recover() }()
	done := make(chan struct{})
	select {
	case r.ch <- routedEvent{flush: done}:
	case <-time.After(timeout):
		return
	}
	select {
	case <-done:
	case <-time.After(timeout):
	}
}

func (r *eventRouter) run() {
	defer close(r.done)
	var batch []store.JobEvent
	var flushes []chan struct{}
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	write := func() {
		if len(batch) > 0 {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			if err := r.st.AppendJobEvents(ctx, batch); err != nil {
				r.log.Error("persisting job events", "error", err, "count", len(batch))
			}
			cancel()
			jobs := map[string]bool{}
			for _, e := range batch {
				jobs[e.JobID] = true
			}
			for j := range jobs {
				r.hub.notify(j)
			}
			batch = batch[:0]
		}
		for _, f := range flushes {
			close(f)
		}
		flushes = flushes[:0]
	}
	for {
		select {
		case re, ok := <-r.ch:
			if !ok {
				write()
				return
			}
			if re.flush != nil {
				flushes = append(flushes, re.flush)
				write()
				continue
			}
			batch = append(batch, re.ev)
			if len(batch) >= 200 {
				write()
			}
		case <-ticker.C:
			write()
		}
	}
}

func (r *eventRouter) close() {
	r.closeMu.Do(func() {
		r.closed.Store(true)
		close(r.ch)
		select {
		case <-r.done:
		case <-time.After(10 * time.Second):
		}
	})
}
