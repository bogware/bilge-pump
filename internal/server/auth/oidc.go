package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/bogware/bilge-pump/internal/config"
)

// OIDCClaims are the identity attributes extracted from an ID token.
type OIDCClaims struct {
	Issuer   string
	Subject  string
	Email    string
	Name     string
	Username string
	Groups   []string
}

// OIDC is a configured OpenID Connect relying party.
type OIDC struct {
	cfg      config.OIDC
	provider *oidc.Provider
	verifier *oidc.IDTokenVerifier
	oauth    oauth2.Config
}

// NewOIDC discovers the issuer and prepares the client. httpClient may be nil.
func NewOIDC(ctx context.Context, cfg config.OIDC, clientSecret, redirectURL string, httpClient *http.Client) (*OIDC, error) {
	if httpClient != nil {
		ctx = oidc.ClientContext(ctx, httpClient)
	}
	p, err := oidc.NewProvider(ctx, cfg.Issuer)
	if err != nil {
		return nil, fmt.Errorf("discovering OIDC issuer: %w", err)
	}
	scopes := cfg.Scopes
	if len(scopes) == 0 {
		scopes = []string{oidc.ScopeOpenID, "profile", "email"}
	} else if !contains(scopes, oidc.ScopeOpenID) {
		scopes = append([]string{oidc.ScopeOpenID}, scopes...)
	}
	return &OIDC{
		cfg:      cfg,
		provider: p,
		verifier: p.Verifier(&oidc.Config{ClientID: cfg.ClientID}),
		oauth: oauth2.Config{
			ClientID:     cfg.ClientID,
			ClientSecret: clientSecret,
			Endpoint:     p.Endpoint(),
			RedirectURL:  redirectURL,
			Scopes:       scopes,
		},
	}, nil
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

// PKCEChallenge returns the S256 challenge for a verifier.
func PKCEChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// AuthCodeURL builds the authorization redirect with state, nonce and PKCE.
func (o *OIDC) AuthCodeURL(state, nonce, verifier string) string {
	return o.oauth.AuthCodeURL(state,
		oidc.Nonce(nonce),
		oauth2.SetAuthURLParam("code_challenge", PKCEChallenge(verifier)),
		oauth2.SetAuthURLParam("code_challenge_method", "S256"),
	)
}

// Exchange redeems an authorization code, verifies the ID token (signature,
// issuer, audience, expiry, nonce) and returns its claims.
func (o *OIDC) Exchange(ctx context.Context, code, verifier, nonce string, httpClient *http.Client) (*OIDCClaims, error) {
	if httpClient != nil {
		ctx = oidc.ClientContext(ctx, httpClient)
	}
	tok, err := o.oauth.Exchange(ctx, code, oauth2.SetAuthURLParam("code_verifier", verifier))
	if err != nil {
		return nil, fmt.Errorf("exchanging authorization code: %w", err)
	}
	raw, ok := tok.Extra("id_token").(string)
	if !ok || raw == "" {
		return nil, errors.New("token response has no id_token")
	}
	idt, err := o.verifier.Verify(ctx, raw)
	if err != nil {
		return nil, fmt.Errorf("verifying id_token: %w", err)
	}
	if idt.Nonce != nonce {
		return nil, errors.New("id_token nonce mismatch")
	}
	var all map[string]any
	if err := idt.Claims(&all); err != nil {
		return nil, fmt.Errorf("decoding claims: %w", err)
	}
	c := &OIDCClaims{Issuer: idt.Issuer, Subject: idt.Subject}
	c.Email, _ = all["email"].(string)
	c.Name, _ = all["name"].(string)
	c.Username, _ = all["preferred_username"].(string)
	if c.Username == "" {
		c.Username = c.Email
	}
	if c.Username == "" {
		c.Username = c.Subject
	}
	claim := o.cfg.GroupsClaim
	if claim == "" {
		claim = "groups"
	}
	switch g := all[claim].(type) {
	case []any:
		for _, v := range g {
			if s, ok := v.(string); ok {
				c.Groups = append(c.Groups, s)
			}
		}
	case string:
		for _, s := range strings.Split(g, ",") {
			if s = strings.TrimSpace(s); s != "" {
				c.Groups = append(c.Groups, s)
			}
		}
	}
	return c, nil
}

// RoleForGroups maps groups to the highest matching role, or the default
// role ("" means access denied).
func RoleForGroups(cfg config.OIDC, groups []string) string {
	has := func(list []string) bool {
		for _, want := range list {
			for _, g := range groups {
				if strings.EqualFold(want, g) {
					return true
				}
			}
		}
		return false
	}
	switch {
	case has(cfg.AdminGroups):
		return RoleAdmin
	case has(cfg.OperatorGroups):
		return RoleOperator
	case has(cfg.ViewerGroups):
		return RoleViewer
	}
	return cfg.DefaultRole
}
