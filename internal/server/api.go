package server

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/engine"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/redact"
	"github.com/bogware/bilge-pump/internal/server/auth"
	"github.com/bogware/bilge-pump/internal/server/store"
	"github.com/bogware/bilge-pump/internal/version"
)

// apiRoute is one REST endpoint. Role "" means unauthenticated access.
type apiRoute struct {
	Method  string
	Pattern string
	Role    string
	h       func(w http.ResponseWriter, r *http.Request, p *principal) error
	// allowPwChange keeps the route reachable while a password change is pending.
	allowPwChange bool
}

func (s *Server) apiRoutes() []apiRoute {
	V, O, A := auth.RoleViewer, auth.RoleOperator, auth.RoleAdmin
	routes := []apiRoute{
		{Method: "POST", Pattern: "/api/v1/auth/login", h: s.apiLogin},
		{Method: "POST", Pattern: "/api/v1/auth/logout", Role: V, h: s.apiLogout, allowPwChange: true},
		{Method: "GET", Pattern: "/api/v1/auth/me", Role: V, h: s.apiMe, allowPwChange: true},
		{Method: "POST", Pattern: "/api/v1/auth/password", Role: V, h: s.apiPassword, allowPwChange: true},
		{Method: "GET", Pattern: "/api/v1/version", Role: V, h: s.apiVersion},

		{Method: "GET", Pattern: "/api/v1/config", Role: V, h: s.apiConfigGet},
		{Method: "PUT", Pattern: "/api/v1/config", Role: A, h: s.apiConfigPut},
		{Method: "POST", Pattern: "/api/v1/config/validate", Role: O, h: s.apiConfigValidate},
		{Method: "GET", Pattern: "/api/v1/config/versions", Role: V, h: s.apiConfigVersions},
		{Method: "GET", Pattern: "/api/v1/config/versions/{id}", Role: V, h: s.apiConfigVersion},
		{Method: "POST", Pattern: "/api/v1/config/versions/{id}/activate", Role: A, h: s.apiConfigActivate},
		{Method: "GET", Pattern: "/api/v1/config/diff", Role: V, h: s.apiConfigDiff},

		{Method: "GET", Pattern: "/api/v1/jobs", Role: V, h: s.apiJobs},
		{Method: "GET", Pattern: "/api/v1/jobs/{id}", Role: V, h: s.apiJob},
		{Method: "GET", Pattern: "/api/v1/jobs/{id}/events", Role: V, h: s.apiJobEvents},
		{Method: "GET", Pattern: "/api/v1/jobs/{id}/stream", Role: V, h: s.apiJobStream},
		{Method: "POST", Pattern: "/api/v1/jobs/{id}/cancel", Role: O, h: s.apiJobCancel},
		{Method: "POST", Pattern: "/api/v1/backups", Role: O, h: s.apiBackup},
		{Method: "POST", Pattern: "/api/v1/restores", Role: O, h: s.apiRestore},
		{Method: "POST", Pattern: "/api/v1/verifications", Role: O, h: s.apiVerify},
		{Method: "POST", Pattern: "/api/v1/drills", Role: O, h: s.apiDrill},
		{Method: "POST", Pattern: "/api/v1/prunes", Role: O, h: s.apiPrune},

		{Method: "GET", Pattern: "/api/v1/destinations/{name}/snapshots", Role: V, h: s.apiSnapshots},
		{Method: "POST", Pattern: "/api/v1/destinations/{name}/snapshots/refresh", Role: O, h: s.apiSnapshotsRefresh},
		{Method: "GET", Pattern: "/api/v1/destinations/{name}/snapshots/{id}", Role: V, h: s.apiSnapshot},
		{Method: "DELETE", Pattern: "/api/v1/destinations/{name}/snapshots/{id}", Role: A, h: s.apiSnapshotForget},
		{Method: "PUT", Pattern: "/api/v1/destinations/{name}/snapshots/{id}/legal-hold", Role: A, h: s.apiSnapshotHold},
		{Method: "GET", Pattern: "/api/v1/destinations/{name}/snapshots/{id}/file", Role: O, h: s.apiSnapshotFile},
		{Method: "GET", Pattern: "/api/v1/destinations/{name}/keys", Role: O, h: s.apiKeys},
		{Method: "POST", Pattern: "/api/v1/destinations/{name}/keys/rotate", Role: A, h: s.apiKeysRotate},
		{Method: "POST", Pattern: "/api/v1/destinations/{name}/keys/export", Role: A, h: s.apiKeysExport},
		{Method: "GET", Pattern: "/api/v1/storage", Role: V, h: s.apiStorage},

		{Method: "POST", Pattern: "/api/v1/discover", Role: O, h: s.apiDiscover},
		{Method: "GET", Pattern: "/api/v1/doctor", Role: O, h: s.apiDoctor},
		{Method: "GET", Pattern: "/api/v1/schedules", Role: V, h: s.apiSchedules},

		{Method: "GET", Pattern: "/api/v1/users", Role: A, h: s.apiUsers},
		{Method: "POST", Pattern: "/api/v1/users", Role: A, h: s.apiUserCreate},
		{Method: "PATCH", Pattern: "/api/v1/users/{id}", Role: A, h: s.apiUserUpdate},
		{Method: "DELETE", Pattern: "/api/v1/users/{id}", Role: A, h: s.apiUserDelete},
		{Method: "GET", Pattern: "/api/v1/tokens", Role: V, h: s.apiTokens},
		{Method: "POST", Pattern: "/api/v1/tokens", Role: V, h: s.apiTokenCreate},
		{Method: "DELETE", Pattern: "/api/v1/tokens/{id}", Role: V, h: s.apiTokenDelete},

		{Method: "GET", Pattern: "/api/v1/audit", Role: A, h: s.apiAudit},
		{Method: "GET", Pattern: "/api/v1/audit/verify", Role: A, h: s.apiAuditVerify},
		{Method: "GET", Pattern: "/api/v1/audit/export", Role: A, h: s.apiAuditExport},
	}
	for _, sec := range configSections {
		routes = append(routes,
			apiRoute{Method: "GET", Pattern: "/api/v1/" + sec, Role: V, h: s.apiSectionList(sec)},
			apiRoute{Method: "GET", Pattern: "/api/v1/" + sec + "/{name}", Role: V, h: s.apiSectionGet(sec)},
			apiRoute{Method: "PUT", Pattern: "/api/v1/" + sec + "/{name}", Role: A, h: s.apiSectionPut(sec)},
			apiRoute{Method: "DELETE", Pattern: "/api/v1/" + sec + "/{name}", Role: A, h: s.apiSectionDelete(sec)},
		)
	}
	return routes
}

