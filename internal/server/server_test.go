package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/engine"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/server/auth"
	"github.com/bogware/bilge-pump/internal/server/store"
)

// ---------------------------------------------------------------------------
// Fake engine
// ---------------------------------------------------------------------------

type fakeEngine struct {
	mu       sync.Mutex
	events   engine.EventSink
	calls    []string
	snaps    []model.SnapshotInfo
	held     map[string]bool
	block    chan struct{} // when non-nil, Backup waits on it or ctx
	backupFn func(ctx context.Context, req engine.BackupRequest) (*engine.RunResult, error)
}

func newFakeEngine() *fakeEngine {
	t0 := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	unit := model.Unit{Provider: "github", Source: "gh", Owner: "example-org", Name: "widgets"}
	return &fakeEngine{
		held: map[string]bool{},
		snaps: []model.SnapshotInfo{
			{ID: "snap-0001", Destination: "local", Format: "bundle", UnitKey: "github/gh/example-org/widgets", Unit: unit, Time: t0, Size: 2048,
				Refs: map[string]string{"refs/heads/main": "0123456789abcdef0123456789abcdef01234567"}, ArtifactCounts: map[model.ArtifactKind]int{model.ArtifactIssues: 3}},
			{ID: "snap-0002", Destination: "local", Format: "bundle", UnitKey: "github/gh/example-org/widgets", Unit: unit, Time: t0.Add(24 * time.Hour), Size: 4096},
		},
	}
}

func (f *fakeEngine) record(c string) {
	f.mu.Lock()
	f.calls = append(f.calls, c)
	f.mu.Unlock()
}

func (f *fakeEngine) called(c string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, x := range f.calls {
		if x == c {
			return true
		}
	}
	return false
}

func (f *fakeEngine) Backup(ctx context.Context, req engine.BackupRequest) (*engine.RunResult, error) {
	f.record("backup")
	if f.backupFn != nil {
		return f.backupFn(ctx, req)
	}
	f.events.Emit(engine.Event{Time: time.Now(), Type: "unit.start", Level: "info", RunID: req.RunID, UnitKey: "github/gh/example-org/widgets", Message: "backing up example-org/widgets"})
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f.events.Emit(engine.Event{Time: time.Now(), Type: "unit.done", Level: "info", RunID: req.RunID, UnitKey: "github/gh/example-org/widgets", Message: "done"})
	return &engine.RunResult{RunID: req.RunID, Policy: req.Policy, Status: engine.StatusSuccess,
		Units: []engine.UnitResult{{UnitKey: "github/gh/example-org/widgets", Status: engine.StatusSuccess, Snapshots: map[string]string{"local": "snap-0003"}}},
		Stats: engine.RunStats{UnitsTotal: 1, UnitsSucceeded: 1, Snapshots: 1}}, nil
}

func (f *fakeEngine) Restore(_ context.Context, req engine.RestoreRequest) (*engine.RestoreResult, error) {
	f.record("restore")
	return &engine.RestoreResult{RunID: req.RunID, Snapshot: f.snaps[0], Target: req.Target, Status: engine.StatusSuccess, Path: req.Target.Path}, nil
}

func (f *fakeEngine) RestoreFile(_ context.Context, _, _, _, path string, w io.Writer) error {
	f.record("restorefile")
	if path != "README.md" {
		return fmt.Errorf("%s: %w", path, store.ErrNotFound)
	}
	_, err := io.WriteString(w, "# widgets\n")
	return err
}

func (f *fakeEngine) Verify(context.Context, engine.VerifyRequest) ([]engine.VerifyResult, error) {
	f.record("verify")
	return []engine.VerifyResult{{Destination: "local", Status: engine.StatusSuccess}}, nil
}

func (f *fakeEngine) Drill(_ context.Context, req engine.DrillRequest) (*engine.DrillResult, error) {
	f.record("drill")
	return &engine.DrillResult{RunID: req.RunID, Policy: req.Policy, Status: engine.StatusSuccess,
		Checks: []engine.SnapshotCheck{{Destination: "local", SnapshotID: "snap-0002", UnitKey: "github/gh/example-org/widgets", Materialized: true, FsckOK: true, RefsMatch: true, MetadataOK: true}}}, nil
}

func (f *fakeEngine) Prune(_ context.Context, req engine.PruneRequest) ([]engine.PruneResult, error) {
	f.record("prune")
	return []engine.PruneResult{{Destination: "local", DryRun: req.DryRun}}, nil
}

func (f *fakeEngine) Snapshots(_ context.Context, dest string, _ model.SnapshotFilter) ([]model.SnapshotInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []model.SnapshotInfo
	for _, s := range f.snaps {
		if s.Destination == dest {
			s.LegalHold = f.held[s.ID]
			out = append(out, s)
		}
	}
	return out, nil
}

func (f *fakeEngine) Snapshot(ctx context.Context, dest, id string) (model.SnapshotInfo, error) {
	list, _ := f.Snapshots(ctx, dest, model.SnapshotFilter{})
	for _, s := range list {
		if s.ID == id {
			return s, nil
		}
	}
	return model.SnapshotInfo{}, fmt.Errorf("snapshot %s: %w", id, store.ErrNotFound)
}

func (f *fakeEngine) Forget(_ context.Context, _, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, s := range f.snaps {
		if s.ID == id {
			f.snaps = append(f.snaps[:i], f.snaps[i+1:]...)
			return nil
		}
	}
	return store.ErrNotFound
}

func (f *fakeEngine) SetLegalHold(_ context.Context, _, id string, on bool) error {
	f.mu.Lock()
	f.held[id] = on
	f.mu.Unlock()
	return nil
}

func (f *fakeEngine) Discover(context.Context, string, []string) ([]model.Unit, error) {
	return []model.Unit{{Provider: "github", Source: "gh", Owner: "example-org", Name: "widgets"}}, nil
}

func (f *fakeEngine) Doctor(context.Context) *engine.DoctorReport {
	return &engine.DoctorReport{Version: "test", Checks: []engine.DoctorCheck{{Category: "tooling", Name: "git", Status: engine.CheckOK, Detail: "git version 2.50"}}}
}

func (f *fakeEngine) KeyringStatus(_ context.Context, dest string) (*engine.KeyringStatus, error) {
	return &engine.KeyringStatus{Destination: dest, Encrypted: true, Exists: true, Identities: 1, Wrappers: []string{"passphrase"}}, nil
}

func (f *fakeEngine) RotateKey(context.Context, string) error {
	f.record("rotate")
	return nil
}

func (f *fakeEngine) ExportIdentities(context.Context, string) (string, error) {
	f.record("export")
	return "# test identity\nexample-identity-not-a-real-key\n", nil
}

func (f *fakeEngine) Close() error { return nil }

// ---------------------------------------------------------------------------
// Harness
// ---------------------------------------------------------------------------

const testPassword = "correct horse battery staple"

var tlsState = tls.ConnectionState{HandshakeComplete: true}

func testConfigYAML(cacheDir, mode string) string {
	return fmt.Sprintf(`version: 1
workspace:
  cacheDir: %q
server:
  configMode: %s
sources:
  - name: gh
    type: github
    github:
      auth:
        method: token
        token: env:BILGE_PUMP_TEST_UNSET_TOKEN
      organizations: [example-org]
destinations:
  - name: local
    format: bundle
    storage:
      type: filesystem
      filesystem:
        path: %q
    encryption:
      mode: none
policies:
  - name: nightly
    sources: [gh]
    destinations: [local]
    schedule:
      cron: "0 2 * * *"
    drill:
      enabled: true
      target: provider
      targetSource: gh
      targetOwner: example-sandbox
`, filepath.ToSlash(cacheDir), mode, filepath.ToSlash(filepath.Join(cacheDir, "repo")))
}

