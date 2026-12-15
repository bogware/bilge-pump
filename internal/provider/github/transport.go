package github

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/bogware/bilge-pump/internal/config"
)

// clock abstracts time so tests can exercise rate limit waits instantly.
type clock interface {
	Now() time.Time
	// Sleep waits for d or until ctx is done.
	Sleep(ctx context.Context, d time.Duration) error
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) Sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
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

// Limits on waits so a misbehaving server cannot stall a run forever.
const (
	maxPrimaryWait     = 75 * time.Minute
	maxSecondaryWait   = 15 * time.Minute
	defaultMaxRetries  = 8
	defaultTimeout     = 2 * time.Minute
	defaultMutationGap = time.Second
)

// newBaseTransport builds the network transport honouring proxy, CA bundle
// and TLS settings from config.HTTPClient.
func newBaseTransport(hc config.HTTPClient) (*http.Transport, error) {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConnsPerHost = 16
	t.ResponseHeaderTimeout = 0 // bounded by request context instead
	if hc.Proxy != "" {
		pu, err := url.Parse(hc.Proxy)
		if err != nil {
			return nil, fmt.Errorf("invalid proxy URL: %w", err)
		}
		t.Proxy = http.ProxyURL(pu)
	} else {
		t.Proxy = http.ProxyFromEnvironment
	}
	if hc.CABundle != "" || hc.InsecureSkipVerify {
		tc := &tls.Config{MinVersion: tls.VersionTLS12}
		if hc.CABundle != "" {
			pem, err := os.ReadFile(hc.CABundle)
			if err != nil {
				return nil, fmt.Errorf("reading CA bundle: %w", err)
			}
			pool, err := x509.SystemCertPool()
			if err != nil || pool == nil {
				pool = x509.NewCertPool()
			}
			if !pool.AppendCertsFromPEM(pem) {
				return nil, errors.New("CA bundle contains no PEM certificates")
			}
			tc.RootCAs = pool
		}
		if hc.InsecureSkipVerify {
			tc.InsecureSkipVerify = true //nolint:gosec // explicit, documented operator opt-in for lab environments
		}
		t.TLSClientConfig = tc
	}
	return t, nil
}

// retryTransport implements client-side rate limiting, GitHub primary and
// secondary rate limit handling, and retries of transient failures.
type retryTransport struct {
	next       http.RoundTripper
	clock      clock
	limiter    *rate.Limiter
	maxRetries int
	timeout    time.Duration
	// mutationGap is the minimum spacing between content-creating requests
	// (GitHub recommends at least one second to avoid secondary limits).
	mutationGap time.Duration

	// log reports long rate limit waits (nil: none), so a restore that is
	// waiting does not look hung.
	log *slog.Logger

	mu           sync.Mutex
	resetAt      map[budget]time.Time // primary limits exhausted until
	lastMutation time.Time
	mutMu        sync.Mutex
}

// budget identifies one primary rate limit. GitHub counts each credential
// (for an App: each organization it is installed on) and each kind of API
// separately, so running out of one must not hold up the others.
type budget struct {
	credential [sha256.Size]byte
	resource   string // core | graphql | search
}

func budgetOf(req *http.Request) budget {
	b := budget{credential: sha256.Sum256([]byte(req.Header.Get("Authorization"))), resource: "core"}
	switch {
	case strings.HasSuffix(req.URL.Path, "/graphql"):
		b.resource = "graphql"
	case strings.Contains(req.URL.Path, "/search/"):
		b.resource = "search"
	}
	return b
}

func newRetryTransport(next http.RoundTripper, hc config.HTTPClient, c clock) *retryTransport {
	rt := &retryTransport{next: next, clock: c, resetAt: map[budget]time.Time{}, maxRetries: hc.MaxRetries, timeout: hc.Timeout.D(), mutationGap: defaultMutationGap}
	if rt.maxRetries <= 0 {
		rt.maxRetries = defaultMaxRetries
	}
	if rt.timeout <= 0 {
		rt.timeout = defaultTimeout
	}
	if hc.RequestsPerSecond > 0 {
		burst := hc.Burst
		if burst <= 0 {
			burst = int(hc.RequestsPerSecond) + 1
		}
		rt.limiter = rate.NewLimiter(rate.Limit(hc.RequestsPerSecond), burst)
	}
	return rt
}

