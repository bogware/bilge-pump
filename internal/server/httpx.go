package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"strings"
	"time"

	"github.com/bogware/bilge-pump/internal/redact"
	"github.com/bogware/bilge-pump/internal/server/auth"
	"github.com/bogware/bilge-pump/internal/server/store"
)

type ctxKey int

const (
	ctxRequestID ctxKey = iota
	ctxPrincipal
	ctxRequestLog
)

// requestLog collects what inner handlers learn about a request (the
// authenticated user) for the access log written by withRequestMeta.
type requestLog struct{ user string }

// apiError is the JSON error envelope: {"error":{"code":"...","message":"..."}}.
type apiError struct {
	Status   int      `json:"-"`
	Code     string   `json:"code"`
	Message  string   `json:"message"`
	Problems []string `json:"problems,omitempty"`
}

func (e *apiError) Error() string { return e.Message }

func errBadRequest(format string, args ...any) *apiError {
	return &apiError{Status: http.StatusBadRequest, Code: "bad_request", Message: fmt.Sprintf(format, args...)}
}

func errNotFound(what string) *apiError {
	return &apiError{Status: http.StatusNotFound, Code: "not_found", Message: what + " not found"}
}

var (
	errUnauthorized = &apiError{Status: http.StatusUnauthorized, Code: "unauthorized", Message: "authentication required"}
	errForbidden    = &apiError{Status: http.StatusForbidden, Code: "forbidden", Message: "insufficient privileges"}
	errDBMode       = &apiError{Status: http.StatusConflict, Code: "config_read_only", Message: "configuration is managed by file (server.configMode: file); edit the file instead"}
	errPwChange     = &apiError{Status: http.StatusForbidden, Code: "password_change_required", Message: "you must change your password before continuing"}
	errCSRF         = &apiError{Status: http.StatusForbidden, Code: "csrf", Message: "missing or invalid CSRF token"}
)

func errUnavailable(err error) *apiError {
	return &apiError{Status: http.StatusServiceUnavailable, Code: "engine_unavailable", Message: "engine unavailable: " + redact.Error(err)}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(true)
	_ = enc.Encode(v)
}

// writeError writes the error envelope, mapping well-known errors.
func writeError(w http.ResponseWriter, err error) {
	var ae *apiError
	switch {
	case errors.As(err, &ae):
	case errors.Is(err, store.ErrNotFound):
		ae = errNotFound("resource")
	case errors.Is(err, store.ErrDuplicate):
		ae = &apiError{Status: http.StatusConflict, Code: "conflict", Message: "resource already exists"}
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		ae = &apiError{Status: http.StatusGatewayTimeout, Code: "timeout", Message: "request cancelled or timed out"}
	default:
		ae = &apiError{Status: http.StatusInternalServerError, Code: "internal", Message: redact.Error(err)}
	}
	body := map[string]any{"code": ae.Code, "message": ae.Message}
	if id := w.Header().Get("X-Request-ID"); id != "" {
		body["requestId"] = id
	}
	if len(ae.Problems) > 0 {
		body["problems"] = ae.Problems
	}
	writeJSON(w, ae.Status, map[string]any{"error": body})
}

// decodeJSON strictly decodes a JSON request body.
func decodeJSON(r *http.Request, v any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		if errors.Is(err, io.EOF) {
			return errBadRequest("request body required")
		}
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return &apiError{Status: http.StatusRequestEntityTooLarge, Code: "body_too_large", Message: fmt.Sprintf("request body exceeds %d bytes", mbe.Limit)}
		}
		return errBadRequest("invalid JSON body: %v", err)
	}
	if dec.More() {
		return errBadRequest("request body must contain a single JSON value")
	}
	return nil
}

// ---------------------------------------------------------------------------
// Client address / trusted proxies
// ---------------------------------------------------------------------------

func (s *Server) trusted(addr netip.Addr) bool {
	for _, c := range s.bootstrap.Server.TrustedProxies {
		if p, err := netip.ParsePrefix(c); err == nil && p.Contains(addr) {
			return true
		}
		if a, err := netip.ParseAddr(c); err == nil && a == addr {
			return true
		}
	}
	return false
}

