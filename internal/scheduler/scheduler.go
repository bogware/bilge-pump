// Package scheduler runs named jobs on cron schedules with timezone support,
// random jitter and overlap prevention. It is used by `bilge-pump daemon` and
// `bilge-pump server`.
package scheduler

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sort"
	"sync"
	"time"

	"github.com/robfig/cron/v3"
)

// Job is a scheduled function. The context is cancelled when the scheduler
// stops.
type Job func(ctx context.Context)

// Entry describes a registered job.
type Entry struct {
	Name     string    `json:"name"`
	Spec     string    `json:"spec"`
	Timezone string    `json:"timezone"`
	Next     time.Time `json:"next"`
	Prev     time.Time `json:"prev,omitzero"`
	Running  bool      `json:"running"`
}

type entry struct {
	id      cron.EntryID
	spec    string
	tz      string
	jitter  time.Duration
	running bool
	prev    time.Time
}

// Scheduler is a cron scheduler. The zero value is not usable; call New.
type Scheduler struct {
	c      *cron.Cron
	log    *slog.Logger
	mu     sync.Mutex
	jobs   map[string]*entry
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

var parser = cron.NewParser(cron.SecondOptional | cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

// Validate checks a cron spec (5 or 6 fields, or descriptors like @daily
// and "@every 6h").
func Validate(spec string) error {
	_, err := parser.Parse(spec)
	return err
}

// NextRun returns the next activation after t for spec in timezone tz.
func NextRun(spec, tz string, t time.Time) (time.Time, error) {
	s, err := parseSpec(spec, tz)
	if err != nil {
		return time.Time{}, err
	}
	return s.Next(t), nil
}

func parseSpec(spec, tz string) (cron.Schedule, error) {
	full := spec
	if tz != "" && tz != "UTC" {
		if _, err := time.LoadLocation(tz); err != nil {
			return nil, fmt.Errorf("invalid timezone %q: %w", tz, err)
		}
		full = "CRON_TZ=" + tz + " " + spec
	}
	s, err := parser.Parse(full)
	if err != nil {
		return nil, fmt.Errorf("invalid schedule %q: %w", spec, err)
	}
	return s, nil
}

// New returns a stopped scheduler.
func New(log *slog.Logger) *Scheduler {
	if log == nil {
		log = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Scheduler{
		c:      cron.New(cron.WithParser(parser), cron.WithLocation(time.UTC)),
		log:    log,
		jobs:   map[string]*entry{},
		ctx:    ctx,
		cancel: cancel,
	}
}

// Add registers (or replaces) a named job. A run is skipped if the previous
// run of the same job is still in progress.
func (s *Scheduler) Add(name, spec, tz string, jitter time.Duration, job Job) error {
	sched, err := parseSpec(spec, tz)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.jobs[name]; ok {
		s.c.Remove(old.id)
	}
	e := &entry{spec: spec, tz: tz, jitter: jitter}
	e.id = s.c.Schedule(sched, cron.FuncJob(func() { s.fire(name, e, job) }))
	s.jobs[name] = e
	return nil
}

func (s *Scheduler) fire(name string, e *entry, job Job) {
	s.mu.Lock()
	if e.running {
		s.mu.Unlock()
		s.log.Warn("skipping scheduled run: previous run still in progress", "job", name)
		return
	}
	e.running = true
	e.prev = time.Now()
	s.mu.Unlock()

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() {
			if r := recover(); r != nil {
				s.log.Error("scheduled job panicked", "job", name, "panic", fmt.Sprint(r))
			}
			s.mu.Lock()
			e.running = false
			s.mu.Unlock()
		}()
		if e.jitter > 0 {
			d := time.Duration(rand.Int64N(int64(e.jitter))) //nolint:gosec // schedule jitter, not security-sensitive
			select {
			case <-time.After(d):
			case <-s.ctx.Done():
				return
			}
		}
		s.log.Info("starting scheduled job", "job", name)
		job(s.ctx)
	}()
}

// Remove unregisters a job.
func (s *Scheduler) Remove(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.jobs[name]; ok {
		s.c.Remove(e.id)
		delete(s.jobs, name)
	}
}

// RemoveAll unregisters every job (used when configuration reloads).
func (s *Scheduler) RemoveAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for n, e := range s.jobs {
		s.c.Remove(e.id)
		delete(s.jobs, n)
	}
}

// Entries returns registered jobs sorted by next run.
func (s *Scheduler) Entries() []Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Entry, 0, len(s.jobs))
	for n, e := range s.jobs {
		ce := s.c.Entry(e.id)
		out = append(out, Entry{Name: n, Spec: e.spec, Timezone: e.tz, Next: ce.Next, Prev: e.prev, Running: e.running})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Next.Before(out[j].Next) })
	return out
}

// Start begins dispatching jobs.
func (s *Scheduler) Start() { s.c.Start() }

// Stop stops scheduling, cancels running jobs' context and waits for them
// to return or for ctx to expire.
func (s *Scheduler) Stop(ctx context.Context) error {
	<-s.c.Stop().Done()
	s.cancel()
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