type harness struct {
	t   *testing.T
	s   *Server
	st  store.Store
	eng *fakeEngine
	h   http.Handler
}

type serverOpt func(cfg *config.Config)

func newHarness(t *testing.T, mode string, opts ...serverOpt) *harness {
	t.Helper()
	dir := t.TempDir()
	cfg, err := config.Parse([]byte(testConfigYAML(dir, mode)), config.YAML)
	if err != nil {
		t.Fatalf("parsing test config: %v", err)
	}
	for _, o := range opts {
		o(cfg)
	}
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	fe := newFakeEngine()
	s, err := New(ctx, Options{
		Config: cfg,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Store:  st,
		EngineFactory: func(_ context.Context, _ *config.Config, events engine.EventSink) (Engine, error) {
			fe.events = events
			return fe, nil
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { s.jobsCancel(); s.events.close() })
	return &harness{t: t, s: s, st: st, eng: fe, h: s.Handler()}
}

// user creates a local user with the given role and returns it.
func (h *harness) user(name, role string) *store.User {
	h.t.Helper()
	hash, err := auth.HashPassword(testPassword)
	if err != nil {
		h.t.Fatal(err)
	}
	u := &store.User{ID: auth.RandomID(), Username: name, Role: role, PasswordHash: hash}
	if err := h.st.CreateUser(context.Background(), u); err != nil {
		h.t.Fatal(err)
	}
	return u
}

// token returns an API token for a new user with role.
func (h *harness) token(role string) string {
	h.t.Helper()
	u := h.user("tok-"+role+"-"+auth.RandomID()[:6], role)
	plain, prefix, hash := auth.NewAPIToken()
	if err := h.st.CreateToken(context.Background(), &store.APIToken{ID: auth.RandomID(), UserID: u.ID, Name: "test", Prefix: prefix, Hash: hash, Role: role}); err != nil {
		h.t.Fatal(err)
	}
	return plain
}

type client struct {
	h       *harness
	cookies map[string]*http.Cookie
	csrf    string
	bearer  string
	headers map[string]string
}

func (h *harness) client() *client {
	return &client{h: h, cookies: map[string]*http.Cookie{}, headers: map[string]string{}}
}

func (c *client) do(method, path string, body any, ctype string) *httptest.ResponseRecorder {
	c.h.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	case url.Values:
		rd = strings.NewReader(b.Encode())
		if ctype == "" {
			ctype = "application/x-www-form-urlencoded"
		}
	default:
		j, _ := json.Marshal(b)
		rd = bytes.NewReader(j)
		if ctype == "" {
			ctype = "application/json"
		}
	}
	req := httptest.NewRequest(method, "http://bilge-pump.example.com"+path, rd)
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	for _, ck := range c.cookies {
		req.AddCookie(ck)
	}
	if c.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearer)
	}
	if c.csrf != "" && method != http.MethodGet {
		req.Header.Set("X-CSRF-Token", c.csrf)
	}
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	c.h.h.ServeHTTP(rec, req)
	for _, ck := range rec.Result().Cookies() {
		if ck.MaxAge < 0 {
			delete(c.cookies, ck.Name)
		} else {
			c.cookies[ck.Name] = ck
		}
	}
	return rec
}

func (c *client) login(user string) {
	c.h.t.Helper()
	rec := c.do("POST", "/api/v1/auth/login", map[string]string{"username": user, "password": testPassword}, "")
	if rec.Code != http.StatusOK {
		c.h.t.Fatalf("login %s: %d %s", user, rec.Code, rec.Body)
	}
	var me meResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &me)
	if me.CSRF == "" {
		c.h.t.Fatal("login response has no CSRF token")
	}
	c.csrf = me.CSRF
}

func decode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("decoding %q: %v", rec.Body.String(), err)
	}
	return v
}

func expect(t *testing.T, rec *httptest.ResponseRecorder, code int) {
	t.Helper()
	if rec.Code != code {
		t.Fatalf("status %d, want %d: %s", rec.Code, code, rec.Body.String())
	}
}

// runQueued leases and executes every queued job synchronously.
func (h *harness) runQueued() {
	h.t.Helper()
	for {
		j, err := h.st.LeaseJob(context.Background(), h.s.instanceID, leaseDuration, h.s.now())
		if err != nil {
			h.t.Fatal(err)
		}
		if j == nil {
			return
		}
		h.s.execute(j)
	}
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

func TestHealthReadyAndSecurityHeaders(t *testing.T) {
	h := newHarness(t, "file")
	c := h.client()
	expect(t, c.do("GET", "/healthz", nil, ""), 200)
	rec := c.do("GET", "/readyz", nil, "")
	expect(t, rec, 200)
	rec = c.do("GET", "/login", nil, "")
	expect(t, rec, 200)
	csp := rec.Header().Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'self'", "script-src 'self'", "frame-ancestors 'none'", "object-src 'none'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP %q lacks %q", csp, want)
		}
	}
	if strings.Contains(csp, "unsafe-inline") {
		t.Error("CSP allows unsafe-inline")
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" || rec.Header().Get("X-Frame-Options") != "DENY" {
		t.Error("missing nosniff / frame headers")
	}
	if rec.Header().Get("X-Request-Id") == "" {
		t.Error("missing request ID")
	}
	// No inline scripts or styles in rendered HTML (strict CSP).
	body := rec.Body.String()
	if strings.Contains(body, "<script>") || strings.Contains(body, "style=") || strings.Contains(body, "<style") {
		t.Error("rendered page contains inline script/style")
	}
	expect(t, c.do("GET", "/api/v1/nope", nil, ""), 404)
	expect(t, c.do("GET", "/static/app.css", nil, ""), 200)
	expect(t, c.do("GET", "/metrics", nil, ""), 404) // no telemetry configured
}

func TestBootstrapAdminForcedPasswordChange(t *testing.T) {
	h := newHarness(t, "file")
	us, err := h.st.ListUsers(context.Background())
	if err != nil || len(us) != 1 || us[0].Username != "admin" || !us[0].MustChangePassword || us[0].Role != auth.RoleAdmin {
		t.Fatalf("bootstrap admin not created as expected: %+v %v", us, err)
	}
	// Give it a known password but keep the forced change.
	hash, _ := auth.HashPassword(testPassword)
	us[0].PasswordHash = hash
	if err := h.st.UpdateUser(context.Background(), &us[0]); err != nil {
		t.Fatal(err)
	}
	c := h.client()
	c.login("admin")
	expect(t, c.do("GET", "/api/v1/jobs", nil, ""), http.StatusForbidden) // password change required
	expect(t, c.do("GET", "/api/v1/auth/me", nil, ""), 200)
	rec := c.do("GET", "/", nil, "")
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/password" {
		t.Fatalf("console should redirect to /password, got %d %s", rec.Code, rec.Header().Get("Location"))
	}
	expect(t, c.do("POST", "/api/v1/auth/password", map[string]string{"current": testPassword, "new": "short"}, ""), 400)
	expect(t, c.do("POST", "/api/v1/auth/password", map[string]string{"current": testPassword, "new": "a much longer passphrase here"}, ""), 204)
	expect(t, c.do("GET", "/api/v1/jobs", nil, ""), 200)
}

