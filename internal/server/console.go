package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/engine"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/redact"
	"github.com/bogware/bilge-pump/internal/server/auth"
	"github.com/bogware/bilge-pump/internal/server/store"
	"github.com/bogware/bilge-pump/internal/server/web"
	"github.com/bogware/bilge-pump/internal/version"
)

// pageSet holds one parsed template set per page (layout + page).
type pageSet struct {
	t map[string]*template.Template
}

var templateFuncs = template.FuncMap{
	"iso": func(t time.Time) string {
		if t.IsZero() {
			return ""
		}
		return t.UTC().Format(time.RFC3339)
	},
	"when": func(t time.Time) string {
		if t.IsZero() {
			return "—"
		}
		return t.UTC().Format("2006-01-02 15:04:05 UTC")
	},
	"ago": func(t time.Time) string {
		if t.IsZero() {
			return "never"
		}
		d := time.Since(t)
		switch {
		case d < 0:
			return "in " + humanDuration(-d)
		case d < time.Minute:
			return "just now"
		default:
			return humanDuration(d) + " ago"
		}
	},
	"until": func(t time.Time) string {
		if t.IsZero() {
			return "—"
		}
		return "in " + humanDuration(time.Until(t))
	},
	"bytes":    humanBytes,
	"secs":     func(f float64) string { return humanDuration(time.Duration(f * float64(time.Second))) },
	"short":    shortID,
	"unitname": model.DisplayKey,
	"yesno": func(b bool) string {
		if b {
			return "yes"
		}
		return "no"
	},
	"json": func(v any) string {
		b, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			return ""
		}
		return redact.String(string(b))
	},
	"prettyjson": func(s string) string {
		var buf bytes.Buffer
		if json.Indent(&buf, []byte(s), "", "  ") != nil {
			return redact.String(s)
		}
		return redact.String(buf.String())
	},
	"join":     strings.Join,
	"split":    strings.Fields,
	"upper":    strings.ToUpper,
	"contains": func(list []string, v string) bool { return contains(list, v) },
	"has":      func(set map[string]bool, k string) bool { return set[k] },
	"eq2":      func(a, b any) bool { return fmt.Sprint(a) == fmt.Sprint(b) },
	"add":      func(a, b int) int { return a + b },
	"status": func(s any) string {
		v := strings.ToLower(fmt.Sprint(s))
		switch v {
		case "success", "ok", "passed", "true":
			return "success"
		case "partial", "warn", "queued", "skipped", "pending":
			return "warn"
		case "failed", "fail", "cancelled", "false", "error":
			return "failed"
		case "running":
			return "running"
		}
		return "neutral"
	},
	"redact": redact.String,
	"deref": func(b *bool) string {
		if b == nil {
			return "—"
		}
		if *b {
			return "yes"
		}
		return "no"
	},
}

