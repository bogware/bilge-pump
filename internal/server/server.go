// Package server implements `bilge-pump server`: the REST API, the web console,
// the scheduler, the job queue and workers, authentication (local accounts,
// OIDC, API tokens), role-based access control and the hash-chained audit
// log. It drives the same engine as the CLI.
package server

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/engine"
	"github.com/bogware/bilge-pump/internal/redact"
	"github.com/bogware/bilge-pump/internal/scheduler"
	"github.com/bogware/bilge-pump/internal/secret"
	"github.com/bogware/bilge-pump/internal/server/auth"
	"github.com/bogware/bilge-pump/internal/server/store"
)

// Timeouts and limits.
const (
	leaseDuration     = 2 * time.Minute
	leaseRenewEvery   = 30 * time.Second
	maxJobAttempts    = 3
	httpDrainTimeout  = 30 * time.Second
	jobDrainTimeout   = 2 * time.Minute
	configPollEvery   = 10 * time.Second
	maintenanceEvery  = 30 * time.Second
	maxBodyBytes      = 1 << 20
	maxConfigBodySize = 4 << 20
)

// Options configure a Server.
type Options struct {
	// Config is the loaded configuration (file mode) or the bootstrap
	// configuration (database mode: server, telemetry and workspace sections;
	// sources, destinations, policies and notifications come from the DB).
	Config *config.Config
	// ConfigPath is the configuration file path (file-mode reloads and the
	// initial database import).
	ConfigPath string
	Logger     *slog.Logger
	// Telemetry is optional (pass a nil interface when absent).
	Telemetry Telemetry
	Secrets   *secret.Resolver
	Notifier  engine.Notifier

	// Optional overrides, mainly for tests.
	EngineFactory EngineFactory
	Store         store.Store
	HTTPClient    *http.Client // outbound HTTP for OIDC
}

// runtime is one loaded configuration version with its engine.
type runtime struct {
	cfg       *config.Config
	raw       string // configuration text as stored (unexpanded)
	version   int64  // config_versions.id in database mode
	eng       Engine
	engErr    error
	loaded    time.Time
	mu        sync.Mutex
	refs      int
	retired   bool
	closeOnce sync.Once
}

func (rt *runtime) release() {
	rt.mu.Lock()
	rt.refs--
	done := rt.retired && rt.refs == 0
	rt.mu.Unlock()
	if done {
		rt.close()
	}
}

func (rt *runtime) close() {
	rt.closeOnce.Do(func() {
		if rt.eng != nil {
			_ = rt.eng.Close()
		}
	})
}

// Server is the bilge-pump server.
type Server struct {
	opts       Options
	log        *slog.Logger
	bootstrap  *config.Config
	store      store.Store
	ownsStore  bool
	tel        Telemetry
	secrets    *secret.Resolver
	instanceID string
	sessionKey []byte
	newEngine  EngineFactory
	httpClient *http.Client

	rtMu sync.RWMutex
	rt   *runtime

	sched   *scheduler.Scheduler
	hub     *hub
	events  *eventRouter
	handler http.Handler
	pages   *pageSet

	oidcMu sync.Mutex
	oidc   *auth.OIDC

	runMu   sync.Mutex
	running map[string]context.CancelFunc
	wake    chan struct{}

	jobsCtx     context.Context
	jobsCancel  context.CancelFunc
	stopLeasing atomic.Bool
	workersWG   sync.WaitGroup

	fileMod  time.Time
	fileSize int64

	now func() time.Time
}

func isNil(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice, reflect.Func:
		return rv.IsNil()
	}
	return false
}

