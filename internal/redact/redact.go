// Package redact removes secrets from strings before they are logged,
// returned in errors, stored in job logs or shown in the web console.
//
// Two mechanisms are combined:
//   - registered values: every secret resolved by internal/secret is
//     registered and replaced verbatim wherever it appears;
//   - patterns: well-known token shapes, credentials embedded in URLs and
//     Authorization headers are masked even if never registered.
package redact

import (
	"context"
	"log/slog"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// Mask replaces redacted content.
const Mask = "[REDACTED]"

var (
	mu     sync.RWMutex
	values []string // sorted longest first
)

// Register adds a secret value to redact. Values shorter than 6 characters
// are ignored to avoid destroying unrelated text.
func Register(v string) {
	v = strings.TrimSpace(v)
	if len(v) < 6 {
		return
	}
	mu.Lock()
	defer mu.Unlock()
	for _, e := range values {
		if e == v {
			return
		}
	}
	values = append(values, v)
	sort.Slice(values, func(i, j int) bool { return len(values[i]) > len(values[j]) })
}

var patterns = []*regexp.Regexp{
	// GitHub tokens (classic, fine-grained, app, oauth, refresh).
	regexp.MustCompile(`\b(gh[pousr]_[A-Za-z0-9]{20,255}|github_pat_[A-Za-z0-9_]{20,255})\b`),
	// GitLab personal access tokens.
	regexp.MustCompile(`\bglpat-[A-Za-z0-9_\-]{20,}\b`),
	// AWS access key IDs and secret-looking assignments.
	regexp.MustCompile(`\b(AKIA|ASIA)[A-Z0-9]{16}\b`),
	regexp.MustCompile(`(?i)(aws_secret_access_key|secret_access_key|secretaccesskey)\s*[=:]\s*\S+`),
	// Slack webhooks / tokens.
	regexp.MustCompile(`https://hooks\.slack\.com/services/[A-Za-z0-9/_\-]+`),
	regexp.MustCompile(`\bxox[abposr]-[A-Za-z0-9\-]{10,}\b`),
	// Azure SAS signatures and storage keys in connection strings.
	regexp.MustCompile(`(?i)\bsig=[A-Za-z0-9%/+=]{10,}`),
	regexp.MustCompile(`(?i)AccountKey=[A-Za-z0-9+/=]{20,}`),
	// age secret keys.
	regexp.MustCompile(`AGE-SECRET-KEY-1[A-Z0-9]{58}`),
	// PEM private keys.
	regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z ]*PRIVATE KEY-----`),
	// Authorization headers.
	regexp.MustCompile(`(?i)(authorization:\s*(basic|bearer|token)\s+)[A-Za-z0-9._~+/=\-]+`),
	// JWTs.
	regexp.MustCompile(`\beyJ[A-Za-z0-9_\-]{10,}\.[A-Za-z0-9_\-]{10,}\.[A-Za-z0-9_\-]{10,}\b`),
}

var urlUserinfo = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.\-]*://)([^/@\s:]+)(:[^/@\s]*)?@`)

// String returns s with secrets masked.
func String(s string) string {
	if s == "" {
		return s
	}
	mu.RLock()
	for _, v := range values {
		if strings.Contains(s, v) {
			s = strings.ReplaceAll(s, v, Mask)
		}
	}
	mu.RUnlock()
	s = urlUserinfo.ReplaceAllString(s, "${1}"+Mask+"@")
	for _, p := range patterns {
		if strings.HasPrefix(p.String(), "(?i)(authorization") {
			s = p.ReplaceAllString(s, "${1}"+Mask)
			continue
		}
		s = p.ReplaceAllString(s, Mask)
	}
	return s
}

// URL returns raw with userinfo and sensitive query parameters removed.
func URL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return String(raw)
	}
	if u.User != nil {
		u.User = url.User(Mask)
	}
	q := u.Query()
	changed := false
	for k := range q {
		lk := strings.ToLower(k)
		if lk == "sig" || lk == "token" || lk == "access_token" || lk == "code" || strings.Contains(lk, "secret") || strings.Contains(lk, "password") || lk == "x-amz-signature" || lk == "x-amz-credential" {
			q.Set(k, Mask)
			changed = true
		}
	}
	if changed {
		u.RawQuery = q.Encode()
	}
	return String(u.String())
}

// Error returns err's message redacted (nil-safe).
func Error(err error) string {
	if err == nil {
		return ""
	}
	return String(err.Error())
}

// redactingHandler wraps a slog.Handler and redacts string attributes and
// the message.
type redactingHandler struct{ h slog.Handler }

// Handler wraps h so all log output is redacted.
func Handler(h slog.Handler) slog.Handler { return redactingHandler{h} }

func (r redactingHandler) Enabled(ctx context.Context, l slog.Level) bool { return r.h.Enabled(ctx, l) }

func (r redactingHandler) Handle(ctx context.Context, rec slog.Record) error {
	nr := slog.NewRecord(rec.Time, rec.Level, String(rec.Message), rec.PC)
	rec.Attrs(func(a slog.Attr) bool {
		nr.AddAttrs(redactAttr(a))
		return true
	})
	return r.h.Handle(ctx, nr)
}

func (r redactingHandler) WithAttrs(as []slog.Attr) slog.Handler {
	out := make([]slog.Attr, len(as))
	for i, a := range as {
		out[i] = redactAttr(a)
	}
	return redactingHandler{r.h.WithAttrs(out)}
}

func (r redactingHandler) WithGroup(name string) slog.Handler {
	return redactingHandler{r.h.WithGroup(name)}
}

func redactAttr(a slog.Attr) slog.Attr {
	v := a.Value.Resolve()
	switch v.Kind() {
	case slog.KindString:
		return slog.String(a.Key, String(v.String()))
	case slog.KindGroup:
		g := v.Group()
		out := make([]any, len(g))
		for i, ga := range g {
			out[i] = redactAttr(ga)
		}
		return slog.Group(a.Key, out...)
	case slog.KindAny:
		if err, ok := v.Any().(error); ok {
			return slog.String(a.Key, Error(err))
		}
		return slog.String(a.Key, String(v.String()))
	default:
		return slog.Attr{Key: a.Key, Value: v}
	}
}
