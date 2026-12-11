package main

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/bogware/bilge-pump/internal/cli"
	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/engine"
	"github.com/bogware/bilge-pump/internal/notify"
	"github.com/bogware/bilge-pump/internal/provider/github"
	"github.com/bogware/bilge-pump/internal/secret"
	"github.com/bogware/bilge-pump/internal/server"
	"github.com/bogware/bilge-pump/internal/telemetry"
)

// hooks wires the concrete telemetry, notification, server and auth
// implementations into the CLI.
func hooks() cli.Hooks {
	return cli.Hooks{
		SetupTelemetry: func(ctx context.Context, cfg config.Telemetry, o cli.TelemetryOptions) (cli.Telemetry, error) {
			t, err := telemetry.Setup(ctx, cfg, telemetry.Options{
				Service:        o.Service,
				Stderr:         o.Stderr,
				LevelOverride:  o.LevelOverride,
				FormatOverride: o.FormatOverride,
				Secrets:        secretsFunc(o.Secrets),
			})
			if err != nil {
				return nil, err
			}
			return telemetryAdapter{t}, nil
		},
		NewNotifier: func(ctx context.Context, cfg *config.Config, secrets func(context.Context, config.SecretRef) (string, error), log *slog.Logger) (engine.Notifier, error) {
			return notify.NewDispatcher(ctx, cfg, secrets, log)
		},
		RunServer: func(ctx context.Context, o cli.ServerOptions) error {
			srv, err := server.New(ctx, server.Options{
				Config:     o.Config,
				ConfigPath: o.ConfigPath,
				Logger:     o.Logger,
				Telemetry:  o.Telemetry,
				Secrets:    o.Secrets,
				Notifier:   o.Notifier,
			})
			if err != nil {
				return err
			}
			return srv.Run(ctx)
		},
		DeviceLogin: github.DeviceLogin,
		StoreSecret: func(service, account, value string) error {
			_, err := secret.StoreInOSKeyring(service, account, value)
			return err
		},
	}
}

func secretsFunc(r *secret.Resolver) func(context.Context, config.SecretRef) (string, error) {
	if r == nil {
		return nil
	}
	return r.Func()
}

// telemetryAdapter exposes *telemetry.Telemetry through cli.Telemetry.
type telemetryAdapter struct{ t *telemetry.Telemetry }

func (a telemetryAdapter) Logger() *slog.Logger                  { return a.t.Logger }
func (a telemetryAdapter) Sink() engine.EventSink                { return a.t.Sink() }
func (a telemetryAdapter) MetricsHandler() http.Handler          { return a.t.MetricsHandler() }
func (a telemetryAdapter) PushMetrics(ctx context.Context) error { return a.t.PushMetrics(ctx) }
func (a telemetryAdapter) WriteTextfile() error                  { return a.t.WriteTextfile() }
func (a telemetryAdapter) Shutdown(ctx context.Context) error    { return a.t.Shutdown(ctx) }