func TestPasswordChangeEndsOtherSessions(t *testing.T) {
	h := newHarness(t, "file")
	h.user("example-user", auth.RoleViewer)
	current, other := h.client(), h.client()
	current.login("example-user")
	other.login("example-user")
	expect(t, current.do("POST", "/api/v1/auth/password", map[string]string{"current": testPassword, "new": "a much longer passphrase here"}, ""), 204)
	expect(t, current.do("GET", "/api/v1/auth/me", nil, ""), 200)
	expect(t, other.do("GET", "/api/v1/auth/me", nil, ""), 401)

	// The console form behaves the same.
	third := h.client()
	rec := third.do("POST", "/api/v1/auth/login", map[string]string{"username": "example-user", "password": "a much longer passphrase here"}, "")
	expect(t, rec, 200)
	third.csrf = decode[meResponse](t, rec).CSRF
	rec = current.do("POST", "/password", url.Values{"current": {"a much longer passphrase here"}, "new": {"yet another long passphrase"}, "confirm": {"yet another long passphrase"}}, "")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("console password change: %d %s", rec.Code, rec.Body)
	}
	expect(t, current.do("GET", "/api/v1/auth/me", nil, ""), 200)
	expect(t, third.do("GET", "/api/v1/auth/me", nil, ""), 401)
}

func TestLoginLockoutAndLogout(t *testing.T) {
	h := newHarness(t, "file")
	h.user("example-user", auth.RoleViewer)
	c := h.client()
	for i := 0; i < 5; i++ {
		expect(t, c.do("POST", "/api/v1/auth/login", map[string]string{"username": "example-user", "password": "wrong password!"}, ""), 401)
	}
	// Even the right password is refused while locked.
	expect(t, c.do("POST", "/api/v1/auth/login", map[string]string{"username": "example-user", "password": testPassword}, ""), 429)
	// Unknown users get the same answer as wrong passwords.
	expect(t, c.do("POST", "/api/v1/auth/login", map[string]string{"username": "nobody", "password": testPassword}, ""), 401)

	h.user("example-user2", auth.RoleViewer)
	c2 := h.client()
	c2.login("example-user2")
	expect(t, c2.do("GET", "/api/v1/auth/me", nil, ""), 200)
	expect(t, c2.do("POST", "/api/v1/auth/logout", nil, ""), 204)
	expect(t, c2.do("GET", "/api/v1/auth/me", nil, ""), 401)
}

func TestSessionCookieAttributes(t *testing.T) {
	h := newHarness(t, "file")
	h.user("example-user", auth.RoleViewer)
	c := h.client()
	rec := c.do("POST", "/api/v1/auth/login", map[string]string{"username": "example-user", "password": testPassword}, "")
	expect(t, rec, 200)
	var found bool
	for _, ck := range rec.Result().Cookies() {
		if strings.Contains(ck.Name, "bilge_pump_session") {
			found = true
			if !ck.HttpOnly || ck.SameSite != http.SameSiteLaxMode || ck.Path != "/" {
				t.Errorf("weak session cookie: %+v", ck)
			}
		}
	}
	if !found {
		t.Fatal("no session cookie")
	}
	// Behind TLS the cookie is Secure and uses the __Host- prefix.
	req := httptest.NewRequest(http.MethodPost, "https://bilge-pump.example.com/api/v1/auth/login", strings.NewReader(`{"username":"example-user","password":"`+testPassword+`"}`))
	req.Header.Set("Content-Type", "application/json")
	req.TLS = &tlsState
	rec = httptest.NewRecorder()
	h.h.ServeHTTP(rec, req)
	expect(t, rec, 200)
	ck := rec.Result().Cookies()[0]
	if ck.Name != "__Host-bilge_pump_session" || !ck.Secure {
		t.Errorf("TLS cookie = %+v", ck)
	}
	if rec.Header().Get("Strict-Transport-Security") == "" {
		t.Error("HSTS missing over TLS")
	}
}

func TestCSRFAndCrossOrigin(t *testing.T) {
	h := newHarness(t, "file")
	h.user("example-op", auth.RoleOperator)
	c := h.client()
	c.login("example-op")
	csrf := c.csrf

	c.csrf = ""
	rec := c.do("POST", "/api/v1/backups", map[string]any{"policy": "nightly"}, "")
	expect(t, rec, http.StatusForbidden)
	if !strings.Contains(rec.Body.String(), "csrf") {
		t.Errorf("expected csrf error, got %s", rec.Body)
	}
	c.csrf = "wrong"
	expect(t, c.do("POST", "/api/v1/backups", map[string]any{"policy": "nightly"}, ""), http.StatusForbidden)
	c.csrf = csrf
	expect(t, c.do("POST", "/api/v1/backups", map[string]any{"policy": "nightly"}, ""), http.StatusAccepted)

	// Cross-site browser requests are refused before authentication.
	c.headers["Sec-Fetch-Site"] = "cross-site"
	rec = c.do("POST", "/api/v1/backups", map[string]any{"policy": "nightly"}, "")
	expect(t, rec, http.StatusForbidden)
	if !strings.Contains(rec.Body.String(), "cross_origin") {
		t.Errorf("expected cross_origin error, got %s", rec.Body)
	}
	// Origin header mismatch without Sec-Fetch-Site.
	delete(c.headers, "Sec-Fetch-Site")
	c.headers["Origin"] = "https://attacker.example.net"
	expect(t, c.do("POST", "/api/v1/backups", map[string]any{"policy": "nightly"}, ""), http.StatusForbidden)
	delete(c.headers, "Origin")

	// Console forms need the CSRF field.
	c.csrf = ""
	expect(t, c.do("POST", "/backup", url.Values{"policy": {"nightly"}}, ""), http.StatusForbidden)
	expect(t, c.do("POST", "/backup", url.Values{"policy": {"nightly"}, "csrf": {csrf}}, ""), http.StatusSeeOther)

	// Token clients do not need CSRF.
	tc := h.client()
	tc.bearer = h.token(auth.RoleOperator)
	expect(t, tc.do("POST", "/api/v1/backups", map[string]any{"policy": "nightly"}, ""), http.StatusAccepted)
}

