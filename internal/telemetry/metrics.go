package telemetry

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/client_golang/prometheus/push"

	"github.com/bogware/bilge-pump/internal/engine"
	"github.com/bogware/bilge-pump/internal/version"
)

// Metrics holds bilge-pump's Prometheus collectors on a private registry.
type Metrics struct {
	Registry *prometheus.Registry

	RunsTotal         *prometheus.CounterVec
	RunDuration       *prometheus.HistogramVec
	UnitsTotal        *prometheus.CounterVec
	UnitDuration      *prometheus.HistogramVec
	BytesUploaded     *prometheus.CounterVec
	SnapshotsTotal    *prometheus.CounterVec
	LastSuccess       *prometheus.GaugeVec
	LastRun           *prometheus.GaugeVec
	DrillChecksTotal  *prometheus.CounterVec
	LastDrillSuccess  *prometheus.GaugeVec
	VerifyErrorsTotal *prometheus.CounterVec
	RestoresTotal     *prometheus.CounterVec
	BuildInfo         *prometheus.GaugeVec
}

// NewMetrics creates and registers all collectors, plus Go runtime and
// process collectors.
func NewMetrics() *Metrics {
	reg := prometheus.NewRegistry()
	durBuckets := []float64{1, 5, 15, 30, 60, 120, 300, 600, 1200, 1800, 3600, 7200, 14400, 28800, 86400}
	m := &Metrics{
		Registry: reg,
		RunsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "bilge_pump_runs_total", Help: "Backup runs by policy and final status.",
		}, []string{"policy", "status"}),
		RunDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "bilge_pump_run_duration_seconds", Help: "Duration of backup runs.", Buckets: durBuckets,
		}, []string{"policy"}),
		UnitsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "bilge_pump_units_total", Help: "Units processed by policy and status.",
		}, []string{"policy", "status"}),
		UnitDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "bilge_pump_unit_duration_seconds", Help: "Duration of individual unit backups.", Buckets: durBuckets,
		}, []string{"policy"}),
		BytesUploaded: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "bilge_pump_bytes_uploaded_total", Help: "Bytes written to destinations.",
		}, []string{"policy", "destination"}),
		SnapshotsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "bilge_pump_snapshots_total", Help: "Snapshots written per destination.",
		}, []string{"destination"}),
		LastSuccess: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "bilge_pump_last_success_timestamp_seconds", Help: "Unix time of the last fully successful run per policy.",
		}, []string{"policy"}),
		LastRun: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "bilge_pump_last_run_timestamp_seconds", Help: "Unix time of the last run per policy and status.",
		}, []string{"policy", "status"}),
		DrillChecksTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "bilge_pump_drill_checks_total", Help: "Restore drill checks by policy and outcome.",
		}, []string{"policy", "status"}),
		LastDrillSuccess: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "bilge_pump_last_drill_success_timestamp_seconds", Help: "Unix time of the last successful restore drill per policy.",
		}, []string{"policy"}),
		VerifyErrorsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "bilge_pump_verify_errors_total", Help: "Integrity errors found by verification per destination.",
		}, []string{"destination"}),
		RestoresTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "bilge_pump_restores_total", Help: "Restores by status.",
		}, []string{"status"}),
		BuildInfo: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "bilge_pump_build_info", Help: "Build information (always 1).",
		}, []string{"version", "commit", "goversion"}),
	}
	reg.MustRegister(
		m.RunsTotal, m.RunDuration, m.UnitsTotal, m.UnitDuration, m.BytesUploaded,
		m.SnapshotsTotal, m.LastSuccess, m.LastRun, m.DrillChecksTotal, m.LastDrillSuccess,
		m.VerifyErrorsTotal, m.RestoresTotal, m.BuildInfo,
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	bi := version.Get()
	m.BuildInfo.WithLabelValues(bi.Version, bi.Commit, runtime.Version()).Set(1)
	return m
}

// Handler serves the Prometheus exposition format.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.Registry, promhttp.HandlerOpts{Registry: m.Registry})
}

// MetricsHandler serves /metrics for this telemetry instance.
func (t *Telemetry) MetricsHandler() http.Handler { return t.Metrics.Handler() }

// PushMetrics pushes all metrics to the configured Pushgateway (used at
// the end of one-shot CLI runs). It is a no-op when none is configured.
func (t *Telemetry) PushMetrics(ctx context.Context) error {
	url := t.cfg.Metrics.PushGateway
	if url == "" {
		return nil
	}
	p := push.New(url, "bilge-pump").Gatherer(t.Metrics.Registry)
	if h, err := os.Hostname(); err == nil && h != "" {
		p = p.Grouping("instance", h)
	}
	if err := p.PushContext(ctx); err != nil {
		return fmt.Errorf("pushing metrics: %w", err)
	}
	return nil
}

// WriteTextfile writes metrics for the node_exporter textfile collector to
// <TextfileDir>/bilge-pump.prom (atomically). No-op when not configured.
func (t *Telemetry) WriteTextfile() error {
	dir := t.cfg.Metrics.TextfileDir
	if dir == "" {
		return nil
	}
	return t.Metrics.WriteTextfile(filepath.Join(dir, "bilge-pump.prom"))
}