func humanDuration(d time.Duration) string {
	switch {
	case d < time.Second:
		return fmt.Sprintf("%dms", d.Milliseconds())
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm %ds", int(d.Minutes()), int(d.Seconds())%60)
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60)
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func loadPages() (*pageSet, error) {
	tfs := web.Templates()
	names, err := fs.Glob(tfs, "templates/*.html")
	if err != nil {
		return nil, err
	}
	ps := &pageSet{t: map[string]*template.Template{}}
	for _, n := range names {
		base := strings.TrimSuffix(strings.TrimPrefix(n, "templates/"), ".html")
		if base == "layout" {
			continue
		}
		t, err := template.New("layout.html").Funcs(templateFuncs).ParseFS(tfs, "templates/layout.html", n)
		if err != nil {
			return nil, fmt.Errorf("parsing template %s: %w", n, err)
		}
		ps.t[base] = t
	}
	return ps, nil
}

// pageData is passed to every template.
type pageData struct {
	Title      string
	Nav        string
	P          *principal
	CSRF       string
	Flash      string
	FlashKind  string
	Mode       string
	Version    string
	LocalAuth  bool
	OIDC       bool
	IsAdmin    bool
	IsOperator bool
	Next       string
	D          map[string]any
}

const flashCookie = "bilge_pump_flash"

func (s *Server) flash(w http.ResponseWriter, r *http.Request, kind, msg string) {
	//nolint:gosec // G124: Secure follows the request scheme (secureCookies); HttpOnly and SameSite are always set
	http.SetCookie(w, &http.Cookie{Name: flashCookie, Value: url.QueryEscape(kind + "|" + msg), Path: "/", MaxAge: 60, HttpOnly: true, Secure: s.secureCookies(r), SameSite: http.SameSiteLaxMode})
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, name string, status int, title, nav string, d map[string]any) {
	p := principalFrom(r.Context())
	pd := pageData{Title: title, Nav: nav, P: p, Mode: s.ConfigMode(), Version: version.Get().Version,
		LocalAuth: s.localAuthEnabled(), OIDC: s.bootstrap.Server.Auth.OIDC != nil, D: d}
	if p != nil {
		if p.Session != nil {
			pd.CSRF = p.Session.CSRF
		}
		pd.IsAdmin = auth.Allows(p.Role, auth.RoleAdmin)
		pd.IsOperator = auth.Allows(p.Role, auth.RoleOperator)
	}
	if c, err := r.Cookie(flashCookie); err == nil {
		if v, err := url.QueryUnescape(c.Value); err == nil {
			pd.FlashKind, pd.Flash, _ = strings.Cut(v, "|")
		}
		//nolint:gosec // G124: Secure follows the request scheme (secureCookies); HttpOnly and SameSite are always set
		http.SetCookie(w, &http.Cookie{Name: flashCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: s.secureCookies(r), SameSite: http.SameSiteLaxMode})
	}
	if d == nil {
		pd.D = map[string]any{}
	}
	t, ok := s.pages.t[name]
	if !ok {
		http.Error(w, "template not found", http.StatusInternalServerError)
		return
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "layout", pd); err != nil {
		s.log.Error("rendering page", "page", name, "error", err)
		http.Error(w, "internal error rendering page", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

func (s *Server) renderError(w http.ResponseWriter, r *http.Request, err error) {
	var ae *apiError
	switch {
	case errors.As(err, &ae):
	case errors.Is(err, store.ErrNotFound):
		ae = errNotFound("page")
	default:
		ae = &apiError{Status: http.StatusInternalServerError, Code: "internal", Message: redact.Error(err)}
	}
	s.render(w, r, "error", ae.Status, "Error", "", map[string]any{"Status": ae.Status, "Code": ae.Code, "Message": ae.Message})
}

// renderAuthError is used by auth flows that may be browser or API driven.
func (s *Server) renderAuthError(w http.ResponseWriter, r *http.Request, err error) {
	if strings.Contains(r.Header.Get("Accept"), "application/json") {
		writeError(w, err)
		return
	}
	s.renderError(w, r, err)
}

type pageHandler func(w http.ResponseWriter, r *http.Request, p *principal) error

// page wraps a console handler with authentication, role and CSRF checks.
func (s *Server) page(role string, allowPw bool, h pageHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p := principalFrom(r.Context())
		if p == nil {
			if r.Method == http.MethodGet {
				http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
				return
			}
			s.renderError(w, r, errUnauthorized)
			return
		}
		if p.User.MustChangePassword && !allowPw {
			http.Redirect(w, r, "/password", http.StatusSeeOther)
			return
		}
		if !auth.Allows(p.Role, role) {
			s.renderError(w, r, errForbidden)
			return
		}
		if r.Method == http.MethodPost {
			if err := r.ParseForm(); err != nil {
				s.renderError(w, r, errBadRequest("invalid form"))
				return
			}
			if !checkCSRF(r, p) {
				s.renderError(w, r, errCSRF)
				return
			}
		}
		if err := h(w, r, p); err != nil {
			s.renderError(w, r, err)
		}
	}
}

func (s *Server) webRoutes(mux *http.ServeMux) {
	V, O, A := auth.RoleViewer, auth.RoleOperator, auth.RoleAdmin
	mux.HandleFunc("GET /{$}", s.page(V, false, s.webDashboard))
	mux.HandleFunc("GET /login", s.webLoginForm)
	mux.HandleFunc("POST /login", s.webLogin)
	mux.HandleFunc("POST /logout", s.page(V, true, s.webLogout))
	mux.HandleFunc("GET /password", s.page(V, true, s.webPasswordForm))
	mux.HandleFunc("POST /password", s.page(V, true, s.webPassword))
	mux.HandleFunc("GET /runs", s.page(V, false, s.webRuns))
	mux.HandleFunc("GET /runs/{id}", s.page(V, false, s.webRun))
	mux.HandleFunc("POST /runs/{id}/cancel", s.page(O, false, s.webRunCancel))
	mux.HandleFunc("GET /backup", s.page(O, false, s.webBackupForm))
	mux.HandleFunc("POST /backup", s.page(O, false, s.webBackup))
	mux.HandleFunc("GET /snapshots", s.page(V, false, s.webSnapshots))
	mux.HandleFunc("GET /snapshots/{dest}", s.page(V, false, s.webDestination))
	mux.HandleFunc("POST /snapshots/{dest}/refresh", s.page(O, false, s.webSnapshotsRefresh))
	mux.HandleFunc("GET /snapshots/{dest}/{id}", s.page(V, false, s.webSnapshot))
	mux.HandleFunc("POST /snapshots/{dest}/{id}/hold", s.page(A, false, s.webSnapshotHold))
	mux.HandleFunc("POST /snapshots/{dest}/{id}/forget", s.page(A, false, s.webSnapshotForget))
	mux.HandleFunc("GET /restore", s.page(O, false, s.webRestoreWizard))
	mux.HandleFunc("POST /restore", s.page(O, false, s.webRestore))
	mux.HandleFunc("GET /verify", s.page(V, false, s.webVerifyPage))
	mux.HandleFunc("POST /verify", s.page(O, false, s.webVerify))
	mux.HandleFunc("POST /drill", s.page(O, false, s.webDrill))
	mux.HandleFunc("POST /prune", s.page(O, false, s.webPrune))
	mux.HandleFunc("GET /config", s.page(V, false, s.webConfig))
	mux.HandleFunc("POST /config", s.page(A, false, s.webConfigSave))
	mux.HandleFunc("POST /config/validate", s.page(O, false, s.webConfigValidate))
	mux.HandleFunc("GET /config/versions/{id}", s.page(V, false, s.webConfigVersion))
	mux.HandleFunc("POST /config/versions/{id}/activate", s.page(A, false, s.webConfigActivate))
	mux.HandleFunc("GET /config/diff", s.page(V, false, s.webConfigDiff))
	mux.HandleFunc("GET /config/new", s.page(V, false, s.webConfigNew))
	mux.HandleFunc("POST /config/new", s.page(V, false, s.webConfigNewSubmit))
	mux.HandleFunc("GET /keys", s.page(O, false, s.webKeys))
	mux.HandleFunc("POST /keys/{dest}/rotate", s.page(A, false, s.webKeysRotate))
	mux.HandleFunc("POST /keys/{dest}/export", s.page(A, false, s.webKeysExport))
	mux.HandleFunc("GET /admin/users", s.page(A, false, s.webUsers))
	mux.HandleFunc("POST /admin/users", s.page(A, false, s.webUserCreate))
	mux.HandleFunc("POST /admin/users/{id}", s.page(A, false, s.webUserAction))
	mux.HandleFunc("GET /tokens", s.page(V, false, s.webTokens))
	mux.HandleFunc("POST /tokens", s.page(V, false, s.webTokenCreate))
	mux.HandleFunc("POST /tokens/{id}/delete", s.page(V, false, s.webTokenDelete))
	mux.HandleFunc("GET /audit", s.page(A, false, s.webAudit))
	mux.HandleFunc("GET /audit/verify", s.page(A, false, s.webAuditVerify))
	mux.HandleFunc("GET /doctor", s.page(O, false, s.webDoctor))
	mux.HandleFunc("GET /about", s.page(V, false, s.webAbout))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { s.renderError(w, r, errNotFound("page")) })
}

// ---------------------------------------------------------------------------
// Auth pages
// ---------------------------------------------------------------------------

func (s *Server) webLoginForm(w http.ResponseWriter, r *http.Request) {
	if principalFrom(r.Context()) != nil {
		http.Redirect(w, r, safeNext(r.URL.Query().Get("next")), http.StatusSeeOther) //nolint:gosec // G710: safeNext allows local paths only
		return
	}
	s.render(w, r, "login", http.StatusOK, "Sign in", "", map[string]any{"Next": safeNext(r.URL.Query().Get("next"))})
}

func (s *Server) webLogin(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.renderError(w, r, errBadRequest("invalid form"))
		return
	}
	next := safeNext(r.PostFormValue("next"))
	u, err := s.loginLocal(r.Context(), r.PostFormValue("username"), r.PostFormValue("password"), s.clientIP(r))
	if err != nil {
		msg := "Sign in failed."
		var ae *apiError
		if errors.As(err, &ae) {
			msg = ae.Message
		}
		s.render(w, r, "login", http.StatusUnauthorized, "Sign in", "", map[string]any{"Next": next, "Error": msg, "Username": r.PostFormValue("username")})
		return
	}
	if _, err := s.startSession(w, r, u, "local"); err != nil {
		s.renderError(w, r, err)
		return
	}
	if u.MustChangePassword {
		next = "/password"
	}
	http.Redirect(w, r, next, http.StatusSeeOther) //nolint:gosec // G710: next passed through safeNext
}

func (s *Server) webLogout(w http.ResponseWriter, r *http.Request, p *principal) error {
	s.endSession(w, r, p)
	s.audit(r.Context(), p.Name(), "auth.logout", p.User.Username, nil, s.clientIP(r))
	http.Redirect(w, r, "/login", http.StatusSeeOther)
	return nil
}

func (s *Server) webPasswordForm(w http.ResponseWriter, r *http.Request, p *principal) error {
	s.render(w, r, "password", http.StatusOK, "Change password", "", map[string]any{"Required": p.User.MustChangePassword, "Local": p.User.Local(), "MinLength": auth.MinPasswordLength})
	return nil
}

func (s *Server) webPassword(w http.ResponseWriter, r *http.Request, p *principal) error {
	if r.PostFormValue("new") != r.PostFormValue("confirm") {
		s.render(w, r, "password", http.StatusBadRequest, "Change password", "", map[string]any{"Required": p.User.MustChangePassword, "Local": true, "Error": "The new passwords do not match.", "MinLength": auth.MinPasswordLength})
		return nil
	}
	if err := s.changePassword(r.Context(), p.User, r.PostFormValue("current"), r.PostFormValue("new"), p.sessionID(), s.clientIP(r)); err != nil {
		var ae *apiError
		msg := redact.Error(err)
		if errors.As(err, &ae) {
			msg = ae.Message
		}
		s.render(w, r, "password", http.StatusBadRequest, "Change password", "", map[string]any{"Required": p.User.MustChangePassword, "Local": true, "Error": msg, "MinLength": auth.MinPasswordLength})
		return nil
	}
	s.flash(w, r, "ok", "Password changed.")
	http.Redirect(w, r, "/", http.StatusSeeOther)
	return nil
}

// ---------------------------------------------------------------------------
// Dashboard & runs
// ---------------------------------------------------------------------------

type policyRow struct {
	Policy    config.Policy
	LastRun   *store.Job
	LastDrill *store.Job
	Next      time.Time
}

func (s *Server) webDashboard(w http.ResponseWriter, r *http.Request, _ *principal) error {
	ctx := r.Context()
	rt := s.current()
	latest, err := s.store.LatestJobs(ctx, store.JobBackup)
	if err != nil {
		return err
	}
	drills, _ := s.store.LatestJobs(ctx, store.JobDrill)
	byPolicy := map[string]store.Job{}
	for _, j := range latest {
		byPolicy[j.Policy] = j
	}
	drillBy := map[string]store.Job{}
	for _, j := range drills {
		drillBy[j.Policy] = j
	}
	next := map[string]time.Time{}
	for _, e := range s.sched.Entries() {
		next[e.Name] = e.Next
	}
	var rows []policyRow
	var failing []engine.UnitResult
	healthy, total := 0, 0
	for _, p := range rt.cfg.Policies {
		row := policyRow{Policy: p, Next: next["backup:"+p.Name]}
		total++ // a policy that never ran is not healthy yet
		if j, ok := byPolicy[p.Name]; ok {
			j := j
			row.LastRun = &j
			if j.Status == store.JobSuccess {
				healthy++
			}
			if j.Result != "" {
				var res engine.RunResult
				if json.Unmarshal([]byte(j.Result), &res) == nil {
					for _, u := range res.Units {
						if u.Status == engine.StatusFailed && len(failing) < 25 {
							failing = append(failing, u)
						}
					}
				}
			}
		}
		if j, ok := drillBy[p.Name]; ok {
			j := j
			row.LastDrill = &j
		}
		rows = append(rows, row)
	}
	recent, _ := s.store.ListJobs(ctx, store.JobFilter{Limit: 10})
	running, _ := s.store.ListJobs(ctx, store.JobFilter{Status: store.JobRunning, Limit: 100})
	queued, _ := s.store.ListJobs(ctx, store.JobFilter{Status: store.JobQueued, Limit: 100})
	storage, _ := s.store.SnapshotSummary(ctx)
	var totalBytes int64
	var totalSnaps int
	for _, d := range storage {
		totalBytes += d.Bytes
		totalSnaps += d.Snapshots
	}
	d := map[string]any{
		"Policies": rows, "Failing": failing, "Recent": recent, "Running": len(running), "Queued": len(queued),
		"Storage": storage, "TotalBytes": totalBytes, "TotalSnapshots": totalSnaps, "Healthy": healthy, "Total": total,
		"Schedules": s.sched.Entries(),
	}
	if rt.engErr != nil {
		d["EngineError"] = redact.Error(rt.engErr)
	}
	s.render(w, r, "dashboard", http.StatusOK, "Dashboard", "dashboard", d)
	return nil
}

func (s *Server) webRuns(w http.ResponseWriter, r *http.Request, _ *principal) error {
	jobs, next, err := s.listJobs(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	nextURL := ""
	if next != "" {
		v := url.Values{}
		for _, k := range []string{"type", "policy", "status"} {
			if q.Get(k) != "" {
				v.Set(k, q.Get(k))
			}
		}
		v.Set("cursor", next)
		nextURL = "/runs?" + v.Encode()
	}
	s.render(w, r, "runs", http.StatusOK, "Runs", "runs", map[string]any{
		"Jobs": jobs, "Next": nextURL, "Type": q.Get("type"), "Policy": q.Get("policy"), "Status": q.Get("status"),
		"Policies": s.current().cfg.Policies,
	})
	return nil
}

func (s *Server) webRun(w http.ResponseWriter, r *http.Request, _ *principal) error {
	ctx := r.Context()
	j, err := s.store.GetJob(ctx, r.PathValue("id"))
	if err != nil {
		return err
	}
	evs, err := s.store.ListJobEvents(ctx, j.ID, 0, 5000)
	if err != nil {
		return err
	}
	var last int64
	if len(evs) > 0 {
		last = evs[len(evs)-1].Seq
	}
	d := map[string]any{"Job": j, "Events": evs, "After": last, "Done": store.Finished(j.Status)}
	if j.Result != "" {
		switch j.Type {
		case store.JobBackup:
			var v engine.RunResult
			if json.Unmarshal([]byte(j.Result), &v) == nil {
				d["Backup"] = v
			}
		case store.JobRestore:
			var v engine.RestoreResult
			if json.Unmarshal([]byte(j.Result), &v) == nil {
				d["Restore"] = v
			}
		case store.JobVerify:
			var v []engine.VerifyResult
			if json.Unmarshal([]byte(j.Result), &v) == nil {
				d["Verify"] = v
			}
		case store.JobDrill:
			var v engine.DrillResult
			if json.Unmarshal([]byte(j.Result), &v) == nil {
				d["Drill"] = v
			}
		case store.JobPrune:
			var v []engine.PruneResult
			if json.Unmarshal([]byte(j.Result), &v) == nil {
				d["Prune"] = v
			}
		}
	}
	s.render(w, r, "run", http.StatusOK, "Run "+j.ID, "runs", d)
	return nil
}

func (s *Server) webRunCancel(w http.ResponseWriter, r *http.Request, p *principal) error {
	j, err := s.cancelJob(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	s.audit(r.Context(), p.Name(), "job.cancel", j.ID, nil, s.clientIP(r))
	s.flash(w, r, "ok", "Cancellation requested.")
	http.Redirect(w, r, "/runs/"+url.PathEscape(j.ID), http.StatusSeeOther)
	return nil
}

func splitList(v string) []string {
	var out []string
	for _, f := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == '\n' || r == '\r' }) {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

func (s *Server) webBackupForm(w http.ResponseWriter, r *http.Request, _ *principal) error {
	s.render(w, r, "backup", http.StatusOK, "Run backup", "backup", map[string]any{"Policies": s.current().cfg.Policies, "Selected": r.URL.Query().Get("policy")})
	return nil
}

func (s *Server) webBackup(w http.ResponseWriter, r *http.Request, p *principal) error {
	req := engine.BackupRequest{
		Policy:       r.PostFormValue("policy"),
		Sources:      r.PostForm["sources"],
		Destinations: r.PostForm["destinations"],
		Units:        splitList(r.PostFormValue("units")),
		DryRun:       r.PostFormValue("dryRun") != "",
		Full:         r.PostFormValue("full") != "",
	}
	j, err := s.submitBackup(r, p, req)
	if err != nil {
		return err
	}
	s.flash(w, r, "ok", "Backup queued.")
	http.Redirect(w, r, "/runs/"+url.PathEscape(j.ID), http.StatusSeeOther)
	return nil
}

// ---------------------------------------------------------------------------
// Snapshots
// ---------------------------------------------------------------------------

func (s *Server) webSnapshots(w http.ResponseWriter, r *http.Request, _ *principal) error {
	sum, err := s.store.SnapshotSummary(r.Context())
	if err != nil {
		return err
	}
	byDest := map[string]store.DestinationSummary{}
	for _, d := range sum {
		byDest[d.Destination] = d
	}
	type destRow struct {
		Dest    config.Destination
		Summary store.DestinationSummary
	}
	var rows []destRow
	for _, d := range s.current().cfg.Destinations {
		rows = append(rows, destRow{Dest: d, Summary: byDest[d.Name]})
	}
	s.render(w, r, "snapshots", http.StatusOK, "Snapshots", "snapshots", map[string]any{"Destinations": rows})
	return nil
}

func (s *Server) webDestination(w http.ResponseWriter, r *http.Request, _ *principal) error {
	dest := r.PathValue("dest")
	if err := s.requireDestination(dest); err != nil {
		return err
	}
	ctx := r.Context()
	units, err := s.store.SnapshotUnits(ctx, dest)
	if err != nil {
		return err
	}
	var loadErr string
	if len(units) == 0 {
		if _, err := s.snapshotList(r, dest, "", true, 0); err != nil {
			loadErr = redact.Error(err)
		}
		units, _ = s.store.SnapshotUnits(ctx, dest)
	}
	q := strings.ToLower(r.URL.Query().Get("q"))
	if q != "" {
		var f []string
		for _, u := range units {
			if strings.Contains(strings.ToLower(u), q) {
				f = append(f, u)
			}
		}
		units = f
	}
	unit := r.URL.Query().Get("unit")
	var snaps []model.SnapshotInfo
	if unit != "" {
		rows, err := s.store.ListSnapshots(ctx, dest, unit, 500)
		if err != nil {
			return err
		}
		snaps = decodeRows(rows)
	}
	s.render(w, r, "destination", http.StatusOK, "Snapshots · "+dest, "snapshots", map[string]any{
		"Dest": dest, "Units": units, "Unit": unit, "Snapshots": snaps, "Q": r.URL.Query().Get("q"), "LoadError": loadErr,
	})
	return nil
}

func (s *Server) webSnapshotsRefresh(w http.ResponseWriter, r *http.Request, _ *principal) error {
	dest := r.PathValue("dest")
	if err := s.requireDestination(dest); err != nil {
		return err
	}
	list, err := s.snapshotList(r, dest, "", true, 0)
	if err != nil {
		s.flash(w, r, "error", "Refresh failed: "+redact.Error(err))
	} else {
		s.flash(w, r, "ok", fmt.Sprintf("Snapshot list refreshed (%d snapshots).", len(list)))
	}
	http.Redirect(w, r, "/snapshots/"+url.PathEscape(dest), http.StatusSeeOther)
	return nil
}

type refRow struct{ Name, Target string }

func (s *Server) webSnapshot(w http.ResponseWriter, r *http.Request, _ *principal) error {
	dest, id := r.PathValue("dest"), r.PathValue("id")
	if err := s.requireDestination(dest); err != nil {
		return err
	}
	in, err := s.getSnapshot(r, dest, id)
	if err != nil {
		return err
	}
	refs := make([]refRow, 0, len(in.Refs))
	for k, v := range in.Refs {
		refs = append(refs, refRow{k, v})
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].Name < refs[j].Name })
	type kc struct {
		Kind  string
		Count int
	}
	var counts []kc
	for k, v := range in.ArtifactCounts {
		counts = append(counts, kc{string(k), v})
	}
	sort.Slice(counts, func(i, j int) bool { return counts[i].Kind < counts[j].Kind })
	tags := make([]refRow, 0, len(in.Tags))
	for k, v := range in.Tags {
		tags = append(tags, refRow{k, v})
	}
	sort.Slice(tags, func(i, j int) bool { return tags[i].Name < tags[j].Name })
	s.render(w, r, "snapshot", http.StatusOK, "Snapshot "+id, "snapshots", map[string]any{
		"Dest": dest, "S": in, "Refs": refs, "Counts": counts, "Tags": tags, "Locked": in.Locked(time.Now()),
	})
	return nil
}

func (s *Server) webSnapshotHold(w http.ResponseWriter, r *http.Request, p *principal) error {
	dest, id := r.PathValue("dest"), r.PathValue("id")
	on := r.PostFormValue("on") == "true"
	if err := s.setHold(r, p, dest, id, on); err != nil {
		s.flash(w, r, "error", redact.Error(err))
	} else if on {
		s.flash(w, r, "ok", "Legal hold placed.")
	} else {
		s.flash(w, r, "ok", "Legal hold released.")
	}
	http.Redirect(w, r, "/snapshots/"+url.PathEscape(dest)+"/"+url.PathEscape(id), http.StatusSeeOther)
	return nil
}

func (s *Server) webSnapshotForget(w http.ResponseWriter, r *http.Request, p *principal) error {
	dest, id := r.PathValue("dest"), r.PathValue("id")
	if err := s.forgetSnapshot(r, p, dest, id); err != nil {
		s.flash(w, r, "error", redact.Error(err))
		http.Redirect(w, r, "/snapshots/"+url.PathEscape(dest)+"/"+url.PathEscape(id), http.StatusSeeOther)
		return nil
	}
	s.flash(w, r, "ok", "Snapshot deleted.")
	http.Redirect(w, r, "/snapshots/"+url.PathEscape(dest), http.StatusSeeOther)
	return nil
}

// ---------------------------------------------------------------------------
// Restore wizard
// ---------------------------------------------------------------------------

// restoreFields are carried between wizard steps.
var restoreStepFields = map[int][]string{
	1: {"dest"},
	2: {"unit", "snapshot", "at"},
	3: {"ttype", "path", "bare", "ref", "url", "username", "password", "sshKey", "source", "owner", "name", "visibility", "create", "allowExisting", "pullrefs", "force"},
	4: {"kinds", "usermap", "dryrun"},
}

func carry(q url.Values, step int) url.Values {
	out := url.Values{}
	skip := map[string]bool{"step": true, "secretError": true}
	for _, f := range restoreStepFields[step] {
		skip[f] = true
	}
	for k, vs := range q {
		if !skip[k] {
			out[k] = vs
		}
	}
	return out
}

func (s *Server) webRestoreWizard(w http.ResponseWriter, r *http.Request, p *principal) error {
	q := r.URL.Query()
	// The wizard carries its state in the query string. Credential fields
	// take secret references only; anything else may be a pasted secret, so
	// drop it from the URL (and history) without echoing it back.
	for _, k := range []string{"password", "sshKey"} {
		if v := q.Get(k); v != "" && !isSecretReference(v) {
			q.Del(k)
			q.Set("step", "3")
			q.Set("secretError", "1")
			http.Redirect(w, r, "/restore?"+q.Encode(), http.StatusSeeOther) //nolint:gosec // fixed same-origin path; only the query is carried over
			return nil
		}
	}
	cfg := s.current().cfg
	step, _ := strconv.Atoi(q.Get("step"))
	if step < 1 || step > 5 {
		step = 1
	}
	if step > 1 && q.Get("dest") == "" {
		step = 1
	}
	if step > 2 && q.Get("snapshot") == "" && q.Get("unit") == "" {
		step = 2
	}
	d := map[string]any{"Step": step, "Q": q, "Carry": carry(q, step), "Destinations": cfg.Destinations, "Sources": cfg.Sources, "RestoreDir": s.defaultRestoreDir()}
	if q.Get("secretError") != "" {
		d["SecretError"] = "Credential fields take a secret reference such as env:RESTORE_TOKEN or file:/run/secrets/token, never the secret itself. The value was discarded."
	}
	dest := q.Get("dest")
	switch step {
	case 2:
		if err := s.requireDestination(dest); err != nil {
			return err
		}
		units, err := s.store.SnapshotUnits(r.Context(), dest)
		if err != nil {
			return err
		}
		if len(units) == 0 {
			if _, err := s.snapshotList(r, dest, "", true, 0); err != nil {
				d["LoadError"] = redact.Error(err)
			}
			units, _ = s.store.SnapshotUnits(r.Context(), dest)
		}
		d["Units"] = units
		if u := q.Get("unit"); u != "" {
			rows, err := s.store.ListSnapshots(r.Context(), dest, u, 200)
			if err != nil {
				return err
			}
			d["Snapshots"] = decodeRows(rows)
		}
	case 3:
		var sandboxes []string
		for _, pol := range cfg.Policies {
			if pol.Drill.TargetSource != "" {
				sandboxes = append(sandboxes, pol.Drill.TargetSource+" → "+pol.Drill.TargetOwner)
			}
		}
		d["Sandboxes"] = sandboxes
	case 4:
		kinds := model.AllArtifacts
		if id := q.Get("snapshot"); id != "" {
			if in, err := s.getSnapshot(r, dest, id); err == nil && len(in.ArtifactCounts) > 0 {
				set := model.ArtifactSet{model.ArtifactGit: true}
				for k := range in.ArtifactCounts {
					set[k] = true
				}
				kinds = set.Sorted()
			}
		}
		d["Kinds"] = kinds
	case 5:
		req, err := restoreRequestFrom(q)
		if err != nil {
			return err
		}
		if err := s.authorizeRestore(p, &req); err != nil {
			d["AuthError"] = err.Error()
		}
		d["Req"] = req
	}
	s.render(w, r, "restore", http.StatusOK, "Restore", "restore", d)
	return nil
}

// restoreRequestFrom builds a request from wizard values.
func restoreRequestFrom(v url.Values) (engine.RestoreRequest, error) {
	req := engine.RestoreRequest{
		Destination: v.Get("dest"),
		SnapshotID:  v.Get("snapshot"),
		UnitKey:     v.Get("unit"),
		DryRun:      v.Get("dryrun") != "",
		Target: engine.RestoreTarget{
			Type: v.Get("ttype"), Path: v.Get("path"), Bare: v.Get("bare") != "", Ref: v.Get("ref"),
			URL: v.Get("url"), Username: v.Get("username"),
			Password: config.SecretRef(v.Get("password")), SSHKey: config.SecretRef(v.Get("sshKey")),
			Source: v.Get("source"), Owner: v.Get("owner"), Name: v.Get("name"), Visibility: v.Get("visibility"),
			Create: v.Get("create") != "", AllowExisting: v.Get("allowExisting") != "",
			IncludePullRefs: v.Get("pullrefs") != "", Force: v.Get("force") != "",
			AllowCommitReferences: v.Get("commitrefs") != "",
		},
	}
	// Only keep the fields that belong to the chosen target type: the wizard
	// submits every section of the form, hidden or not.
	t := &req.Target
	switch t.Type {
	case engine.TargetLocal:
		t.URL, t.Username, t.Password, t.SSHKey, t.Force, t.AllowCommitReferences = "", "", "", "", false, false
		t.Source, t.Owner, t.Name, t.Visibility, t.Create, t.AllowExisting, t.IncludePullRefs = "", "", "", "", false, false, false
	case engine.TargetGit:
		t.Path, t.Bare, t.Ref = "", false, ""
		t.Source, t.Owner, t.Name, t.Visibility, t.Create, t.AllowExisting, t.IncludePullRefs = "", "", "", "", false, false, false
	case engine.TargetProvider:
		t.Path, t.Bare, t.Ref, t.URL, t.Username, t.Password, t.SSHKey = "", false, "", "", "", "", ""
	}
	if at := strings.TrimSpace(v.Get("at")); at != "" && req.SnapshotID == "" {
		t, err := time.Parse("2006-01-02T15:04", at)
		if err != nil {
			if t, err = time.Parse(time.RFC3339, at); err != nil {
				return req, errBadRequest("invalid point-in-time %q", at)
			}
		}
		req.At = t.UTC()
	}
	for _, k := range v["kinds"] {
		kind, err := model.ParseArtifactKind(k)
		if err != nil {
			return req, errBadRequest("%v", err)
		}
		req.Kinds = append(req.Kinds, kind)
	}
	for _, ref := range []config.SecretRef{req.Target.Password, req.Target.SSHKey} {
		if err := config.ValidateSecretRef(ref); err != nil {
			return req, errBadRequest("credentials must be secret references: %v", err)
		}
		if strings.HasPrefix(string(ref), "plain:") {
			return req, errBadRequest("plain: secrets are not accepted in the console; use env:, file:, keyring: or a secret manager reference")
		}
	}
	if um := strings.TrimSpace(v.Get("usermap")); um != "" {
		req.UserMap = map[string]string{}
		for _, line := range strings.Split(um, "\n") {
			a, b, ok := strings.Cut(strings.TrimSpace(line), "=")
			if ok && strings.TrimSpace(a) != "" {
				req.UserMap[strings.TrimSpace(a)] = strings.TrimSpace(b)
			}
		}
	}
	return req, nil
}

func (s *Server) webRestore(w http.ResponseWriter, r *http.Request, p *principal) error {
	req, err := restoreRequestFrom(r.PostForm)
	if err != nil {
		return err
	}
	j, err := s.submitRestore(r, p, req)
	if err != nil {
		return err
	}
	s.flash(w, r, "ok", "Restore queued.")
	http.Redirect(w, r, "/runs/"+url.PathEscape(j.ID), http.StatusSeeOther)
	return nil
}

// ---------------------------------------------------------------------------
// Verify / drill / prune
// ---------------------------------------------------------------------------

func (s *Server) webVerifyPage(w http.ResponseWriter, r *http.Request, _ *principal) error {
	ctx := r.Context()
	verifies, _ := s.store.ListJobs(ctx, store.JobFilter{Type: store.JobVerify, Limit: 15})
	drills, _ := s.store.ListJobs(ctx, store.JobFilter{Type: store.JobDrill, Limit: 15})
	prunes, _ := s.store.ListJobs(ctx, store.JobFilter{Type: store.JobPrune, Limit: 10})
	cfg := s.current().cfg
	s.render(w, r, "verify", http.StatusOK, "Verify & drills", "verify", map[string]any{
		"Policies": cfg.Policies, "Destinations": cfg.Destinations, "Verifies": verifies, "Drills": drills, "Prunes": prunes,
	})
	return nil
}

func (s *Server) webVerify(w http.ResponseWriter, r *http.Request, p *principal) error {
	pct, _ := strconv.ParseFloat(r.PostFormValue("readDataPercent"), 64)
	if pct < 0 || pct > 100 {
		return errBadRequest("readDataPercent must be between 0 and 100")
	}
	req := engine.VerifyRequest{Policy: r.PostFormValue("policy"), Destinations: r.PostForm["destinations"], ReadDataPercent: pct, Deep: r.PostFormValue("deep") != ""}
	j, err := s.submitVerify(r, p, req)
	if err != nil {
		return err
	}
	s.flash(w, r, "ok", "Verification queued.")
	http.Redirect(w, r, "/runs/"+url.PathEscape(j.ID), http.StatusSeeOther)
	return nil
}

func (s *Server) webDrill(w http.ResponseWriter, r *http.Request, p *principal) error {
	n, _ := strconv.Atoi(r.PostFormValue("sampleSize"))
	j, err := s.submitDrill(r, p, engine.DrillRequest{Policy: r.PostFormValue("policy"), SampleSize: n})
	if err != nil {
		return err
	}
	s.flash(w, r, "ok", "Drill queued.")
	http.Redirect(w, r, "/runs/"+url.PathEscape(j.ID), http.StatusSeeOther)
	return nil
}

func (s *Server) webPrune(w http.ResponseWriter, r *http.Request, p *principal) error {
	req := engine.PruneRequest{Policy: r.PostFormValue("policy"), DryRun: r.PostFormValue("dryRun") != ""}
	if _, err := s.requirePolicy(req.Policy); err != nil {
		return err
	}
	if !req.DryRun && !auth.Allows(p.Role, auth.RoleAdmin) {
		return &apiError{Status: http.StatusForbidden, Code: "forbidden", Message: "pruning requires the admin role; operators may run a dry run"}
	}
	j, err := s.enqueue(r.Context(), p.Name(), s.clientIP(r), store.JobPrune, req.Policy, engine.TriggerManual, req)
	if err != nil {
		return err
	}
	http.Redirect(w, r, "/runs/"+url.PathEscape(j.ID), http.StatusSeeOther)
	return nil
}

// ---------------------------------------------------------------------------
// Configuration
// ---------------------------------------------------------------------------

func (s *Server) configPageData(r *http.Request) (map[string]any, error) {
	v := s.configView()
	d := map[string]any{"View": v, "Editor": v.YAML}
	if s.ConfigMode() == "database" {
		vs, err := s.store.ListConfigVersions(r.Context(), 50)
		if err != nil {
			return nil, err
		}
		d["Versions"] = vs
	}
	return d, nil
}

func (s *Server) webConfig(w http.ResponseWriter, r *http.Request, _ *principal) error {
	d, err := s.configPageData(r)
	if err != nil {
		return err
	}
	s.render(w, r, "config", http.StatusOK, "Configuration", "config", d)
	return nil
}

func (s *Server) webConfigValidate(w http.ResponseWriter, r *http.Request, _ *principal) error {
	d, err := s.configPageData(r)
	if err != nil {
		return err
	}
	text := r.PostFormValue("yaml")
	d["Editor"] = text
	d["Problems"] = validateConfigText(text)
	d["Validated"] = true
	s.render(w, r, "config", http.StatusOK, "Configuration", "config", d)
	return nil
}

func (s *Server) webConfigSave(w http.ResponseWriter, r *http.Request, p *principal) error {
	text := r.PostFormValue("yaml")
	v, err := s.saveConfig(r.Context(), p.Name(), s.clientIP(r), text, r.PostFormValue("comment"))
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.Code == "invalid_config" {
			d, derr := s.configPageData(r)
			if derr != nil {
				return derr
			}
			d["Editor"] = text
			d["Problems"] = ae.Problems
			d["Validated"] = true
			s.render(w, r, "config", http.StatusUnprocessableEntity, "Configuration", "config", d)
			return nil
		}
		return err
	}
	s.flash(w, r, "ok", fmt.Sprintf("Configuration version %d saved and activated.", v.ID))
	http.Redirect(w, r, "/config", http.StatusSeeOther)
	return nil
}

