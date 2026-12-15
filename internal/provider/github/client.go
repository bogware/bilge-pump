package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	gh "github.com/google/go-github/v93/github"

	"github.com/bogware/bilge-pump/internal/guard"
	"github.com/bogware/bilge-pump/internal/redact"
)

// api is an authenticated client for one credential (a PAT, or one GitHub
// App installation). Data is fetched as raw JSON so backups preserve every
// field GitHub returns, including fields newer than this code.
type api struct {
	gh   *gh.Client
	http *http.Client
	ep   endpoints
	clk  clock
	// absent is a path prefix (e.g. "repos/owner/name") whose resources
	// don't exist yet: dry runs against a target that a real restore would
	// create read it as empty instead of asking the server.
	absent string
}

// withAbsent returns a copy of a that treats GETs under prefix as not found.
func (a *api) withAbsent(prefix string) *api {
	c := *a
	c.absent = strings.ToLower(prefix)
	return &c
}

func (a *api) isAbsent(path string) bool {
	if a.absent == "" {
		return false
	}
	p := strings.ToLower(path)
	return p == a.absent || strings.HasPrefix(p, a.absent+"/") || strings.HasPrefix(p, a.absent+"?")
}

func newAPI(ep endpoints, transport http.RoundTripper, ua string, clk clock) (*api, error) {
	hc := &http.Client{Transport: transport}
	c, err := gh.NewClient(
		gh.WithHTTPClient(hc),
		gh.WithURLs(&ep.API, &ep.Upload),
		gh.WithUserAgent(ua),
		gh.WithDisableRateLimitCheck(), // handled by retryTransport
	)
	if err != nil {
		return nil, fmt.Errorf("creating GitHub client: %w", err)
	}
	return &api{gh: c, http: hc, ep: ep, clk: clk}, nil
}

// esc joins path segments, escaping each one.
func esc(segs ...string) string {
	out := make([]string, len(segs))
	for i, s := range segs {
		out[i] = url.PathEscape(s)
	}
	return strings.Join(out, "/")
}

// withQuery appends query parameters to a path.
func withQuery(path string, kv ...string) string {
	q := url.Values{}
	for i := 0; i+1 < len(kv); i += 2 {
		q.Set(kv[i], kv[i+1])
	}
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	return path + sep + q.Encode()
}

// apiError is a classified API failure.
type apiError struct {
	Status  int
	Message string
	Method  string
	Path    string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("GitHub API %s %s: HTTP %d: %s", e.Method, e.Path, e.Status, e.Message)
}

// statusOf returns the HTTP status of an API error (0 if not an API error).
func statusOf(err error) int {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.Status
	}
	var er *gh.ErrorResponse
	if errors.As(err, &er) && er.Response != nil {
		return er.Response.StatusCode
	}
	var rl *gh.RateLimitError
	if errors.As(err, &rl) && rl.Response != nil {
		return rl.Response.StatusCode
	}
	var ab *gh.AbuseRateLimitError
	if errors.As(err, &ab) && ab.Response != nil {
		return ab.Response.StatusCode
	}
	return 0
}

func isNotFound(err error) bool { return statusOf(err) == http.StatusNotFound }

// skippable reports whether an error means "feature unavailable or not
// permitted" rather than a transient failure.
func skippable(err error) bool {
	switch statusOf(err) {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusGone,
		http.StatusUnprocessableEntity, http.StatusConflict, http.StatusUnavailableForLegalReasons, http.StatusNotImplemented:
		return true
	}
	return false
}

// apiMessage returns the server's message carried by err.
func apiMessage(err error) string {
	var ae *apiError
	var er *gh.ErrorResponse
	switch {
	case errors.As(err, &ae):
		return ae.Message
	case errors.As(err, &er):
		return er.Message
	}
	return err.Error()
}

