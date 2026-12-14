package server

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/bogware/bilge-pump/internal/redact"
	"github.com/bogware/bilge-pump/internal/server/auth"
	"github.com/bogware/bilge-pump/internal/server/store"
)

// principal is the authenticated caller.
type principal struct {
	User    *store.User
	Role    string
	Via     string // session | token
	Session *store.Session
	TokenID string
}

// Name is the actor recorded in audit logs.
func (p *principal) Name() string {
	if p == nil || p.User == nil {
		return "anonymous"
	}
	if p.Via == "token" {
		return p.User.Username + " (token " + p.TokenID[:8] + ")"
	}
	return p.User.Username
}

func principalFrom(ctx context.Context) *principal {
	p, _ := ctx.Value(ctxPrincipal).(*principal)
	return p
}

func (s *Server) sessionCookieName(r *http.Request) string {
	if s.secureCookies(r) {
		return "__Host-bilge_pump_session"
	}
	return "bilge_pump_session"
}

// authenticate resolves the caller from a bearer API token or a session
// cookie. It returns nil (no error) for anonymous requests.
func (s *Server) authenticate(r *http.Request) (*principal, error) {
	ctx := r.Context()
	if h := r.Header.Get("Authorization"); h != "" {
		scheme, tok, ok := strings.Cut(h, " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") || !auth.LooksLikeAPIToken(strings.TrimSpace(tok)) {
			return nil, errUnauthorized
		}
		t, err := s.store.GetTokenByHash(ctx, auth.Hash(strings.TrimSpace(tok)))
		if errors.Is(err, store.ErrNotFound) {
			return nil, errUnauthorized
		}
		if err != nil {
			return nil, err
		}
		now := s.now()
		if !t.Expires.IsZero() && now.After(t.Expires) {
			return nil, &apiError{Status: http.StatusUnauthorized, Code: "token_expired", Message: "API token expired"}
		}
		u, err := s.store.GetUser(ctx, t.UserID)
		if err != nil || u.Disabled {
			return nil, errUnauthorized
		}
		if t.LastUsed.IsZero() || now.Sub(t.LastUsed) > time.Minute {
			_ = s.store.TouchToken(ctx, t.ID, now)
		}
		return &principal{User: u, Role: auth.MinRole(t.Role, u.Role), Via: "token", TokenID: t.ID}, nil
	}
	c, err := r.Cookie(s.sessionCookieName(r))
	if err != nil {
		return nil, nil //nolint:nilerr // no session cookie: anonymous request
	}
	token, ok := auth.VerifySigned(s.sessionKey, c.Value)
	if !ok {
		return nil, nil
	}
	se, err := s.store.GetSession(ctx, auth.Hash(token))
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	now := s.now()
	if now.After(se.Expires) {
		_ = s.store.DeleteSession(ctx, se.IDHash)
		return nil, nil
	}
	u, err := s.store.GetUser(ctx, se.UserID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if u.Disabled {
		return nil, nil
	}
	if now.Sub(se.LastSeen) > time.Minute {
		_ = s.store.TouchSession(ctx, se.IDHash, now)
	}
	return &principal{User: u, Role: u.Role, Via: "session", Session: se}, nil
}

// withPrincipal attaches the caller (if any) to the request context.
func (s *Server) withPrincipal(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, err := s.authenticate(r)
		if err != nil {
			if strings.HasPrefix(r.URL.Path, "/api/") {
				writeError(w, err)
				return
			}
			p = nil
		}
		if p != nil {
			r = r.WithContext(context.WithValue(r.Context(), ctxPrincipal, p))
			if meta, ok := r.Context().Value(ctxRequestLog).(*requestLog); ok {
				meta.user = p.Name()
			}
		}
		next.ServeHTTP(w, r)
	})
}

// checkCSRF validates the per-session token on state-changing requests made
// with cookie authentication (defence in depth on top of cross-origin
// protection and SameSite cookies).
func checkCSRF(r *http.Request, p *principal) bool {
	if p == nil || p.Via != "session" {
		return true
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	tok := r.Header.Get("X-CSRF-Token")
	if tok == "" {
		tok = r.PostFormValue("csrf")
	}
	return tok != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(p.Session.CSRF)) == 1
}