func (s *Server) webConfigVersion(w http.ResponseWriter, r *http.Request, _ *principal) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	v, err := s.store.GetConfigVersion(r.Context(), id)
	if err != nil {
		return err
	}
	v.YAML = maskConfigText(v.YAML)
	s.render(w, r, "config_version", http.StatusOK, fmt.Sprintf("Configuration version %d", id), "config", map[string]any{"V": v})
	return nil
}

func (s *Server) webConfigActivate(w http.ResponseWriter, r *http.Request, p *principal) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	if err := s.activateConfig(r.Context(), p.Name(), s.clientIP(r), id); err != nil {
		s.flash(w, r, "error", err.Error())
	} else {
		s.flash(w, r, "ok", fmt.Sprintf("Configuration version %d activated.", id))
	}
	http.Redirect(w, r, "/config", http.StatusSeeOther)
	return nil
}

func (s *Server) webConfigDiff(w http.ResponseWriter, r *http.Request, _ *principal) error {
	a, err := s.configText(r, "from")
	if err != nil {
		return err
	}
	b, err := s.configText(r, "to")
	if err != nil {
		return err
	}
	s.render(w, r, "config_diff", http.StatusOK, "Configuration diff", "config", map[string]any{
		"Lines": lineDiff(maskConfigText(a), maskConfigText(b)), "From": r.URL.Query().Get("from"), "To": r.URL.Query().Get("to"),
	})
	return nil
}