// featureUnavailable reports errors meaning the feature is disabled or not
// offered (plan, server version, repository state) rather than a missing
// permission: GitHub says so in the message.
func featureUnavailable(err error) bool {
	switch statusOf(err) {
	case http.StatusForbidden, http.StatusNotFound, http.StatusGone, http.StatusUnprocessableEntity, http.StatusNotImplemented:
	default:
		return false
	}
	m := strings.ToLower(apiMessage(err))
	for _, s := range []string{"disabled", "not enabled", "must be enabled", "upgrade to github", "not available",
		"no analysis found", "not protected", "not supported"} {
		if strings.Contains(m, s) {
			return true
		}
	}
	return false
}

// skipReason renders a short, secret-free reason for Skip.
func skipReason(err error) string {
	st := statusOf(err)
	msg := apiMessage(err)
	hint := ""
	switch st {
	case http.StatusNotFound:
		hint = " (feature disabled, not available on this plan/version, or insufficient permission)"
	case http.StatusForbidden, http.StatusUnauthorized:
		hint = " (insufficient permission or token scope)"
	case http.StatusGone:
		hint = " (feature disabled for this repository)"
	}
	return redact.String(fmt.Sprintf("HTTP %d: %s%s", st, msg, hint))
}

// guardDenial returns the write guard refusal carried by err (unwrapped
// from the *url.Error the HTTP client adds), or nil. Refusals hold no
// credentials, so they are returned unredacted and stay detectable with
// errors.Is(err, guard.ErrDenied).
func guardDenial(err error) error {
	if !errors.Is(err, guard.ErrDenied) {
		return nil
	}
	var ue *url.Error
	if errors.As(err, &ue) && errors.Is(ue.Err, guard.ErrDenied) {
		return ue.Err
	}
	return err
}

func (a *api) wrap(err error, method, path string) error {
	if err == nil {
		return nil
	}
	if d := guardDenial(err); d != nil {
		return fmt.Errorf("GitHub API %s %s: %w", method, path, d)
	}
	var er *gh.ErrorResponse
	if errors.As(err, &er) && er.Response != nil {
		return &apiError{Status: er.Response.StatusCode, Message: er.Message, Method: method, Path: path}
	}
	if st := statusOf(err); st != 0 {
		return &apiError{Status: st, Message: redact.Error(err), Method: method, Path: path}
	}
	return fmt.Errorf("GitHub API %s %s: %s", method, path, redact.Error(err))
}