// WriteTextfile writes the exposition format to path via a temp file and
// rename, so collectors never read a partial file.
func (m *Metrics) WriteTextfile(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return fmt.Errorf("creating textfile directory: %w", err)
	}
	if err := prometheus.WriteToTextfile(path, m.Registry); err != nil {
		return fmt.Errorf("writing metrics textfile: %w", err)
	}
	return nil
}

// Engine event fields consumed by the metrics sink. The engine emits:
//
//	run.done          Policy; Fields: status, durationSec, unitsTotal,
//	                  unitsSucceeded, unitsFailed, bytesUploaded
//	unit.done         Policy; Fields: status, durationSec, bytes
//	snapshot.written  Policy, Destination; Fields: bytes
//	drill.done        Policy; Fields: status, checks, failed
//	verify.done       Destination; Fields: status, errors
//	restore.done      Fields: status
//
// Bytes are counted from snapshot.written only (never from run.done) so
// uploads are not double counted. Numeric fields may be any Go integer or
// float type.
const (
	FieldStatus         = "status"
	FieldDurationSec    = "durationSec"
	FieldUnitsTotal     = "unitsTotal"
	FieldUnitsSucceeded = "unitsSucceeded"
	FieldUnitsFailed    = "unitsFailed"
	FieldBytesUploaded  = "bytesUploaded"
	FieldBytes          = "bytes"
	FieldChecks         = "checks"
	FieldFailed         = "failed"
	FieldErrors         = "errors"
)

// Sink returns an engine.EventSink that updates metrics from engine events.
func (t *Telemetry) Sink() engine.EventSink { return t.Metrics.Sink() }

// Sink returns an engine.EventSink that updates these metrics.
func (m *Metrics) Sink() engine.EventSink { return engine.EventSinkFunc(m.observe) }

func (m *Metrics) observe(e engine.Event) {
	status := str(e.Fields[FieldStatus])
	policy := e.Policy
	ts := e.Time
	if ts.IsZero() {
		ts = time.Now()
	}
	switch e.Type {
	case engine.EvRunDone:
		if status == "" {
			status = "unknown"
		}
		m.RunsTotal.WithLabelValues(policy, status).Inc()
		if d, ok := num(e.Fields[FieldDurationSec]); ok {
			m.RunDuration.WithLabelValues(policy).Observe(d)
		}
		m.LastRun.WithLabelValues(policy, status).Set(float64(ts.Unix()))
		if status == string(engine.StatusSuccess) {
			m.LastSuccess.WithLabelValues(policy).Set(float64(ts.Unix()))
		}
	case engine.EvUnitDone:
		if status == "" {
			status = "unknown"
		}
		m.UnitsTotal.WithLabelValues(policy, status).Inc()
		if d, ok := num(e.Fields[FieldDurationSec]); ok {
			m.UnitDuration.WithLabelValues(policy).Observe(d)
		}
	case engine.EvSnapshot:
		m.SnapshotsTotal.WithLabelValues(e.Destination).Inc()
		if b, ok := num(e.Fields[FieldBytes]); ok && b > 0 {
			m.BytesUploaded.WithLabelValues(policy, e.Destination).Add(b)
		}
	case engine.EvDrillDone:
		checks, _ := num(e.Fields[FieldChecks])
		failed, _ := num(e.Fields[FieldFailed])
		if ok := checks - failed; ok > 0 {
			m.DrillChecksTotal.WithLabelValues(policy, "success").Add(ok)
		}
		if failed > 0 {
			m.DrillChecksTotal.WithLabelValues(policy, "failed").Add(failed)
		}
		if status == string(engine.StatusSuccess) {
			m.LastDrillSuccess.WithLabelValues(policy).Set(float64(ts.Unix()))
		}
	case engine.EvVerifyDone:
		if n, ok := num(e.Fields[FieldErrors]); ok && n > 0 {
			m.VerifyErrorsTotal.WithLabelValues(e.Destination).Add(n)
		} else {
			// Ensure the series exists so alerts can use increase() from zero.
			m.VerifyErrorsTotal.WithLabelValues(e.Destination).Add(0)
		}
	case engine.EvRestoreDone:
		if status == "" {
			status = "unknown"
		}
		m.RestoresTotal.WithLabelValues(status).Inc()
	}
}

func str(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case engine.Status:
		return string(t)
	case fmt.Stringer:
		return t.String()
	case nil:
		return ""
	default:
		return fmt.Sprint(t)
	}
}

func num(v any) (float64, bool) {
	switch t := v.(type) {
	case int:
		return float64(t), true
	case int32:
		return float64(t), true
	case int64:
		return float64(t), true
	case uint:
		return float64(t), true
	case uint32:
		return float64(t), true
	case uint64:
		return float64(t), true
	case float32:
		return float64(t), true
	case float64:
		return t, true
	case time.Duration:
		return t.Seconds(), true
	default:
		return 0, false
	}
}
