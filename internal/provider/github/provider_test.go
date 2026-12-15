package github

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/guard"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
)

func TestDeriveEndpoints(t *testing.T) {
	cases := []struct {
		api, graphql, upload, web, host string
	}{
		{"", "https://api.github.com/graphql", "https://uploads.github.com/", "https://github.com", "github.com"},
		{"https://api.contoso.ghe.com", "https://api.contoso.ghe.com/graphql", "https://uploads.contoso.ghe.com/", "https://contoso.ghe.com", "contoso.ghe.com"},
		{"https://ghe.example.com/api/v3", "https://ghe.example.com/api/graphql", "https://ghe.example.com/api/uploads/", "https://ghe.example.com", "ghe.example.com"},
	}
	for _, c := range cases {
		e, err := deriveEndpoints(c.api, "")
		if err != nil {
			t.Fatal(err)
		}
		if e.GraphQL != c.graphql || e.Upload != c.upload || e.Web != c.web || e.WebHost != c.host {
			t.Errorf("%q: got %+v", c.api, e)
		}
		if !strings.HasSuffix(e.API, "/") {
			t.Errorf("%q: API must end with /", c.api)
		}
	}
	if _, err := deriveEndpoints("ftp://x", ""); err == nil {
		t.Error("expected error for bad scheme")
	}
	e, _ := deriveEndpoints("https://ghe.example.com/api/v3/", "https://gql.example.com/q")
	if e.GraphQL != "https://gql.example.com/q" {
		t.Errorf("graphql override ignored: %s", e.GraphQL)
	}
}

type captureRT struct{ auth []string }

func (c *captureRT) RoundTrip(r *http.Request) (*http.Response, error) {
	c.auth = append(c.auth, r.Header.Get("Authorization"))
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Header: http.Header{}, Request: r}, nil
}

func TestAuthTransportOnlyTrustedHosts(t *testing.T) {
	cap := &captureRT{}
	at := &authTransport{next: cap, token: func(context.Context) (string, error) { return testToken, nil }, scheme: "token", hosts: map[string]bool{"https://api.github.com:443": true}}
	for _, u := range []string{"https://api.github.com/user", "https://objects.githubusercontent.com/asset"} {
		req, _ := http.NewRequest(http.MethodGet, u, nil)
		if u != "https://api.github.com/user" {
			req.Header.Set("Authorization", "token leaked")
		}
		if _, err := at.RoundTrip(req); err != nil {
			t.Fatal(err)
		}
	}
	if cap.auth[0] != "token "+testToken {
		t.Errorf("trusted host: got %q", cap.auth[0])
	}
	if cap.auth[1] != "" {
		t.Errorf("untrusted host must not receive credentials, got %q", cap.auth[1])
	}
}

func TestSecondaryRateLimitRetry(t *testing.T) {
	f := newFakeGitHub(t)
	var n atomic.Int32
	f.handle(http.MethodGet, "/user", func(w http.ResponseWriter, _ *http.Request) {
		switch n.Add(1) {
		case 1:
			writeJSON(w, http.StatusForbidden, map[string]any{"message": "You have exceeded a secondary rate limit."})
		case 2:
			w.Header().Set("Retry-After", "7")
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"message": "slow down"})
		default:
			writeJSON(w, http.StatusOK, map[string]any{"login": "octo-user"})
		}
	})
	clk := newFakeClock()
	p := newTestProvider(t, f, config.GitHubSource{Organizations: []string{"example-org"}}, clk)
	var logs strings.Builder
	p.rt.log = slog.New(slog.NewTextHandler(&logs, nil))
	var me struct {
		Login string `json:"login"`
	}
	if _, err := p.auth.tokAPI.get(context.Background(), "user", &me); err != nil {
		t.Fatal(err)
	}
	if me.Login != "octo-user" || n.Load() != 3 {
		t.Fatalf("login=%q calls=%d", me.Login, n.Load())
	}
	s := clk.slept()
	if len(s) != 2 || s[0] < 30*time.Second || s[1] != 7*time.Second {
		t.Fatalf("unexpected sleeps %v", s)
	}
	// The long wait is reported (a waiting restore must not look hung);
	// the short one is not.
	if got := logs.String(); strings.Count(got, "rate limit reached") != 1 || !strings.Contains(got, "GET /api/v3/user") {
		t.Errorf("log = %q", got)
	}
}