// do performs a request. body is JSON encoded; out (if non-nil) receives the
// decoded response or, if an io.Writer, the raw body.
func (a *api) do(ctx context.Context, method, path string, body, out any, hdr ...string) (*gh.Response, error) {
	req, err := a.gh.NewRequest(ctx, method, path, body)
	if err != nil {
		return nil, err
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := a.gh.Do(req, out)
	return resp, a.wrap(err, method, path)
}

func (a *api) get(ctx context.Context, path string, out any) (*gh.Response, error) {
	if a.isAbsent(path) {
		return nil, &gh.ErrorResponse{Response: &http.Response{StatusCode: http.StatusNotFound, Request: &http.Request{Method: http.MethodGet}}, Message: "not created yet (dry run)"}
	}
	return a.do(ctx, http.MethodGet, path, nil, out)
}

// exists performs a GET and reports false (without error) on 404.
func (a *api) exists(ctx context.Context, path string, out any) (bool, error) {
	_, err := a.get(ctx, path, out)
	if isNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

// list iterates all pages of a list endpoint. key selects the array inside
// wrapped responses ({"total_count":..,"secrets":[...]}); empty means the
// response is a bare array.
func (a *api) list(ctx context.Context, path, key string, fn func(json.RawMessage) error) error {
	if a.isAbsent(path) {
		return nil // nothing there yet
	}
	next := withQuery(path, "per_page", "100")
	for page := 0; next != ""; page++ {
		var raw json.RawMessage
		resp, err := a.get(ctx, next, &raw)
		if err != nil {
			return err
		}
		items, err := extractItems(raw, key)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		for _, it := range items {
			if err := fn(it); err != nil {
				return err
			}
		}
		next = ""
		switch {
		case resp == nil:
		case resp.NextPage != 0:
			next = withQuery(path, "per_page", "100", "page", strconv.Itoa(resp.NextPage))
		case resp.After != "":
			next = withQuery(path, "per_page", "100", "after", resp.After)
		case resp.Cursor != "":
			next = withQuery(path, "per_page", "100", "cursor", resp.Cursor)
		}
		if len(items) == 0 {
			next = ""
		}
	}
	return nil
}

func extractItems(raw json.RawMessage, key string) ([]json.RawMessage, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	if key == "" {
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, fmt.Errorf("expected a JSON array: %w", err)
		}
		return items, nil
	}
	var wrapper map[string]json.RawMessage
	if err := json.Unmarshal(raw, &wrapper); err != nil {
		return nil, fmt.Errorf("expected a JSON object: %w", err)
	}
	var items []json.RawMessage
	if v, ok := wrapper[key]; ok && len(v) > 0 && string(v) != "null" {
		if err := json.Unmarshal(v, &items); err != nil {
			return nil, err
		}
	}
	return items, nil
}

// listAll collects all items as generic objects.
func (a *api) listAll(ctx context.Context, path, key string) ([]obj, error) {
	var out []obj
	err := a.list(ctx, path, key, func(r json.RawMessage) error {
		o, err := decodeObj(r)
		if err != nil {
			return err
		}
		out = append(out, o)
		return nil
	})
	return out, err
}

// download streams a URL (absolute or API-relative) into w.
func (a *api) download(ctx context.Context, rawURL, accept string, w io.Writer, limit int64) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, err
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := a.http.Do(req)
	if err != nil {
		if d := guardDenial(err); d != nil {
			return 0, fmt.Errorf("downloading %s: %w", redact.URL(rawURL), d)
		}
		return 0, fmt.Errorf("downloading %s: %s", redact.URL(rawURL), redact.Error(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return 0, &apiError{Status: resp.StatusCode, Message: http.StatusText(resp.StatusCode), Method: http.MethodGet, Path: redact.URL(rawURL)}
	}
	r := io.Reader(resp.Body)
	if limit > 0 {
		r = io.LimitReader(resp.Body, limit+1)
	}
	n, err := io.Copy(w, r)
	if err != nil {
		return n, err
	}
	if limit > 0 && n > limit {
		return n, fmt.Errorf("download exceeds %d bytes", limit)
	}
	return n, nil
}

// ---------------------------------------------------------------------------
// GraphQL
// ---------------------------------------------------------------------------

type gqlErr struct {
	Type    string `json:"type"`
	Message string `json:"message"`
	Path    []any  `json:"path"`
}

// gqlError is returned when the GraphQL response contains errors.
type gqlError struct{ Errors []gqlErr }

func (e *gqlError) Error() string {
	msgs := make([]string, 0, len(e.Errors))
	for _, x := range e.Errors {
		if x.Type != "" {
			msgs = append(msgs, x.Type+": "+x.Message)
		} else {
			msgs = append(msgs, x.Message)
		}
	}
	return "GitHub GraphQL: " + redact.String(strings.Join(msgs, "; "))
}

func (e *gqlError) has(t string) bool {
	for _, x := range e.Errors {
		if x.Type == t {
			return true
		}
	}
	return false
}

// graphql executes a query. RATE_LIMITED responses are retried after the
// reset time; NOT_FOUND / FORBIDDEN are mapped to apiError statuses so the
// caller can Skip.
func (a *api) graphql(ctx context.Context, query string, vars map[string]any, out any) error {
	data, errs, err := a.graphqlPartial(ctx, query, vars)
	if err != nil {
		return err
	}
	if len(errs) > 0 {
		ge := &gqlError{Errors: errs}
		switch {
		case ge.has("NOT_FOUND"):
			return &apiError{Status: http.StatusNotFound, Message: ge.Error(), Method: http.MethodPost, Path: "graphql"}
		case ge.has("FORBIDDEN") || ge.has("INSUFFICIENT_SCOPES"):
			return &apiError{Status: http.StatusForbidden, Message: ge.Error(), Method: http.MethodPost, Path: "graphql"}
		default:
			return ge
		}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(data, out)
}

// graphqlPartial executes a query and returns the data together with any
// GraphQL errors: GitHub answers a query that touches fields the token may
// not read with the rest of the data. RATE_LIMITED is retried.
func (a *api) graphqlPartial(ctx context.Context, query string, vars map[string]any) (json.RawMessage, []gqlErr, error) {
	body, err := json.Marshal(map[string]any{"query": query, "variables": vars})
	if err != nil {
		return nil, nil, err
	}
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.ep.GraphQL, bytes.NewReader(body))
		if err != nil {
			return nil, nil, err
		}
		req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		resp, err := a.http.Do(req)
		if err != nil {
			if d := guardDenial(err); d != nil {
				return nil, nil, fmt.Errorf("GitHub GraphQL: %w", d)
			}
			return nil, nil, fmt.Errorf("GitHub GraphQL: %s", redact.Error(err))
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
		resp.Body.Close()
		if err != nil {
			return nil, nil, err
		}
		if resp.StatusCode >= 300 {
			return nil, nil, &apiError{Status: resp.StatusCode, Message: redact.String(strings.TrimSpace(string(data[:min(len(data), 300)]))), Method: http.MethodPost, Path: "graphql"}
		}
		var env struct {
			Data   json.RawMessage `json:"data"`
			Errors []gqlErr        `json:"errors"`
		}
		if err := json.Unmarshal(data, &env); err != nil {
			return nil, nil, fmt.Errorf("GitHub GraphQL: invalid response: %w", err)
		}
		if ge := (&gqlError{Errors: env.Errors}); ge.has("RATE_LIMITED") && attempt < 10 {
			wait := time.Minute
			if s, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
				if d := time.Until(time.Unix(s, 0)) + time.Second; d > 0 && d < maxPrimaryWait {
					wait = d
				}
			}
			if err := a.clk.Sleep(ctx, wait); err != nil {
				return nil, nil, err
			}
			continue
		}
		return env.Data, env.Errors, nil
	}
}

// ---------------------------------------------------------------------------
// Generic JSON objects
// ---------------------------------------------------------------------------

// obj is a decoded JSON object with numbers preserved exactly.
type obj = map[string]any

func decodeObj(raw []byte) (obj, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var o obj
	if err := d.Decode(&o); err != nil {
		return nil, err
	}
	return o, nil
}

func str(o obj, keys ...string) string {
	var cur any = o
	for _, k := range keys {
		m, ok := cur.(map[string]any)
		if !ok {
			return ""
		}
		cur = m[k]
	}
	switch v := cur.(type) {
	case string:
		return v
	case json.Number:
		return v.String()
	case float64:
		// Snapshot records are decoded without UseNumber: issue numbers
		// and IDs arrive as float64 (exact below 2^53).
		if v == math.Trunc(v) && math.Abs(v) < 1<<53 {
			return strconv.FormatInt(int64(v), 10)
		}
		return strconv.FormatFloat(v, 'f', -1, 64)
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case bool:
		return strconv.FormatBool(v)
	}
	return ""
}

func num(o obj, keys ...string) int64 {
	s := str(o, keys...)
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}

func boolean(o obj, key string) bool {
	b, _ := o[key].(bool)
	return b
}

func sub(o obj, key string) obj {
	m, _ := o[key].(map[string]any)
	return m
}

func arr(o obj, key string) []obj {
	raw, _ := o[key].([]any)
	out := make([]obj, 0, len(raw))
	for _, r := range raw {
		if m, ok := r.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func strs(o obj, key string) []string {
	raw, _ := o[key].([]any)
	out := make([]string, 0, len(raw))
	for _, r := range raw {
		if s, ok := r.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func parseTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}
