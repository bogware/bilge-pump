package server

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/bogware/bilge-pump/internal/server/web"
)

//go:embed openapi.yaml
var openapiYAML []byte

var (
	openapiOnce sync.Once
	openapiJSON []byte
)

func openapiDoc() []byte {
	openapiOnce.Do(func() {
		j, err := yaml.YAMLToJSON(openapiYAML)
		if err != nil {
			j = []byte(`{"error":"invalid embedded OpenAPI document"}`)
		}
		openapiJSON = j
	})
	return openapiJSON
}

func (s *Server) buildHandler() http.Handler {
	mux := http.NewServeMux()
	for _, rt := range s.apiRoutes() {
		mux.Handle(rt.Method+" "+rt.Pattern, s.wrapAPI(rt))
	}
	mux.HandleFunc("GET /api/v1/auth/oidc/login", s.handleOIDCLogin)
	mux.HandleFunc("GET /api/v1/auth/oidc/callback", s.handleOIDCCallback)
	mux.HandleFunc("GET /api/v1/openapi.json", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(openapiDoc())
	})
	mux.HandleFunc("GET /api/v1/openapi.yaml", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/yaml")
		_, _ = w.Write(openapiYAML)
	})
	mux.HandleFunc("/api/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, errNotFound("endpoint"))
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /readyz", s.handleReady)
	mux.HandleFunc("GET /metrics", s.handleMetrics)
	mux.Handle("GET /static/", http.StripPrefix("/static/", web.StaticHandler()))
	s.webRoutes(mux)

	cop := http.NewCrossOriginProtection()
	if pu := strings.TrimRight(s.bootstrap.Server.PublicURL, "/"); pu != "" {
		if err := cop.AddTrustedOrigin(pu); err != nil {
			s.log.Warn("server.publicUrl is not a valid origin for cross-origin protection", "error", err)
		}
	}
	cop.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.log.Warn("blocked cross-origin request", "path", r.URL.Path, "origin", r.Header.Get("Origin"))
		writeError(w, &apiError{Status: http.StatusForbidden, Code: "cross_origin", Message: "cross-origin request blocked"})
	}))

	var h http.Handler = mux
	h = s.withPrincipal(h)
	h = limitBody(h)
	h = cop.Handler(h)
	h = s.securityHeaders(h)
	h = s.withRequestMeta(h)
	return h
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	status := map[string]string{"store": "ok", "engine": "ok"}
	code := http.StatusOK
	if err := s.store.Ping(ctx); err != nil {
		status["store"] = "unavailable"
		code = http.StatusServiceUnavailable
	}
	if rt := s.current(); rt == nil || rt.eng == nil {
		// Configuration problems do not fail readiness: the console must stay
		// reachable to fix them.
		status["engine"] = "degraded"
	}
	writeJSON(w, code, status)
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if s.tel == nil {
		http.NotFound(w, r)
		return
	}
	if want := os.Getenv("BILGE_PUMP_METRICS_TOKEN"); want != "" {
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="metrics"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	}
	s.tel.MetricsHandler().ServeHTTP(w, r)
}
