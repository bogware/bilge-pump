package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/engine"
	"github.com/bogware/bilge-pump/internal/scheduler"
)

// daemonState persists last run times so missed runs can be caught up.
type daemonState struct {
	LastRun map[string]time.Time `json:"lastRun"`
}

func loadDaemonState(path string) daemonState {
	st := daemonState{LastRun: map[string]time.Time{}}
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &st)
		if st.LastRun == nil {
			st.LastRun = map[string]time.Time{}
		}
	}
	return st
}

func (s daemonState) save(path string) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// scheduledJob describes one schedule derived from configuration.
type scheduledJob struct {
	Name, Kind, Policy, Spec, TZ string
	Jitter                       time.Duration
	CatchUp                      bool
}

// jobsFromConfig derives backup, verify and drill schedules from policies.
func jobsFromConfig(cfg *config.Config) []scheduledJob {
	var jobs []scheduledJob
	for _, p := range cfg.Policies {
		tz := p.Schedule.Timezone
		if p.Schedule.Cron != "" && config.BoolOr(p.Schedule.Enabled, true) {
			jobs = append(jobs, scheduledJob{Name: "backup:" + p.Name, Kind: "backup", Policy: p.Name, Spec: p.Schedule.Cron, TZ: tz, Jitter: p.Schedule.Jitter.D(), CatchUp: p.Schedule.MissedRuns == "run-once"})
		}
		if p.Verify.Schedule != "" {
			jobs = append(jobs, scheduledJob{Name: "verify:" + p.Name, Kind: "verify", Policy: p.Name, Spec: p.Verify.Schedule, TZ: tz})
		}
		if p.Drill.Enabled && p.Drill.Schedule != "" {
			jobs = append(jobs, scheduledJob{Name: "drill:" + p.Name, Kind: "drill", Policy: p.Name, Spec: p.Drill.Schedule, TZ: tz})
		}
	}
	return jobs
}

type daemon struct {
	a         *app
	mu        sync.Mutex
	eng       EngineAPI
	cfg       *config.Config
	sched     *scheduler.Scheduler
	state     daemonState
	statePath string
	ready     bool
}