func isMutation(m string) bool {
	return m != http.MethodGet && m != http.MethodHead && m != http.MethodOptions
}

// idempotent methods may be retried after server errors; POST/PATCH may
// have been applied and are only retried for rate limit responses, which
// GitHub guarantees were not processed.
func idempotent(m string) bool {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodPut, http.MethodDelete:
		return true
	}
	return false
}

// RoundTrip implements http.RoundTripper.
func (t *retryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	for attempt := 0; ; attempt++ {
		if err := t.waitPrimary(req); err != nil {
			return nil, err
		}
		if t.limiter != nil {
			if err := t.limiter.Wait(ctx); err != nil {
				return nil, err
			}
		}
		if isMutation(req.Method) {
			if err := t.paceMutation(ctx); err != nil {
				return nil, err
			}
		}
		r, err := rewindable(req, attempt)
		if err != nil {
			return nil, err
		}
		actx, cancel := context.WithTimeout(ctx, t.timeout)
		resp, err := t.next.RoundTrip(r.WithContext(actx))
		if err != nil {
			cancel()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if !idempotent(req.Method) || attempt >= t.maxRetries || !retryableNetErr(err) {
				return nil, err
			}
			if err := t.clock.Sleep(ctx, backoff(attempt, time.Second, 30*time.Second)); err != nil {
				return nil, err
			}
			continue
		}
		resp.Body = &cancelBody{ReadCloser: resp.Body, cancel: cancel}
		t.observe(req, resp)

		wait, retry, budget := t.classify(resp, attempt)
		if !retry {
			return resp, nil
		}
		if budget && attempt >= t.maxRetries {
			return resp, nil
		}
		if !budget && attempt >= t.maxRetries*4 {
			// Rate limit waits do not consume the normal retry budget, but are
			// still bounded so a broken server cannot loop forever.
			return resp, nil
		}
		drain(resp)
		if !budget && wait >= longWait && t.log != nil {
			t.log.Warn("GitHub rate limit reached; waiting before retrying", "wait", wait.Round(time.Second).String(),
				"status", resp.StatusCode, "request", req.Method+" "+req.URL.Path)
		}
		if err := t.clock.Sleep(ctx, wait); err != nil {
			return nil, err
		}
	}
}

// longWait is the rate limit wait worth reporting.
const longWait = 30 * time.Second

type cancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelBody) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

func drain(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
}

func rewindable(req *http.Request, attempt int) (*http.Request, error) {
	if attempt == 0 || req.Body == nil || req.Body == http.NoBody {
		return req, nil
	}
	if req.GetBody == nil {
		return nil, errors.New("request body cannot be replayed for retry")
	}
	body, err := req.GetBody()
	if err != nil {
		return nil, err
	}
	r := req.Clone(req.Context())
	r.Body = body
	return r, nil
}

func retryableNetErr(err error) bool {
	var ne net.Error
	if errors.As(err, &ne) {
		return true
	}
	s := err.Error()
	return strings.Contains(s, "connection reset") || strings.Contains(s, "EOF") || strings.Contains(s, "broken pipe") || strings.Contains(s, "connection refused")
}

func backoff(attempt int, base, maxD time.Duration) time.Duration {
	d := base << min(attempt, 10)
	if d > maxD || d <= 0 {
		d = maxD
	}
	// Full jitter between d/2 and d.
	return d/2 + time.Duration(rand.Int64N(int64(d/2)+1)) //nolint:gosec // jitter, not security sensitive
}

func (t *retryTransport) waitPrimary(req *http.Request) error {
	b := budgetOf(req)
	t.mu.Lock()
	until, ok := t.resetAt[b]
	t.mu.Unlock()
	if !ok {
		return nil
	}
	if now := t.clock.Now(); now.Before(until) {
		d := min(until.Sub(now)+time.Second, maxPrimaryWait)
		if err := t.clock.Sleep(req.Context(), d); err != nil {
			return err
		}
	}
	t.mu.Lock()
	if !t.resetAt[b].After(until) {
		delete(t.resetAt, b)
	}
	t.mu.Unlock()
	return nil
}