func (s *Server) webConfigNew(w http.ResponseWriter, r *http.Request, _ *principal) error {
	s.render(w, r, "config_new", http.StatusOK, "Add to configuration", "config", map[string]any{"Kind": r.URL.Query().Get("kind"), "F": url.Values{}})
	return nil
}

func (s *Server) webConfigNewSubmit(w http.ResponseWriter, r *http.Request, p *principal) error {
	f := r.PostForm
	section, name, item, err := snippetFromForm(f)
	d := map[string]any{"Kind": f.Get("kind"), "F": f}
	if err != nil {
		d["Error"] = err.Error()
		s.render(w, r, "config_new", http.StatusBadRequest, "Add to configuration", "config", d)
		return nil //nolint:nilerr // the problem is rendered in the form
	}
	snippet, _ := editSection("version: 1\n", section, name, item)
	d["Snippet"] = snippet
	if f.Get("apply") != "" {
		if !auth.Allows(p.Role, auth.RoleAdmin) {
			return errForbidden
		}
		y, err := editSection(s.current().raw, section, name, item)
		if err != nil {
			return err
		}
		v, err := s.saveConfig(r.Context(), p.Name(), s.clientIP(r), y, fmt.Sprintf("add %s %s via console", section, name))
		if err != nil {
			d["Error"] = err.Error()
			s.render(w, r, "config_new", http.StatusUnprocessableEntity, "Add to configuration", "config", d)
			return nil //nolint:nilerr // the problem is rendered in the form
		}
		s.flash(w, r, "ok", fmt.Sprintf("Added %s %q (configuration version %d).", strings.TrimSuffix(section, "s"), name, v.ID))
		http.Redirect(w, r, "/config", http.StatusSeeOther)
		return nil
	}
	s.render(w, r, "config_new", http.StatusOK, "Add to configuration", "config", d)
	return nil
}

