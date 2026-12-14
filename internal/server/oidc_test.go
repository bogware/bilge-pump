package server

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/server/auth"
)

// fakeIssuer is a minimal OpenID Connect provider: discovery, JWKS and a
// token endpoint that enforces PKCE and returns signed ID tokens.
type fakeIssuer struct {
	t      *testing.T
	srv    *httptest.Server
	key    *rsa.PrivateKey
	mu     sync.Mutex
	codes  map[string]pendingCode
	groups []string
	// badNonce makes the token endpoint return a mismatched nonce.
	badNonce bool
}

type pendingCode struct {
	nonce, challenge, redirect string
}

func newFakeIssuer(t *testing.T) *fakeIssuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeIssuer{t: t, key: key, codes: map[string]pendingCode{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                f.srv.URL,
			"authorization_endpoint":                f.srv.URL + "/authorize",
			"token_endpoint":                        f.srv.URL + "/token",
			"jwks_uri":                              f.srv.URL + "/jwks",
			"response_types_supported":              []string{"code"},
			"subject_types_supported":               []string{"public"},
			"id_token_signing_alg_values_supported": []string{"RS256"},
			"code_challenge_methods_supported":      []string{"S256"},
		})
	})
	mux.HandleFunc("GET /jwks", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}})
	})
	mux.HandleFunc("POST /token", f.token)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

// authorize simulates the user approving the login at the provider.
func (f *fakeIssuer) authorize(authURL string) (code, state string) {
	f.t.Helper()
	u, err := url.Parse(authURL)
	if err != nil {
		f.t.Fatal(err)
	}
	q := u.Query()
	if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
		f.t.Fatalf("authorization request lacks PKCE: %s", authURL)
	}
	if q.Get("nonce") == "" || q.Get("state") == "" {
		f.t.Fatalf("authorization request lacks state/nonce: %s", authURL)
	}
	code = auth.RandomString(16)
	f.mu.Lock()
	f.codes[code] = pendingCode{nonce: q.Get("nonce"), challenge: q.Get("code_challenge"), redirect: q.Get("redirect_uri")}
	f.mu.Unlock()
	return code, q.Get("state")
}

func (f *fakeIssuer) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	pc, ok := f.codes[r.PostForm.Get("code")]
	delete(f.codes, r.PostForm.Get("code"))
	f.mu.Unlock()
	sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
	if !ok || base64.RawURLEncoding.EncodeToString(sum[:]) != pc.challenge || r.PostForm.Get("redirect_uri") != pc.redirect {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
		return
	}
	nonce := pc.nonce
	if f.badNonce {
		nonce = "something-else"
	}
	now := time.Now()
	claims := map[string]any{
		"iss": f.srv.URL, "sub": "user-123", "aud": "bilge-pump", "exp": now.Add(time.Hour).Unix(), "iat": now.Unix(),
		"nonce": nonce, "email": "example-user@example.com", "name": "Example User", "preferred_username": "example-user",
		"groups": f.groups,
	}
	payload, _ := json.Marshal(claims)
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: f.key}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "k1"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	jws, err := signer.Sign(payload)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	idt, _ := jws.CompactSerialize()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at-" + auth.RandomString(8), "token_type": "Bearer", "expires_in": 3600, "id_token": idt})
}

func newOIDCHarness(t *testing.T) (*harness, *fakeIssuer) {
	f := newFakeIssuer(t)
	h := newHarness(t, "file", func(cfg *config.Config) {
		cfg.Server.PublicURL = "https://bilge-pump.example.com/"
		cfg.Server.Auth.OIDC = &config.OIDC{Issuer: f.srv.URL, ClientID: "bilge-pump", OperatorGroups: []string{"bilge-pump-operators"}, AdminGroups: []string{"bilge-pump-admins"}}
	})
	return h, f
}

