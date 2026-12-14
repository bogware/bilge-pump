package notify

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/version"
)

// WebhookPayloadVersion versions the generic webhook JSON body.
const WebhookPayloadVersion = 1

// WebhookPayload is the JSON body POSTed by the webhook notifier.
type WebhookPayload struct {
	Version int    `json:"version"`
	Source  string `json:"source"`
	Tool    string `json:"tool"`
	Event   Event  `json:"event"`
}

// Signature computes the X-Bilge-Pump-Signature value for body: "sha256=" +
// hex(HMAC-SHA256(secret, body)). Receivers should compare in constant time
// and reject stale X-Bilge-Pump-Timestamp values (the body also carries the
// event time).
func Signature(secret string, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write(body)
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

// VerifySignature checks a signature header in constant time.
func VerifySignature(secret string, body []byte, header string) bool {
	return hmac.Equal([]byte(Signature(secret, body)), []byte(strings.TrimSpace(header)))
}

type webhook struct {
	base
	cfg    config.WebhookNotifier
	sigKey lazyValue
}

func (w *webhook) Send(ctx context.Context, ev Event) error {
	body, err := json.Marshal(WebhookPayload{Version: WebhookPayloadVersion, Source: "bilge-pump", Tool: version.Current(), Event: ev})
	if err != nil {
		return &SendError{Notifier: w.name, Err: err}
	}
	headers := map[string]string{
		"X-Bilge-Pump-Event":     ev.Type,
		"X-Bilge-Pump-Timestamp": strconv.FormatInt(time.Now().Unix(), 10),
	}
	for k, r := range w.cfg.Headers {
		v, err := w.secret(ctx, r)
		if err != nil {
			return &SendError{Notifier: w.name, Err: err}
		}
		headers[k] = v
	}
	if w.cfg.Secret != "" {
		s, err := w.sigKey.get(ctx, &w.base, w.cfg.Secret)
		if err != nil {
			return &SendError{Notifier: w.name, Err: err}
		}
		headers["X-Bilge-Pump-Signature"] = Signature(s, body)
	}
	return w.postBody(ctx, w.cfg.URL, body, headers)
}