func secretField(f url.Values, key string) (config.SecretRef, error) {
	v := strings.TrimSpace(f.Get(key))
	if v == "" {
		return "", nil
	}
	if err := config.ValidateSecretRef(config.SecretRef(v)); err != nil {
		return "", fmt.Errorf("%s: %w", key, err)
	}
	if strings.HasPrefix(v, "plain:") {
		return "", fmt.Errorf("%s: plain: secrets are not accepted in the console", key)
	}
	return config.SecretRef(v), nil
}

// snippetFromForm builds a configuration item from the guided form.
func snippetFromForm(f url.Values) (section, name string, item map[string]any, err error) {
	name = strings.TrimSpace(f.Get("name"))
	if name == "" {
		return "", "", nil, errors.New("name is required")
	}
	sec := func(key string) config.SecretRef {
		if err != nil {
			return ""
		}
		var v config.SecretRef
		v, err = secretField(f, key)
		return v
	}
	atoi := func(k string) int { n, _ := strconv.Atoi(f.Get(k)); return n }
	var v any
	switch f.Get("kind") {
	case "source":
		section = "sources"
		src := config.Source{Name: name, Type: f.Get("type")}
		switch src.Type {
		case "github":
			src.GitHub = &config.GitHubSource{APIURL: f.Get("apiUrl"), Organizations: splitList(f.Get("organizations")),
				Auth: config.GitHubAuth{Method: f.Get("ghAuth"), Token: sec("token"), PrivateKey: sec("privateKey")}}
			src.GitHub.Auth.AppID, _ = strconv.ParseInt(f.Get("appId"), 10, 64)
			src.GitHub.Auth.InstallationID, _ = strconv.ParseInt(f.Get("installationId"), 10, 64)
		case "azuredevops":
			src.AzureDevOps = &config.AzureDevOpsSource{URL: f.Get("adoUrl"), Organizations: splitList(f.Get("organizations")),
				Auth: config.AzureAuth{Method: f.Get("adoAuth"), Token: sec("adoToken"), TenantID: f.Get("tenantId"), ClientID: f.Get("clientId"), ClientSecret: sec("clientSecret")}}
		case "plaingit":
			src.PlainGit = &config.PlainGitSource{Repositories: []config.PlainGitRepo{{URL: f.Get("gitUrl"), Username: f.Get("gitUser"), Password: sec("gitPassword"), SSHKey: sec("sshKey")}}}
		default:
			return "", "", nil, errors.New("choose a source type")
		}
		v = src
	case "destination":
		section = "destinations"
		dst := config.Destination{Name: name, Format: f.Get("format"), Storage: config.Storage{Type: f.Get("storage"), Prefix: f.Get("prefix")}}
		switch dst.Storage.Type {
		case "filesystem":
			dst.Storage.Filesystem = &config.FilesystemStorage{Path: f.Get("path")}
		case "s3":
			dst.Storage.S3 = &config.S3Storage{Bucket: f.Get("bucket"), Region: f.Get("region"), Endpoint: f.Get("endpoint"), UsePathStyle: f.Get("pathStyle") != ""}
		case "azure":
			dst.Storage.Azure = &config.AzureStorage{AccountName: f.Get("account"), Container: f.Get("container"), Auth: config.AzureAuth{Method: f.Get("azAuth")}}
		case "gcs":
			dst.Storage.GCS = &config.GCSStorage{Bucket: f.Get("bucket")}
		case "sftp":
			dst.Storage.SFTP = &config.SFTPStorage{Host: f.Get("host"), Username: f.Get("sftpUser"), Path: f.Get("path"), PrivateKey: sec("sftpKey"), KnownHosts: f.Get("knownHosts")}
		case "webdav":
			dst.Storage.WebDAV = &config.WebDAVStorage{URL: f.Get("webdavUrl"), Username: f.Get("webdavUser"), Password: sec("webdavPassword")}
		case "rclone":
			dst.Storage.Rclone = &config.RcloneStorage{Remote: f.Get("remote")}
		}
		if f.Get("encryption") == "none" {
			dst.Encryption.Mode = "none"
		} else {
			dst.Encryption.Mode = "age"
			switch f.Get("wrapper") {
			case "passphrase":
				dst.Encryption.Wrappers = []config.KeyWrapper{{Type: "passphrase", Passphrase: sec("passphrase")}}
			case "aws-kms", "gcp-kms", "azure-keyvault":
				dst.Encryption.Wrappers = []config.KeyWrapper{{Type: f.Get("wrapper"), KeyID: f.Get("keyId"), Region: f.Get("kmsRegion")}}
			case "vault-transit":
				dst.Encryption.Wrappers = []config.KeyWrapper{{Type: "vault-transit", KeyID: f.Get("keyId"), VaultAddress: f.Get("vaultAddress"), VaultToken: sec("vaultToken")}}
			}
		}
		if m := f.Get("immutability"); m == "governance" || m == "compliance" {
			dst.Immutability.Mode = m
			if dst.Immutability.Period, err = config.ParseDuration(f.Get("period")); err != nil {
				return "", "", nil, fmt.Errorf("period: %w", err)
			}
		}
		v = dst
	case "policy":
		section = "policies"
		pol := config.Policy{Name: name, Sources: splitList(f.Get("sources")), Destinations: splitList(f.Get("destinations")),
			Schedule:  config.Schedule{Cron: f.Get("cron"), Timezone: f.Get("timezone")},
			Retention: config.Retention{KeepLast: atoi("keepLast"), KeepDaily: atoi("keepDaily"), KeepWeekly: atoi("keepWeekly"), KeepMonthly: atoi("keepMonthly"), KeepYearly: atoi("keepYearly")},
			Drill:     config.Drill{Enabled: f.Get("drill") != "", Schedule: f.Get("drillCron")},
		}
		v = pol
	case "notification":
		section = "notifications"
		n := config.Notifier{Name: name, Type: f.Get("ntype"), On: f["on"]}
		switch n.Type {
		case "slack":
			n.Slack = &config.SlackNotifier{WebhookURL: sec("webhookUrl")}
		case "teams":
			n.Teams = &config.TeamsNotifier{WebhookURL: sec("webhookUrl")}
		case "webhook":
			n.Webhook = &config.WebhookNotifier{URL: f.Get("url"), Secret: sec("hmacSecret")}
		case "pagerduty":
			n.PagerDuty = &config.PagerDuty{RoutingKey: sec("routingKey")}
		case "email":
			n.Email = &config.EmailNotifier{Host: f.Get("smtpHost"), Port: atoi("smtpPort"), Username: f.Get("smtpUser"), Password: sec("smtpPassword"), From: f.Get("from"), To: splitList(f.Get("to"))}
		default:
			return "", "", nil, errors.New("choose a notification type")
		}
		v = n
	default:
		return "", "", nil, errors.New("choose what to add")
	}
	if err != nil {
		return "", "", nil, err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "", "", nil, err
	}
	if err := json.Unmarshal(b, &item); err != nil {
		return "", "", nil, err
	}
	return section, name, item, nil
}