func TestOIDCRequiresPublicURL(t *testing.T) {
	for _, pub := range []string{"", "bilge-pump.example.com", "https://", "ftp://bilge-pump.example.com"} {
		cfg := &config.Config{}
		cfg.Server.PublicURL = pub
		cfg.Server.Auth.OIDC = &config.OIDC{Issuer: "https://idp.example.com", ClientID: "bilge-pump"}
		if err := checkServerConfig(cfg); err == nil || !strings.Contains(err.Error(), "server.publicUrl") {
			t.Errorf("publicUrl %q: err = %v", pub, err)
		}
	}
	cfg := &config.Config{}
	cfg.Server.PublicURL = "https://bilge-pump.example.com"
	cfg.Server.Auth.OIDC = &config.OIDC{Issuer: "https://idp.example.com", ClientID: "bilge-pump"}
	if err := checkServerConfig(cfg); err != nil {
		t.Fatal(err)
	}
}

func TestOIDCRedirectURIIgnoresHostHeader(t *testing.T) {
	h, f := newOIDCHarness(t)
	f.groups = []string{"bilge-pump-operators"}
	req := httptest.NewRequest(http.MethodGet, "http://evil.example.net/api/v1/auth/oidc/login?next=/", nil)
	rec := httptest.NewRecorder()
	h.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("oidc login: %d %s", rec.Code, rec.Body)
	}
	u, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if got := u.Query().Get("redirect_uri"); got != "https://bilge-pump.example.com/api/v1/auth/oidc/callback" {
		t.Fatalf("redirect_uri = %q", got)
	}
}

// startSSO begins a login and returns the provider authorization URL.
func startSSO(t *testing.T, c *client, next string) string {
	t.Helper()
	rec := c.do("GET", "/api/v1/auth/oidc/login?next="+url.QueryEscape(next), nil, "")
	if rec.Code != http.StatusFound {
		t.Fatalf("oidc login: %d %s", rec.Code, rec.Body)
	}
	if _, ok := c.cookies[oidcCookie]; !ok {
		t.Fatal("login state cookie not set")
	}
	return rec.Header().Get("Location")
}

func TestOIDCLoginFlow(t *testing.T) {
	h, f := newOIDCHarness(t)
	f.groups = []string{"bilge-pump-operators", "unrelated"}
	if h.s.localAuthEnabled() {
		t.Fatal("local auth should default to off when OIDC is configured")
	}
	c := h.client()
	loc := startSSO(t, c, "/runs")
	if !strings.HasPrefix(loc, f.srv.URL+"/authorize") {
		t.Fatalf("redirected to %s", loc)
	}
	code, state := f.authorize(loc)
	rec := c.do("GET", "/api/v1/auth/oidc/callback?code="+url.QueryEscape(code)+"&state="+url.QueryEscape(state), nil, "")
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/runs" {
		t.Fatalf("callback: %d %s %s", rec.Code, rec.Header().Get("Location"), rec.Body)
	}
	me := decode[meResponse](t, c.do("GET", "/api/v1/auth/me", nil, ""))
	if me.Role != auth.RoleOperator || me.User.Username != "example-user" || me.User.OIDCSubject != "user-123" {
		t.Fatalf("me = %+v / %+v", me, me.User)
	}
	// Local sign-in is disabled in this configuration.
	expect(t, h.client().do("POST", "/api/v1/auth/login", map[string]string{"username": "example-user", "password": testPassword}, ""), 403)

	// A second login maps to the same account and follows group changes.
	f.groups = []string{"bilge-pump-admins"}
	c2 := h.client()
	code, state = f.authorize(startSSO(t, c2, "/"))
	expect(t, c2.do("GET", "/api/v1/auth/oidc/callback?code="+code+"&state="+state, nil, ""), http.StatusFound)
	me = decode[meResponse](t, c2.do("GET", "/api/v1/auth/me", nil, ""))
	if me.Role != auth.RoleAdmin {
		t.Fatalf("role after group change = %s", me.Role)
	}
	us, _ := h.st.ListUsers(t.Context())
	if len(us) != 1 {
		t.Fatalf("expected one SSO user, got %d", len(us))
	}
}