// wrapAPI applies authentication, authorization and CSRF checks.
func (s *Server) wrapAPI(rt apiRoute) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := principalFrom(r.Context())
		if rt.Role != "" {
			if p == nil {
				writeError(w, errUnauthorized)
				return
			}
			if !auth.Allows(p.Role, rt.Role) {
				writeError(w, errForbidden)
				return
			}
			if p.User.MustChangePassword && !rt.allowPwChange {
				writeError(w, errPwChange)
				return
			}
			if !checkCSRF(r, p) {
				writeError(w, errCSRF)
				return
			}
		}
		if err := rt.h(w, r, p); err != nil {
			writeError(w, err)
		}
	})
}

func ok(w http.ResponseWriter, v any) error {
	writeJSON(w, http.StatusOK, v)
	return nil
}

func items[T any](list []T) map[string]any {
	if list == nil {
		list = []T{}
	}
	return map[string]any{"items": list}
}

// engineFor returns the active runtime and its engine, or a 503 error. The
// caller must release the runtime.
func (s *Server) engineFor() (*runtime, Engine, error) {
	rt := s.acquire()
	if rt.eng == nil {
		rt.release()
		return nil, nil, errUnavailable(rt.engErr)
	}
	return rt, rt.eng, nil
}

func (s *Server) requireDestination(name string) error {
	if _, ok := s.current().cfg.Destination(name); !ok {
		return errNotFound("destination " + name)
	}
	return nil
}

func (s *Server) requirePolicy(name string) (*config.Policy, error) {
	if name == "" {
		return nil, errBadRequest("policy is required")
	}
	p, ok := s.current().cfg.Policy(name)
	if !ok {
		return nil, errNotFound("policy " + name)
	}
	return p, nil
}

// ---------------------------------------------------------------------------
// Auth
// ---------------------------------------------------------------------------

type meResponse struct {
	User               *store.User `json:"user"`
	Role               string      `json:"role"`
	Via                string      `json:"via"`
	CSRF               string      `json:"csrf,omitempty"`
	MustChangePassword bool        `json:"mustChangePassword"`
}

func (s *Server) apiLogin(w http.ResponseWriter, r *http.Request, _ *principal) error {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	u, err := s.loginLocal(r.Context(), req.Username, req.Password, s.clientIP(r))
	if err != nil {
		return err
	}
	se, err := s.startSession(w, r, u, "local")
	if err != nil {
		return err
	}
	return ok(w, meResponse{User: u, Role: u.Role, Via: "session", CSRF: se.CSRF, MustChangePassword: u.MustChangePassword})
}

func (s *Server) apiLogout(w http.ResponseWriter, r *http.Request, p *principal) error {
	s.endSession(w, r, p)
	s.audit(r.Context(), p.Name(), "auth.logout", p.User.Username, nil, s.clientIP(r))
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) apiMe(w http.ResponseWriter, _ *http.Request, p *principal) error {
	resp := meResponse{User: p.User, Role: p.Role, Via: p.Via, MustChangePassword: p.User.MustChangePassword}
	if p.Session != nil {
		resp.CSRF = p.Session.CSRF
	}
	return ok(w, resp)
}

func (s *Server) apiPassword(w http.ResponseWriter, r *http.Request, p *principal) error {
	var req struct {
		Current string `json:"current"`
		New     string `json:"new"`
	}
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	if err := s.changePassword(r.Context(), p.User, req.Current, req.New, p.sessionID(), s.clientIP(r)); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) apiVersion(w http.ResponseWriter, _ *http.Request, _ *principal) error {
	return ok(w, version.Get())
}

// ---------------------------------------------------------------------------
// Config
// ---------------------------------------------------------------------------

func (s *Server) apiConfigGet(w http.ResponseWriter, r *http.Request, _ *principal) error {
	v := s.configView()
	if r.URL.Query().Get("format") == "yaml" {
		w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
		_, err := io.WriteString(w, v.YAML)
		return err
	}
	return ok(w, v)
}

type configPut struct {
	YAML    string `json:"yaml"`
	Comment string `json:"comment,omitempty"`
}

func (s *Server) apiConfigPut(w http.ResponseWriter, r *http.Request, p *principal) error {
	var req configPut
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	v, err := s.saveConfig(r.Context(), p.Name(), s.clientIP(r), req.YAML, req.Comment)
	if err != nil {
		return err
	}
	v.YAML = ""
	return ok(w, v)
}

func (s *Server) apiConfigValidate(w http.ResponseWriter, r *http.Request, _ *principal) error {
	var req configPut
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	probs := validateConfigText(req.YAML)
	return ok(w, map[string]any{"valid": len(probs) == 0, "problems": probs})
}

func (s *Server) apiConfigVersions(w http.ResponseWriter, r *http.Request, _ *principal) error {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	vs, err := s.store.ListConfigVersions(r.Context(), limit)
	if err != nil {
		return err
	}
	return ok(w, items(vs))
}

func pathID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return 0, errBadRequest("invalid version id")
	}
	return id, nil
}

func (s *Server) apiConfigVersion(w http.ResponseWriter, r *http.Request, _ *principal) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	v, err := s.store.GetConfigVersion(r.Context(), id)
	if err != nil {
		return err
	}
	v.YAML = maskConfigText(v.YAML)
	return ok(w, v)
}

func (s *Server) apiConfigActivate(w http.ResponseWriter, r *http.Request, p *principal) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	if err := s.activateConfig(r.Context(), p.Name(), s.clientIP(r), id); err != nil {
		return err
	}
	return ok(w, map[string]any{"activated": id})
}

func (s *Server) configText(r *http.Request, key string) (string, error) {
	v := r.URL.Query().Get(key)
	if v == "" || v == "active" {
		return s.current().raw, nil
	}
	id, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return "", errBadRequest("invalid %s version", key)
	}
	cv, err := s.store.GetConfigVersion(r.Context(), id)
	if err != nil {
		return "", err
	}
	return cv.YAML, nil
}