func TestRoleMatrix(t *testing.T) {
	h := newHarness(t, "database")
	anon := h.client()
	viewer, operator, admin := h.client(), h.client(), h.client()
	viewer.bearer, operator.bearer, admin.bearer = h.token(auth.RoleViewer), h.token(auth.RoleOperator), h.token(auth.RoleAdmin)

	cases := []struct {
		method, path string
		body         any
		minRole      string
		okCode       int
	}{
		{"GET", "/api/v1/jobs", nil, auth.RoleViewer, 200},
		{"GET", "/api/v1/config", nil, auth.RoleViewer, 200},
		{"GET", "/api/v1/schedules", nil, auth.RoleViewer, 200},
		{"GET", "/api/v1/storage", nil, auth.RoleViewer, 200},
		{"GET", "/api/v1/destinations/local/snapshots", nil, auth.RoleViewer, 200},
		{"POST", "/api/v1/backups", map[string]any{"policy": "nightly"}, auth.RoleOperator, 202},
		{"POST", "/api/v1/verifications", map[string]any{}, auth.RoleOperator, 202},
		{"POST", "/api/v1/drills", map[string]any{"policy": "nightly"}, auth.RoleOperator, 202},
		{"POST", "/api/v1/prunes", map[string]any{"policy": "nightly", "dryRun": true}, auth.RoleOperator, 202},
		{"GET", "/api/v1/doctor", nil, auth.RoleOperator, 200},
		{"GET", "/api/v1/destinations/local/keys", nil, auth.RoleOperator, 200},
		{"GET", "/api/v1/users", nil, auth.RoleAdmin, 200},
		{"GET", "/api/v1/audit", nil, auth.RoleAdmin, 200},
		{"POST", "/api/v1/destinations/local/keys/rotate", nil, auth.RoleAdmin, 200},
		{"PUT", "/api/v1/destinations/local/snapshots/snap-0001/legal-hold", map[string]any{"on": true}, auth.RoleAdmin, 200},
	}
	for _, tc := range cases {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			expect(t, anon.do(tc.method, tc.path, tc.body, ""), 401)
			for _, who := range []struct {
				role string
				c    *client
			}{{auth.RoleViewer, viewer}, {auth.RoleOperator, operator}, {auth.RoleAdmin, admin}} {
				want := http.StatusForbidden
				if auth.Allows(who.role, tc.minRole) {
					want = tc.okCode
				}
				if rec := who.c.do(tc.method, tc.path, tc.body, ""); rec.Code != want {
					t.Errorf("%s: got %d want %d: %s", who.role, rec.Code, want, rec.Body)
				}
			}
		})
	}
	// Non-dry-run prune is admin-only even though the route is operator.
	expect(t, operator.do("POST", "/api/v1/prunes", map[string]any{"policy": "nightly"}, ""), 403)
	expect(t, admin.do("POST", "/api/v1/prunes", map[string]any{"policy": "nightly"}, ""), 202)
}

func TestAPITokens(t *testing.T) {
	h := newHarness(t, "file")
	h.user("example-op", auth.RoleOperator)
	c := h.client()
	c.login("example-op")

	// Cannot exceed own role.
	expect(t, c.do("POST", "/api/v1/tokens", map[string]any{"name": "ci", "role": "admin"}, ""), 403)
	rec := c.do("POST", "/api/v1/tokens", map[string]any{"name": "ci", "role": "operator", "expiresInDays": 30}, "")
	expect(t, rec, 201)
	resp := decode[struct {
		Token string         `json:"token"`
		Info  store.APIToken `json:"info"`
	}](t, rec)
	if !auth.LooksLikeAPIToken(resp.Token) || resp.Info.Prefix == "" {
		t.Fatalf("bad token response: %+v", resp)
	}
	// The plaintext is never stored.
	ts, _ := h.st.ListTokens(context.Background(), "")
	for _, tk := range ts {
		if strings.Contains(tk.Hash, resp.Token) || tk.Hash == resp.Token {
			t.Fatal("token stored in plaintext")
		}
	}
	tc := h.client()
	tc.bearer = resp.Token
	expect(t, tc.do("GET", "/api/v1/auth/me", nil, ""), 200)
	// Tokens cannot mint tokens.
	expect(t, tc.do("POST", "/api/v1/tokens", map[string]any{"name": "x"}, ""), 403)
	// Garbage and revoked tokens fail.
	bad := h.client()
	bad.bearer = "bilge_pump_deadbeef_notatoken"
	expect(t, bad.do("GET", "/api/v1/auth/me", nil, ""), 401)
	expect(t, c.do("DELETE", "/api/v1/tokens/"+resp.Info.ID, nil, ""), 204)
	expect(t, tc.do("GET", "/api/v1/auth/me", nil, ""), 401)
}

func TestAPITokenExpiry(t *testing.T) {
	h := newHarness(t, "file")
	h.user("example-op", auth.RoleOperator)
	c := h.client()
	c.login("example-op")
	create := func(body map[string]any) (string, store.APIToken) {
		t.Helper()
		rec := c.do("POST", "/api/v1/tokens", body, "")
		expect(t, rec, 201)
		resp := decode[struct {
			Token string         `json:"token"`
			Info  store.APIToken `json:"info"`
		}](t, rec)
		return resp.Token, resp.Info
	}
	// Tokens expire after defaultTokenDays unless told otherwise.
	def, info := create(map[string]any{"name": "default"})
	if d := time.Until(info.Expires); d < (defaultTokenDays-1)*24*time.Hour || d > defaultTokenDays*24*time.Hour {
		t.Fatalf("default expiry %v", info.Expires)
	}
	never, info := create(map[string]any{"name": "never", "expiresInDays": 0})
	if !info.Expires.IsZero() {
		t.Fatalf("expiresInDays 0 should never expire, got %v", info.Expires)
	}
	expect(t, c.do("POST", "/api/v1/tokens", map[string]any{"name": "bad", "expiresInDays": -1}, ""), 400)

	later := time.Now().UTC().Add((defaultTokenDays + 1) * 24 * time.Hour)
	h.s.now = func() time.Time { return later }
	tc := h.client()
	tc.bearer = def
	rec := tc.do("GET", "/api/v1/auth/me", nil, "")
	expect(t, rec, 401)
	if !strings.Contains(rec.Body.String(), "token_expired") {
		t.Fatalf("expired token: %s", rec.Body)
	}
	tc.bearer = never
	expect(t, tc.do("GET", "/api/v1/auth/me", nil, ""), 200)
}

func TestUserManagement(t *testing.T) {
	h := newHarness(t, "file")
	admin := h.client()
	adminUser := h.user("example-admin", auth.RoleAdmin)
	admin.login("example-admin")
	rec := admin.do("POST", "/api/v1/users", map[string]any{"username": "example-new", "password": testPassword, "role": "viewer"}, "")
	expect(t, rec, 201)
	u := decode[store.User](t, rec)
	if !u.MustChangePassword {
		t.Error("new users must change their password")
	}
	expect(t, admin.do("POST", "/api/v1/users", map[string]any{"username": "example-new", "password": testPassword, "role": "viewer"}, ""), 409)
	expect(t, admin.do("PATCH", "/api/v1/users/"+u.ID, map[string]any{"role": "operator"}, ""), 200)
	expect(t, admin.do("PATCH", "/api/v1/users/"+u.ID, map[string]any{"role": "superuser"}, ""), 400)
	// Admins cannot demote or delete themselves (last-admin protection).
	expect(t, admin.do("PATCH", "/api/v1/users/"+adminUser.ID, map[string]any{"role": "viewer"}, ""), 409)
	expect(t, admin.do("DELETE", "/api/v1/users/"+adminUser.ID, nil, ""), 409)
	expect(t, admin.do("DELETE", "/api/v1/users/"+u.ID, nil, ""), 204)
}