func TestOIDCRejections(t *testing.T) {
	h, f := newOIDCHarness(t)
	f.groups = []string{"bilge-pump-operators"}

	// State mismatch.
	c := h.client()
	code, _ := f.authorize(startSSO(t, c, "/"))
	expect(t, c.do("GET", "/api/v1/auth/oidc/callback?code="+code+"&state=forged", nil, ""), http.StatusUnauthorized)

	// Missing state cookie (e.g. login CSRF from another browser).
	c = h.client()
	code, state := f.authorize(startSSO(t, c, "/"))
	delete(c.cookies, oidcCookie)
	expect(t, c.do("GET", "/api/v1/auth/oidc/callback?code="+code+"&state="+state, nil, ""), http.StatusUnauthorized)

	// Nonce mismatch.
	f.badNonce = true
	c = h.client()
	code, state = f.authorize(startSSO(t, c, "/"))
	expect(t, c.do("GET", "/api/v1/auth/oidc/callback?code="+code+"&state="+state, nil, ""), http.StatusUnauthorized)
	f.badNonce = false

	// No mapped group and no default role.
	f.groups = []string{"someone-else"}
	c = h.client()
	code, state = f.authorize(startSSO(t, c, "/"))
	expect(t, c.do("GET", "/api/v1/auth/oidc/callback?code="+code+"&state="+state, nil, ""), http.StatusForbidden)
	expect(t, c.do("GET", "/api/v1/auth/me", nil, ""), http.StatusUnauthorized)

	// Open redirects through next= are neutralised.
	f.groups = []string{"bilge-pump-operators"}
	c = h.client()
	code, state = f.authorize(startSSO(t, c, "//evil.example.net/x"))
	rec := c.do("GET", "/api/v1/auth/oidc/callback?code="+code+"&state="+state, nil, "")
	if rec.Header().Get("Location") != "/" {
		t.Fatalf("redirect to %q", rec.Header().Get("Location"))
	}

	// Every failure is audited.
	es, _ := h.st.ListAudit(t.Context(), 0, 100)
	failed := 0
	for _, e := range es {
		if e.Action == "auth.login.failed" || e.Action == "auth.login.denied" {
			failed++
		}
	}
	if failed < 4 {
		t.Fatalf("expected at least 4 audited failures, got %d", failed)
	}
}

func TestOIDCLostRoleRevokesAccess(t *testing.T) {
	h, f := newOIDCHarness(t)
	f.groups = []string{"bilge-pump-operators"}
	c := h.client()
	code, state := f.authorize(startSSO(t, c, "/"))
	expect(t, c.do("GET", "/api/v1/auth/oidc/callback?code="+code+"&state="+state, nil, ""), http.StatusFound)
	me := decode[meResponse](t, c.do("GET", "/api/v1/auth/me", nil, ""))
	c.csrf = me.CSRF
	rec := c.do("POST", "/api/v1/tokens", map[string]any{"name": "ci", "role": "operator"}, "")
	expect(t, rec, http.StatusCreated)
	tc := h.client()
	tc.bearer = decode[struct {
		Token string `json:"token"`
	}](t, rec).Token
	expect(t, tc.do("GET", "/api/v1/auth/me", nil, ""), http.StatusOK)

	// The user leaves every mapped group: the next sign-in is denied and
	// the existing session and token stop working.
	f.groups = []string{"someone-else"}
	c2 := h.client()
	code, state = f.authorize(startSSO(t, c2, "/"))
	expect(t, c2.do("GET", "/api/v1/auth/oidc/callback?code="+code+"&state="+state, nil, ""), http.StatusForbidden)
	expect(t, c.do("GET", "/api/v1/auth/me", nil, ""), http.StatusUnauthorized)
	expect(t, tc.do("GET", "/api/v1/auth/me", nil, ""), http.StatusUnauthorized)
}
