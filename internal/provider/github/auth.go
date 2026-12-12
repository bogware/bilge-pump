package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/bradleyfalzon/ghinstallation/v2"

	"github.com/bogware/bilge-pump/internal/gitx"
	"github.com/bogware/bilge-pump/internal/guard"
	"github.com/bogware/bilge-pump/internal/redact"
)

// Auth methods.
const (
	authToken  = "token"
	authApp    = "app"
	authDevice = "device"
)

// authenticator hands out API clients per owner. With token auth a single
// client serves every owner; with GitHub App auth each owner (org/user) maps
// to its installation, whose short-lived token is refreshed automatically.
type authenticator struct {
	method string
	ep     endpoints
	rt     http.RoundTripper // guarded retry transport (unauthenticated)
	ua     string
	clk    clock

	token   string
	tokAPI  *api
	appID   int64
	instID  int64
	appsTr  *ghinstallation.AppsTransport
	appAPI  *api // authenticated as the App (JWT)
	mu      sync.Mutex
	byOwner map[string]*installation
	byID    map[int64]*installation
}

type installation struct {
	id      int64
	account string
	tr      *ghinstallation.Transport
	api     *api
}

// rt carries API requests; authRT carries the GitHub App's own requests
// (JWT-authenticated reads and installation token exchanges).
func newAuthenticator(method string, ep endpoints, rt, authRT http.RoundTripper, ua string, clk clock, token string, appID, instID int64, privateKey []byte) (*authenticator, error) {
	a := &authenticator{method: method, ep: ep, rt: rt, ua: ua, clk: clk, byOwner: map[string]*installation{}, byID: map[int64]*installation{}}
	switch method {
	case authToken, authDevice:
		if strings.TrimSpace(token) == "" {
			return nil, errors.New("GitHub token is empty")
		}
		a.token = strings.TrimSpace(token)
		redact.Register(a.token)
		tr := &authTransport{next: rt, token: func(context.Context) (string, error) { return a.token, nil }, scheme: "token", hosts: ep.authHosts(), ua: ua}
		api, err := newAPI(ep, tr, ua, clk)
		if err != nil {
			return nil, err
		}
		a.tokAPI = api
	case authApp:
		if appID == 0 || len(privateKey) == 0 {
			return nil, errors.New("GitHub App auth needs appId and privateKey")
		}
		atr, err := ghinstallation.NewAppsTransport(authRT, appID, privateKey)
		if err != nil {
			return nil, fmt.Errorf("parsing GitHub App private key: %w", err)
		}
		atr.BaseURL = strings.TrimSuffix(ep.API, "/")
		a.appsTr, a.appID, a.instID = atr, appID, instID
		api, err := newAPI(ep, &authTransport{next: atr, hosts: ep.authHosts(), ua: ua}, ua, clk)
		if err != nil {
			return nil, err
		}
		a.appAPI = api
	default:
		return nil, fmt.Errorf("unsupported GitHub auth method %q", method)
	}
	return a, nil
}

// installationAPI returns (creating once) the client for an installation ID.
func (a *authenticator) installationAPI(id int64, account string) (*installation, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if in, ok := a.byID[id]; ok {
		return in, nil
	}
	itr := ghinstallation.NewFromAppsTransport(a.appsTr, id)
	itr.BaseURL = strings.TrimSuffix(a.ep.API, "/")
	tr := &authTransport{next: a.rt, token: func(ctx context.Context) (string, error) {
		t, err := itr.Token(ctx)
		if err == nil {
			redact.Register(t)
		}
		return t, err
	}, scheme: "token", hosts: a.ep.authHosts(), ua: a.ua}
	api, err := newAPI(a.ep, tr, a.ua, a.clk)
	if err != nil {
		return nil, err
	}
	in := &installation{id: id, account: account, tr: itr, api: api}
	a.byID[id] = in
	return in, nil
}

// forOwner returns the API client to use for resources of owner.
func (a *authenticator) forOwner(ctx context.Context, owner string) (*api, error) {
	if a.method != authApp {
		return a.tokAPI, nil
	}
	if a.instID != 0 {
		in, err := a.installationAPI(a.instID, owner)
		if err != nil {
			return nil, err
		}
		return in.api, nil
	}
	key := strings.ToLower(owner)
	a.mu.Lock()
	in, ok := a.byOwner[key]
	a.mu.Unlock()
	if ok {
		return in.api, nil
	}
	var inst struct {
		ID      int64 `json:"id"`
		Account struct {
			Login string `json:"login"`
		} `json:"account"`
	}
	_, err := a.appAPI.get(ctx, esc("orgs", owner, "installation"), &inst)
	if isNotFound(err) {
		_, err = a.appAPI.get(ctx, esc("users", owner, "installation"), &inst)
	}
	if err != nil {
		if isNotFound(err) {
			return nil, fmt.Errorf("the GitHub App (id %d) is not installed on %q", a.appID, owner)
		}
		return nil, fmt.Errorf("finding GitHub App installation for %q: %w", owner, err)
	}
	in, err = a.installationAPI(inst.ID, inst.Account.Login)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	a.byOwner[key] = in
	a.mu.Unlock()
	return in.api, nil
}

// installations lists the App's installations (App auth only).
func (a *authenticator) installations(ctx context.Context) ([]obj, error) {
	if a.method != authApp {
		return nil, nil
	}
	return a.appAPI.listAll(ctx, "app/installations", "")
}