func TestPrimaryRateLimitWait(t *testing.T) {
	f := newFakeGitHub(t)
	clk := newFakeClock()
	reset := clk.Now().Add(2 * time.Minute).Unix()
	var n atomic.Int32
	f.handle(http.MethodGet, "/user", func(w http.ResponseWriter, _ *http.Request) {
		switch n.Add(1) {
		case 1:
			// Budget exhausted by this request.
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", itoa(reset))
			writeJSON(w, http.StatusOK, map[string]any{"login": "octo-user"})
		case 2:
			// Server still enforces the limit once.
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", itoa(reset+60))
			writeJSON(w, http.StatusForbidden, map[string]any{"message": "API rate limit exceeded"})
		default:
			writeJSON(w, http.StatusOK, map[string]any{"login": "octo-user"})
		}
	})
	p := newTestProvider(t, f, config.GitHubSource{Organizations: []string{"example-org"}}, clk)
	for i := 0; i < 2; i++ {
		if _, err := p.auth.tokAPI.get(context.Background(), "user", nil); err != nil {
			t.Fatal(err)
		}
	}
	var total time.Duration
	for _, s := range clk.slept() {
		total += s
	}
	if total < 3*time.Minute-time.Second {
		t.Fatalf("expected to wait for both resets, slept %v (%v)", total, clk.slept())
	}
	if n.Load() != 3 {
		t.Fatalf("calls=%d", n.Load())
	}
}

