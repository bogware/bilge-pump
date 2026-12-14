package telemetry

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/engine"
	"github.com/bogware/bilge-pump/internal/redact"
)

func TestLoggerRedactsAndFormats(t *testing.T) {
	redact.Register("super-EXAMPLE-secret-value")
	var buf bytes.Buffer
	tel, err := Setup(context.Background(), config.Telemetry{Log: config.Log{Level: "info", Format: "json"}}, Options{Stderr: &buf})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tel.Shutdown(context.Background()) }()
	tel.Logger.Info("token super-EXAMPLE-secret-value used", "url", "https://user:pw@example.com/x", "k", "super-EXAMPLE-secret-value")
	tel.Logger.Debug("hidden at info level")
	out := buf.String()
	if strings.Contains(out, "super-EXAMPLE-secret-value") || strings.Contains(out, "user:pw") {
		t.Fatalf("secret leaked: %s", out)
	}
	if !strings.HasPrefix(out, "{") || strings.Contains(out, "hidden") {
		t.Fatalf("unexpected output: %s", out)
	}
	tel.SetLevel(-4)
	tel.Logger.Debug("now visible")
	if !strings.Contains(buf.String(), "now visible") {
		t.Fatal("SetLevel had no effect")
	}
}

func TestSetupOverridesAndFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "logs", "bilge-pump.log")
	tel, err := Setup(context.Background(), config.Telemetry{Log: config.Log{Level: "error", Format: "json", File: p}},
		Options{LevelOverride: "debug", FormatOverride: "text"})
	if err != nil {
		t.Fatal(err)
	}
	tel.Logger.Debug("hello file")
	if err := tel.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "msg=\"hello file\"") {
		t.Fatalf("expected text-format debug line, got %q", b)
	}
	if _, err := Setup(context.Background(), config.Telemetry{Log: config.Log{Level: "loud"}}, Options{}); err == nil {
		t.Fatal("expected invalid level error")
	}
}

func TestMetricsSink(t *testing.T) {
	m := NewMetrics()
	s := m.Sink()
	now := time.Now()
	s.Emit(engine.Event{Type: engine.EvUnitDone, Policy: "nightly", Fields: map[string]any{"status": "success", "durationSec": 12.5, "bytes": int64(100)}})
	s.Emit(engine.Event{Type: engine.EvUnitDone, Policy: "nightly", Fields: map[string]any{"status": "failed", "durationSec": 3}})
	s.Emit(engine.Event{Type: engine.EvSnapshot, Policy: "nightly", Destination: "s3", Fields: map[string]any{"bytes": int64(2048)}})
	s.Emit(engine.Event{Type: engine.EvSnapshot, Policy: "nightly", Destination: "s3", Fields: map[string]any{"bytes": 1024}})
	s.Emit(engine.Event{Type: engine.EvRunDone, Policy: "nightly", Time: now, Fields: map[string]any{"status": engine.StatusSuccess, "durationSec": 60.0, "unitsTotal": 2, "bytesUploaded": int64(3072)}})
	s.Emit(engine.Event{Type: engine.EvDrillDone, Policy: "nightly", Time: now, Fields: map[string]any{"status": "partial", "checks": 5, "failed": 1}})
	s.Emit(engine.Event{Type: engine.EvVerifyDone, Destination: "s3", Fields: map[string]any{"status": "failed", "errors": 3}})
	s.Emit(engine.Event{Type: engine.EvRestoreDone, Fields: map[string]any{"status": "success"}})
	s.Emit(engine.Event{Type: engine.EvLog, Message: "ignored"})

	checks := []struct {
		name string
		got  float64
		want float64
	}{
		{"units success", testutil.ToFloat64(m.UnitsTotal.WithLabelValues("nightly", "success")), 1},
		{"units failed", testutil.ToFloat64(m.UnitsTotal.WithLabelValues("nightly", "failed")), 1},
		{"bytes", testutil.ToFloat64(m.BytesUploaded.WithLabelValues("nightly", "s3")), 3072},
		{"snapshots", testutil.ToFloat64(m.SnapshotsTotal.WithLabelValues("s3")), 2},
		{"runs", testutil.ToFloat64(m.RunsTotal.WithLabelValues("nightly", "success")), 1},
		{"last success", testutil.ToFloat64(m.LastSuccess.WithLabelValues("nightly")), float64(now.Unix())},
		{"drill ok", testutil.ToFloat64(m.DrillChecksTotal.WithLabelValues("nightly", "success")), 4},
		{"drill failed", testutil.ToFloat64(m.DrillChecksTotal.WithLabelValues("nightly", "failed")), 1},
		{"verify errors", testutil.ToFloat64(m.VerifyErrorsTotal.WithLabelValues("s3")), 3},
		{"restores", testutil.ToFloat64(m.RestoresTotal.WithLabelValues("success")), 1},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
		}
	}
	if n := testutil.CollectAndCount(m.LastDrillSuccess); n != 0 {
		t.Errorf("partial drill must not set last drill success (series=%d)", n)
	}
	if n := testutil.CollectAndCount(m.RunDuration); n != 1 {
		t.Errorf("run duration series = %d", n)
	}
}