// anyAPI returns a client usable for owner-independent calls (GraphQL
// enterprise queries, /user). For App auth it uses the configured or first
// installation.
func (a *authenticator) anyAPI(ctx context.Context) (*api, error) {
	if a.method != authApp {
		return a.tokAPI, nil
	}
	if a.instID != 0 {
		in, err := a.installationAPI(a.instID, "")
		if err != nil {
			return nil, err
		}
		return in.api, nil
	}
	insts, err := a.installations(ctx)
	if err != nil {
		return nil, err
	}
	if len(insts) == 0 {
		return nil, fmt.Errorf("the GitHub App (id %d) has no installations", a.appID)
	}
	in, err := a.installationAPI(num(insts[0], "id"), str(insts[0], "account", "login"))
	if err != nil {
		return nil, err
	}
	return in.api, nil
}

// gitCredentials returns HTTPS credentials for owner's repositories.
func (a *authenticator) gitCredentials(ctx context.Context, owner string) (gitx.Credentials, error) {
	if a.method != authApp {
		return gitx.Credentials{Username: "x-access-token", Password: a.token}, nil
	}
	if _, err := a.forOwner(ctx, owner); err != nil {
		return gitx.Credentials{}, err
	}
	a.mu.Lock()
	var in *installation
	if a.instID != 0 {
		in = a.byID[a.instID]
	} else {
		in = a.byOwner[strings.ToLower(owner)]
	}
	a.mu.Unlock()
	if in == nil {
		return gitx.Credentials{}, fmt.Errorf("no GitHub App installation for %q", owner)
	}
	tok, err := in.tr.Token(ctx)
	if err != nil {
		return gitx.Credentials{}, fmt.Errorf("creating installation token: %s", redact.Error(err))
	}
	redact.Register(tok)
	return gitx.Credentials{Username: "x-access-token", Password: tok}, nil
}

// ---------------------------------------------------------------------------
// OAuth device flow
// ---------------------------------------------------------------------------

// deviceSleep is replaced in tests.
var deviceSleep = realClock{}.Sleep

// DeviceLogin performs the OAuth device authorization flow against the
// GitHub deployment whose REST API is apiBaseURL (empty = github.com). prompt
// is called once with the verification URI and user code to show the user.
// The returned token should be stored in a secret store (the CLI uses the OS
// keychain) and referenced from config with method "device".
func DeviceLogin(ctx context.Context, apiBaseURL, clientID string, scopes []string, prompt func(verificationURI, userCode string)) (string, error) {
	if clientID == "" {
		return "", errors.New("device login requires an OAuth App client ID")
	}
	ep, err := deriveEndpoints(apiBaseURL, "")
	if err != nil {
		return "", err
	}
	cls, err := newClassifier(ep)
	if err != nil {
		return "", err
	}
	hc := &http.Client{Timeout: time.Minute, Transport: guard.Transport(http.DefaultTransport, cls.classifyAuth)}
	post := func(path string, form url.Values, out any) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.Web+path, strings.NewReader(form.Encode()))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json")
		resp, err := hc.Do(req)
		if err != nil {
			return fmt.Errorf("device login: %s", redact.Error(err))
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return err
		}
		if resp.StatusCode >= 300 {
			return fmt.Errorf("device login: HTTP %d", resp.StatusCode)
		}
		return json.Unmarshal(b, out)
	}
	var code struct {
		DeviceCode      string `json:"device_code"`
		UserCode        string `json:"user_code"`
		VerificationURI string `json:"verification_uri"`
		ExpiresIn       int    `json:"expires_in"`
		Interval        int    `json:"interval"`
		Error           string `json:"error"`
		ErrorDesc       string `json:"error_description"`
	}
	if err := post("/login/device/code", url.Values{"client_id": {clientID}, "scope": {strings.Join(scopes, " ")}}, &code); err != nil {
		return "", err
	}
	if code.Error != "" {
		return "", fmt.Errorf("device login: %s: %s", code.Error, code.ErrorDesc)
	}
	if prompt != nil {
		prompt(code.VerificationURI, code.UserCode)
	}
	interval := time.Duration(max(code.Interval, 1)) * time.Second
	deadline := time.Now().Add(time.Duration(max(code.ExpiresIn, 60)) * time.Second)
	for time.Now().Before(deadline) {
		if err := deviceSleep(ctx, interval); err != nil {
			return "", err
		}
		var tok struct {
			AccessToken string `json:"access_token"`
			Error       string `json:"error"`
			ErrorDesc   string `json:"error_description"`
			Interval    int    `json:"interval"`
		}
		if err := post("/login/oauth/access_token", url.Values{
			"client_id":   {clientID},
			"device_code": {code.DeviceCode},
			"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
		}, &tok); err != nil {
			return "", err
		}
		switch tok.Error {
		case "":
			if tok.AccessToken == "" {
				return "", errors.New("device login: empty access token")
			}
			redact.Register(tok.AccessToken)
			return tok.AccessToken, nil
		case "authorization_pending":
		case "slow_down":
			if tok.Interval > 0 {
				interval = time.Duration(tok.Interval) * time.Second
			} else {
				interval += 5 * time.Second
			}
		case "expired_token":
			return "", errors.New("device login: the code expired; start again")
		case "access_denied":
			return "", errors.New("device login: authorization was denied")
		default:
			return "", fmt.Errorf("device login: %s: %s", tok.Error, tok.ErrorDesc)
		}
	}
	return "", errors.New("device login: timed out waiting for authorization")
}
