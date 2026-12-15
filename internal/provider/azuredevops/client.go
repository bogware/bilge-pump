package azuredevops

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/guard"
	"github.com/bogware/bilge-pump/internal/redact"
)

// Service identifies an Azure DevOps service host. On Azure DevOps Services
// several APIs live on dedicated hosts (vssps.dev.azure.com, ...); on Azure
// DevOps Server everything is served from the collection URL.
type service string

const (
	svcCore  service = ""
	svcVSSPS service = "vssps"        // identities, graph
	svcVSRM  service = "vsrm"         // release management
	svcAudit service = "auditservice" // audit log
	svcFeeds service = "feeds"        // Azure Artifacts
)

const (
	defaultAPIVersion = "7.1"
	defaultRPS        = 20
	defaultBurst      = 40
	defaultMaxRetries = 8
	defaultTimeout    = 2 * time.Minute
	maxBackoff        = 2 * time.Minute
)

// apiError is a non-2xx response from Azure DevOps.
type apiError struct {
	Status  int
	Method  string
	URL     string // redacted
	Message string
	TypeKey string
}

func (e *apiError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = http.StatusText(e.Status)
	}
	return fmt.Sprintf("azure devops: %s %s: %d %s", e.Method, e.URL, e.Status, msg)
}

func statusOf(err error) int {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.Status
	}
	return 0
}

func isNotFound(err error) bool { return statusOf(err) == http.StatusNotFound }
func isForbidden(err error) bool {
	s := statusOf(err)
	return s == http.StatusForbidden || s == http.StatusUnauthorized
}
func isConflict(err error) bool { return statusOf(err) == http.StatusConflict }

// client is a minimal Azure DevOps REST client.
type client struct {
	http       *http.Client
	base       *url.URL // e.g. https://dev.azure.com or https://ado.example.com/tfs
	services   bool     // Azure DevOps Services host layout
	apiVersion string
	auth       authorizer
	limiter    *rate.Limiter
	maxRetries int
	userAgent  string
	// sleep is injectable for tests.
	sleep func(ctx context.Context, d time.Duration) error

	mu         sync.Mutex
	pauseUntil map[string]time.Time // by throttleScope
	log        *slog.Logger         // may be nil
}

// authorizer adds credentials to requests.
type authorizer interface {
	authorize(ctx context.Context, req *http.Request) error
}