func (s *Server) apiConfigDiff(w http.ResponseWriter, r *http.Request, _ *principal) error {
	a, err := s.configText(r, "from")
	if err != nil {
		return err
	}
	b, err := s.configText(r, "to")
	if err != nil {
		return err
	}
	return ok(w, items(lineDiff(maskConfigText(a), maskConfigText(b))))
}

func (s *Server) apiSectionList(sec string) func(http.ResponseWriter, *http.Request, *principal) error {
	return func(w http.ResponseWriter, _ *http.Request, _ *principal) error {
		list, err := s.sectionItems(sec)
		if err != nil {
			return err
		}
		return ok(w, items(list))
	}
}

func (s *Server) apiSectionGet(sec string) func(http.ResponseWriter, *http.Request, *principal) error {
	return func(w http.ResponseWriter, r *http.Request, _ *principal) error {
		list, err := s.sectionItems(sec)
		if err != nil {
			return err
		}
		for _, it := range list {
			if it["name"] == r.PathValue("name") {
				return ok(w, it)
			}
		}
		return errNotFound(strings.TrimSuffix(sec, "s") + " " + r.PathValue("name"))
	}
}

func (s *Server) apiSectionPut(sec string) func(http.ResponseWriter, *http.Request, *principal) error {
	return func(w http.ResponseWriter, r *http.Request, p *principal) error {
		if s.ConfigMode() != "database" {
			return errDBMode
		}
		var item map[string]any
		if err := decodeJSON(r, &item); err != nil {
			return err
		}
		name := r.PathValue("name")
		if n, ok := item["name"]; ok && n != name {
			return errBadRequest("name in body (%v) does not match URL (%s)", n, name)
		}
		item["name"] = name
		y, err := editSection(s.current().raw, sec, name, item)
		if err != nil {
			return err
		}
		v, err := s.saveConfig(r.Context(), p.Name(), s.clientIP(r), y, fmt.Sprintf("set %s %s", sec, name))
		if err != nil {
			return err
		}
		return ok(w, map[string]any{"version": v.ID})
	}
}

func (s *Server) apiSectionDelete(sec string) func(http.ResponseWriter, *http.Request, *principal) error {
	return func(w http.ResponseWriter, r *http.Request, p *principal) error {
		if s.ConfigMode() != "database" {
			return errDBMode
		}
		name := r.PathValue("name")
		y, err := editSection(s.current().raw, sec, name, nil)
		if err != nil {
			return err
		}
		v, err := s.saveConfig(r.Context(), p.Name(), s.clientIP(r), y, fmt.Sprintf("delete %s %s", sec, name))
		if err != nil {
			return err
		}
		return ok(w, map[string]any{"version": v.ID})
	}
}

// ---------------------------------------------------------------------------
// Jobs
// ---------------------------------------------------------------------------

func encodeCursor(j store.Job) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(j.Created.UnixMilli(), 10) + ":" + j.ID))
}

func decodeCursor(c string) (time.Time, string, error) {
	b, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return time.Time{}, "", errBadRequest("invalid cursor")
	}
	msStr, id, ok := strings.Cut(string(b), ":")
	v, err := strconv.ParseInt(msStr, 10, 64)
	if !ok || err != nil {
		return time.Time{}, "", errBadRequest("invalid cursor")
	}
	return time.UnixMilli(v).UTC(), id, nil
}

// jobView adds decoded request/result JSON to a job.
type jobView struct {
	store.Job
	RequestData json.RawMessage `json:"requestData,omitempty"`
	ResultData  json.RawMessage `json:"resultData,omitempty"`
}

func viewJob(j store.Job, full bool) jobView {
	v := jobView{Job: j}
	if full {
		if json.Valid([]byte(j.Request)) {
			v.RequestData = json.RawMessage(j.Request)
		}
		if j.Result != "" && json.Valid([]byte(j.Result)) {
			v.ResultData = json.RawMessage(j.Result)
		}
	}
	v.Request, v.Result = "", ""
	return v
}

func (s *Server) listJobs(r *http.Request) ([]store.Job, string, error) {
	q := r.URL.Query()
	f := store.JobFilter{Type: q.Get("type"), Policy: q.Get("policy"), Status: q.Get("status")}
	f.Limit, _ = strconv.Atoi(q.Get("limit"))
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 50
	}
	if c := q.Get("cursor"); c != "" {
		t, id, err := decodeCursor(c)
		if err != nil {
			return nil, "", err
		}
		f.Before, f.BeforeID = t, id
	}
	jobs, err := s.store.ListJobs(r.Context(), f)
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(jobs) == f.Limit {
		next = encodeCursor(jobs[len(jobs)-1])
	}
	return jobs, next, nil
}

func (s *Server) apiJobs(w http.ResponseWriter, r *http.Request, _ *principal) error {
	jobs, next, err := s.listJobs(r)
	if err != nil {
		return err
	}
	out := make([]jobView, len(jobs))
	for i, j := range jobs {
		out[i] = viewJob(j, false)
	}
	return ok(w, map[string]any{"items": out, "nextCursor": next})
}

func (s *Server) apiJob(w http.ResponseWriter, r *http.Request, _ *principal) error {
	j, err := s.store.GetJob(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	return ok(w, viewJob(*j, true))
}

func (s *Server) apiJobEvents(w http.ResponseWriter, r *http.Request, _ *principal) error {
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if _, err := s.store.GetJob(r.Context(), r.PathValue("id")); err != nil {
		return err
	}
	evs, err := s.store.ListJobEvents(r.Context(), r.PathValue("id"), after, limit)
	if err != nil {
		return err
	}
	return ok(w, items(evs))
}

// apiJobStream streams job events as Server-Sent Events until the job
// finishes. Resumable with Last-Event-ID or ?after=.
func (s *Server) apiJobStream(w http.ResponseWriter, r *http.Request, _ *principal) error {
	ctx := r.Context()
	id := r.PathValue("id")
	if _, err := s.store.GetJob(ctx, id); err != nil {
		return err
	}
	after, _ := strconv.ParseInt(r.Header.Get("Last-Event-ID"), 10, 64)
	if q := r.URL.Query().Get("after"); q != "" {
		after, _ = strconv.ParseInt(q, 10, 64)
	}
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_ = rc.SetWriteDeadline(time.Time{})
	wake, unsub := s.hub.subscribe(id)
	defer unsub()
	keepalive := time.NewTicker(20 * time.Second)
	defer keepalive.Stop()
	for {
		evs, err := s.store.ListJobEvents(ctx, id, after, 500)
		if err != nil {
			return nil
		}
		for _, e := range evs {
			b, _ := json.Marshal(e)
			if _, err := fmt.Fprintf(w, "id: %d\nevent: job\ndata: %s\n\n", e.Seq, b); err != nil {
				return nil
			}
			after = e.Seq
		}
		if len(evs) > 0 {
			_ = rc.Flush()
		}
		if len(evs) == 500 {
			continue
		}
		j, err := s.store.GetJob(ctx, id)
		if err != nil {
			return nil
		}
		if store.Finished(j.Status) {
			done, _ := json.Marshal(map[string]string{"status": j.Status})
			fmt.Fprintf(w, "event: done\ndata: %s\n\n", done) //nolint:gosec // G705: JSON-encoded, served as text/event-stream
			_ = rc.Flush()
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-wake:
		case <-time.After(time.Second):
		case <-keepalive.C:
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return nil
			}
			_ = rc.Flush()
		}
	}
}