func TestHandlerAndTextfile(t *testing.T) {
	tel, err := Setup(context.Background(), config.Telemetry{Metrics: config.Metrics{TextfileDir: t.TempDir()}}, Options{Stderr: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	tel.Sink().Emit(engine.Event{Type: engine.EvRunDone, Policy: "p", Fields: map[string]any{"status": "failed"}})

	srv := httptest.NewServer(tel.MetricsHandler())
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	for _, want := range []string{`bilge_pump_runs_total{policy="p",status="failed"} 1`, "bilge_pump_build_info{", "go_goroutines"} {
		if !strings.Contains(string(body), want) {
			t.Errorf("exposition missing %q", want)
		}
	}

	if err := tel.WriteTextfile(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(tel.Config().Metrics.TextfileDir, "bilge-pump.prom"))
	if err != nil || !strings.Contains(string(b), "bilge_pump_runs_total") {
		t.Fatalf("textfile: %v %q", err, b)
	}
}

func TestPushMetrics(t *testing.T) {
	var hits atomic.Int32
	var path atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		path.Store(r.URL.Path)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	tel, err := Setup(context.Background(), config.Telemetry{Metrics: config.Metrics{PushGateway: srv.URL}}, Options{Stderr: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if err := tel.PushMetrics(context.Background()); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 1 || !strings.HasPrefix(path.Load().(string), "/metrics/job/bilge-pump") {
		t.Fatalf("push hits=%d path=%v", hits.Load(), path.Load())
	}
	none, _ := Setup(context.Background(), config.Telemetry{}, Options{Stderr: io.Discard})
	if err := none.PushMetrics(context.Background()); err != nil {
		t.Fatal("push without gateway must be a no-op")
	}
}

func TestTracingSetup(t *testing.T) {
	ctx := context.Background()
	tel, err := Setup(ctx, config.Telemetry{Tracing: config.Tracing{
		Enabled: true, Protocol: "http", Endpoint: "http://127.0.0.1:1/v1/traces", Insecure: true, SampleRatio: 0.5,
		Headers: map[string]config.SecretRef{"Authorization": "env:X"},
	}}, Options{Stderr: io.Discard, Secrets: func(context.Context, config.SecretRef) (string, error) { return "Bearer EXAMPLE", nil }})
	if err != nil {
		t.Fatal(err)
	}
	_, span := tel.Tracer().Start(ctx, "test")
	if !span.SpanContext().IsValid() {
		t.Fatal("expected a recording tracer")
	}
	span.End()
	sctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_ = tel.Shutdown(sctx) // export fails against a closed port; shutdown must still return

	if _, err := Setup(ctx, config.Telemetry{Tracing: config.Tracing{Enabled: true, Protocol: "carrier-pigeon"}}, Options{Stderr: io.Discard}); err == nil {
		t.Fatal("expected invalid protocol error")
	}
	if _, err := Setup(ctx, config.Telemetry{Tracing: config.Tracing{Enabled: true, Headers: map[string]config.SecretRef{"a": "env:A"}}}, Options{Stderr: io.Discard}); err == nil {
		t.Fatal("expected missing resolver error")
	}
}