// startSession creates a session and sets the cookie.
func (s *Server) startSession(w http.ResponseWriter, r *http.Request, u *store.User, via string) (*store.Session, error) {
	token := auth.RandomString(32)
	now := s.now()
	se := &store.Session{
		IDHash:   auth.Hash(token),
		UserID:   u.ID,
		CSRF:     auth.RandomString(24),
		Created:  now,
		Expires:  now.Add(s.bootstrap.Server.Auth.SessionTTL.D()),
		LastSeen: now,
		UAHash:   auth.Hash(r.UserAgent())[:16],
		IPHash:   auth.Hash(s.clientIP(r))[:16],
		Via:      via,
	}
	if err := s.store.CreateSession(r.Context(), se); err != nil {
		return nil, fmt.Errorf("creating session: %w", err)
	}
	//nolint:gosec // G124: Secure follows the request scheme (secureCookies); HttpOnly and SameSite are always set
	http.SetCookie(w, &http.Cookie{
		Name:     s.sessionCookieName(r),
		Value:    auth.SignedValue(s.sessionKey, token),
		Path:     "/",
		HttpOnly: true,
		Secure:   s.secureCookies(r),
		SameSite: http.SameSiteLaxMode,
		Expires:  se.Expires,
	})
	return se, nil
}

func (s *Server) endSession(w http.ResponseWriter, r *http.Request, p *principal) {
	if p != nil && p.Session != nil {
		_ = s.store.DeleteSession(r.Context(), p.Session.IDHash)
	}
	//nolint:gosec // G124: Secure follows the request scheme (secureCookies); HttpOnly and SameSite are always set
	http.SetCookie(w, &http.Cookie{Name: s.sessionCookieName(r), Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: s.secureCookies(r), SameSite: http.SameSiteLaxMode})
}

var (
	errInvalidCredentials = &apiError{Status: http.StatusUnauthorized, Code: "invalid_credentials", Message: "invalid username or password"}
	errLocked             = &apiError{Status: http.StatusTooManyRequests, Code: "account_locked", Message: "too many failed attempts; try again later"}
	errLocalDisabled      = &apiError{Status: http.StatusForbidden, Code: "local_auth_disabled", Message: "local accounts are disabled; sign in with SSO"}
)

// loginLocal authenticates a username/password pair with lockout.
func (s *Server) loginLocal(ctx context.Context, username, password, ip string) (*store.User, error) {
	if !s.localAuthEnabled() {
		return nil, errLocalDisabled
	}
	username = strings.TrimSpace(username)
	u, err := s.store.GetUserByName(ctx, username)
	if errors.Is(err, store.ErrNotFound) || (err == nil && (!u.Local() || u.Disabled)) {
		auth.VerifyPassword("", password) // equalize timing
		s.audit(ctx, username, "auth.login.failed", username, map[string]any{"reason": "unknown or disabled account"}, ip)
		return nil, errInvalidCredentials
	}
	if err != nil {
		return nil, err
	}
	now := s.now()
	if u.LockedUntil.After(now) {
		s.audit(ctx, username, "auth.login.failed", username, map[string]any{"reason": "locked"}, ip)
		return nil, errLocked
	}
	if !auth.VerifyPassword(u.PasswordHash, password) {
		u.FailedLogins++
		if d := auth.Lockout(u.FailedLogins); d > 0 {
			u.LockedUntil = now.Add(d)
		}
		_ = s.store.UpdateUser(ctx, u)
		s.audit(ctx, username, "auth.login.failed", username, map[string]any{"reason": "bad password", "failures": u.FailedLogins}, ip)
		return nil, errInvalidCredentials
	}
	u.FailedLogins = 0
	u.LockedUntil = time.Time{}
	u.LastLogin = now
	if err := s.store.UpdateUser(ctx, u); err != nil {
		return nil, err
	}
	s.audit(ctx, username, "auth.login", username, map[string]any{"method": "local"}, ip)
	return u, nil
}

// changePassword verifies the current password, sets a new one and ends
// the user's other sessions. keep is the ID hash of the session making the
// change ("" when it is made with an API token).
func (s *Server) changePassword(ctx context.Context, u *store.User, current, next, keep, ip string) error {
	if !u.Local() {
		return errBadRequest("SSO accounts have no local password")
	}
	if !auth.VerifyPassword(u.PasswordHash, current) {
		s.audit(ctx, u.Username, "auth.password.failed", u.Username, nil, ip)
		return &apiError{Status: http.StatusForbidden, Code: "invalid_credentials", Message: "current password is incorrect"}
	}
	if err := auth.CheckPasswordPolicy(next, u.Username); err != nil {
		return errBadRequest("%v", err)
	}
	if current == next {
		return errBadRequest("new password must differ from the current one")
	}
	h, err := auth.HashPassword(next)
	if err != nil {
		return err
	}
	u.PasswordHash = h
	u.MustChangePassword = false
	if err := s.store.UpdateUser(ctx, u); err != nil {
		return err
	}
	if err := s.store.DeleteUserSessionsExcept(ctx, u.ID, keep); err != nil {
		return fmt.Errorf("ending other sessions: %w", err)
	}
	s.audit(ctx, u.Username, "auth.password.change", u.Username, nil, ip)
	return nil
}