func newClient(rawBase, apiVersion string, hc config.HTTPClient, auth authorizer, userAgent string) (*client, error) {
	if rawBase == "" {
		rawBase = "https://dev.azure.com"
	}
	u, err := url.Parse(strings.TrimRight(rawBase, "/"))
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("invalid azure devops url %q", rawBase)
	}
	if apiVersion == "" {
		apiVersion = defaultAPIVersion
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if hc.Proxy != "" {
		pu, err := url.Parse(hc.Proxy)
		if err != nil {
			return nil, fmt.Errorf("invalid proxy url: %w", err)
		}
		transport.Proxy = http.ProxyURL(pu)
	}
	if hc.CABundle != "" || hc.InsecureSkipVerify {
		tc := &tls.Config{MinVersion: tls.VersionTLS12}
		if hc.CABundle != "" {
			pem, err := os.ReadFile(hc.CABundle)
			if err != nil {
				return nil, fmt.Errorf("reading caBundle: %w", err)
			}
			pool, _ := x509.SystemCertPool()
			if pool == nil {
				pool = x509.NewCertPool()
			}
			if !pool.AppendCertsFromPEM(pem) {
				return nil, errors.New("caBundle contains no PEM certificates")
			}
			tc.RootCAs = pool
		}
		if hc.InsecureSkipVerify {
			tc.InsecureSkipVerify = true // #nosec G402 -- explicit operator opt-in, documented as test-only
		}
		transport.TLSClientConfig = tc
	}
	timeout := hc.Timeout.D()
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	rps := hc.RequestsPerSecond
	if rps <= 0 {
		rps = defaultRPS
	}
	burst := hc.Burst
	if burst <= 0 {
		burst = defaultBurst
	}
	retries := hc.MaxRetries
	if retries <= 0 {
		retries = defaultMaxRetries
	}
	host := strings.ToLower(u.Hostname())
	return &client{
		http:       &http.Client{Transport: transport, Timeout: timeout},
		base:       u,
		services:   host == "dev.azure.com" || strings.HasSuffix(host, ".dev.azure.com"),
		apiVersion: apiVersion,
		auth:       auth,
		limiter:    rate.NewLimiter(rate.Limit(rps), burst),
		maxRetries: retries,
		userAgent:  userAgent,
		sleep:      sleepCtx,
	}, nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// host returns the scheme+host+base path for a service and organization
// (collection on Server).
func (c *client) host(svc service, org string) string {
	b := *c.base
	if c.services && svc != svcCore {
		b.Host = string(svc) + "." + c.base.Host
	}
	return strings.TrimRight(b.String(), "/") + "/" + url.PathEscape(org)
}

// api builds an API URL. path is relative to the organization (e.g.
// "contoso-project/_apis/git/repositories"); version is "" for the default
// or a suffix such as "-preview.1".
func (c *client) api(svc service, org, path string, q url.Values, version string) string {
	if q == nil {
		q = url.Values{}
	}
	if q.Get("api-version") == "" {
		v := c.apiVersion
		if version != "" && !strings.Contains(v, "preview") {
			v += version
		}
		q.Set("api-version", v)
	}
	return c.host(svc, org) + "/" + strings.TrimLeft(path, "/") + "?" + q.Encode()
}

// escapeSeg escapes one path segment (project and team names may contain spaces).
func escapeSeg(s string) string { return url.PathEscape(s) }

// request carries one HTTP call.
type request struct {
	method      string
	url         string
	body        any    // JSON-encoded unless rawBody is set
	rawBody     []byte // sent verbatim
	contentType string
	accept      string
}

// do performs a request with rate limiting, throttling awareness and retries.
// The response body is decoded into out (if non-nil and the status is 2xx).
func (c *client) do(ctx context.Context, r request, out any) (http.Header, error) {
	resp, err := c.send(ctx, r)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if out != nil {
		if w, ok := out.(io.Writer); ok {
			_, err = io.Copy(w, resp.Body)
			return resp.Header, err
		}
		dec := json.NewDecoder(resp.Body)
		if err := dec.Decode(out); err != nil && !errors.Is(err, io.EOF) {
			return resp.Header, fmt.Errorf("decoding %s: %w", redact.URL(r.url), err)
		}
	} else {
		_, _ = io.Copy(io.Discard, resp.Body)
	}
	return resp.Header, nil
}

// stream performs a GET and returns the open response body (for attachment
// downloads). The caller must close it.
func (c *client) stream(ctx context.Context, rawURL string) (io.ReadCloser, error) {
	resp, err := c.send(ctx, request{method: http.MethodGet, url: rawURL, accept: "application/octet-stream"})
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

func (c *client) send(ctx context.Context, r request) (*http.Response, error) {
	var payload []byte
	ctype := r.contentType
	switch {
	case r.rawBody != nil:
		payload = r.rawBody
		if ctype == "" {
			ctype = "application/octet-stream"
		}
	case r.body != nil:
		b, err := json.Marshal(r.body)
		if err != nil {
			return nil, fmt.Errorf("encoding request: %w", err)
		}
		payload = b
		if ctype == "" {
			ctype = "application/json"
		}
	}
	scope := c.throttleScope(r.url)
	var lastErr error
	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if err := c.waitPause(ctx, scope); err != nil {
			return nil, err
		}
		if err := c.limiter.Wait(ctx); err != nil {
			return nil, err
		}
		var body io.Reader
		if payload != nil {
			body = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(ctx, r.method, r.url, body)
		if err != nil {
			return nil, fmt.Errorf("building request: %w", err)
		}
		if ctype != "" {
			req.Header.Set("Content-Type", ctype)
		}
		accept := r.accept
		if accept == "" {
			accept = "application/json"
		}
		req.Header.Set("Accept", accept)
		req.Header.Set("User-Agent", c.userAgent)
		req.Header.Set("X-TFS-FedAuthRedirect", "Suppress")
		if c.auth != nil {
			if err := c.auth.authorize(ctx, req); err != nil {
				return nil, fmt.Errorf("authorizing request: %w", err)
			}
		}
		resp, err := c.http.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if errors.Is(err, guard.ErrDenied) {
				// Refused by the write guard: never retried. The guard's
				// message names the method and path, never the query.
				var ue *url.Error
				if errors.As(err, &ue) {
					err = ue.Err
				}
				return nil, err
			}
			lastErr = fmt.Errorf("azure devops: %s %s: %s", r.method, redact.URL(r.url), redact.Error(err))
			if err := c.sleep(ctx, backoff(attempt)); err != nil {
				return nil, err
			}
			continue
		}
		delay := c.throttleDelay(resp.Header)
		if delay > 0 {
			c.setPause(scope, delay)
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return resp, nil
		}
		ae := readAPIError(resp, r)
		resp.Body.Close()
		if !retryable(resp.StatusCode) {
			return nil, ae
		}
		lastErr = ae
		if delay <= 0 {
			delay = backoff(attempt)
		}
		if err := c.sleep(ctx, delay); err != nil {
			return nil, err
		}
	}
	return nil, fmt.Errorf("giving up after %d retries: %w", c.maxRetries, lastErr)
}

func retryable(status int) bool {
	switch status {
	case http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout, http.StatusRequestTimeout:
		return true
	}
	return false
}

func backoff(attempt int) time.Duration {
	d := time.Duration(1<<min(attempt, 7)) * 500 * time.Millisecond
	return min(d, maxBackoff)
}

// throttleDelay interprets Azure DevOps throttling headers. Retry-After may
// be sent even on successful responses when a client approaches its limits.
func (c *client) throttleDelay(h http.Header) time.Duration {
	if v := h.Get("Retry-After"); v != "" {
		if secs, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return min(time.Duration(secs)*time.Second, maxBackoff)
		}
		if t, err := http.ParseTime(v); err == nil {
			return min(time.Until(t), maxBackoff)
		}
	}
	if v := h.Get("X-RateLimit-Delay"); v != "" {
		if secs, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && secs > 0 {
			return min(time.Duration(secs*float64(time.Second)), maxBackoff)
		}
	}
	return 0
}

