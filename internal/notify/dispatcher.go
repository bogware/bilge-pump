package notify

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
)

// Dispatcher timing. Variables so tests can shorten them.
var (
	attemptTimeout = 30 * time.Second
	overallTimeout = 2 * time.Minute
	maxAttempts    = 4 // first try + 3 retries
	backoffBase    = 2 * time.Second
)

// Dispatcher routes events to configured notifiers.
type Dispatcher struct {
	log       *slog.Logger
	notifiers map[string]Notifier
}

// NewDispatcher builds notifiers for every configured notification. It
// fails if any notifier is structurally invalid; secret references are
// resolved lazily at send time.
func NewDispatcher(ctx context.Context, cfg *config.Config, secrets func(context.Context, config.SecretRef) (string, error), log *slog.Logger) (*Dispatcher, error) {
	if log == nil {
		log = slog.Default()
	}
	d := &Dispatcher{log: log, notifiers: map[string]Notifier{}}
	if cfg == nil {
		return d, nil
	}
	var errs []error
	for _, nc := range cfg.Notifications {
		n, err := New(ctx, nc, secrets)
		if err != nil {
			errs = append(errs, fmt.Errorf("notification %q: %w", nc.Name, err))
			continue
		}
		d.notifiers[nc.Name] = n
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return d, nil
}

// NewDispatcherFrom builds a dispatcher from explicit notifiers (tests, embedding).
func NewDispatcherFrom(log *slog.Logger, ns ...Notifier) *Dispatcher {
	if log == nil {
		log = slog.Default()
	}
	d := &Dispatcher{log: log, notifiers: map[string]Notifier{}}
	for _, n := range ns {
		d.notifiers[n.Name()] = n
	}
	return d
}

// Names returns the configured notifier names.
func (d *Dispatcher) Names() []string {
	out := make([]string, 0, len(d.notifiers))
	for n := range d.notifiers {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Notify sends ev to every named notifier subscribed to ev.Type, in
// parallel, retrying transient failures with exponential backoff. It
// returns one error per failed notifier (nil when all succeeded) and never
// blocks longer than about two minutes.
func (d *Dispatcher) Notify(ctx context.Context, names []string, ev Event) []error {
	if ev.Time.IsZero() {
		ev.Time = time.Now().UTC()
	}
	if ev.Severity == "" {
		ev.Severity = severityFor(ev.Type)
	}
	var targets []Notifier
	var errs []error
	for _, name := range names {
		n, ok := d.notifiers[name]
		if !ok {
			errs = append(errs, fmt.Errorf("unknown notifier %q", name))
			continue
		}
		if n.Wants(ev.Type) {
			targets = append(targets, n)
		}
	}
	if len(targets) == 0 {
		return errs
	}
	ctx, cancel := context.WithTimeout(ctx, overallTimeout)
	defer cancel()

	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, n := range targets {
		wg.Add(1)
		go func(n Notifier) {
			defer wg.Done()
			if err := d.send(ctx, n, ev); err != nil {
				d.log.Warn("notification failed", "notifier", n.Name(), "type", n.Type(), "event", ev.Type, "error", err)
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		}(n)
	}
	wg.Wait()
	return errs
}

// Test sends a test event to one notifier regardless of its subscriptions.
func (d *Dispatcher) Test(ctx context.Context, name string) error {
	n, ok := d.notifiers[name]
	if !ok {
		return fmt.Errorf("unknown notifier %q", name)
	}
	ev := Event{
		Type: EventSuccess, Time: time.Now().UTC(), Severity: "info",
		Title:   "bilge-pump test notification",
		Summary: "If you can read this, notifications from bilge-pump are working.",
		Facts:   []Fact{{Name: "Notifier", Value: name}},
	}
	ctx, cancel := context.WithTimeout(ctx, overallTimeout)
	defer cancel()
	return d.send(ctx, n, ev)
}

func (d *Dispatcher) send(ctx context.Context, n Notifier, ev Event) error {
	var err error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		actx, cancel := context.WithTimeout(ctx, attemptTimeout)
		err = n.Send(actx, ev)
		cancel()
		if err == nil {
			return nil
		}
		if !isRetryable(err) || attempt == maxAttempts {
			break
		}
		wait := backoffBase << (attempt - 1)
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return fmt.Errorf("%w (gave up: %w)", err, ctx.Err())
		}
	}
	return err
}