// sessionID returns the ID hash of the caller's session, or "".
func (p *principal) sessionID() string {
	if p == nil || p.Session == nil {
		return ""
	}
	return p.Session.IDHash
}

// reauth confirms a sensitive action: local users re-enter their password;
// SSO users must have signed in within the last 15 minutes.
func (s *Server) reauth(ctx context.Context, p *principal, password string) error {
	if p.Via == "token" {
		return nil // tokens are explicit, scoped credentials
	}
	if p.User.Local() {
		if !auth.VerifyPassword(p.User.PasswordHash, password) {
			return &apiError{Status: http.StatusForbidden, Code: "reauth_required", Message: "password confirmation failed"}
		}
		return nil
	}
	if p.Session == nil || s.now().Sub(p.Session.Created) > 15*time.Minute {
		return &apiError{Status: http.StatusForbidden, Code: "reauth_required", Message: "sign out and sign in again with SSO to confirm this action"}
	}
	return nil
}

// ---------------------------------------------------------------------------
// OIDC
// ---------------------------------------------------------------------------

type oidcState struct {
	State    string `json:"s"`
	Nonce    string `json:"n"`
	Verifier string `json:"v"`
	Next     string `json:"x"`
	Exp      int64  `json:"e"`
}

func (s *Server) oidcClient(ctx context.Context) (*auth.OIDC, error) {
	cfg := s.bootstrap.Server.Auth.OIDC
	if cfg == nil {
		return nil, &apiError{Status: http.StatusNotFound, Code: "oidc_disabled", Message: "single sign-on is not configured"}
	}
	s.oidcMu.Lock()
	defer s.oidcMu.Unlock()
	if s.oidc != nil {
		return s.oidc, nil
	}
	secret, err := s.secrets.Resolve(ctx, cfg.ClientSecret)
	if err != nil {
		return nil, fmt.Errorf("resolving OIDC client secret: %w", err)
	}
	o, err := auth.NewOIDC(ctx, *cfg, secret, s.publicBase()+"/api/v1/auth/oidc/callback", s.httpClient)
	if err != nil {
		return nil, err
	}
	s.oidc = o
	return o, nil
}

// safeNext only allows local absolute paths as post-login redirects; any
// other value becomes "/".
func safeNext(next string) string {
	if !isLocalPath(next) {
		return "/"
	}
	return next
}

// isLocalPath reports whether next is a path on this server: no scheme or
// host, a path starting with a single "/", printable ASCII only, and no
// backslash or control character, also after percent-decoding (browsers
// drop tabs and newlines and treat "\" as "/", so "/%09/example.net" or
// "/\example.net" would leave the site).
func isLocalPath(next string) bool {
	if len(next) > 2048 {
		return false
	}
	for i := 0; i < len(next); i++ {
		if next[i] <= ' ' || next[i] >= 0x7f || next[i] == '\\' {
			return false
		}
	}
	u, err := url.Parse(next)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || u.Opaque != "" {
		return false
	}
	// Decode repeatedly so double-encoded forms are caught too.
	for s, i := next, 0; i < 4; i++ {
		if !strings.HasPrefix(s, "/") || strings.HasPrefix(s, "//") || strings.ContainsFunc(s, func(r rune) bool { return r < ' ' || r == 0x7f || r == '\\' }) {
			return false
		}
		d, err := url.PathUnescape(s)
		if err != nil {
			return false
		}
		if d == s {
			return true
		}
		s = d
	}
	return false
}

const oidcCookie = "bilge_pump_oidc"

func (s *Server) handleOIDCLogin(w http.ResponseWriter, r *http.Request) {
	o, err := s.oidcClient(r.Context())
	if err != nil {
		s.renderAuthError(w, r, err)
		return
	}
	st := oidcState{State: auth.RandomString(24), Nonce: auth.RandomString(24), Verifier: auth.RandomString(48), Next: safeNext(r.URL.Query().Get("next")), Exp: s.now().Add(10 * time.Minute).Unix()}
	b, _ := json.Marshal(st)
	//nolint:gosec // G124: Secure follows the request scheme (secureCookies); HttpOnly and SameSite are always set
	http.SetCookie(w, &http.Cookie{
		Name: oidcCookie, Value: auth.SignedValue(s.sessionKey, base64.RawURLEncoding.EncodeToString(b)),
		Path: "/api/v1/auth/oidc/", HttpOnly: true, Secure: s.secureCookies(r), SameSite: http.SameSiteLaxMode, MaxAge: 600,
	})
	http.Redirect(w, r, o.AuthCodeURL(st.State, st.Nonce, st.Verifier), http.StatusFound) //nolint:gosec // G710: target is the configured issuer's authorization endpoint
}