// ---------------------------------------------------------------------------
// Keys
// ---------------------------------------------------------------------------

type keyRow struct {
	Dest   config.Destination
	Status *engine.KeyringStatus
	Error  string
}

func (s *Server) keyRows(r *http.Request) []keyRow {
	rt := s.acquire()
	defer rt.release()
	var rows []keyRow
	for _, d := range rt.cfg.Destinations {
		row := keyRow{Dest: d}
		if rt.eng == nil {
			row.Error = "engine unavailable"
		} else if st, err := rt.eng.KeyringStatus(r.Context(), d.Name); err != nil {
			row.Error = redact.Error(err)
		} else {
			row.Status = st
		}
		rows = append(rows, row)
	}
	return rows
}

func (s *Server) webKeys(w http.ResponseWriter, r *http.Request, p *principal) error {
	s.render(w, r, "keys", http.StatusOK, "Encryption keys", "keys", map[string]any{"Rows": s.keyRows(r), "LocalUser": p.User.Local()})
	return nil
}

func (s *Server) webKeysRotate(w http.ResponseWriter, r *http.Request, p *principal) error {
	dest := r.PathValue("dest")
	if err := s.rotateKey(r, p, dest); err != nil {
		s.flash(w, r, "error", err.Error())
	} else {
		s.flash(w, r, "ok", "New data key generated for "+dest+". Existing snapshots remain readable.")
	}
	http.Redirect(w, r, "/keys", http.StatusSeeOther)
	return nil
}