func (s *Server) apiJobCancel(w http.ResponseWriter, r *http.Request, p *principal) error {
	j, err := s.cancelJob(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	s.audit(r.Context(), p.Name(), "job.cancel", j.ID, nil, s.clientIP(r))
	return ok(w, viewJob(*j, false))
}

func accepted(w http.ResponseWriter, j *store.Job) error {
	w.Header().Set("Location", "/api/v1/jobs/"+j.ID)
	writeJSON(w, http.StatusAccepted, viewJob(*j, false))
	return nil
}

// submitBackup validates and queues a backup.
func (s *Server) submitBackup(r *http.Request, p *principal, req engine.BackupRequest) (*store.Job, error) {
	pol, err := s.requirePolicy(req.Policy)
	if err != nil {
		return nil, err
	}
	for _, d := range req.Destinations {
		if !contains(pol.Destinations, d) {
			return nil, errBadRequest("destination %q is not part of policy %q", d, pol.Name)
		}
	}
	for _, src := range req.Sources {
		if !contains(pol.Sources, src) {
			return nil, errBadRequest("source %q is not part of policy %q", src, pol.Name)
		}
	}
	req.RunID = ""
	req.Trigger = engine.TriggerAPI
	return s.enqueue(r.Context(), p.Name(), s.clientIP(r), store.JobBackup, pol.Name, engine.TriggerAPI, req)
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func (s *Server) apiBackup(w http.ResponseWriter, r *http.Request, p *principal) error {
	var req engine.BackupRequest
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	j, err := s.submitBackup(r, p, req)
	if err != nil {
		return err
	}
	return accepted(w, j)
}

// authorizeRestore enforces role rules: operators may only restore to the
// server's restore directory or into a policy's drill sandbox source.
func (s *Server) authorizeRestore(p *principal, req *engine.RestoreRequest) error {
	cfg := s.current().cfg
	if req.Destination == "" {
		return errBadRequest("destination is required")
	}
	if _, ok := cfg.Destination(req.Destination); !ok {
		return errNotFound("destination " + req.Destination)
	}
	if req.SnapshotID == "" && req.UnitKey == "" {
		return errBadRequest("snapshotId or unitKey is required")
	}
	t := &req.Target
	for _, ref := range []config.SecretRef{t.Password, t.SSHKey} {
		if err := config.ValidateSecretRef(ref); err != nil {
			return errBadRequest("target credentials must be secret references: %v", err)
		}
		if strings.HasPrefix(string(ref), "plain:") {
			return errBadRequest("plain: secrets are not accepted by the server; use env:, file:, keyring: or a secret manager reference")
		}
	}
	switch t.Type {
	case engine.TargetLocal:
		base, err := filepath.Abs(s.defaultRestoreDir())
		if err != nil {
			return errBadRequest("invalid restore directory")
		}
		if t.Path == "" {
			t.Path = filepath.Join(base, model.SanitizeKeySegment(time.Now().UTC().Format("20060102T150405Z")))
		}
		if auth.Allows(p.Role, auth.RoleAdmin) {
			return nil
		}
		abs, err := filepath.Abs(t.Path)
		if err != nil {
			return errBadRequest("invalid path")
		}
		rel, err := filepath.Rel(base, abs)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			return &apiError{Status: http.StatusForbidden, Code: "forbidden", Message: "operators may only restore locally under " + base}
		}
		t.Path = abs
		return nil
	case engine.TargetGit:
		if t.URL == "" {
			return errBadRequest("target.url is required")
		}
		if !auth.Allows(p.Role, auth.RoleAdmin) {
			return &apiError{Status: http.StatusForbidden, Code: "forbidden", Message: "restoring to a git URL requires the admin role"}
		}
		return nil
	case engine.TargetProvider:
		if t.Source == "" || t.Owner == "" {
			return errBadRequest("target.source and target.owner are required")
		}
		if _, ok := cfg.Source(t.Source); !ok {
			return errNotFound("source " + t.Source)
		}
		if auth.Allows(p.Role, auth.RoleAdmin) {
			return nil
		}
		for _, pol := range cfg.Policies {
			if pol.Drill.TargetSource == t.Source && pol.Drill.TargetOwner != "" && strings.EqualFold(pol.Drill.TargetOwner, t.Owner) {
				return nil
			}
		}
		return &apiError{Status: http.StatusForbidden, Code: "forbidden", Message: "operators may only restore into a configured drill sandbox; production restores require the admin role"}
	default:
		return errBadRequest("target.type must be local, git or provider")
	}
}

func (s *Server) submitRestore(r *http.Request, p *principal, req engine.RestoreRequest) (*store.Job, error) {
	if err := s.authorizeRestore(p, &req); err != nil {
		return nil, err
	}
	req.RunID = ""
	return s.enqueue(r.Context(), p.Name(), s.clientIP(r), store.JobRestore, "", engine.TriggerAPI, req)
}

func (s *Server) apiRestore(w http.ResponseWriter, r *http.Request, p *principal) error {
	var req engine.RestoreRequest
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	j, err := s.submitRestore(r, p, req)
	if err != nil {
		return err
	}
	return accepted(w, j)
}

func (s *Server) submitVerify(r *http.Request, p *principal, req engine.VerifyRequest) (*store.Job, error) {
	if req.Policy != "" {
		if _, err := s.requirePolicy(req.Policy); err != nil {
			return nil, err
		}
	}
	for _, d := range req.Destinations {
		if err := s.requireDestination(d); err != nil {
			return nil, err
		}
	}
	req.RunID = ""
	return s.enqueue(r.Context(), p.Name(), s.clientIP(r), store.JobVerify, req.Policy, engine.TriggerAPI, req)
}

func (s *Server) apiVerify(w http.ResponseWriter, r *http.Request, p *principal) error {
	var req engine.VerifyRequest
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	j, err := s.submitVerify(r, p, req)
	if err != nil {
		return err
	}
	return accepted(w, j)
}

func (s *Server) submitDrill(r *http.Request, p *principal, req engine.DrillRequest) (*store.Job, error) {
	if _, err := s.requirePolicy(req.Policy); err != nil {
		return nil, err
	}
	req.RunID = ""
	req.Trigger = engine.TriggerAPI
	return s.enqueue(r.Context(), p.Name(), s.clientIP(r), store.JobDrill, req.Policy, engine.TriggerAPI, req)
}

func (s *Server) apiDrill(w http.ResponseWriter, r *http.Request, p *principal) error {
	var req engine.DrillRequest
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	j, err := s.submitDrill(r, p, req)
	if err != nil {
		return err
	}
	return accepted(w, j)
}

func (s *Server) apiPrune(w http.ResponseWriter, r *http.Request, p *principal) error {
	var req engine.PruneRequest
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	if _, err := s.requirePolicy(req.Policy); err != nil {
		return err
	}
	if !req.DryRun && !auth.Allows(p.Role, auth.RoleAdmin) {
		return &apiError{Status: http.StatusForbidden, Code: "forbidden", Message: "pruning (deleting snapshots) requires the admin role; operators may run dryRun"}
	}
	j, err := s.enqueue(r.Context(), p.Name(), s.clientIP(r), store.JobPrune, req.Policy, engine.TriggerAPI, req)
	if err != nil {
		return err
	}
	return accepted(w, j)
}

// ---------------------------------------------------------------------------
// Snapshots
// ---------------------------------------------------------------------------

func decodeRows(rows []store.SnapshotRow) []model.SnapshotInfo {
	out := make([]model.SnapshotInfo, 0, len(rows))
	for _, r := range rows {
		var in model.SnapshotInfo
		if json.Unmarshal([]byte(r.Info), &in) == nil {
			out = append(out, in)
		}
	}
	return out
}

// snapshotList returns cached snapshots, refreshing from the destination
// when requested or when nothing is cached yet.
func (s *Server) snapshotList(r *http.Request, dest, unit string, refresh bool, limit int) ([]model.SnapshotInfo, error) {
	ctx := r.Context()
	rows, err := s.store.ListSnapshots(ctx, dest, unit, limit)
	if err != nil {
		return nil, err
	}
	if refresh || len(rows) == 0 {
		rt, _, err := s.engineFor()
		if err != nil {
			if len(rows) > 0 {
				return decodeRows(rows), nil
			}
			return nil, err
		}
		defer rt.release()
		if err := s.refreshSnapshots(ctx, rt, dest); err != nil {
			return nil, err
		}
		if rows, err = s.store.ListSnapshots(ctx, dest, unit, limit); err != nil {
			return nil, err
		}
	}
	return decodeRows(rows), nil
}

func (s *Server) apiSnapshots(w http.ResponseWriter, r *http.Request, _ *principal) error {
	dest := r.PathValue("name")
	if err := s.requireDestination(dest); err != nil {
		return err
	}
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	list, err := s.snapshotList(r, dest, q.Get("unit"), q.Get("refresh") == "1" || q.Get("refresh") == "true", limit)
	if err != nil {
		return err
	}
	return ok(w, items(list))
}

func (s *Server) apiSnapshotsRefresh(w http.ResponseWriter, r *http.Request, _ *principal) error {
	dest := r.PathValue("name")
	if err := s.requireDestination(dest); err != nil {
		return err
	}
	list, err := s.snapshotList(r, dest, "", true, 0)
	if err != nil {
		return err
	}
	return ok(w, map[string]any{"snapshots": len(list)})
}

func (s *Server) getSnapshot(r *http.Request, dest, id string) (model.SnapshotInfo, error) {
	if row, err := s.store.GetSnapshot(r.Context(), dest, id); err == nil {
		var in model.SnapshotInfo
		if json.Unmarshal([]byte(row.Info), &in) == nil {
			return in, nil
		}
	}
	rt, eng, err := s.engineFor()
	if err != nil {
		return model.SnapshotInfo{}, err
	}
	defer rt.release()
	in, err := eng.Snapshot(r.Context(), dest, id)
	if err != nil {
		return model.SnapshotInfo{}, &apiError{Status: http.StatusNotFound, Code: "not_found", Message: redact.Error(err)}
	}
	return in, nil
}

func (s *Server) apiSnapshot(w http.ResponseWriter, r *http.Request, _ *principal) error {
	dest := r.PathValue("name")
	if err := s.requireDestination(dest); err != nil {
		return err
	}
	in, err := s.getSnapshot(r, dest, r.PathValue("id"))
	if err != nil {
		return err
	}
	return ok(w, in)
}

func (s *Server) forgetSnapshot(r *http.Request, p *principal, dest, id string) error {
	if err := s.requireDestination(dest); err != nil {
		return err
	}
	rt, eng, err := s.engineFor()
	if err != nil {
		return err
	}
	defer rt.release()
	// Defence in depth: never ask the engine to delete a protected snapshot.
	if in, err := eng.Snapshot(r.Context(), dest, id); err != nil {
		return err
	} else if in.Locked(s.now()) {
		return &apiError{Status: http.StatusConflict, Code: "snapshot_locked", Message: "snapshot is protected by a retention lock or legal hold"}
	}
	if err := eng.Forget(r.Context(), dest, id); err != nil {
		s.audit(r.Context(), p.Name(), "snapshot.forget.failed", dest+"/"+id, map[string]any{"error": redact.Error(err)}, s.clientIP(r))
		return &apiError{Status: http.StatusConflict, Code: "forget_failed", Message: redact.Error(err)}
	}
	_ = s.store.DeleteSnapshot(r.Context(), dest, id)
	s.audit(r.Context(), p.Name(), "snapshot.forget", dest+"/"+id, nil, s.clientIP(r))
	return nil
}

func (s *Server) apiSnapshotForget(w http.ResponseWriter, r *http.Request, p *principal) error {
	if err := s.forgetSnapshot(r, p, r.PathValue("name"), r.PathValue("id")); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) setHold(r *http.Request, p *principal, dest, id string, on bool) error {
	if err := s.requireDestination(dest); err != nil {
		return err
	}
	rt, eng, err := s.engineFor()
	if err != nil {
		return err
	}
	defer rt.release()
	if err := eng.SetLegalHold(r.Context(), dest, id, on); err != nil {
		return &apiError{Status: http.StatusConflict, Code: "legal_hold_failed", Message: redact.Error(err)}
	}
	if in, err := eng.Snapshot(r.Context(), dest, id); err == nil {
		b, _ := json.Marshal(in)
		_ = s.store.UpsertSnapshot(r.Context(), store.SnapshotRow{Destination: dest, ID: id, UnitKey: in.UnitKey, Time: in.Time, Size: in.Size, Info: string(b)})
	}
	s.audit(r.Context(), p.Name(), "snapshot.legal_hold", dest+"/"+id, map[string]any{"on": on}, s.clientIP(r))
	return nil
}

func (s *Server) apiSnapshotHold(w http.ResponseWriter, r *http.Request, p *principal) error {
	var req struct {
		On bool `json:"on"`
	}
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	if err := s.setHold(r, p, r.PathValue("name"), r.PathValue("id"), req.On); err != nil {
		return err
	}
	return ok(w, map[string]any{"legalHold": req.On})
}

func (s *Server) apiSnapshotFile(w http.ResponseWriter, r *http.Request, p *principal) error {
	dest, id := r.PathValue("name"), r.PathValue("id")
	if err := s.requireDestination(dest); err != nil {
		return err
	}
	q := r.URL.Query()
	filePath := strings.TrimPrefix(q.Get("path"), "/")
	if filePath == "" || strings.Contains(filePath, "..") {
		return errBadRequest("path is required and must be relative")
	}
	ref := q.Get("ref")
	if ref == "" {
		ref = "HEAD"
	}
	rt, eng, err := s.engineFor()
	if err != nil {
		return err
	}
	defer rt.release()
	s.audit(r.Context(), p.Name(), "snapshot.file.download", dest+"/"+id, map[string]any{"ref": ref, "path": filePath}, s.clientIP(r))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(filePath)}))
	w.Header().Set("Cache-Control", "no-store")
	cw := &countingWriter{w: w}
	if err := eng.RestoreFile(r.Context(), dest, id, ref, filePath, cw); err != nil {
		if cw.n == 0 {
			w.Header().Del("Content-Disposition")
			return &apiError{Status: http.StatusNotFound, Code: "not_found", Message: redact.Error(err)}
		}
		s.log.Error("streaming file failed mid-response", "error", redact.Error(err))
	}
	return nil
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(b []byte) (int, error) {
	n, err := c.w.Write(b)
	c.n += int64(n)
	return n, err
}