func (s *Server) handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ip := s.clientIP(r)
	fail := func(reason string, err error) {
		s.audit(ctx, "anonymous", "auth.login.failed", "oidc", map[string]any{"reason": reason, "error": redact.Error(err)}, ip)
		s.renderAuthError(w, r, &apiError{Status: http.StatusUnauthorized, Code: "sso_failed", Message: "single sign-on failed: " + reason})
	}
	//nolint:gosec // G124: Secure follows the request scheme (secureCookies); HttpOnly and SameSite are always set
	http.SetCookie(w, &http.Cookie{Name: oidcCookie, Value: "", Path: "/api/v1/auth/oidc/", MaxAge: -1, HttpOnly: true, Secure: s.secureCookies(r), SameSite: http.SameSiteLaxMode})
	if e := r.URL.Query().Get("error"); e != "" {
		fail("identity provider returned "+e, nil)
		return
	}
	c, err := r.Cookie(oidcCookie)
	if err != nil {
		fail("missing login state (cookies blocked or login expired)", err)
		return
	}
	raw, ok := auth.VerifySigned(s.sessionKey, c.Value)
	if !ok {
		fail("invalid login state", nil)
		return
	}
	var st oidcState
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || json.Unmarshal(b, &st) != nil || s.now().Unix() > st.Exp {
		fail("expired login state", err)
		return
	}
	if subtle.ConstantTimeCompare([]byte(st.State), []byte(r.URL.Query().Get("state"))) != 1 {
		fail("state mismatch", nil)
		return
	}
	o, err := s.oidcClient(ctx)
	if err != nil {
		fail("provider unavailable", err)
		return
	}
	claims, err := o.Exchange(ctx, r.URL.Query().Get("code"), st.Verifier, st.Nonce, s.httpClient)
	if err != nil {
		fail("token validation failed", err)
		return
	}
	// The role is recomputed from the current claims at every sign-in.
	role := auth.RoleForGroups(*s.bootstrap.Server.Auth.OIDC, claims.Groups)
	if role == "" {
		details := map[string]any{"reason": "no mapped role"}
		// An existing account lost its access: end its sessions and revoke
		// its API tokens, which would otherwise keep the old role.
		if u, err := s.store.GetUserBySubject(ctx, claims.Issuer, claims.Subject); err == nil {
			if err := s.revokeAccess(ctx, u.ID); err != nil {
				s.log.Error("revoking sessions and tokens of a user with no role", "user", u.Username, "error", redact.Error(err))
			}
			details["revoked"] = true
		}
		s.audit(ctx, claims.Username, "auth.login.denied", claims.Subject, details, ip)
		s.renderAuthError(w, r, &apiError{Status: http.StatusForbidden, Code: "no_role", Message: "your account is not authorized for bilge-pump (no matching group)"})
		return
	}
	u, err := s.upsertOIDCUser(ctx, claims, role)
	if err != nil {
		fail("account provisioning failed", err)
		return
	}
	if u.Disabled {
		fail("account disabled", nil)
		return
	}
	if _, err := s.startSession(w, r, u, "oidc"); err != nil {
		fail("session creation failed", err)
		return
	}
	s.audit(ctx, u.Username, "auth.login", u.Username, map[string]any{"method": "oidc", "role": role}, ip)
	http.Redirect(w, r, st.Next, http.StatusFound)
}

// revokeAccess ends every session of a user and deletes their API tokens.
func (s *Server) revokeAccess(ctx context.Context, userID string) error {
	return errors.Join(s.store.DeleteUserSessions(ctx, userID), s.store.DeleteUserTokens(ctx, userID))
}

func (s *Server) upsertOIDCUser(ctx context.Context, c *auth.OIDCClaims, role string) (*store.User, error) {
	u, err := s.store.GetUserBySubject(ctx, c.Issuer, c.Subject)
	now := s.now()
	if err == nil {
		u.Role, u.Email, u.DisplayName, u.LastLogin = role, c.Email, c.Name, now
		return u, s.store.UpdateUser(ctx, u)
	}
	if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	u = &store.User{ID: auth.RandomID(), Username: c.Username, DisplayName: c.Name, Email: c.Email, Role: role, OIDCIssuer: c.Issuer, OIDCSubject: c.Subject, LastLogin: now}
	if err := s.store.CreateUser(ctx, u); errors.Is(err, store.ErrDuplicate) {
		u.Username = c.Username + "-" + auth.Hash(c.Issuer + c.Subject)[:6]
		err = s.store.CreateUser(ctx, u)
		if err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	return u, nil
}