func (a *app) daemonCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "daemon",
		Short: "Run policy schedules (backups, verification, drills) in the foreground",
		Long: `Run every policy schedule from the configuration: backups (schedule.cron),
storage verification (verify.schedule) and restore drills (drill.schedule).

If telemetry.metrics.listen is set, /metrics, /healthz and /readyz are served
there. The configuration is reloaded on SIGHUP (Unix) and whenever the file
changes. Use 'bilge-pump server' instead for the web console and REST API.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			eng, err := a.engine(ctx)
			if err != nil {
				return err
			}
			d := &daemon{a: a, eng: eng, cfg: a.cfg, sched: scheduler.New(a.logger())}
			d.statePath = filepath.Join(a.cfg.Workspace.CacheDir, "daemon-state.json")
			d.state = loadDaemonState(d.statePath)
			return d.run(ctx)
		},
	}
}

func (d *daemon) run(ctx context.Context) error {
	log := d.a.logger()
	if err := d.schedule(ctx); err != nil {
		return err
	}
	d.sched.Start()
	var srv *http.Server
	if l := d.cfg.Telemetry.Metrics.Listen; l != "" {
		mux := http.NewServeMux()
		mux.Handle("/metrics", d.a.tel.MetricsHandler())
		mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
		mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
			d.mu.Lock()
			ready := d.ready
			d.mu.Unlock()
			if !ready {
				http.Error(w, "not ready", http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte("ready\n"))
		})
		srv = &http.Server{Addr: l, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
		go func() {
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Error("metrics listener failed", "error", err)
			}
		}()
		log.Info("serving metrics and health endpoints", "listen", l)
	}
	d.mu.Lock()
	d.ready = true
	d.mu.Unlock()
	for _, e := range d.sched.Entries() {
		log.Info("scheduled", "job", e.Name, "next", e.Next.Format(time.RFC3339))
	}
	if len(d.sched.Entries()) == 0 {
		log.Warn("no schedules configured (set policies[].schedule.cron, verify.schedule or drill.schedule)")
	}

	hup := reloadSignals()
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	lastMod := fileModTime(d.a.cfgFile)
	for {
		select {
		case <-ctx.Done():
			log.Info("shutting down daemon")
			stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if srv != nil {
				_ = srv.Shutdown(stopCtx)
			}
			return d.sched.Stop(stopCtx)
		case <-hup:
			d.reload(ctx)
			lastMod = fileModTime(d.a.cfgFile)
		case <-ticker.C:
			if m := fileModTime(d.a.cfgFile); !m.Equal(lastMod) {
				lastMod = m
				d.reload(ctx)
			}
		}
	}
}

func fileModTime(p string) time.Time {
	if fi, err := os.Stat(p); err == nil {
		return fi.ModTime()
	}
	return time.Time{}
}

// schedule registers jobs for the current configuration and catches up
// missed runs where the policy asks for it.
func (d *daemon) schedule(ctx context.Context) error {
	d.sched.RemoveAll()
	now := time.Now()
	for _, j := range jobsFromConfig(d.cfg) {
		if err := d.sched.Add(j.Name, j.Spec, j.TZ, j.Jitter, func(jctx context.Context) { d.runJob(jctx, j) }); err != nil {
			return fmt.Errorf("schedule %s: %w", j.Name, err)
		}
		if j.CatchUp {
			if last, ok := d.state.LastRun[j.Name]; ok {
				if next, err := scheduler.NextRun(j.Spec, j.TZ, last); err == nil && next.Before(now) {
					d.a.logger().Info("catching up missed run", "job", j.Name, "missed", next.Format(time.RFC3339))
					go d.runJob(ctx, j)
				}
			}
		}
	}
	return nil
}

func (d *daemon) reload(ctx context.Context) {
	log := d.a.logger()
	cfg, err := config.Load(d.a.cfgFile)
	if err != nil {
		log.Error("configuration reload failed; keeping the previous configuration", "error", err)
		return
	}
	eng, err := d.a.hooks.NewEngine(ctx, engine.Options{
		Config: cfg, Logger: log, Events: engine.MultiSink{d.a.progress, d.a.tel.Sink()}, Secrets: d.a.secrets, Notifier: d.a.notifier, PublicURL: cfg.Server.PublicURL,
	})
	if err != nil {
		log.Error("configuration reload failed; keeping the previous configuration", "error", err)
		return
	}
	d.mu.Lock()
	old := d.eng
	d.eng, d.cfg = eng, cfg
	d.a.eng = eng
	d.mu.Unlock()
	if err := d.schedule(ctx); err != nil {
		log.Error("rescheduling after reload failed", "error", err)
	}
	// The old engine may still be used by running jobs; close it after a grace period.
	go func() {
		time.Sleep(10 * time.Minute)
		_ = old.Close()
	}()
	log.Info("configuration reloaded", "jobs", len(d.sched.Entries()))
}

func (d *daemon) runJob(ctx context.Context, j scheduledJob) {
	d.mu.Lock()
	eng := d.eng
	d.state.LastRun[j.Name] = time.Now().UTC()
	if err := d.state.save(d.statePath); err != nil {
		d.a.logger().Warn("saving daemon state", "error", err)
	}
	d.mu.Unlock()
	log := d.a.logger().With("job", j.Name)
	var err error
	switch j.Kind {
	case "backup":
		var res *engine.RunResult
		res, err = eng.Backup(ctx, engine.BackupRequest{Policy: j.Policy, Trigger: engine.TriggerSchedule})
		if err == nil {
			log.Info("backup finished", "run", res.RunID, "status", string(res.Status), "units", res.Stats.UnitsTotal, "failed", res.Stats.UnitsFailed)
		}
	case "verify":
		var res []engine.VerifyResult
		res, err = eng.Verify(ctx, engine.VerifyRequest{Policy: j.Policy})
		for _, r := range res {
			log.Info("verify finished", "destination", r.Destination, "status", string(r.Status))
		}
	case "drill":
		var res *engine.DrillResult
		res, err = eng.Drill(ctx, engine.DrillRequest{Policy: j.Policy, Trigger: engine.TriggerSchedule})
		if err == nil {
			log.Info("drill finished", "run", res.RunID, "status", string(res.Status))
		}
	}
	if err != nil {
		log.Error("scheduled job failed", "error", err)
	}
	d.a.flushMetrics(ctx)
}

// serverDefaultConfig lets a server start without a configuration file, as a
// fresh container does: it runs in database mode with defaults and is
// configured in the console. An explicit -c or BILGE_PUMP_CONFIG path must still
// exist.
func (a *app) serverDefaultConfig() (bool, error) {
	if a.cfg != nil || a.cfgPath != "" {
		return false, nil
	}
	if _, err := config.Find(""); !errors.Is(err, config.ErrNoConfigFile) {
		return false, nil
	}
	cfg, err := config.Parse([]byte("version: 1\n"), config.YAML)
	if err != nil {
		return false, fmt.Errorf("default server configuration: %w", err)
	}
	a.cfg = cfg
	return true, nil
}

func (a *app) serverCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "server",
		Short: "Run the web console, REST API, scheduler and job workers",
		Long: `Run bilge-pump as a long-lived service: web console, REST API (/api/v1), scheduler,
job workers, /metrics, /healthz and /readyz. Designed for containers
(Amazon ECS, Kubernetes, Azure Container Apps) as well as VMs.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if a.hooks.RunServer == nil {
				return errors.New("server mode is not available in this build")
			}
			defaults, err := a.serverDefaultConfig()
			if err != nil {
				return err
			}
			if err := a.runtime(ctx); err != nil {
				return err
			}
			if defaults {
				a.logger().Info("no configuration file found; starting with defaults (database mode, SQLite store in the cache directory). Configure sources, destinations and policies in the console.")
			}
			return a.hooks.RunServer(ctx, ServerOptions{
				Config:     a.cfg,
				ConfigPath: a.cfgFile,
				Logger:     a.logger(),
				Telemetry:  a.tel,
				Secrets:    a.secrets,
				Notifier:   a.notifier,
			})
		},
	}
}