func (s *Server) apiStorage(w http.ResponseWriter, r *http.Request, _ *principal) error {
	sum, err := s.store.SnapshotSummary(r.Context())
	if err != nil {
		return err
	}
	return ok(w, items(sum))
}

// ---------------------------------------------------------------------------
// Keys
// ---------------------------------------------------------------------------

func (s *Server) apiKeys(w http.ResponseWriter, r *http.Request, _ *principal) error {
	dest := r.PathValue("name")
	if err := s.requireDestination(dest); err != nil {
		return err
	}
	rt, eng, err := s.engineFor()
	if err != nil {
		return err
	}
	defer rt.release()
	st, err := eng.KeyringStatus(r.Context(), dest)
	if err != nil {
		return &apiError{Status: http.StatusBadGateway, Code: "keyring_error", Message: redact.Error(err)}
	}
	return ok(w, st)
}

func (s *Server) rotateKey(r *http.Request, p *principal, dest string) error {
	if err := s.requireDestination(dest); err != nil {
		return err
	}
	rt, eng, err := s.engineFor()
	if err != nil {
		return err
	}
	defer rt.release()
	if err := eng.RotateKey(r.Context(), dest); err != nil {
		s.audit(r.Context(), p.Name(), "keys.rotate.failed", dest, map[string]any{"error": redact.Error(err)}, s.clientIP(r))
		return &apiError{Status: http.StatusBadGateway, Code: "keyring_error", Message: redact.Error(err)}
	}
	s.audit(r.Context(), p.Name(), "keys.rotate", dest, nil, s.clientIP(r))
	return nil
}