// New constructs a server: opens the store, loads the active configuration,
// builds the engine and the HTTP handler, and bootstraps the first admin.
func New(ctx context.Context, opts Options) (*Server, error) {
	cfg := opts.Config
	if cfg == nil {
		if opts.ConfigPath == "" {
			return nil, errors.New("server: config or config path is required")
		}
		var err error
		if cfg, err = config.Load(opts.ConfigPath); err != nil {
			return nil, err
		}
	}
	if err := checkServerConfig(cfg); err != nil {
		return nil, err
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	baseLog := log
	log = log.With("component", "server")
	s := &Server{
		opts:       opts,
		log:        log,
		bootstrap:  cfg,
		secrets:    opts.Secrets,
		httpClient: opts.HTTPClient,
		hub:        newHub(),
		running:    map[string]context.CancelFunc{},
		wake:       make(chan struct{}, 1),
		now:        func() time.Time { return time.Now().UTC() },
	}
	if !isNil(opts.Telemetry) {
		s.tel = opts.Telemetry
	}
	if s.secrets == nil {
		s.secrets = secret.NewResolver()
	}
	host, _ := os.Hostname()
	s.instanceID = fmt.Sprintf("%s-%s", host, auth.RandomID()[:8])
	s.jobsCtx, s.jobsCancel = context.WithCancel(context.Background())
	s.sched = scheduler.New(baseLog.With("component", "scheduler"))

	// Store.
	if opts.Store != nil {
		s.store = opts.Store
	} else {
		sc := cfg.Server.Store
		dsn, err := s.secrets.Resolve(ctx, sc.DSN)
		if err != nil {
			return nil, fmt.Errorf("resolving store DSN: %w", err)
		}
		st, err := store.Open(ctx, sc.Driver, sc.Path, dsn)
		if err != nil {
			return nil, fmt.Errorf("opening store: %w", err)
		}
		s.store, s.ownsStore = st, true
	}
	s.events = newEventRouter(s.store, s.hub, log)
	go s.events.run()

	if err := s.initSessionKey(ctx); err != nil {
		s.closeStore()
		return nil, err
	}

	s.newEngine = opts.EngineFactory
	if s.newEngine == nil {
		s.newEngine = func(ctx context.Context, c *config.Config, events engine.EventSink) (Engine, error) {
			return engine.New(ctx, engine.Options{
				Config:    c,
				Logger:    baseLog.With("component", "engine"),
				Events:    events,
				Secrets:   s.secrets,
				Notifier:  opts.Notifier,
				PublicURL: c.Server.PublicURL,
			})
		}
	}

	if err := s.loadInitialConfig(ctx); err != nil {
		s.closeStore()
		return nil, err
	}
	if err := s.bootstrapAdmin(ctx); err != nil {
		s.closeStore()
		return nil, err
	}
	pages, err := loadPages()
	if err != nil {
		s.closeStore()
		return nil, err
	}
	s.pages = pages
	s.handler = s.buildHandler()
	return s, nil
}

func (s *Server) closeStore() {
	if s.ownsStore {
		_ = s.store.Close()
	}
}

func (s *Server) initSessionKey(ctx context.Context) error {
	if ref := s.bootstrap.Server.Auth.SessionSecret; ref != "" {
		v, err := s.secrets.Resolve(ctx, ref)
		if err != nil {
			return fmt.Errorf("resolving session secret: %w", err)
		}
		if len(v) < 32 {
			return errors.New("server.auth.sessionSecret must be at least 32 bytes")
		}
		s.sessionKey = []byte(v)
		return nil
	}
	v, ok, err := s.store.GetSetting(ctx, "session_secret")
	if err != nil {
		return fmt.Errorf("reading session secret: %w", err)
	}
	if !ok {
		v = auth.RandomString(48)
		if err := s.store.SetSetting(ctx, "session_secret", v); err != nil {
			return fmt.Errorf("storing session secret: %w", err)
		}
	}
	key, err := base64.RawURLEncoding.DecodeString(v)
	if err != nil || len(key) < 32 {
		key = []byte(v)
	}
	s.sessionKey = key
	return nil
}

// Handler returns the HTTP handler (for tests and embedding).
func (s *Server) Handler() http.Handler { return s.handler }

// ConfigMode returns "file" or "database".
func (s *Server) ConfigMode() string { return s.bootstrap.Server.ConfigMode }

// current returns the active runtime without taking a reference (read-only
// use such as rendering configuration).
func (s *Server) current() *runtime {
	s.rtMu.RLock()
	defer s.rtMu.RUnlock()
	return s.rt
}

// acquire returns the active runtime with a reference; call release.
func (s *Server) acquire() *runtime {
	s.rtMu.RLock()
	rt := s.rt
	rt.mu.Lock()
	rt.refs++
	rt.mu.Unlock()
	s.rtMu.RUnlock()
	return rt
}

func (s *Server) engineSink() engine.EventSink {
	if s.tel != nil {
		return engine.MultiSink{s.events, s.tel.Sink()}
	}
	return s.events
}

// buildRuntime constructs a runtime; engine construction errors are kept
// so the console can still start and show the problem.
func (s *Server) buildRuntime(ctx context.Context, cfg *config.Config, raw string, version int64) *runtime {
	rt := &runtime{cfg: cfg, raw: raw, version: version, loaded: s.now()}
	eng, err := s.newEngine(ctx, cfg, s.engineSink())
	if err != nil {
		s.log.Error("engine initialization failed; console remains available to fix the configuration", "error", redact.Error(err))
		rt.engErr = err
	} else {
		rt.eng = eng
	}
	return rt
}

// swap installs a new runtime and reschedules jobs.
func (s *Server) swap(rt *runtime) {
	s.rtMu.Lock()
	old := s.rt
	s.rt = rt
	s.rtMu.Unlock()
	if old != nil {
		old.mu.Lock()
		old.retired = true
		idle := old.refs == 0
		old.mu.Unlock()
		if idle {
			old.close()
		}
	}
	s.registerSchedules(rt.cfg)
}

// mergeBootstrap applies sections that always come from the bootstrap
// configuration (the database cannot change how it is itself reached).
func (s *Server) mergeBootstrap(cfg *config.Config) {
	cfg.Server = s.bootstrap.Server
	cfg.Telemetry = s.bootstrap.Telemetry
}

func (s *Server) loadInitialConfig(ctx context.Context) error {
	if s.ConfigMode() == "file" {
		raw := ""
		if s.opts.ConfigPath != "" {
			b, err := os.ReadFile(s.opts.ConfigPath)
			if err != nil {
				return fmt.Errorf("reading config file: %w", err)
			}
			raw = string(b)
			if fi, err := os.Stat(s.opts.ConfigPath); err == nil {
				s.fileMod, s.fileSize = fi.ModTime(), fi.Size()
			}
		} else {
			b, _ := config.Marshal(s.bootstrap, config.YAML)
			raw = string(b)
		}
		s.swap(s.buildRuntime(ctx, s.bootstrap, raw, 0))
		return nil
	}

	v, err := s.store.ActiveConfig(ctx)
	if errors.Is(err, store.ErrNotFound) {
		raw := ""
		if s.opts.ConfigPath != "" && config.EncodingForPath(s.opts.ConfigPath) == config.YAML {
			b, err := os.ReadFile(s.opts.ConfigPath)
			if err != nil {
				return fmt.Errorf("reading config file for initial import: %w", err)
			}
			raw = string(b)
		} else {
			b, err := config.Marshal(s.bootstrap, config.YAML)
			if err != nil {
				return err
			}
			raw = string(b)
		}
		v = &store.ConfigVersion{YAML: raw, Author: "system", Comment: "initial import"}
		if err := s.store.SaveConfigVersion(ctx, v, true); err != nil {
			return fmt.Errorf("importing initial configuration: %w", err)
		}
		s.audit(ctx, "system", "config.import", fmt.Sprintf("version:%d", v.ID), nil, "")
	} else if err != nil {
		return fmt.Errorf("loading active configuration: %w", err)
	}
	cfg, perr := config.Parse([]byte(v.YAML), config.YAML)
	if perr == nil {
		// A version stored by an older release may change host programs.
		perr = s.checkHostCommands(cfg)
	}
	if perr != nil {
		s.log.Error("active configuration version is invalid; using bootstrap configuration", "version", v.ID, "error", redact.Error(perr))
		cfg = s.bootstrap
	} else {
		s.mergeBootstrap(cfg)
	}
	s.swap(s.buildRuntime(ctx, cfg, v.YAML, v.ID))
	return nil
}

// reloadFile re-reads the configuration file when it changed (file mode).
func (s *Server) reloadFile(ctx context.Context) {
	if s.ConfigMode() != "file" || s.opts.ConfigPath == "" {
		return
	}
	fi, err := os.Stat(s.opts.ConfigPath)
	if err != nil || (fi.ModTime().Equal(s.fileMod) && fi.Size() == s.fileSize) {
		return
	}
	s.fileMod, s.fileSize = fi.ModTime(), fi.Size()
	b, err := os.ReadFile(s.opts.ConfigPath)
	if err != nil {
		s.log.Error("reading changed config file", "error", redact.Error(err))
		return
	}
	cfg, err := config.Parse(b, config.EncodingForPath(s.opts.ConfigPath))
	if err != nil {
		s.log.Error("changed config file is invalid; keeping the current configuration", "error", redact.Error(err))
		s.audit(ctx, "system", "config.reload.failed", s.opts.ConfigPath, map[string]any{"error": redact.Error(err)}, "")
		return
	}
	cfg.Server = s.bootstrap.Server
	s.swap(s.buildRuntime(ctx, cfg, string(b), 0))
	s.log.Info("configuration reloaded from file")
	s.audit(ctx, "system", "config.reload", s.opts.ConfigPath, nil, "")
}

// localAuthEnabled reports whether username/password login is available.
func (s *Server) localAuthEnabled() bool {
	a := s.bootstrap.Server.Auth
	return config.BoolOr(a.Local.Enabled, a.OIDC == nil)
}

func (s *Server) bootstrapAdmin(ctx context.Context) error {
	if !s.localAuthEnabled() {
		return nil
	}
	n, err := s.store.CountUsers(ctx)
	if err != nil {
		return fmt.Errorf("counting users: %w", err)
	}
	if n > 0 {
		return nil
	}
	la := s.bootstrap.Server.Auth.Local
	name := la.BootstrapAdmin
	if name == "" {
		name = "admin"
	}
	pw, err := s.secrets.Resolve(ctx, la.BootstrapAdminPassword)
	if err != nil {
		return fmt.Errorf("resolving bootstrap admin password: %w", err)
	}
	generated := pw == ""
	if generated {
		pw = auth.GeneratePassword()
	} else if err := auth.CheckPasswordPolicy(pw, name); err != nil {
		return fmt.Errorf("bootstrap admin password: %w", err)
	}
	h, err := auth.HashPassword(pw)
	if err != nil {
		return err
	}
	u := &store.User{ID: auth.RandomID(), Username: name, DisplayName: "Administrator", Role: auth.RoleAdmin, PasswordHash: h, MustChangePassword: generated}
	if err := s.store.CreateUser(ctx, u); err != nil {
		if errors.Is(err, store.ErrDuplicate) {
			return nil // another replica won the race
		}
		return fmt.Errorf("creating bootstrap admin: %w", err)
	}
	s.audit(ctx, "system", "user.bootstrap", name, nil, "")
	if generated {
		// Printed exactly once; the account must change it at first login.
		s.log.Warn("created bootstrap admin with a one-time password — sign in and change it immediately",
			"username", name, "password", pw)
	}
	return nil
}

// Run serves HTTP, runs the scheduler, workers and maintenance until ctx is
// cancelled, then shuts down gracefully.
func (s *Server) Run(ctx context.Context) error {
	srvCfg := s.bootstrap.Server
	httpSrv := &http.Server{
		Addr:              srvCfg.Listen,
		Handler:           s.handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
		ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
	}
	if srvCfg.TLS != nil {
		httpSrv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", srvCfg.Listen)
	if err != nil {
		return fmt.Errorf("listening on %s: %w", srvCfg.Listen, err)
	}

	workers := srvCfg.Workers
	if workers <= 0 {
		workers = config.DefaultWorkers
	}
	for i := 0; i < workers; i++ {
		s.workersWG.Add(1)
		go s.worker(i) //nolint:gosec // G118: workers use jobsCtx, which outlives ctx to drain jobs on shutdown
	}
	schedEnabled := config.BoolOr(srvCfg.Scheduler, true)
	if schedEnabled {
		s.sched.Start()
		s.enqueueMissedRuns(ctx)
	}
	maintDone := make(chan struct{})
	go s.maintenance(ctx, maintDone)

	errCh := make(chan error, 1)
	go func() {
		s.log.Info("bilge-pump server listening", "addr", ln.Addr().String(), "configMode", s.ConfigMode(), "store", s.store.Driver(), "instance", s.instanceID, "scheduler", schedEnabled)
		var err error
		if srvCfg.TLS != nil {
			err = httpSrv.ServeTLS(ln, srvCfg.TLS.CertFile, srvCfg.TLS.KeyFile)
		} else {
			err = httpSrv.Serve(ln)
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	var runErr error
	select {
	case <-ctx.Done():
	case err := <-errCh:
		runErr = err
	}
	s.log.Info("shutting down")

	shCtx, cancel := context.WithTimeout(context.Background(), httpDrainTimeout)
	_ = httpSrv.Shutdown(shCtx)
	cancel()

	stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	_ = s.sched.Stop(stopCtx)
	cancel()
	<-maintDone

	// Stop leasing; give running jobs time to finish, then cancel them.
	s.stopLeasing.Store(true)
	s.signalWake()
	done := make(chan struct{})
	go func() { s.workersWG.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(jobDrainTimeout):
		s.log.Warn("running jobs did not finish in time; cancelling them")
		s.jobsCancel()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			s.log.Error("jobs did not stop after cancellation")
		}
	}
	s.jobsCancel()
	s.events.close()

	if rt := s.current(); rt != nil {
		rt.close()
	}
	s.closeStore()
	return runErr
}

func (s *Server) maintenance(ctx context.Context, done chan<- struct{}) {
	defer close(done)
	maint := time.NewTicker(maintenanceEvery)
	poll := time.NewTicker(configPollEvery)
	defer maint.Stop()
	defer poll.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-maint.C:
			now := s.now()
			if rq, fl, err := s.store.RequeueExpired(ctx, now, maxJobAttempts); err != nil {
				s.log.Error("requeueing expired jobs", "error", err)
			} else if rq+fl > 0 {
				s.log.Warn("recovered jobs with expired leases", "requeued", rq, "failed", fl)
				if rq > 0 {
					s.signalWake()
				}
			}
			if _, err := s.store.DeleteExpiredSessions(ctx, now); err != nil {
				s.log.Error("deleting expired sessions", "error", err)
			}
		case <-poll.C:
			s.reloadFile(ctx)
		}
	}
}

// defaultRestoreDir is where local restores land when no path is given and
// the only place operators may restore to.
func (s *Server) defaultRestoreDir() string {
	return filepath.Join(s.current().cfg.Workspace.CacheDir, "restores")
}

// publicBase returns the configured external base URL (no trailing
// slash). It is never derived from the request: the Host header is
// client-controlled.
func (s *Server) publicBase() string {
	return strings.TrimRight(s.bootstrap.Server.PublicURL, "/")
}

// checkServerConfig reports server settings that config validation does
// not cover because they only matter to `bilge-pump server`.
func checkServerConfig(cfg *config.Config) error {
	if cfg.Server.Auth.OIDC == nil {
		return nil
	}
	u, err := url.Parse(cfg.Server.PublicURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
		return errors.New("server.publicUrl must be the server's external URL, such as https://bilge-pump.example.com, when server.auth.oidc is configured: the OIDC redirect URI is built from it")
	}
	return nil
}