func (s *Server) webKeysExport(w http.ResponseWriter, r *http.Request, p *principal) error {
	dest := r.PathValue("dest")
	ids, err := s.exportKeys(r, p, dest, r.PostFormValue("password"))
	d := map[string]any{"Rows": s.keyRows(r), "LocalUser": p.User.Local()}
	if err != nil {
		d["ExportError"] = err.Error()
		d["ExportDest"] = dest
		s.render(w, r, "keys", http.StatusForbidden, "Encryption keys", "keys", d)
		return nil //nolint:nilerr // the problem is rendered on the page
	}
	d["Exported"] = ids
	d["ExportDest"] = dest
	s.render(w, r, "keys", http.StatusOK, "Encryption keys", "keys", d)
	return nil
}

// ---------------------------------------------------------------------------
// Users & tokens
// ---------------------------------------------------------------------------

func (s *Server) webUsers(w http.ResponseWriter, r *http.Request, _ *principal) error {
	us, err := s.store.ListUsers(r.Context())
	if err != nil {
		return err
	}
	s.render(w, r, "users", http.StatusOK, "Users", "users", map[string]any{"Users": us, "Now": time.Now(), "MinLength": auth.MinPasswordLength})
	return nil
}

func (s *Server) webUserCreate(w http.ResponseWriter, r *http.Request, p *principal) error {
	_, err := s.createUser(r, p, userCreate{Username: r.PostFormValue("username"), Password: r.PostFormValue("password"), Role: r.PostFormValue("role"), DisplayName: r.PostFormValue("displayName"), Email: r.PostFormValue("email")})
	if err != nil {
		s.flash(w, r, "error", err.Error())
	} else {
		s.flash(w, r, "ok", "User created. They must change the password at first sign-in.")
	}
	http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
	return nil
}