func (s *Server) apiKeysRotate(w http.ResponseWriter, r *http.Request, p *principal) error {
	if err := s.rotateKey(r, p, r.PathValue("name")); err != nil {
		return err
	}
	return ok(w, map[string]any{"rotated": true})
}

// exportKeys returns break-glass identities after re-authentication.
func (s *Server) exportKeys(r *http.Request, p *principal, dest, password string) (string, error) {
	if err := s.requireDestination(dest); err != nil {
		return "", err
	}
	if err := s.reauth(r.Context(), p, password); err != nil {
		s.audit(r.Context(), p.Name(), "keys.export.denied", dest, nil, s.clientIP(r))
		return "", err
	}
	rt, eng, err := s.engineFor()
	if err != nil {
		return "", err
	}
	defer rt.release()
	ids, err := eng.ExportIdentities(r.Context(), dest)
	if err != nil {
		return "", &apiError{Status: http.StatusBadGateway, Code: "keyring_error", Message: redact.Error(err)}
	}
	s.audit(r.Context(), p.Name(), "keys.export", dest, nil, s.clientIP(r))
	return ids, nil
}

func (s *Server) apiKeysExport(w http.ResponseWriter, r *http.Request, p *principal) error {
	var req struct {
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	ids, err := s.exportKeys(r, p, r.PathValue("name"), req.Password)
	if err != nil {
		return err
	}
	return ok(w, map[string]any{"identities": ids})
}

// ---------------------------------------------------------------------------
// Discover / doctor / schedules
// ---------------------------------------------------------------------------

func (s *Server) apiDiscover(w http.ResponseWriter, r *http.Request, _ *principal) error {
	var req struct {
		Policy  string   `json:"policy"`
		Sources []string `json:"sources"`
	}
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	if req.Policy == "" && len(req.Sources) == 0 {
		return errBadRequest("policy or sources required")
	}
	rt, eng, err := s.engineFor()
	if err != nil {
		return err
	}
	defer rt.release()
	units, err := eng.Discover(r.Context(), req.Policy, req.Sources)
	if err != nil {
		return &apiError{Status: http.StatusBadGateway, Code: "discover_failed", Message: redact.Error(err)}
	}
	return ok(w, items(units))
}

func (s *Server) apiDoctor(w http.ResponseWriter, r *http.Request, _ *principal) error {
	rt, eng, err := s.engineFor()
	if err != nil {
		return err
	}
	defer rt.release()
	return ok(w, eng.Doctor(r.Context()))
}

func (s *Server) apiSchedules(w http.ResponseWriter, _ *http.Request, _ *principal) error {
	return ok(w, items(s.sched.Entries()))
}

// ---------------------------------------------------------------------------
// Users / tokens
// ---------------------------------------------------------------------------

func (s *Server) apiUsers(w http.ResponseWriter, r *http.Request, _ *principal) error {
	us, err := s.store.ListUsers(r.Context())
	if err != nil {
		return err
	}
	return ok(w, items(us))
}

type userCreate struct {
	Username           string `json:"username"`
	Password           string `json:"password"`
	Role               string `json:"role"`
	DisplayName        string `json:"displayName,omitempty"`
	Email              string `json:"email,omitempty"`
	MustChangePassword *bool  `json:"mustChangePassword,omitempty"`
}

var usernameOK = func(u string) bool {
	if len(u) < 2 || len(u) > 64 {
		return false
	}
	for _, c := range u {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && !strings.ContainsRune("._-@", c) {
			return false
		}
	}
	return true
}

func (s *Server) createUser(r *http.Request, p *principal, req userCreate) (*store.User, error) {
	if !usernameOK(req.Username) {
		return nil, errBadRequest("username must be 2-64 characters of letters, digits, . _ - @")
	}
	if !auth.ValidRole(req.Role) {
		return nil, errBadRequest("role must be viewer, operator or admin")
	}
	if err := auth.CheckPasswordPolicy(req.Password, req.Username); err != nil {
		return nil, errBadRequest("%v", err)
	}
	h, err := auth.HashPassword(req.Password)
	if err != nil {
		return nil, err
	}
	u := &store.User{ID: auth.RandomID(), Username: req.Username, DisplayName: req.DisplayName, Email: req.Email, Role: req.Role, PasswordHash: h, MustChangePassword: config.BoolOr(req.MustChangePassword, true)}
	if err := s.store.CreateUser(r.Context(), u); err != nil {
		return nil, err
	}
	s.audit(r.Context(), p.Name(), "user.create", u.Username, map[string]any{"role": u.Role}, s.clientIP(r))
	return u, nil
}

func (s *Server) apiUserCreate(w http.ResponseWriter, r *http.Request, p *principal) error {
	var req userCreate
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	u, err := s.createUser(r, p, req)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, u)
	return nil
}