func (t *retryTransport) paceMutation(ctx context.Context) error {
	if t.mutationGap <= 0 {
		return nil
	}
	t.mutMu.Lock()
	defer t.mutMu.Unlock()
	if !t.lastMutation.IsZero() {
		if d := t.mutationGap - t.clock.Now().Sub(t.lastMutation); d > 0 {
			if err := t.clock.Sleep(ctx, d); err != nil {
				return err
			}
		}
	}
	t.lastMutation = t.clock.Now()
	return nil
}

// observe records primary rate limit state from response headers.
func (t *retryTransport) observe(req *http.Request, resp *http.Response) {
	rem := resp.Header.Get("X-RateLimit-Remaining")
	reset := resp.Header.Get("X-RateLimit-Reset")
	if rem != "0" || reset == "" {
		return
	}
	sec, err := strconv.ParseInt(reset, 10, 64)
	if err != nil {
		return
	}
	until := time.Unix(sec, 0)
	b := budgetOf(req)
	t.mu.Lock()
	first := until.After(t.resetAt[b])
	t.resetAt[b] = until
	t.mu.Unlock()
	// Many requests may run into the same limit; report it once.
	if wait := until.Sub(t.clock.Now()); first && wait >= longWait && t.log != nil {
		t.log.Warn("GitHub rate limit used up; requests continue after the reset", "limit", resp.Header.Get("X-RateLimit-Limit"),
			"api", b.resource, "wait", wait.Round(time.Second).String(), "reset", until.UTC().Format(time.RFC3339))
	}
}

// classify decides whether to retry. budget reports whether the retry
// counts against MaxRetries (rate limit waits do not).
func (t *retryTransport) classify(resp *http.Response, attempt int) (wait time.Duration, retry, budget bool) {
	switch {
	case resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests:
		if ra := resp.Header.Get("Retry-After"); ra != "" {
			if s, err := strconv.Atoi(ra); err == nil {
				d := time.Duration(s) * time.Second
				if d > maxSecondaryWait {
					d = maxSecondaryWait
				}
				return d, true, false
			}
		}
		if resp.Header.Get("X-RateLimit-Remaining") == "0" {
			// observe recorded the reset time; waitPrimary applies the wait
			// before the next attempt.
			return 0, true, false
		}
		if peekSecondary(resp) {
			// GitHub asks to wait at least a minute when no Retry-After is given.
			return backoff(attempt, time.Minute, maxSecondaryWait), true, false
		}
		return 0, false, false
	case resp.StatusCode >= 500 && resp.StatusCode != http.StatusNotImplemented:
		if !idempotent(resp.Request.Method) {
			return 0, false, false
		}
		return backoff(attempt, time.Second, 30*time.Second), true, true
	}
	return 0, false, false
}

// peekSecondary inspects (and restores) a 403/429 body for secondary rate
// limit wording.
func peekSecondary(resp *http.Response) bool {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(b))
	s := strings.ToLower(string(b))
	return resp.StatusCode == http.StatusTooManyRequests || strings.Contains(s, "secondary rate limit") || strings.Contains(s, "abuse detection") || strings.Contains(s, "rate limit exceeded")
}

// tokenSource supplies the bearer token for a request.
type tokenSource func(ctx context.Context) (string, error)

// authTransport adds credentials only for trusted GitHub hosts, so tokens
// are never sent to redirect targets such as release asset storage.
type authTransport struct {
	next   http.RoundTripper
	token  tokenSource
	scheme string // "token" or "Bearer"
	hosts  map[string]bool
	ua     string
}

func (a *authTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r := req.Clone(req.Context())
	if a.ua != "" && r.Header.Get("User-Agent") == "" {
		r.Header.Set("User-Agent", a.ua)
	}
	trusted := a.hosts[originKey(r.URL)]
	if a.token != nil && trusted && r.Header.Get("Authorization") == "" {
		tok, err := a.token(r.Context())
		if err != nil {
			return nil, fmt.Errorf("obtaining GitHub token: %w", err)
		}
		if tok != "" {
			r.Header.Set("Authorization", a.scheme+" "+tok)
		}
	} else if !trusted {
		r.Header.Del("Authorization")
	}
	return a.next.RoundTrip(r)
}