func TestJobExecutionEventsAndSSE(t *testing.T) {
	h := newHarness(t, "file")
	c := h.client()
	c.bearer = h.token(auth.RoleOperator)
	rec := c.do("POST", "/api/v1/backups", map[string]any{"policy": "nightly"}, "")
	expect(t, rec, 202)
	j := decode[store.Job](t, rec)
	if j.Status != store.JobQueued {
		t.Fatalf("status %s", j.Status)
	}
	h.runQueued()

	rec = c.do("GET", "/api/v1/jobs/"+j.ID, nil, "")
	expect(t, rec, 200)
	got := decode[jobView](t, rec)
	if got.Status != store.JobSuccess || got.Started.IsZero() || got.Finished.IsZero() {
		t.Fatalf("job after run: %+v", got.Job)
	}
	evs := decode[struct {
		Items []store.JobEvent `json:"items"`
	}](t, c.do("GET", "/api/v1/jobs/"+j.ID+"/events", nil, ""))
	var types []string
	for i, e := range evs.Items {
		types = append(types, e.Type)
		if e.Seq != int64(i+1) {
			t.Errorf("event %d has seq %d", i, e.Seq)
		}
	}
	joined := strings.Join(types, ",")
	for _, want := range []string{"job.start", "unit.start", "unit.done", "job.done"} {
		if !strings.Contains(joined, want) {
			t.Errorf("events %s lack %s", joined, want)
		}
	}

	// SSE replays the log of a finished job and ends with "done".
	rec = c.do("GET", "/api/v1/jobs/"+j.ID+"/stream", nil, "")
	expect(t, rec, 200)
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content type %q", ct)
	}
	frames := parseSSE(rec.Body.String())
	if len(frames) != len(evs.Items)+1 || frames[len(frames)-1].event != "done" {
		t.Fatalf("unexpected SSE frames: %+v", frames)
	}
	// Last-Event-ID resumes after the given sequence.
	c.headers["Last-Event-ID"] = "2"
	rec = c.do("GET", "/api/v1/jobs/"+j.ID+"/stream", nil, "")
	delete(c.headers, "Last-Event-ID")
	if frames2 := parseSSE(rec.Body.String()); len(frames2) != len(evs.Items)-2+1 {
		t.Fatalf("resume returned %d frames", len(frames2))
	}

	// Audit trail records the submission and completion.
	es, _ := h.st.ListAudit(context.Background(), 0, 100)
	var actions []string
	for _, e := range es {
		actions = append(actions, e.Action)
	}
	if a := strings.Join(actions, ","); !strings.Contains(a, "job.enqueue") || !strings.Contains(a, "job.finish") {
		t.Errorf("audit actions: %s", a)
	}
}

func TestSSELiveStream(t *testing.T) {
	h := newHarness(t, "file")
	h.eng.block = make(chan struct{})
	tok := h.token(auth.RoleOperator)
	srv := httptest.NewServer(h.h)
	defer srv.Close()

	c := h.client()
	c.bearer = tok
	j := decode[store.Job](t, c.do("POST", "/api/v1/backups", map[string]any{"policy": "nightly"}, ""))
	lj, err := h.st.LeaseJob(context.Background(), h.s.instanceID, leaseDuration, h.s.now())
	if err != nil || lj == nil {
		t.Fatalf("lease: %v", err)
	}
	done := make(chan struct{})
	go func() { h.s.execute(lj); close(done) }()

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/jobs/"+j.ID+"/stream", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	resp, err := http.DefaultClient.Do(req.WithContext(ctx))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	sc := bufio.NewScanner(resp.Body)
	sawStart, released := false, false
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "data:") && strings.Contains(line, "backing up example-org/widgets") && !released {
			sawStart = true
			released = true
			close(h.eng.block) // let the job finish while we are streaming
		}
		if line == "event: done" {
			break
		}
	}
	if !sawStart {
		t.Fatal("did not receive live event before completion")
	}
	<-done
}

func TestCancelJobs(t *testing.T) {
	h := newHarness(t, "file")
	c := h.client()
	c.bearer = h.token(auth.RoleOperator)
	// Queued jobs are cancelled immediately.
	j := decode[store.Job](t, c.do("POST", "/api/v1/backups", map[string]any{"policy": "nightly"}, ""))
	rec := c.do("POST", "/api/v1/jobs/"+j.ID+"/cancel", nil, "")
	expect(t, rec, 200)
	if decode[store.Job](t, rec).Status != store.JobCancelled {
		t.Fatal("queued job not cancelled")
	}
	// Running jobs are cancelled through their context.
	h.eng.block = make(chan struct{})
	j = decode[store.Job](t, c.do("POST", "/api/v1/backups", map[string]any{"policy": "nightly"}, ""))
	lj, _ := h.st.LeaseJob(context.Background(), h.s.instanceID, leaseDuration, h.s.now())
	done := make(chan struct{})
	go func() { h.s.execute(lj); close(done) }()
	deadline := time.Now().Add(10 * time.Second)
	for !h.eng.called("backup") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	expect(t, c.do("POST", "/api/v1/jobs/"+j.ID+"/cancel", nil, ""), 200)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("running job did not stop after cancel")
	}
	got, _ := h.st.GetJob(context.Background(), j.ID)
	if got.Status != store.JobCancelled {
		t.Fatalf("status %s, want cancelled", got.Status)
	}
}

func TestRestoreAuthorization(t *testing.T) {
	h := newHarness(t, "file")
	op, admin := h.client(), h.client()
	op.bearer, admin.bearer = h.token(auth.RoleOperator), h.token(auth.RoleAdmin)
	base := map[string]any{"destination": "local", "snapshotId": "snap-0001"}
	with := func(target map[string]any) map[string]any {
		m := map[string]any{"target": target}
		for k, v := range base {
			m[k] = v
		}
		return m
	}
	restoreDir := h.s.defaultRestoreDir()
	expect(t, op.do("POST", "/api/v1/restores", with(map[string]any{"type": "local"}), ""), 202)
	expect(t, op.do("POST", "/api/v1/restores", with(map[string]any{"type": "local", "path": filepath.Join(restoreDir, "x")}), ""), 202)
	expect(t, op.do("POST", "/api/v1/restores", with(map[string]any{"type": "local", "path": filepath.Join(restoreDir, "..", "escape")}), ""), 403)
	expect(t, op.do("POST", "/api/v1/restores", with(map[string]any{"type": "git", "url": "https://git.example.com/example-org/r.git"}), ""), 403)
	expect(t, admin.do("POST", "/api/v1/restores", with(map[string]any{"type": "git", "url": "https://git.example.com/example-org/r.git"}), ""), 202)
	expect(t, op.do("POST", "/api/v1/restores", with(map[string]any{"type": "provider", "source": "gh", "owner": "example-org"}), ""), 403)
	expect(t, op.do("POST", "/api/v1/restores", with(map[string]any{"type": "provider", "source": "gh", "owner": "example-sandbox"}), ""), 202)
	// Secret values are refused; only references are accepted.
	expect(t, admin.do("POST", "/api/v1/restores", with(map[string]any{"type": "git", "url": "https://git.example.com/x.git", "password": "hunter2-plaintext"}), ""), 400)
	expect(t, op.do("POST", "/api/v1/restores", map[string]any{"destination": "nope", "snapshotId": "x", "target": map[string]any{"type": "local"}}, ""), 404)

	h.runQueued()
	if !h.eng.called("restore") {
		t.Fatal("restore not executed")
	}
}

func TestSnapshotsAPI(t *testing.T) {
	h := newHarness(t, "file")
	admin := h.client()
	admin.bearer = h.token(auth.RoleAdmin)
	list := decode[struct {
		Items []model.SnapshotInfo `json:"items"`
	}](t, admin.do("GET", "/api/v1/destinations/local/snapshots", nil, ""))
	if len(list.Items) != 2 {
		t.Fatalf("got %d snapshots", len(list.Items))
	}
	expect(t, admin.do("GET", "/api/v1/destinations/local/snapshots/snap-0001", nil, ""), 200)
	expect(t, admin.do("GET", "/api/v1/destinations/nope/snapshots", nil, ""), 404)
	rec := admin.do("GET", "/api/v1/destinations/local/snapshots/snap-0001/file?path=README.md", nil, "")
	expect(t, rec, 200)
	if rec.Body.String() != "# widgets\n" {
		t.Fatalf("file body %q", rec.Body)
	}
	expect(t, admin.do("PUT", "/api/v1/destinations/local/snapshots/snap-0001/legal-hold", map[string]any{"on": true}, ""), 200)
	// Held snapshots cannot be deleted.
	expect(t, admin.do("DELETE", "/api/v1/destinations/local/snapshots/snap-0001", nil, ""), 409)
	expect(t, admin.do("DELETE", "/api/v1/destinations/local/snapshots/snap-0002", nil, ""), 204)
	sum := decode[struct {
		Items []store.DestinationSummary `json:"items"`
	}](t, admin.do("GET", "/api/v1/storage", nil, ""))
	if len(sum.Items) != 1 || sum.Items[0].Snapshots != 1 {
		t.Fatalf("storage summary %+v", sum.Items)
	}
}

