package telemetry

import (
	"context"
	"fmt"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/version"
)

// setupTracing configures an OTLP exporter and registers the tracer
// provider and W3C propagators globally.
func setupTracing(ctx context.Context, cfg config.Tracing, opts Options) (trace.Tracer, func(context.Context) error, error) {
	headers := map[string]string{}
	for k, ref := range cfg.Headers {
		if opts.Secrets == nil {
			return nil, nil, fmt.Errorf("tracing header %q: no secret resolver configured", k)
		}
		v, err := opts.Secrets(ctx, ref)
		if err != nil {
			return nil, nil, fmt.Errorf("tracing header %q: %w", k, err)
		}
		headers[k] = v
	}

	var client otlptrace.Client
	switch strings.ToLower(cfg.Protocol) {
	case "", "grpc":
		o := []otlptracegrpc.Option{otlptracegrpc.WithHeaders(headers)}
		if cfg.Endpoint != "" {
			o = append(o, endpointGRPC(cfg.Endpoint)...)
		}
		if cfg.Insecure {
			o = append(o, otlptracegrpc.WithInsecure())
		}
		client = otlptracegrpc.NewClient(o...)
	case "http":
		o := []otlptracehttp.Option{otlptracehttp.WithHeaders(headers)}
		if cfg.Endpoint != "" {
			if strings.Contains(cfg.Endpoint, "://") {
				o = append(o, otlptracehttp.WithEndpointURL(cfg.Endpoint))
			} else {
				o = append(o, otlptracehttp.WithEndpoint(cfg.Endpoint))
			}
		}
		if cfg.Insecure {
			o = append(o, otlptracehttp.WithInsecure())
		}
		client = otlptracehttp.NewClient(o...)
	default:
		return nil, nil, fmt.Errorf("tracing.protocol must be grpc or http (got %q)", cfg.Protocol)
	}

	exp, err := otlptrace.New(ctx, client)
	if err != nil {
		return nil, nil, fmt.Errorf("creating OTLP exporter: %w", err)
	}
	res, err := resource.New(ctx,
		resource.WithFromEnv(),
		resource.WithTelemetrySDK(),
		resource.WithHost(),
		resource.WithAttributes(
			attribute.String("service.name", opts.Service),
			attribute.String("service.version", version.Current()),
		),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("building trace resource: %w", err)
	}
	ratio := cfg.SampleRatio
	if ratio <= 0 || ratio > 1 {
		ratio = 1
	}
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exp),
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(ratio))),
	)
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))
	return tp.Tracer("github.com/bogware/bilge-pump"), tp.Shutdown, nil
}

func endpointGRPC(ep string) []otlptracegrpc.Option {
	if strings.Contains(ep, "://") {
		return []otlptracegrpc.Option{otlptracegrpc.WithEndpointURL(ep)}
	}
	return []otlptracegrpc.Option{otlptracegrpc.WithEndpoint(ep)}
}
