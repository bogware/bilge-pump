package github

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/provider"
)

const testToken = "ghp_EXAMPLEEXAMPLEEXAMPLEEXAMPLE0000"

// fakeClock advances instantly when slept.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	sleeps []time.Duration
}

func newFakeClock() *fakeClock { return &fakeClock{now: time.Now()} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	c.mu.Lock()
	c.sleeps = append(c.sleeps, d)
	c.now = c.now.Add(d)
	c.mu.Unlock()
	return ctx.Err()
}

func (c *fakeClock) slept() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.sleeps...)
}

type call struct {
	Method string
	Path   string
	Query  string
	Body   []byte
	Auth   string
}

// fakeGitHub simulates the subset of GitHub REST/GraphQL used by a test.
// Routes are registered without the /api/v3 prefix. Unregistered routes
// return 404.
type fakeGitHub struct {
	t      *testing.T
	srv    *httptest.Server
	mu     sync.Mutex
	routes map[string]http.HandlerFunc
	calls  []call
	gql    func(t *testing.T, query string, vars map[string]any) any
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	t.Helper()
	f := &fakeGitHub{t: t, routes: map[string]http.HandlerFunc{}}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeGitHub) apiURL() string { return f.srv.URL + "/api/v3/" }

func (f *fakeGitHub) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	p := strings.TrimPrefix(r.URL.Path, "/api/v3")
	f.mu.Lock()
	f.calls = append(f.calls, call{Method: r.Method, Path: p, Query: r.URL.RawQuery, Body: body, Auth: r.Header.Get("Authorization")})
	h := f.routes[r.Method+" "+p]
	gql := f.gql
	f.mu.Unlock()
	if p == "/api/graphql" && r.Method == http.MethodPost && gql != nil {
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.Unmarshal(body, &req)
		writeJSON(w, http.StatusOK, gql(f.t, req.Query, req.Variables))
		return
	}
	if h == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
		return
	}
	r.Body = io.NopCloser(strings.NewReader(string(body)))
	h(w, r)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if v != nil {
		_ = json.NewEncoder(w).Encode(v)
	}
}

func (f *fakeGitHub) handle(method, path string, h http.HandlerFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.routes[method+" "+path] = h
}

func (f *fakeGitHub) json(method, path string, status int, v any) {
	f.handle(method, path, func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, status, v) })
}

// pages serves a paginated list using Link headers.
func (f *fakeGitHub) pages(path string, pages ...[]any) {
	f.handle(http.MethodGet, path, func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if n < 1 {
			n = 1
		}
		if n < len(pages) {
			q := r.URL.Query()
			q.Set("page", strconv.Itoa(n+1))
			w.Header().Set("Link", fmt.Sprintf(`<%s%s?%s>; rel="next"`, f.srv.URL, r.URL.Path, q.Encode()))
		}
		var items []any
		if n <= len(pages) {
			items = pages[n-1]
		}
		if items == nil {
			items = []any{}
		}
		writeJSON(w, http.StatusOK, items)
	})
}

func (f *fakeGitHub) list(path string, items ...any) { f.pages(path, items) }

func (f *fakeGitHub) callsMatching(method, prefix string) []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []call
	for _, c := range f.calls {
		if (method == "" || c.Method == method) && strings.HasPrefix(c.Path, prefix) {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeGitHub) allCalls() []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]call(nil), f.calls...)
}

// caBundle writes the test server certificate so the provider trusts it.
func (f *fakeGitHub) caBundle(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "ca.pem")
	cert := f.srv.Certificate()
	if err := os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// newTestProvider builds a token-authenticated provider against f.
func newTestProvider(t *testing.T, f *fakeGitHub, gh config.GitHubSource, clk *fakeClock) *Provider {
	t.Helper()
	if gh.APIURL == "" {
		gh.APIURL = f.apiURL()
	}
	if gh.Auth.Method == "" {
		gh.Auth = config.GitHubAuth{Method: "token", Token: "env:TEST_TOKEN"}
	}
	src := config.Source{Name: "gh", Type: "github", GitHub: &gh, HTTP: config.HTTPClient{CABundle: f.caBundle(t), MaxRetries: 3}}
	secrets := func(_ context.Context, ref config.SecretRef) (string, error) {
		switch ref {
		case "env:TEST_TOKEN":
			return testToken, nil
		case "env:TEST_KEY":
			return testAppKeyPEM, nil
		}
		return "", nil
	}
	gap := time.Duration(0)
	if clk == nil {
		clk = newFakeClock()
	}
	p, err := newProvider(context.Background(), src, provider.Options{Secrets: secrets, UserAgent: "bilge-pump-test"}, deps{clock: clk, mutationGap: &gap})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// testAppKeyPEM is set by tests that need GitHub App auth.
var testAppKeyPEM string

// repoJSON returns a REST repository object.
func repoJSON(f *fakeGitHub, owner, name string, extra map[string]any) map[string]any {
	host := strings.TrimPrefix(f.srv.URL, "https://")
	r := map[string]any{
		"id": 1000 + len(name), "node_id": "R_" + name, "name": name, "full_name": owner + "/" + name,
		"owner":          map[string]any{"login": owner},
		"clone_url":      "https://" + host + "/" + owner + "/" + name + ".git",
		"ssh_url":        "git@" + host + ":" + owner + "/" + name + ".git",
		"html_url":       "https://" + host + "/" + owner + "/" + name,
		"default_branch": "main", "visibility": "private", "private": true,
		"has_wiki": true, "has_issues": true, "has_discussions": true, "size": 42,
		"created_at": "2024-01-01T00:00:00Z", "pushed_at": "2024-06-01T00:00:00Z",
		"topics": []any{"go"},
	}
	for k, v := range extra {
		r[k] = v
	}
	return r
}