func TestKeyExportRequiresReauth(t *testing.T) {
	h := newHarness(t, "file")
	h.user("example-admin", auth.RoleAdmin)
	c := h.client()
	c.login("example-admin")
	expect(t, c.do("POST", "/api/v1/destinations/local/keys/export", map[string]any{"password": "wrong password!"}, ""), 403)
	rec := c.do("POST", "/api/v1/destinations/local/keys/export", map[string]any{"password": testPassword}, "")
	expect(t, rec, 200)
	es, _ := h.st.ListAudit(context.Background(), 0, 50)
	found := false
	for _, e := range es {
		if e.Action == "keys.export" {
			found = true
			if strings.Contains(e.Details, "example-identity") {
				t.Fatal("identity leaked into audit log")
			}
		}
	}
	if !found {
		t.Fatal("export not audited")
	}
}

func TestConfigDatabaseMode(t *testing.T) {
	h := newHarness(t, "database")
	admin := h.client()
	admin.bearer = h.token(auth.RoleAdmin)
	view := decode[configView](t, admin.do("GET", "/api/v1/config", nil, ""))
	if view.Mode != "database" || view.Version != 1 || view.ReadOnly {
		t.Fatalf("view %+v", view)
	}
	// Invalid documents are rejected with problems.
	rec := admin.do("PUT", "/api/v1/config", map[string]any{"yaml": "version: 1\npolicies:\n  - name: broken\n    sources: [missing]\n"}, "")
	expect(t, rec, 422)
	newYAML := strings.Replace(view.YAML, "0 2 * * *", "0 3 * * *", 1)
	if newYAML == view.YAML {
		t.Fatalf("test setup: cron not found in\n%s", view.YAML)
	}
	rec = admin.do("PUT", "/api/v1/config", map[string]any{"yaml": newYAML, "comment": "move to 3am"}, "")
	expect(t, rec, 200)
	if v := decode[store.ConfigVersion](t, rec); v.ID != 2 {
		t.Fatalf("saved version %d", v.ID)
	}
	if h.s.current().version != 2 {
		t.Fatal("new version not active")
	}
	vs := decode[struct {
		Items []store.ConfigVersion `json:"items"`
	}](t, admin.do("GET", "/api/v1/config/versions", nil, ""))
	if len(vs.Items) != 2 {
		t.Fatalf("versions %d", len(vs.Items))
	}
	diff := decode[struct {
		Items []diffLine `json:"items"`
	}](t, admin.do("GET", "/api/v1/config/diff?from=1&to=2", nil, ""))
	var adds int
	for _, l := range diff.Items {
		if l.Op == "+" {
			adds++
		}
	}
	if adds == 0 {
		t.Fatal("diff shows no change")
	}
	expect(t, admin.do("POST", "/api/v1/config/versions/1/activate", nil, ""), 200)
	if h.s.current().version != 1 {
		t.Fatal("rollback not active")
	}
	// Section API: add a destination, then remove it.
	dest := map[string]any{"name": "extra", "format": "bundle", "storage": map[string]any{"type": "filesystem", "filesystem": map[string]any{"path": filepath.ToSlash(t.TempDir())}}, "encryption": map[string]any{"mode": "none"}}
	expect(t, admin.do("PUT", "/api/v1/destinations/extra", dest, ""), 200)
	expect(t, admin.do("GET", "/api/v1/destinations/extra", nil, ""), 200)
	expect(t, admin.do("DELETE", "/api/v1/destinations/extra", nil, ""), 200)
	expect(t, admin.do("GET", "/api/v1/destinations/extra", nil, ""), 404)
	// Removing a destination a policy still uses is invalid.
	expect(t, admin.do("DELETE", "/api/v1/destinations/local", nil, ""), 422)
	// Validation endpoint.
	res := decode[struct {
		Valid    bool     `json:"valid"`
		Problems []string `json:"problems"`
	}](t, admin.do("POST", "/api/v1/config/validate", map[string]any{"yaml": "version: 1\nbogus: true\n"}, ""))
	if res.Valid || len(res.Problems) == 0 {
		t.Fatal("invalid config validated")
	}
}

func TestConfigFileModeReadOnly(t *testing.T) {
	h := newHarness(t, "file")
	admin := h.client()
	admin.bearer = h.token(auth.RoleAdmin)
	view := decode[configView](t, admin.do("GET", "/api/v1/config", nil, ""))
	if !view.ReadOnly || view.Mode != "file" {
		t.Fatalf("view %+v", view)
	}
	rec := admin.do("PUT", "/api/v1/config", map[string]any{"yaml": view.YAML}, "")
	expect(t, rec, 409)
	expect(t, admin.do("PUT", "/api/v1/policies/nightly", map[string]any{"name": "nightly"}, ""), 409)
}

func TestConfigNeverExpandsEnvOrShowsSecrets(t *testing.T) {
	t.Setenv("BILGE_PUMP_TEST_LEAKY", "super-secret-value-123456")
	h := newHarness(t, "database")
	admin := h.client()
	admin.bearer = h.token(auth.RoleAdmin)
	view := decode[configView](t, admin.do("GET", "/api/v1/config", nil, ""))
	yml := strings.Replace(view.YAML, "example-org", "${BILGE_PUMP_TEST_LEAKY}", 1)
	if yml == view.YAML {
		t.Fatal("test setup: organization not found in config YAML")
	}
	expect(t, admin.do("PUT", "/api/v1/config", map[string]any{"yaml": yml}, ""), 200)
	rec := admin.do("GET", "/api/v1/config", nil, "")
	if strings.Contains(rec.Body.String(), "super-secret-value-123456") {
		t.Fatal("environment variable expanded into the config view")
	}
}

func TestAuditChainAPI(t *testing.T) {
	h := newHarness(t, "file")
	admin := h.client()
	admin.bearer = h.token(auth.RoleAdmin)
	expect(t, admin.do("POST", "/api/v1/backups", map[string]any{"policy": "nightly"}, ""), 202)
	res := decode[auditVerifyResult](t, admin.do("GET", "/api/v1/audit/verify", nil, ""))
	if !res.Intact || res.Checked == 0 {
		t.Fatalf("verify %+v", res)
	}
	rec := admin.do("GET", "/api/v1/audit/export", nil, "")
	expect(t, rec, 200)
	lines := strings.Split(strings.TrimSpace(rec.Body.String()), "\n")
	if int64(len(lines)) < res.Checked {
		t.Fatalf("export has %d lines, chain has %d", len(lines), res.Checked)
	}
	for _, l := range lines {
		var e store.AuditEntry
		if err := json.Unmarshal([]byte(l), &e); err != nil || e.Hash == "" {
			t.Fatalf("bad JSONL line %q", l)
		}
	}
}

