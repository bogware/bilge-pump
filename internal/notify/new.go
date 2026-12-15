package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/redact"
	"github.com/bogware/bilge-pump/internal/version"
)

// SecretFunc resolves secret references.
type SecretFunc func(context.Context, config.SecretRef) (string, error)

// New builds a notifier from configuration. Secret references are resolved
// lazily on first send, so construction never needs network access.
func New(_ context.Context, cfg config.Notifier, secrets SecretFunc) (Notifier, error) {
	if secrets == nil {
		secrets = func(context.Context, config.SecretRef) (string, error) {
			return "", errors.New("no secret resolver configured")
		}
	}
	b := base{name: cfg.Name, kind: cfg.Type, on: map[string]bool{}, secrets: secrets, client: defaultHTTPClient()}
	for _, e := range cfg.On {
		b.on[e] = true
	}
	switch cfg.Type {
	case "slack":
		if cfg.Slack == nil || cfg.Slack.WebhookURL == "" {
			return nil, errors.New("slack.webhookUrl is required")
		}
		return &slack{base: b, url: cfg.Slack.WebhookURL}, nil
	case "teams":
		if cfg.Teams == nil || cfg.Teams.WebhookURL == "" {
			return nil, errors.New("teams.webhookUrl is required")
		}
		return &teams{base: b, url: cfg.Teams.WebhookURL}, nil
	case "email":
		if cfg.Email == nil {
			return nil, errors.New("email section is required")
		}
		return newEmail(b, *cfg.Email)
	case "sns":
		if cfg.SNS == nil || cfg.SNS.TopicARN == "" {
			return nil, errors.New("sns.topicArn is required")
		}
		return &snsTopic{base: b, cfg: *cfg.SNS}, nil
	case "webhook":
		if cfg.Webhook == nil || cfg.Webhook.URL == "" {
			return nil, errors.New("webhook.url is required")
		}
		return &webhook{base: b, cfg: *cfg.Webhook}, nil
	case "pagerduty":
		if cfg.PagerDuty == nil || cfg.PagerDuty.RoutingKey == "" {
			return nil, errors.New("pagerduty.routingKey is required")
		}
		return &pagerDuty{base: b, cfg: *cfg.PagerDuty, endpoint: pagerDutyEndpoint}, nil
	default:
		return nil, fmt.Errorf("unknown notification type %q", cfg.Type)
	}
}

// base implements the common parts of Notifier.
type base struct {
	name    string
	kind    string
	on      map[string]bool
	secrets SecretFunc
	client  *http.Client
}

func (b *base) Name() string                { return b.name }
func (b *base) Type() string                { return b.kind }
func (b *base) Wants(eventType string) bool { return b.on[eventType] }

func (b *base) secret(ctx context.Context, r config.SecretRef) (string, error) {
	if r == "" {
		return "", nil
	}
	return b.secrets(ctx, r)
}

func defaultHTTPClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 20 * time.Second
	tr.TLSHandshakeTimeout = 10 * time.Second
	return &http.Client{Timeout: 30 * time.Second, Transport: tr}
}

// SendError describes a failed delivery. Retryable is set for network
// errors, timeouts, HTTP 429 and 5xx responses.
type SendError struct {
	Notifier  string
	Status    int
	Retryable bool
	Err       error
}

func (e *SendError) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("notifier %s: HTTP %d: %v", e.Notifier, e.Status, e.Err)
	}
	return fmt.Sprintf("notifier %s: %v", e.Notifier, e.Err)
}

func (e *SendError) Unwrap() error { return e.Err }

// isRetryable reports whether err should be retried.
func isRetryable(err error) bool {
	var se *SendError
	if errors.As(err, &se) {
		return se.Retryable
	}
	var ne net.Error
	return errors.As(err, &ne)
}

// postJSON sends v as JSON. The URL is never included in errors because
// webhook URLs are themselves credentials.
func (b *base) postJSON(ctx context.Context, url string, v any, headers map[string]string) error {
	body, err := json.Marshal(v)
	if err != nil {
		return &SendError{Notifier: b.name, Err: err}
	}
	return b.postBody(ctx, url, body, headers)
}

func (b *base) postBody(ctx context.Context, url string, body []byte, headers map[string]string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return &SendError{Notifier: b.name, Err: errors.New("invalid target URL")}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", version.UserAgent())
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := b.client.Do(req)
	if err != nil {
		// url.Error embeds the URL; strip it.
		return &SendError{Notifier: b.name, Retryable: true, Err: errors.New(redact.String(stripURLError(err)))}
	}
	defer resp.Body.Close()
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	return &SendError{
		Notifier:  b.name,
		Status:    resp.StatusCode,
		Retryable: resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500,
		Err:       errors.New(redact.String(string(bytes.TrimSpace(snippet)))),
	}
}

func stripURLError(err error) string {
	type unwrapper interface{ Unwrap() error }
	var ue interface {
		error
		unwrapper
	}
	if errors.As(err, &ue) {
		if inner := ue.Unwrap(); inner != nil {
			return inner.Error()
		}
	}
	return err.Error()
}

// severityFor returns a default severity for an event type.
func severityFor(t string) string {
	switch t {
	case EventFailure, EventDrillFailure, EventVerifyFailure, EventRestoreFailure:
		return "error"
	case EventPartial, EventWarning, EventSourceAlert:
		return "warning"
	default:
		return "info"
	}
}

// isFailure reports whether the event type signals a problem.
func isFailure(t string) bool {
	switch t {
	case EventFailure, EventPartial, EventWarning, EventDrillFailure, EventVerifyFailure, EventRestoreFailure, EventSourceAlert:
		return true
	}
	return false
}

// truncate limits a list for display, appending "... and N more".
func truncate(items []string, max int) []string {
	if len(items) <= max {
		return items
	}
	out := append([]string(nil), items[:max]...)
	return append(out, fmt.Sprintf("... and %d more", len(items)-max))
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// lazyValue resolves a secret once and caches it.
type lazyValue struct {
	once sync.Once
	val  string
	err  error
}

func (l *lazyValue) get(ctx context.Context, b *base, r config.SecretRef) (string, error) {
	l.once.Do(func() { l.val, l.err = b.secret(ctx, r) })
	return l.val, l.err
}
