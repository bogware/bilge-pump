package azuredevops

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/guard"
	"github.com/bogware/bilge-pump/internal/provider"
)

// fakeADO is a minimal in-memory Azure DevOps Server (collection layout:
// every service under one host) for tests.
type fakeADO struct {
	t      *testing.T
	srv    *httptest.Server
	mu     sync.Mutex
	routes []route
	calls  []string // "METHOD path"
	bodies map[string][]string
	reqs   []fakeReq // every request, in order
}

// fakeReq is one request received by the fake.
type fakeReq struct {
	Method string
	Path   string
	Query  url.Values
	Body   string
}

func (r fakeReq) String() string { return r.Method + " " + r.Path }

type route struct {
	method string
	re     *regexp.Regexp
	h      func(w http.ResponseWriter, r *http.Request, m []string, body []byte)
}

func newFake(t *testing.T) *fakeADO {
	f := &fakeADO{t: t, bodies: map[string][]string{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeADO) on(method, pattern string, h func(w http.ResponseWriter, r *http.Request, m []string, body []byte)) {
	f.routes = append(f.routes, route{method: method, re: regexp.MustCompile("^" + pattern + "$"), h: h})
}

func (f *fakeADO) json(method, pattern string, v any) {
	f.on(method, pattern, func(w http.ResponseWriter, _ *http.Request, _ []string, _ []byte) { writeJSON(w, v) })
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func list(items ...any) map[string]any { return map[string]any{"count": len(items), "value": items} }

func (f *fakeADO) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Basic ") {
		http.Error(w, `{"message":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	if r.URL.Query().Get("api-version") == "" && !strings.Contains(r.URL.Path, "/_api/") { // the web UI's endpoints take none
		http.Error(w, `{"message":"api-version missing"}`, http.StatusBadRequest)
		return
	}
	key := r.Method + " " + r.URL.Path
	f.mu.Lock()
	f.calls = append(f.calls, key)
	f.bodies[key] = append(f.bodies[key], string(body))
	f.reqs = append(f.reqs, fakeReq{Method: r.Method, Path: r.URL.Path, Query: r.URL.Query(), Body: string(body)})
	f.mu.Unlock()
	for _, rt := range f.routes {
		if rt.method != r.Method {
			continue
		}
		if m := rt.re.FindStringSubmatch(r.URL.Path); m != nil {
			rt.h(w, r, m, body)
			return
		}
	}
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write([]byte(`{"message":"no route ` + key + `"}`))
}

func (f *fakeADO) count(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

// mutations returns every received request that is not a GET, HEAD or
// OPTIONS (including read-only POST queries).
func (f *fakeADO) mutations() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, r := range f.reqs {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
		default:
			out = append(out, r.String())
		}
	}
	return out
}

// readOnlyPOSTPath matches the read-only POST queries the provider sends.
var readOnlyPOSTPath = regexp.MustCompile(`(?i)/_apis/wit/(wiql|workitemsbatch)$`)

// writes returns received requests that can change state: mutations
// except the read-only POST queries.
func (f *fakeADO) writes() []string {
	var out []string
	for _, m := range f.mutations() {
		if strings.HasPrefix(m, "POST ") && readOnlyPOSTPath.MatchString(m) {
			continue
		}
		out = append(out, m)
	}
	return out
}

// requests returns received requests matching method and path pattern.
func (f *fakeADO) requests(method, pattern string) []fakeReq {
	re := regexp.MustCompile("^" + pattern + "$")
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fakeReq
	for _, r := range f.reqs {
		if r.Method == method && re.MatchString(r.Path) {
			out = append(out, r)
		}
	}
	return out
}

// newTestProvider builds a provider against the fake with a PAT and no-op sleeps.
func newTestProvider(t *testing.T, f *fakeADO, ado config.AzureDevOpsSource) (*Provider, *[]time.Duration) {
	t.Helper()
	ado.URL = f.srv.URL
	ado.Auth = config.AzureAuth{Method: "pat", Token: "env:ADO_PAT"}
	src := config.Source{Name: "ado", Type: Kind, AzureDevOps: &ado, HTTP: config.HTTPClient{RequestsPerSecond: 1000, Burst: 1000, MaxRetries: 3}}
	pv, err := New(context.Background(), src, provider.Options{Secrets: func(context.Context, config.SecretRef) (string, error) {
		return "example-pat-value-0000", nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	p := pv.(*Provider)
	var slept []time.Duration
	var mu sync.Mutex
	p.c.sleep = func(ctx context.Context, d time.Duration) error {
		mu.Lock()
		slept = append(slept, d)
		mu.Unlock()
		return ctx.Err()
	}
	return p, &slept
}

// writeCtx returns a context with a write-mode guard on ledger l.
func writeCtx(l *guard.Ledger) context.Context {
	return guard.WithGuard(context.Background(), guard.New(guard.Write, l, "restore-1"))
}

// projectResource is the guard resource of a project on the fake's host.
func projectResource(p *Provider, org, name, id string) guard.Resource {
	return guard.Resource{Provider: Kind, Host: p.hostName(), Kind: guard.KindProject, Owner: org, Name: name, ID: id}
}

// ownedProjectCtx returns a write context whose ledger records the project
// as created by bilge-pump.
func ownedProjectCtx(t *testing.T, p *Provider, org, name, id string) (context.Context, *guard.Ledger) {
	t.Helper()
	l := guard.NewMemoryLedger()
	if err := l.Own(guard.Entry{Resource: projectResource(p, org, name, id), How: guard.HowCreated}); err != nil {
		t.Fatal(err)
	}
	return writeCtx(l), l
}

func mustDeny(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, guard.ErrDenied) {
		t.Fatalf("expected a write guard refusal, got %v", err)
	}
}

func fabrikamProject(f *fakeADO) {
	f.json("GET", "/contoso/_apis/projects/(Fabrikam|p-fab)", map[string]any{"id": "p-fab", "name": "Fabrikam", "visibility": "private"})
}