// TestRateLimitBudgetsAreSeparate: the REST limit of one installation must
// not hold up GraphQL or another installation, and is reported once.
func TestRateLimitBudgetsAreSeparate(t *testing.T) {
	clk := newFakeClock()
	var logs strings.Builder
	rt := newRetryTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		h := http.Header{}
		if r.Header.Get("Authorization") == "token one" && r.URL.Path == "/user" {
			h.Set("X-RateLimit-Remaining", "0")
			h.Set("X-RateLimit-Reset", itoa(clk.Now().Add(30*time.Minute).Unix()))
		}
		return &http.Response{StatusCode: http.StatusOK, Header: h, Body: http.NoBody, Request: r}, nil
	}), config.HTTPClient{}, clk)
	rt.log = slog.New(slog.NewTextHandler(&logs, nil))
	rt.mutationGap = 0
	send := func(token, path string) (slept bool) {
		before := len(clk.slept())
		method := http.MethodGet
		if path == "/graphql" {
			method = http.MethodPost
		}
		r, _ := http.NewRequest(method, "https://api.github.com"+path, http.NoBody)
		r.Header.Set("Authorization", "token "+token)
		resp, err := rt.RoundTrip(r)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return len(clk.slept()) > before
	}
	if send("one", "/user") || send("one", "/graphql") || send("two", "/user") {
		t.Error("waited for another budget")
	}
	if !strings.Contains(logs.String(), "api=core") || strings.Count(logs.String(), "rate limit used up") != 1 {
		t.Errorf("log = %q", logs.String())
	}
	if !send("one", "/user") {
		t.Error("did not wait for the exhausted budget")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func providerTarget(owner, name string, create bool) provider.RepoTarget {
	return provider.RepoTarget{Owner: owner, Name: name, Create: create}
}

func decodeJSONBody(r *http.Request, v any) error { return json.NewDecoder(r.Body).Decode(v) }

func TestDiscover(t *testing.T) {
	f := newFakeGitHub(t)
	f.gql = func(t *testing.T, q string, vars map[string]any) any {
		if !strings.Contains(q, "enterprise(slug") {
			t.Errorf("unexpected query %s", q)
		}
		return map[string]any{"data": map[string]any{"enterprise": map[string]any{"organizations": map[string]any{
			"pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{map[string]any{"login": "fabrikam"}},
		}}}}
	}
	f.pages("/orgs/example-org/repos",
		[]any{repoJSON(f, "example-org", "widgets", nil)},
		[]any{repoJSON(f, "example-org", "empty", map[string]any{"size": 0, "pushed_at": "2024-01-01T00:00:00Z", "visibility": "internal", "has_wiki": false})},
	)
	f.list("/orgs/fabrikam/repos", repoJSON(f, "fabrikam", "gadgets", map[string]any{"archived": true, "fork": true}))
	f.json(http.MethodGet, "/user", 200, map[string]any{"login": "octo-user"})
	f.json(http.MethodGet, "/repos/contoso/tools", 200, repoJSON(f, "contoso", "tools", nil))
	f.list("/gists", map[string]any{"id": "abc123", "owner": map[string]any{"login": "octo-user"}, "public": false,
		"git_pull_url": f.srv.URL + "/abc123.git", "git_push_url": f.srv.URL + "/abc123.git", "description": "notes"})

	p := newTestProvider(t, f, config.GitHubSource{
		Enterprises: []string{"contoso-ent"}, Organizations: []string{"example-org"},
		Repositories: []string{"contoso/tools", "example-org/widgets"}, Gists: true,
	}, nil)
	var units []model.Unit
	if err := p.Discover(context.Background(), func(u model.Unit) error { units = append(units, u); return nil }); err != nil {
		t.Fatal(err)
	}
	byName := map[string]model.Unit{}
	for _, u := range units {
		byName[string(u.Type)+":"+u.Owner+"/"+u.Name] = u
	}
	want := []string{"org:example-org/", "repo:example-org/widgets", "repo:example-org/empty", "org:fabrikam/", "repo:fabrikam/gadgets", "repo:contoso/tools", "gist:octo-user/abc123"}
	for _, w := range want {
		if _, ok := byName[w]; !ok {
			t.Errorf("missing unit %s (got %v)", w, keys(byName))
		}
	}
	if len(units) != len(want) {
		t.Errorf("expected %d units (explicit duplicate removed), got %d", len(want), len(units))
	}
	w := byName["repo:example-org/widgets"]
	if w.Repo.WikiURL == "" || !strings.HasSuffix(w.Repo.WikiURL, "widgets.wiki.git") || w.Repo.Empty || w.Host != "127.0.0.1" {
		t.Errorf("widgets info: %+v host=%s", w.Repo, w.Host)
	}
	e := byName["repo:example-org/empty"]
	if !e.Repo.Empty || e.Repo.Visibility != "internal" || e.Repo.WikiURL != "" {
		t.Errorf("empty info: %+v", e.Repo)
	}
	g := byName["repo:fabrikam/gadgets"]
	if !g.Repo.Archived || !g.Repo.Fork {
		t.Errorf("gadgets flags: %+v", g.Repo)
	}
	if k := w.Key(); k != "github/127.0.0.1/example-org/repo/widgets" {
		t.Errorf("key %s", k)
	}
	// All API calls carried the token.
	for _, c := range f.allCalls() {
		if c.Auth != "token "+testToken {
			t.Fatalf("call %s %s had auth %q", c.Method, c.Path, c.Auth)
		}
	}
}

func keys(m map[string]model.Unit) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestCheckReportsScopes(t *testing.T) {
	f := newFakeGitHub(t)
	f.handle(http.MethodGet, "/user", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-OAuth-Scopes", "repo, read:org")
		writeJSON(w, 200, map[string]any{"login": "octo-user"})
	})
	f.json(http.MethodGet, "/rate_limit", 200, map[string]any{"resources": map[string]any{"core": map[string]any{"limit": 5000, "remaining": 4999, "reset": 1700000000}}})
	p := newTestProvider(t, f, config.GitHubSource{Organizations: []string{"example-org"}}, nil)
	res, err := p.Check(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Identity != "octo-user" || len(res.Scopes) != 2 || !strings.Contains(res.RateLimit, "4999/5000") {
		t.Fatalf("%+v", res)
	}
	found := false
	for _, w := range res.Warnings {
		if strings.Contains(w, "admin:org") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected admin:org warning, got %v", res.Warnings)
	}
}

// GitHub silently leaves out repositories a token can't see.
func TestHiddenRepositoriesAreReported(t *testing.T) {
	priv := map[string]any{"visibility": "private", "private": true}
	pub := map[string]any{"visibility": "public", "private": false}
	for name, c := range map[string]struct {
		org   map[string]any
		repos []map[string]any // overrides
		want  string
	}{
		"sees everything":       {map[string]any{"total_private_repos": 1}, []map[string]any{pub, priv}, ""},
		"misses some":           {map[string]any{"total_private_repos": 3}, []map[string]any{pub, priv}, "sees 1 of the 3 private repositories"},
		"only public, no count": {map[string]any{"public_repos": 1}, []map[string]any{pub}, "sees only public repositories of example-org"},
		"private, no count":     {map[string]any{"public_repos": 1}, []map[string]any{pub, priv}, ""},
		"no private ones":       {map[string]any{"total_private_repos": 0}, []map[string]any{pub}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeGitHub(t)
			f.json(http.MethodGet, "/user", 200, map[string]any{"login": "octo-user"})
			f.json(http.MethodGet, "/orgs/example-org", 200, c.org)
			f.handle(http.MethodGet, "/orgs/example-org/repos", func(w http.ResponseWriter, r *http.Request) {
				var out []any
				for i, o := range c.repos {
					if r.URL.Query().Get("type") != "private" || o["private"] == true {
						out = append(out, repoJSON(f, "example-org", fmt.Sprintf("repo%d", i), o))
					}
				}
				if out == nil {
					out = []any{}
				}
				writeJSON(w, 200, out)
			})
			p := newTestProvider(t, f, config.GitHubSource{Organizations: []string{"example-org"}}, nil)
			var logged bytes.Buffer
			p.rt.log = slog.New(slog.NewTextHandler(&logged, nil))
			if err := p.Discover(context.Background(), func(model.Unit) error { return nil }); err != nil {
				t.Fatal(err)
			}
			res, err := p.Check(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			for where, got := range map[string]string{"discover": logged.String(), "check": strings.Join(res.Warnings, "\n")} {
				if c.want != "" && !strings.Contains(got, c.want) {
					t.Errorf("%s: %q does not mention %q", where, got, c.want)
				}
				if c.want == "" && strings.Contains(got, "credential sees") {
					t.Errorf("%s: unexpected warning %q", where, got)
				}
			}
		})
	}
}

func TestGitHubAppInstallationFlow(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	testAppKeyPEM = string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	t.Cleanup(func() { testAppKeyPEM = "" })

	f := newFakeGitHub(t)
	f.handle(http.MethodGet, "/orgs/example-org/installation", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ey") {
			t.Errorf("installation lookup must use the App JWT, got %q", r.Header.Get("Authorization"))
		}
		writeJSON(w, 200, map[string]any{"id": 42, "account": map[string]any{"login": "example-org"}})
	})
	var tokens atomic.Int32
	f.handle(http.MethodPost, "/app/installations/42/access_tokens", func(w http.ResponseWriter, _ *http.Request) {
		tokens.Add(1)
		writeJSON(w, 201, map[string]any{"token": "ghs_EXAMPLEINSTALLATIONTOKEN0000", "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
	})
	f.list("/orgs/example-org/repos", repoJSON(f, "example-org", "widgets", nil))

	p := newTestProvider(t, f, config.GitHubSource{
		Organizations: []string{"example-org"},
		Auth:          config.GitHubAuth{Method: "app", AppID: 7, PrivateKey: "env:TEST_KEY"},
	}, nil)
	var units []model.Unit
	if err := p.Discover(context.Background(), func(u model.Unit) error { units = append(units, u); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(units) != 2 {
		t.Fatalf("units: %v", units)
	}
	creds, err := p.GitCredentials(context.Background(), units[1])
	if err != nil {
		t.Fatal(err)
	}
	if creds.Username != "x-access-token" || creds.Password != "ghs_EXAMPLEINSTALLATIONTOKEN0000" {
		t.Fatalf("creds %+v", creds)
	}
	for _, c := range f.callsMatching(http.MethodGet, "/orgs/example-org/repos") {
		if c.Auth != "token ghs_EXAMPLEINSTALLATIONTOKEN0000" {
			t.Errorf("repo listing used %q", c.Auth)
		}
	}
	if tokens.Load() != 1 {
		t.Errorf("installation token should be cached, minted %d", tokens.Load())
	}
}

func TestDeviceLogin(t *testing.T) {
	var polls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch r.URL.Path {
		case "/login/device/code":
			if r.Form.Get("client_id") != "Iv1.example" || r.Form.Get("scope") != "repo read:org" {
				t.Errorf("bad device code request %v", r.Form)
			}
			writeJSON(w, 200, map[string]any{"device_code": "dc", "user_code": "ABCD-1234", "verification_uri": "https://github.com/login/device", "expires_in": 900, "interval": 5})
		case "/login/oauth/access_token":
			switch polls.Add(1) {
			case 1:
				writeJSON(w, 200, map[string]any{"error": "authorization_pending"})
			case 2:
				writeJSON(w, 200, map[string]any{"error": "slow_down", "interval": 10})
			default:
				writeJSON(w, 200, map[string]any{"access_token": "gho_EXAMPLEDEVICETOKEN0000000000000000"})
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	var intervals []time.Duration
	old := deviceSleep
	deviceSleep = func(_ context.Context, d time.Duration) error { intervals = append(intervals, d); return nil }
	defer func() { deviceSleep = old }()

	var shown string
	tok, err := DeviceLogin(context.Background(), srv.URL+"/api/v3/", "Iv1.example", []string{"repo", "read:org"}, func(uri, code string) { shown = uri + " " + code })
	if err != nil {
		t.Fatal(err)
	}
	if tok != "gho_EXAMPLEDEVICETOKEN0000000000000000" || shown != "https://github.com/login/device ABCD-1234" {
		t.Fatalf("tok=%q shown=%q", tok, shown)
	}
	if len(intervals) != 3 || intervals[0] != 5*time.Second || intervals[2] != 10*time.Second {
		t.Fatalf("intervals %v", intervals)
	}
}

func TestDeleteRepoSafetyRail(t *testing.T) {
	f := newFakeGitHub(t)
	drill := "widgets-bilge-pump-drill-20260101"
	f.json(http.MethodGet, "/repos/example-org/"+drill, 200, repoJSON(f, "example-org", drill, nil))
	f.json(http.MethodDelete, "/repos/example-org/"+drill, 204, nil)
	p := newTestProvider(t, f, config.GitHubSource{Organizations: []string{"example-org"}}, nil)
	l := guard.NewMemoryLedger()
	ctx := writeCtx(l)
	if err := p.DeleteRepo(ctx, model.Unit{Type: model.UnitRepo, Owner: "example-org", Name: "widgets"}); err == nil {
		t.Fatal("deleting a non-drill repository must be refused")
	}
	if len(f.callsMatching(http.MethodDelete, "")) != 0 {
		t.Fatal("no DELETE may be sent for refused repositories")
	}
	live := repoRes("example-org", drill, strconv.Itoa(1000+len(drill)))
	if err := guard.New(guard.Write, l, "drill").Created(live); err != nil {
		t.Fatal(err)
	}
	if err := p.DeleteRepo(ctx, model.Unit{Type: model.UnitRepo, Owner: "example-org", Name: drill}); err != nil {
		t.Fatal(err)
	}
	if len(f.callsMatching(http.MethodDelete, "/repos/example-org/"+drill)) != 1 {
		t.Fatal("expected DELETE for drill repository")
	}
}

func TestEnsureRepo(t *testing.T) {
	f := newFakeGitHub(t)
	f.json(http.MethodGet, "/user", 200, map[string]any{"login": "octo-user"})
	var created map[string]any
	f.handle(http.MethodPost, "/orgs/example-org/repos", func(w http.ResponseWriter, r *http.Request) {
		_ = decodeJSONBody(r, &created)
		writeJSON(w, 201, repoJSON(f, "example-org", created["name"].(string), map[string]any{"size": 0}))
	})
	f.json(http.MethodGet, "/repos/example-org/existing", 200, repoJSON(f, "example-org", "existing", nil))
	f.list("/repos/example-org/existing/branches", map[string]any{"name": "main"})
	p := newTestProvider(t, f, config.GitHubSource{Organizations: []string{"example-org"}}, nil)
	l := guard.NewMemoryLedger()
	ctx := writeCtx(l)

	// Replica creation without a source manifest: private, no description.
	u, err := p.EnsureRepo(ctx, providerTarget("example-org", "replica", true), nil)
	if err != nil {
		t.Fatal(err)
	}
	if created["visibility"] != "private" || created["description"] != nil || u.Repo.CloneURL == "" {
		t.Fatalf("created=%v unit=%+v", created, u.Repo)
	}
	// From a manifest: visibility and description copied.
	src := &model.UnitManifest{Unit: model.Unit{Type: model.UnitRepo, Repo: &model.RepoInfo{Visibility: "internal", Description: "Widgets", HasWiki: true, Extra: map[string]string{"homepage": "https://example.com"}}}}
	if _, err := p.EnsureRepo(ctx, providerTarget("example-org", "copy", true), src); err != nil {
		t.Fatal(err)
	}
	if created["visibility"] != "internal" || created["description"] != "Widgets" || created["homepage"] != "https://example.com" || created["has_wiki"] != true {
		t.Fatalf("created=%v", created)
	}
	// An existing repository bilge-pump did not create is refused, even when
	// restoring into existing repositories is allowed.
	tgt := providerTarget("example-org", "existing", false)
	tgt.AllowExisting = true
	if _, err := p.EnsureRepo(ctx, tgt, src); !errors.Is(err, guard.ErrDenied) {
		t.Fatalf("expected guard refusal for a foreign repository, got %v", err)
	}
	// Once adopted, a non-empty one still needs AllowExisting.
	existing := repoRes("example-org", "existing", strconv.Itoa(1000+len("existing")))
	if err := l.Adopt(existing, "dedicated restore target"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.EnsureRepo(ctx, providerTarget("example-org", "existing", true), src); err == nil || errors.Is(err, guard.ErrDenied) {
		t.Fatalf("expected refusal for existing non-empty repository, got %v", err)
	}
	if _, err := p.EnsureRepo(ctx, tgt, src); err != nil {
		t.Fatal(err)
	}
	// Missing repository without Create.
	if _, err := p.EnsureRepo(ctx, providerTarget("example-org", "missing", false), src); err == nil {
		t.Fatal("expected error when creation is not allowed")
	}
}