func TestPagination(t *testing.T) {
	h := newHarness(t, "file")
	c := h.client()
	c.bearer = h.token(auth.RoleOperator)
	for i := 0; i < 5; i++ {
		expect(t, c.do("POST", "/api/v1/backups", map[string]any{"policy": "nightly"}, ""), 202)
	}
	seen := map[string]bool{}
	cursor := ""
	pages := 0
	for {
		p := "/api/v1/jobs?limit=2"
		if cursor != "" {
			p += "&cursor=" + url.QueryEscape(cursor)
		}
		page := decode[struct {
			Items      []store.Job `json:"items"`
			NextCursor string      `json:"nextCursor"`
		}](t, c.do("GET", p, nil, ""))
		pages++
		for _, j := range page.Items {
			if seen[j.ID] {
				t.Fatalf("duplicate %s", j.ID)
			}
			seen[j.ID] = true
		}
		if page.NextCursor == "" || pages > 10 {
			break
		}
		cursor = page.NextCursor
	}
	if len(seen) != 5 || pages != 3 {
		t.Fatalf("saw %d jobs in %d pages", len(seen), pages)
	}
	expect(t, c.do("GET", "/api/v1/jobs?cursor=bm90LWEtY3Vyc29y", nil, ""), 400)
}

func TestErrorEnvelope(t *testing.T) {
	h := newHarness(t, "file")
	c := h.client()
	c.bearer = h.token(auth.RoleOperator)
	rec := c.do("POST", "/api/v1/backups", `{"policy":"nightly","unknown":1}`, "application/json")
	expect(t, rec, 400)
	env := decode[struct {
		Error struct {
			Code      string `json:"code"`
			Message   string `json:"message"`
			RequestID string `json:"requestId"`
		} `json:"error"`
	}](t, rec)
	if env.Error.Code == "" || env.Error.Message == "" || env.Error.RequestID == "" {
		t.Fatalf("envelope %+v", env)
	}
	expect(t, c.do("POST", "/api/v1/backups", map[string]any{"policy": "nope"}, ""), 404)
	big := `{"policy":"` + strings.Repeat("a", 2<<20) + `"}`
	expect(t, c.do("POST", "/api/v1/backups", big, "application/json"), 413)
}