func remoteAddr(r *http.Request) (netip.Addr, bool) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	a, err := netip.ParseAddr(host)
	return a.Unmap(), err == nil
}

// clientIP returns the client address, honouring X-Forwarded-For only when
// the connection comes from a trusted proxy (walking right to left).
func (s *Server) clientIP(r *http.Request) string {
	ra, ok := remoteAddr(r)
	if !ok {
		return r.RemoteAddr
	}
	if !s.trusted(ra) {
		return ra.String()
	}
	parts := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
	for i := len(parts) - 1; i >= 0; i-- {
		a, err := netip.ParseAddr(strings.TrimSpace(parts[i]))
		if err != nil {
			break
		}
		a = a.Unmap()
		if !s.trusted(a) {
			return a.String()
		}
	}
	return ra.String()
}

func (s *Server) requestIsHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	if ra, ok := remoteAddr(r); ok && s.trusted(ra) {
		return strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	}
	return false
}

// secureCookies reports whether cookies must carry the Secure attribute.
func (s *Server) secureCookies(r *http.Request) bool {
	return s.bootstrap.Server.TLS != nil || strings.HasPrefix(strings.ToLower(s.bootstrap.Server.PublicURL), "https://") || s.requestIsHTTPS(r)
}

// ---------------------------------------------------------------------------
// Middleware
// ---------------------------------------------------------------------------

type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(b)
	r.bytes += int64(n)
	return n, err
}

// Flush supports SSE through the recorder.
func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

var reqIDRE = regexp.MustCompile(`^[A-Za-z0-9._\-]{8,64}$`)

func (s *Server) withRequestMeta(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		id := r.Header.Get("X-Request-ID")
		if ra, ok := remoteAddr(r); !ok || !s.trusted(ra) || !reqIDRE.MatchString(id) {
			id = auth.RandomID()
		}
		w.Header().Set("X-Request-ID", id)
		ctx := context.WithValue(r.Context(), ctxRequestID, id)
		meta := &requestLog{}
		ctx = context.WithValue(ctx, ctxRequestLog, meta)
		rec := &statusRecorder{ResponseWriter: w}
		defer func() {
			if p := recover(); p != nil {
				s.log.Error("panic serving request", "requestId", id, "path", r.URL.Path, "panic", redact.String(fmt.Sprint(p)))
				if rec.status == 0 {
					writeError(rec, &apiError{Status: http.StatusInternalServerError, Code: "internal", Message: "internal error"})
				}
			}
			if r.URL.Path == "/healthz" || strings.HasPrefix(r.URL.Path, "/static/") {
				return
			}
			user := meta.user
			s.log.Info("http request", "requestId", id, "method", r.Method, "path", redact.String(r.URL.Path),
				"status", rec.status, "bytes", rec.bytes, "durationMs", time.Since(start).Milliseconds(),
				"ip", s.clientIP(r), "user", user)
		}()
		next.ServeHTTP(rec, r.WithContext(ctx))
	})
}

// securityHeaders sets a strict baseline for every response.
func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; font-src 'self'; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=(), usb=()")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		if s.requestIsHTTPS(r) || s.bootstrap.Server.TLS != nil {
			h.Set("Strict-Transport-Security", "max-age=63072000; includeSubDomains")
		}
		next.ServeHTTP(w, r)
	})
}

// limitBody caps request body sizes.
func limitBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		limit := int64(maxBodyBytes)
		if strings.HasPrefix(r.URL.Path, "/api/v1/config") || strings.HasPrefix(r.URL.Path, "/config") {
			limit = maxConfigBodySize
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		next.ServeHTTP(w, r)
	})
}

// audit appends an audit record; failures are logged, never fatal.
func (s *Server) audit(ctx context.Context, actor, action, target string, details map[string]any, ip string) {
	d := ""
	if len(details) > 0 {
		if b, err := json.Marshal(details); err == nil {
			d = redact.String(string(b))
		}
	}
	if ctx == nil || ctx.Err() != nil {
		ctx = context.Background()
	}
	if err := s.store.AppendAudit(ctx, &store.AuditEntry{Actor: actor, Action: action, Target: target, Details: d, IP: ip}); err != nil {
		s.log.Error("writing audit log", "action", action, "error", err)
	}
}