// throttleScope returns what a throttled request stands for: its
// organization on Azure DevOps Services, which counts usage for each one
// separately, or else the whole server.
func (c *client) throttleScope(rawURL string) string {
	if !c.services {
		return ""
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	org, _, _ := strings.Cut(strings.TrimPrefix(u.EscapedPath(), "/"), "/")
	// The scope ends up in the log.
	return strings.ToLower(strings.NewReplacer("\n", "", "\r", "").Replace(org))
}

// longPause is the throttling worth reporting.
const longPause = 30 * time.Second

func (c *client) setPause(scope string, d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if was := c.pauseUntil[scope]; now.Add(d).After(was) {
		if d >= longPause && !was.After(now) && c.log != nil {
			c.log.Warn("Azure DevOps is throttling requests; waiting", "organization", scope, "wait", d.Round(time.Second).String())
		}
		if c.pauseUntil == nil {
			c.pauseUntil = map[string]time.Time{}
		}
		c.pauseUntil[scope] = now.Add(d)
	}
}

func (c *client) waitPause(ctx context.Context, scope string) error {
	c.mu.Lock()
	d := time.Until(c.pauseUntil[scope])
	c.mu.Unlock()
	if d > 0 {
		return c.sleep(ctx, d)
	}
	return nil
}

func readAPIError(resp *http.Response, r request) *apiError {
	ae := &apiError{Status: resp.StatusCode, Method: r.method, URL: redact.URL(r.url)}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var body struct {
		Message string `json:"message"`
		TypeKey string `json:"typeKey"`
	}
	if json.Unmarshal(b, &body) == nil && body.Message != "" {
		ae.Message = redact.String(body.Message)
		ae.TypeKey = body.TypeKey
	} else if len(b) > 0 && !bytes.HasPrefix(bytes.TrimSpace(b), []byte("<")) {
		msg := strings.TrimSpace(string(b))
		if len(msg) > 300 {
			msg = msg[:300] + "..."
		}
		ae.Message = redact.String(msg)
	}
	return ae
}

// getJSON GETs a URL into out.
func (c *client) getJSON(ctx context.Context, rawURL string, out any) (http.Header, error) {
	return c.do(ctx, request{method: http.MethodGet, url: rawURL}, out)
}

// listResponse is the standard {count, value} envelope.
type listResponse struct {
	Count             int               `json:"count"`
	Value             []json.RawMessage `json:"value"`
	ContinuationToken string            `json:"continuationToken"`
}

// list iterates a collection endpoint, following continuation tokens
// (x-ms-continuationtoken header or body continuationToken). fn is called
// for each raw element.
func (c *client) list(ctx context.Context, rawURL string, fn func(json.RawMessage) error) error {
	next := rawURL
	seen := map[string]bool{}
	for next != "" {
		var page listResponse
		h, err := c.getJSON(ctx, next, &page)
		if err != nil {
			return err
		}
		for _, v := range page.Value {
			if err := fn(v); err != nil {
				return err
			}
		}
		tok := h.Get("X-Ms-Continuationtoken")
		if tok == "" {
			tok = page.ContinuationToken
		}
		if tok == "" || seen[tok] || len(page.Value) == 0 {
			return nil
		}
		seen[tok] = true
		next = withParam(rawURL, "continuationToken", tok)
	}
	return nil
}

// listSkip iterates an endpoint paginated by $top/$skip.
func (c *client) listSkip(ctx context.Context, rawURL string, top int, fn func(json.RawMessage) error) error {
	for skip := 0; ; skip += top {
		u := withParam(withParam(rawURL, "$top", strconv.Itoa(top)), "$skip", strconv.Itoa(skip))
		var page listResponse
		if _, err := c.getJSON(ctx, u, &page); err != nil {
			return err
		}
		for _, v := range page.Value {
			if err := fn(v); err != nil {
				return err
			}
		}
		if len(page.Value) < top {
			return nil
		}
	}
}

// listAll collects a continuation-token collection into a slice.
func (c *client) listAll(ctx context.Context, rawURL string) ([]json.RawMessage, error) {
	var out []json.RawMessage
	err := c.list(ctx, rawURL, func(m json.RawMessage) error { out = append(out, m); return nil })
	return out, err
}

func withParam(rawURL, key, val string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	q := u.Query()
	q.Set(key, val)
	u.RawQuery = q.Encode()
	return u.String()
}