func (s *Server) webUserAction(w http.ResponseWriter, r *http.Request, p *principal) error {
	id := r.PathValue("id")
	var err error
	msg := "User updated."
	switch r.PostFormValue("action") {
	case "role":
		role := r.PostFormValue("role")
		_, err = s.updateUser(r, p, id, userUpdate{Role: &role})
	case "disable", "enable":
		dis := r.PostFormValue("action") == "disable"
		_, err = s.updateUser(r, p, id, userUpdate{Disabled: &dis})
	case "unlock":
		_, err = s.updateUser(r, p, id, userUpdate{Unlock: true})
	case "reset":
		pw := r.PostFormValue("password")
		_, err = s.updateUser(r, p, id, userUpdate{Password: &pw})
		msg = "Password reset; the user must change it at next sign-in."
	case "delete":
		err = s.deleteUser(r, p, id)
		msg = "User deleted."
	default:
		err = errBadRequest("unknown action")
	}
	if err != nil {
		s.flash(w, r, "error", err.Error())
	} else {
		s.flash(w, r, "ok", msg)
	}
	http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
	return nil
}

func (s *Server) webTokens(w http.ResponseWriter, r *http.Request, p *principal) error {
	uid := p.User.ID
	all := auth.Allows(p.Role, auth.RoleAdmin) && r.URL.Query().Get("all") == "1"
	if all {
		uid = ""
	}
	ts, err := s.store.ListTokens(r.Context(), uid)
	if err != nil {
		return err
	}
	users := map[string]string{}
	if all {
		us, _ := s.store.ListUsers(r.Context())
		for _, u := range us {
			users[u.ID] = u.Username
		}
	}
	s.render(w, r, "tokens", http.StatusOK, "API tokens", "tokens", map[string]any{"Tokens": ts, "All": all, "Users": users})
	return nil
}

func (s *Server) webTokenCreate(w http.ResponseWriter, r *http.Request, p *principal) error {
	req := tokenCreate{Name: r.PostFormValue("name"), Role: r.PostFormValue("role")}
	if v := strings.TrimSpace(r.PostFormValue("expiresInDays")); v != "" {
		days, err := strconv.Atoi(v)
		if err != nil {
			days = -1 // rejected by createToken
		}
		req.ExpiresInDays = &days
	}
	plain, t, err := s.createToken(r, p, req)
	if err != nil {
		s.flash(w, r, "error", err.Error())
		http.Redirect(w, r, "/tokens", http.StatusSeeOther)
		return nil
	}
	ts, _ := s.store.ListTokens(r.Context(), p.User.ID)
	s.render(w, r, "tokens", http.StatusCreated, "API tokens", "tokens", map[string]any{"Tokens": ts, "NewToken": plain, "NewInfo": t})
	return nil
}

func (s *Server) webTokenDelete(w http.ResponseWriter, r *http.Request, p *principal) error {
	if err := s.deleteToken(r, p, r.PathValue("id")); err != nil {
		s.flash(w, r, "error", err.Error())
	} else {
		s.flash(w, r, "ok", "Token revoked.")
	}
	http.Redirect(w, r, "/tokens", http.StatusSeeOther)
	return nil
}

// ---------------------------------------------------------------------------
// Audit, doctor, about
// ---------------------------------------------------------------------------

func (s *Server) webAudit(w http.ResponseWriter, r *http.Request, _ *principal) error {
	before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	es, err := s.store.ListAudit(r.Context(), before, 100)
	if err != nil {
		return err
	}
	next := ""
	if len(es) == 100 {
		next = "/audit?before=" + strconv.FormatInt(es[len(es)-1].Seq, 10)
	}
	s.render(w, r, "audit", http.StatusOK, "Audit log", "audit", map[string]any{"Entries": es, "Next": next})
	return nil
}

func (s *Server) webAuditVerify(w http.ResponseWriter, r *http.Request, _ *principal) error {
	res, err := s.verifyAudit(r)
	if err != nil {
		return err
	}
	es, err := s.store.ListAudit(r.Context(), 0, 100)
	if err != nil {
		return err
	}
	s.render(w, r, "audit", http.StatusOK, "Audit log", "audit", map[string]any{"Entries": es, "Verify": res})
	return nil
}

func (s *Server) webDoctor(w http.ResponseWriter, r *http.Request, _ *principal) error {
	rt := s.acquire()
	defer rt.release()
	d := map[string]any{}
	if rt.eng == nil {
		d["EngineError"] = redact.Error(rt.engErr)
	} else {
		d["Report"] = rt.eng.Doctor(r.Context())
	}
	s.render(w, r, "doctor", http.StatusOK, "Doctor", "doctor", d)
	return nil
}

func (s *Server) webAbout(w http.ResponseWriter, r *http.Request, _ *principal) error {
	rt := s.current()
	s.render(w, r, "about", http.StatusOK, "About", "about", map[string]any{
		"Build": version.Get(), "Instance": s.instanceID, "Store": s.store.Driver(), "ConfigVersion": rt.version, "Loaded": rt.loaded,
	})
	return nil
}

// isSecretReference reports whether v is a secret reference the console
// accepts (a known scheme other than plain:).
func isSecretReference(v string) bool {
	if strings.HasPrefix(v, "plain:") {
		return false
	}
	scheme, rest, ok := strings.Cut(v, ":")
	return ok && rest != "" && scheme != "" && config.ValidateSecretRef(config.SecretRef(v)) == nil
}

// runIDPattern matches IDs that start with a UTC timestamp, such as run and
// archive snapshot IDs (20261214T191742Z-a616a5cc).
var runIDPattern = regexp.MustCompile(`^\d{8}T\d{6}Z-([0-9a-f]+)$`)

// shortID abbreviates an ID for tables. Timestamp-prefixed IDs keep their
// random suffix (the prefix is the same for every run of a day); others,
// such as content hashes, keep their first 12 characters.
func shortID(s string) string {
	if m := runIDPattern.FindStringSubmatch(s); m != nil {
		return m[1]
	}
	if len(s) > 12 {
		return s[:12]
	}
	return s
}