func TestScheduledEnqueueIsIdempotent(t *testing.T) {
	h := newHarness(t, "file")
	ctx := context.Background()
	req := engine.BackupRequest{Policy: "nightly", Trigger: engine.TriggerSchedule}
	h.s.enqueueScheduled(ctx, "backup:nightly", store.JobBackup, "nightly", req)
	h.s.enqueueScheduled(ctx, "backup:nightly", store.JobBackup, "nightly", req)
	js, err := h.st.ListJobs(ctx, store.JobFilter{Type: store.JobBackup, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(js) != 1 {
		t.Fatalf("scheduled run enqueued %d times", len(js))
	}
	es := h.s.sched.Entries()
	if len(es) == 0 {
		t.Fatal("no schedule registered")
	}
}

func TestOpenAPICoversEveryRoute(t *testing.T) {
	h := newHarness(t, "file")
	var doc struct {
		OpenAPI string                                `json:"openapi"`
		Paths   map[string]map[string]json.RawMessage `json:"paths"`
	}
	rec := h.client().do("GET", "/api/v1/openapi.json", nil, "")
	expect(t, rec, 200)
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(doc.OpenAPI, "3.1") {
		t.Fatalf("openapi version %q", doc.OpenAPI)
	}
	routes := map[string]bool{}
	for _, r := range h.s.apiRoutes() {
		key := strings.ToLower(r.Method) + " " + r.Pattern
		routes[key] = true
		ops, ok := doc.Paths[r.Pattern]
		if !ok {
			t.Errorf("path %s missing from OpenAPI document", r.Pattern)
			continue
		}
		if _, ok := ops[strings.ToLower(r.Method)]; !ok {
			t.Errorf("%s %s missing from OpenAPI document", r.Method, r.Pattern)
		}
	}
	extra := map[string]bool{"/api/v1/openapi.json": true, "/api/v1/openapi.yaml": true, "/api/v1/auth/oidc/login": true, "/api/v1/auth/oidc/callback": true}
	for p, ops := range doc.Paths {
		if extra[p] {
			continue
		}
		for m := range ops {
			if m == "parameters" {
				continue
			}
			if !routes[m+" "+p] {
				t.Errorf("OpenAPI documents %s %s, which is not routed", m, p)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Console pages
// ---------------------------------------------------------------------------

func TestConsolePagesRender(t *testing.T) {
	h := newHarness(t, "database")
	h.user("example-admin", auth.RoleAdmin)
	c := h.client()

	// Unauthenticated pages redirect to sign-in.
	rec := c.do("GET", "/runs", nil, "")
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/login?next=") {
		t.Fatalf("unauthenticated: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	// Form sign-in.
	rec = c.do("POST", "/login", url.Values{"username": {"example-admin"}, "password": {"wrong password!"}}, "")
	expect(t, rec, 401)
	rec = c.do("POST", "/login", url.Values{"username": {"example-admin"}, "password": {testPassword}, "next": {"/runs"}}, "")
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/runs" {
		t.Fatalf("login: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	// Open redirects are refused.
	if safeNext("//evil.example.net") != "/" || safeNext("https://evil.example.net") != "/" {
		t.Fatal("open redirect")
	}

	// Seed data: a finished backup, a verification and cached snapshots.
	tc := h.client()
	tc.bearer = h.token(auth.RoleAdmin)
	j := decode[store.Job](t, tc.do("POST", "/api/v1/backups", map[string]any{"policy": "nightly"}, ""))
	expect(t, tc.do("POST", "/api/v1/verifications", map[string]any{"deep": true}, ""), 202)
	expect(t, tc.do("POST", "/api/v1/drills", map[string]any{"policy": "nightly"}, ""), 202)
	expect(t, tc.do("POST", "/api/v1/prunes", map[string]any{"policy": "nightly", "dryRun": true}, ""), 202)
	expect(t, tc.do("POST", "/api/v1/restores", map[string]any{"destination": "local", "snapshotId": "snap-0001", "target": map[string]any{"type": "local"}}, ""), 202)
	h.runQueued()
	expect(t, tc.do("GET", "/api/v1/destinations/local/snapshots?refresh=true", nil, ""), 200)
	jobs, _ := h.st.ListJobs(context.Background(), store.JobFilter{Limit: 20})

	pages := []string{
		"/", "/runs", "/runs?type=backup&status=success", "/runs/" + j.ID, "/backup", "/backup?policy=nightly",
		"/snapshots", "/snapshots/local", "/snapshots/local?unit=github/gh/example-org/widgets", "/snapshots/local/snap-0001",
		"/restore", "/restore?step=2&dest=local", "/restore?step=2&dest=local&unit=github/gh/example-org/widgets",
		"/restore?step=3&dest=local&unit=github/gh/example-org/widgets&snapshot=snap-0001",
		"/restore?step=4&dest=local&unit=github/gh/example-org/widgets&snapshot=snap-0001&ttype=local",
		"/restore?step=5&dest=local&unit=github/gh/example-org/widgets&snapshot=snap-0001&ttype=git&url=https://git.example.com/x.git",
		"/verify", "/config", "/config/versions/1", "/config/diff?from=1&to=active",
		"/config/new", "/config/new?kind=source", "/config/new?kind=destination", "/config/new?kind=policy", "/config/new?kind=notification",
		"/keys", "/admin/users", "/tokens", "/tokens?all=1", "/audit", "/audit/verify", "/doctor", "/about", "/password",
	}
	for _, jb := range jobs {
		pages = append(pages, "/runs/"+jb.ID)
	}
	// The review step summarizes the request in words.
	review := c.do("GET", "/restore?step=5&dest=local&unit=github/gh/example-org/widgets&snapshot=snap-0001&ttype=provider&source=gh&owner=example-sandbox&name=widgets&create=1&commitrefs=1", nil, "").Body.String()
	for _, want := range []string{"example-sandbox/widgets", "created if missing", "commit references to other repositories allowed", "quiet (no assignments"} {
		if !strings.Contains(review, want) {
			t.Errorf("restore review missing %q", want)
		}
	}
	for _, p := range pages {
		rec := c.do("GET", p, nil, "")
		if rec.Code != 200 {
			t.Errorf("GET %s: %d\n%s", p, rec.Code, rec.Body)
			continue
		}
		if rec.Header().Get("Content-Security-Policy") == "" {
			t.Errorf("GET %s: no CSP", p)
		}
		body := rec.Body.String()
		if !strings.Contains(body, "</html>") {
			t.Errorf("GET %s: truncated page", p)
		}
		if strings.Contains(body, "style=\"") || strings.Contains(body, "<script>") || strings.Contains(body, " onclick=") {
			t.Errorf("GET %s: inline script or style violates CSP", p)
		}
	}
	expect(t, c.do("GET", "/nope", nil, ""), 404)

	// A pasted secret (not a reference) in a wizard credential field is
	// dropped from the URL and never rendered back.
	for _, v := range []string{"ghp_example0000000000000000000000000000", "plain:example-secret"} {
		rec := c.do("GET", "/restore?step=4&dest=local&unit=github/gh/example-org/widgets&snapshot=snap-0001&ttype=git&url=https://git.example.com/x.git&password="+url.QueryEscape(v), nil, "")
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("wizard with a literal secret: %d, want 303", rec.Code)
		}
		loc := rec.Header().Get("Location")
		if strings.Contains(loc, "password") || strings.Contains(loc, "example") && strings.Contains(loc, v) {
			t.Fatalf("secret kept in redirect: %s", loc)
		}
		page := c.do("GET", loc, nil, "")
		if page.Code != 200 || strings.Contains(page.Body.String(), v) || !strings.Contains(page.Body.String(), "never the secret itself") {
			t.Fatalf("after redirect: %d, secret echoed or no error", page.Code)
		}
	}
	expect(t, c.do("GET", "/restore?step=4&dest=local&unit=github/gh/example-org/widgets&snapshot=snap-0001&ttype=git&url=https://git.example.com/x.git&password=env:RESTORE_TOKEN", nil, ""), 200)

	// A few POST flows through the console.
	csrf := sessionCSRF(t, h, c)
	rec = c.do("POST", "/config/new", url.Values{"csrf": {csrf}, "kind": {"notification"}, "name": {"ops-hook"}, "ntype": {"webhook"}, "url": {"https://hooks.example.com/bilge-pump"}, "hmacSecret": {"env:HOOK_SECRET"}}, "")
	expect(t, rec, 200)
	if !strings.Contains(rec.Body.String(), "ops-hook") {
		t.Error("snippet not rendered")
	}
	rec = c.do("POST", "/config/new", url.Values{"csrf": {csrf}, "kind": {"notification"}, "name": {"ops-hook"}, "ntype": {"webhook"}, "url": {"https://hooks.example.com/bilge-pump"}, "hmacSecret": {"plain:oops"}}, "")
	expect(t, rec, 400)
	rec = c.do("POST", "/config/new", url.Values{"csrf": {csrf}, "kind": {"notification"}, "name": {"ops-hook"}, "ntype": {"webhook"}, "url": {"https://hooks.example.com/bilge-pump"}, "apply": {"1"}}, "")
	expect(t, rec, http.StatusSeeOther)
	if _, ok := h.s.current().cfg.Notifier("ops-hook"); !ok {
		t.Error("notification not added to the active configuration")
	}
	rec = c.do("POST", "/tokens", url.Values{"csrf": {csrf}, "name": {"console"}, "role": {"viewer"}, "expiresInDays": {"7"}}, "")
	expect(t, rec, 201)
	if !strings.Contains(rec.Body.String(), "bilge_pump_") {
		t.Error("new token not shown once")
	}
	rec = c.do("POST", "/restore", url.Values{"csrf": {csrf}, "dest": {"local"}, "snapshot": {"snap-0001"}, "unit": {"github/gh/example-org/widgets"}, "ttype": {"local"}}, "")
	expect(t, rec, http.StatusSeeOther)
	rec = c.do("POST", "/logout", url.Values{"csrf": {csrf}}, "")
	expect(t, rec, http.StatusSeeOther)
	rec = c.do("GET", "/", nil, "")
	expect(t, rec, http.StatusSeeOther)
}

func TestConsoleViewerCannotMutate(t *testing.T) {
	h := newHarness(t, "database")
	h.user("example-viewer", auth.RoleViewer)
	c := h.client()
	expect(t, c.do("POST", "/login", url.Values{"username": {"example-viewer"}, "password": {testPassword}}, ""), http.StatusSeeOther)
	csrf := sessionCSRF(t, h, c)
	expect(t, c.do("GET", "/admin/users", nil, ""), 403)
	expect(t, c.do("GET", "/restore", nil, ""), 403)
	expect(t, c.do("POST", "/backup", url.Values{"csrf": {csrf}, "policy": {"nightly"}}, ""), 403)
	expect(t, c.do("POST", "/config", url.Values{"csrf": {csrf}, "yaml": {"version: 1\n"}}, ""), 403)
	rec := c.do("GET", "/", nil, "")
	expect(t, rec, 200)
	if strings.Contains(rec.Body.String(), `href="/admin/users"`) {
		t.Error("viewer sees admin navigation")
	}
}

func sessionCSRF(t *testing.T, h *harness, c *client) string {
	t.Helper()
	rec := c.do("GET", "/api/v1/auth/me", nil, "")
	expect(t, rec, 200)
	return decode[meResponse](t, rec).CSRF
}

type sseFrame struct{ id, event, data string }

func parseSSE(s string) []sseFrame {
	var out []sseFrame
	for _, block := range strings.Split(s, "\n\n") {
		var f sseFrame
		for _, line := range strings.Split(block, "\n") {
			switch {
			case strings.HasPrefix(line, "id: "):
				f.id = strings.TrimPrefix(line, "id: ")
			case strings.HasPrefix(line, "event: "):
				f.event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				f.data = strings.TrimPrefix(line, "data: ")
			}
		}
		if f.event != "" {
			out = append(out, f)
		}
	}
	return out
}

func TestRunWorkersAndGracefulShutdown(t *testing.T) {
	h := newHarness(t, "file", func(cfg *config.Config) { cfg.Server.Listen = "127.0.0.1:0" })
	c := h.client()
	c.bearer = h.token(auth.RoleOperator)
	j := decode[store.Job](t, c.do("POST", "/api/v1/backups", map[string]any{"policy": "nightly"}, ""))

	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- h.s.Run(ctx) }()
	deadline := time.Now().Add(20 * time.Second)
	for {
		got, err := h.st.GetJob(context.Background(), j.ID)
		if err == nil && store.Finished(got.Status) {
			if got.Status != store.JobSuccess {
				t.Fatalf("job finished as %s: %s", got.Status, got.Error)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("worker did not run the queued job")
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-errc:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("Run did not shut down")
	}
}