type userUpdate struct {
	Role        *string `json:"role,omitempty"`
	Disabled    *bool   `json:"disabled,omitempty"`
	DisplayName *string `json:"displayName,omitempty"`
	Email       *string `json:"email,omitempty"`
	Password    *string `json:"password,omitempty"` // admin reset; forces change
	Unlock      bool    `json:"unlock,omitempty"`
}

func (s *Server) countAdmins(r *http.Request) int {
	us, _ := s.store.ListUsers(r.Context())
	n := 0
	for _, u := range us {
		if u.Role == auth.RoleAdmin && !u.Disabled {
			n++
		}
	}
	return n
}

func (s *Server) updateUser(r *http.Request, p *principal, id string, req userUpdate) (*store.User, error) {
	u, err := s.store.GetUser(r.Context(), id)
	if err != nil {
		return nil, err
	}
	changes := map[string]any{}
	demoting := (req.Role != nil && *req.Role != auth.RoleAdmin) || (req.Disabled != nil && *req.Disabled)
	if u.Role == auth.RoleAdmin && !u.Disabled && demoting && s.countAdmins(r) <= 1 {
		return nil, &apiError{Status: http.StatusConflict, Code: "last_admin", Message: "cannot demote or disable the last active admin"}
	}
	if req.Role != nil {
		if !auth.ValidRole(*req.Role) {
			return nil, errBadRequest("invalid role")
		}
		if u.ID == p.User.ID && *req.Role != u.Role {
			return nil, &apiError{Status: http.StatusConflict, Code: "self_role_change", Message: "you cannot change your own role; ask another admin"}
		}
		u.Role, changes["role"] = *req.Role, *req.Role
	}
	if req.Disabled != nil {
		if *req.Disabled && u.ID == p.User.ID {
			return nil, errBadRequest("you cannot disable yourself")
		}
		u.Disabled, changes["disabled"] = *req.Disabled, *req.Disabled
	}
	if req.DisplayName != nil {
		u.DisplayName = *req.DisplayName
	}
	if req.Email != nil {
		u.Email = *req.Email
	}
	if req.Password != nil {
		if !u.Local() {
			return nil, errBadRequest("SSO accounts have no local password")
		}
		if err := auth.CheckPasswordPolicy(*req.Password, u.Username); err != nil {
			return nil, errBadRequest("%v", err)
		}
		h, err := auth.HashPassword(*req.Password)
		if err != nil {
			return nil, err
		}
		u.PasswordHash, u.MustChangePassword = h, true
		changes["passwordReset"] = true
	}
	if req.Unlock {
		u.FailedLogins, u.LockedUntil = 0, time.Time{}
		changes["unlocked"] = true
	}
	if err := s.store.UpdateUser(r.Context(), u); err != nil {
		return nil, err
	}
	if u.Disabled || req.Password != nil || req.Role != nil {
		_ = s.store.DeleteUserSessions(r.Context(), u.ID)
	}
	s.audit(r.Context(), p.Name(), "user.update", u.Username, changes, s.clientIP(r))
	return u, nil
}

func (s *Server) apiUserUpdate(w http.ResponseWriter, r *http.Request, p *principal) error {
	var req userUpdate
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	u, err := s.updateUser(r, p, r.PathValue("id"), req)
	if err != nil {
		return err
	}
	return ok(w, u)
}

