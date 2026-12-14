// Package telemetry configures structured logging (slog, always redacted),
// Prometheus metrics and OpenTelemetry tracing for the CLI, daemon and
// server.
package telemetry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/redact"
)

// Options tune Setup.
type Options struct {
	// Service name used for traces and the build-info metric (default "bilge-pump").
	Service string
	// Stderr receives log output when no log file is configured (default os.Stderr).
	Stderr io.Writer
	// LevelOverride / FormatOverride take precedence over cfg (CLI flags).
	LevelOverride  string
	FormatOverride string
	// Secrets resolves tracing header references.
	Secrets func(context.Context, config.SecretRef) (string, error)
}

// Telemetry bundles the configured logger, metrics and tracer.
type Telemetry struct {
	Logger  *slog.Logger
	Metrics *Metrics

	cfg      config.Telemetry
	level    *slog.LevelVar
	logFile  *os.File
	tracer   trace.Tracer
	shutdown []func(context.Context) error
}

// Setup builds logging, metrics and (optionally) tracing from cfg.
func Setup(ctx context.Context, cfg config.Telemetry, opts Options) (*Telemetry, error) {
	if opts.Service == "" {
		opts.Service = "bilge-pump"
	}
	if opts.Stderr == nil {
		opts.Stderr = os.Stderr
	}
	t := &Telemetry{cfg: cfg, level: new(slog.LevelVar)}

	levelName := cfg.Log.Level
	if opts.LevelOverride != "" {
		levelName = opts.LevelOverride
	}
	lvl, err := ParseLevel(levelName)
	if err != nil {
		return nil, err
	}
	t.level.Set(lvl)

	out := opts.Stderr
	if cfg.Log.File != "" {
		if err := os.MkdirAll(filepath.Dir(cfg.Log.File), 0o750); err != nil {
			return nil, fmt.Errorf("creating log directory: %w", err)
		}
		f, err := os.OpenFile(cfg.Log.File, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, fmt.Errorf("opening log file: %w", err)
		}
		t.logFile = f
		out = f
	}
	format := cfg.Log.Format
	if opts.FormatOverride != "" {
		format = opts.FormatOverride
	}
	t.Logger = NewLogger(out, format, t.level)

	t.Metrics = NewMetrics()

	t.tracer = noop.NewTracerProvider().Tracer(opts.Service)
	if cfg.Tracing.Enabled {
		tr, shut, err := setupTracing(ctx, cfg.Tracing, opts)
		if err != nil {
			_ = t.closeFile()
			return nil, err
		}
		t.tracer = tr
		t.shutdown = append(t.shutdown, shut)
	}
	return t, nil
}

// ParseLevel converts a level name to a slog.Level (default info).
func ParseLevel(s string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "info":
		return slog.LevelInfo, nil
	case "debug":
		return slog.LevelDebug, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return 0, fmt.Errorf("unknown log level %q (valid: debug, info, warn, error)", s)
	}
}

// NewLogger returns a redacting slog logger writing text or JSON to w.
func NewLogger(w io.Writer, format string, level slog.Leveler) *slog.Logger {
	o := &slog.HandlerOptions{Level: level}
	var h slog.Handler
	if strings.EqualFold(format, "json") {
		h = slog.NewJSONHandler(w, o)
	} else {
		h = slog.NewTextHandler(w, o)
	}
	return slog.New(redact.Handler(h))
}

// SetLevel changes the log level at runtime.
func (t *Telemetry) SetLevel(l slog.Level) { t.level.Set(l) }

// Tracer returns the configured tracer (a no-op tracer when disabled).
func (t *Telemetry) Tracer() trace.Tracer { return t.tracer }

// Config returns the telemetry configuration in effect.
func (t *Telemetry) Config() config.Telemetry { return t.cfg }

// Shutdown flushes traces and closes the log file.
func (t *Telemetry) Shutdown(ctx context.Context) error {
	var errs []error
	for _, f := range t.shutdown {
		if err := f(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	t.shutdown = nil
	if err := t.closeFile(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (t *Telemetry) closeFile() error {
	if t.logFile == nil {
		return nil
	}
	err := t.logFile.Close()
	t.logFile = nil
	return err
}