func (s *Server) deleteUser(r *http.Request, p *principal, id string) error {
	if id == p.User.ID {
		return &apiError{Status: http.StatusConflict, Code: "self_delete", Message: "you cannot delete yourself"}
	}
	u, err := s.store.GetUser(r.Context(), id)
	if err != nil {
		return err
	}
	if u.Role == auth.RoleAdmin && !u.Disabled && s.countAdmins(r) <= 1 {
		return &apiError{Status: http.StatusConflict, Code: "last_admin", Message: "cannot delete the last active admin"}
	}
	if err := s.store.DeleteUser(r.Context(), id); err != nil {
		return err
	}
	s.audit(r.Context(), p.Name(), "user.delete", u.Username, nil, s.clientIP(r))
	return nil
}

func (s *Server) apiUserDelete(w http.ResponseWriter, r *http.Request, p *principal) error {
	if err := s.deleteUser(r, p, r.PathValue("id")); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) apiTokens(w http.ResponseWriter, r *http.Request, p *principal) error {
	uid := p.User.ID
	if auth.Allows(p.Role, auth.RoleAdmin) && r.URL.Query().Get("all") == "true" {
		uid = ""
	}
	ts, err := s.store.ListTokens(r.Context(), uid)
	if err != nil {
		return err
	}
	return ok(w, items(ts))
}

// defaultTokenDays is the lifetime of API tokens created without
// expiresInDays.
const defaultTokenDays = 90

type tokenCreate struct {
	Name string `json:"name"`
	Role string `json:"role,omitempty"`
	// ExpiresInDays is the token's lifetime: omitted means
	// defaultTokenDays, 0 means it never expires.
	ExpiresInDays *int `json:"expiresInDays,omitempty"`
}

// createToken issues an API token for the caller, capped to their role.
func (s *Server) createToken(r *http.Request, p *principal, req tokenCreate) (string, *store.APIToken, error) {
	if p.Via == "token" {
		return "", nil, &apiError{Status: http.StatusForbidden, Code: "forbidden", Message: "API tokens cannot create other tokens"}
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" || len(req.Name) > 100 {
		return "", nil, errBadRequest("name is required (max 100 characters)")
	}
	role := req.Role
	if role == "" {
		role = p.Role
	}
	if !auth.ValidRole(role) {
		return "", nil, errBadRequest("invalid role")
	}
	if !auth.Allows(p.Role, role) {
		return "", nil, &apiError{Status: http.StatusForbidden, Code: "forbidden", Message: "a token cannot have a higher role than its owner (" + p.Role + ")"}
	}
	days := defaultTokenDays
	if req.ExpiresInDays != nil {
		days = *req.ExpiresInDays
	}
	if days < 0 || days > 3650 {
		return "", nil, errBadRequest("expiresInDays must be between 0 (never) and 3650")
	}
	plain, prefix, hash := auth.NewAPIToken()
	t := &store.APIToken{ID: auth.RandomID(), UserID: p.User.ID, Name: req.Name, Prefix: prefix, Hash: hash, Role: role}
	if days > 0 {
		t.Expires = s.now().Add(time.Duration(days) * 24 * time.Hour)
	}
	if err := s.store.CreateToken(r.Context(), t); err != nil {
		return "", nil, err
	}
	s.audit(r.Context(), p.Name(), "token.create", t.Name, map[string]any{"role": role, "prefix": prefix}, s.clientIP(r))
	return plain, t, nil
}

func (s *Server) apiTokenCreate(w http.ResponseWriter, r *http.Request, p *principal) error {
	var req tokenCreate
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	plain, t, err := s.createToken(r, p, req)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, map[string]any{"token": plain, "info": t, "note": "store this token now; it cannot be shown again"})
	return nil
}

func (s *Server) deleteToken(r *http.Request, p *principal, id string) error {
	ts, err := s.store.ListTokens(r.Context(), "")
	if err != nil {
		return err
	}
	for _, t := range ts {
		if t.ID == id {
			if t.UserID != p.User.ID && !auth.Allows(p.Role, auth.RoleAdmin) {
				return errForbidden
			}
			if err := s.store.DeleteToken(r.Context(), id); err != nil {
				return err
			}
			s.audit(r.Context(), p.Name(), "token.delete", t.Name, map[string]any{"prefix": t.Prefix}, s.clientIP(r))
			return nil
		}
	}
	return errNotFound("token")
}

func (s *Server) apiTokenDelete(w http.ResponseWriter, r *http.Request, p *principal) error {
	if err := s.deleteToken(r, p, r.PathValue("id")); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// ---------------------------------------------------------------------------
// Audit
// ---------------------------------------------------------------------------

func (s *Server) apiAudit(w http.ResponseWriter, r *http.Request, _ *principal) error {
	before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	es, err := s.store.ListAudit(r.Context(), before, limit)
	if err != nil {
		return err
	}
	next := ""
	if len(es) > 0 && (limit <= 0 && len(es) == 100 || len(es) == limit) {
		next = strconv.FormatInt(es[len(es)-1].Seq, 10)
	}
	return ok(w, map[string]any{"items": es, "nextBefore": next})
}

type auditVerifyResult struct {
	Intact   bool   `json:"intact"`
	Checked  int64  `json:"checked"`
	BrokenAt int64  `json:"brokenAt,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

func (s *Server) verifyAudit(r *http.Request) (auditVerifyResult, error) {
	n, broken, reason, err := store.VerifyAudit(r.Context(), s.store)
	return auditVerifyResult{Intact: broken == 0, Checked: n, BrokenAt: broken, Reason: reason}, err
}

func (s *Server) apiAuditVerify(w http.ResponseWriter, r *http.Request, _ *principal) error {
	res, err := s.verifyAudit(r)
	if err != nil {
		return err
	}
	return ok(w, res)
}

func (s *Server) apiAuditExport(w http.ResponseWriter, r *http.Request, p *principal) error {
	s.audit(r.Context(), p.Name(), "audit.export", "", nil, s.clientIP(r))
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Content-Disposition", `attachment; filename="bilge-pump-audit.jsonl"`)
	enc := json.NewEncoder(w)
	err := s.store.IterateAudit(r.Context(), func(e store.AuditEntry) error { return enc.Encode(e) })
	if err != nil {
		s.log.Error("exporting audit log", "error", err)
	}
	return nil
}
