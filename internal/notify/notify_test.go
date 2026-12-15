package notify

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
)

func init() {
	backoffBase = 5 * time.Millisecond
}

func secretsMap(m map[string]string) SecretFunc {
	return func(_ context.Context, r config.SecretRef) (string, error) {
		v, ok := m[string(r)]
		if !ok {
			return "", errors.New("unknown secret")
		}
		return v, nil
	}
}

func sampleEvent(t string) Event {
	return Event{
		Type: t, Time: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), Policy: "nightly", RunID: "run-1",
		Title: "Backup nightly failed", Summary: "2 of 10 units failed",
		Facts:    []Fact{{"Units", "10"}, {"Failed", "2"}},
		Failures: []string{"example-org/a: timeout", "example-org/b: auth"},
		URL:      "https://bilge-pump.example.com/runs/run-1", Severity: "error",
	}
}

type capture struct {
	mu      sync.Mutex
	bodies  [][]byte
	headers []http.Header
	status  []int // status codes to return in order; last repeats
	calls   atomic.Int32
}

func (c *capture) handler(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	c.mu.Lock()
	c.bodies = append(c.bodies, b)
	c.headers = append(c.headers, r.Header.Clone())
	n := int(c.calls.Add(1))
	code := http.StatusOK
	if len(c.status) > 0 {
		if n-1 < len(c.status) {
			code = c.status[n-1]
		} else {
			code = c.status[len(c.status)-1]
		}
	}
	c.mu.Unlock()
	w.WriteHeader(code)
	_, _ = w.Write([]byte("ok"))
}

func newServer(c *capture) *httptest.Server { return httptest.NewServer(http.HandlerFunc(c.handler)) }

func TestSlackPayload(t *testing.T) {
	c := &capture{}
	srv := newServer(c)
	defer srv.Close()
	n, err := New(context.Background(), config.Notifier{Name: "ops", Type: "slack", On: []string{"failure"}, Slack: &config.SlackNotifier{WebhookURL: "env:SLACK"}},
		secretsMap(map[string]string{"env:SLACK": srv.URL}))
	if err != nil {
		t.Fatal(err)
	}
	if !n.Wants("failure") || n.Wants("success") {
		t.Fatal("Wants filtering wrong")
	}
	ev := sampleEvent(EventFailure)
	for i := 0; i < 20; i++ {
		ev.Failures = append(ev.Failures, "unit-"+strconv.Itoa(i))
	}
	if err := n.Send(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	var p struct {
		Text   string           `json:"text"`
		Blocks []map[string]any `json:"blocks"`
	}
	if err := json.Unmarshal(c.bodies[0], &p); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(p.Text, "Backup nightly failed") || len(p.Blocks) < 5 {
		t.Fatalf("unexpected payload: %s", c.bodies[0])
	}
	if p.Blocks[0]["type"] != "header" {
		t.Fatal("first block must be header")
	}
	if !strings.Contains(string(c.bodies[0]), "and 12 more") {
		t.Fatal("failures list not truncated")
	}
	if !strings.Contains(c.headers[0].Get("User-Agent"), "bilge-pump/") {
		t.Fatal("missing user agent")
	}
}

func TestTeamsAdaptiveCard(t *testing.T) {
	c := &capture{}
	srv := newServer(c)
	defer srv.Close()
	n, err := New(context.Background(), config.Notifier{Name: "teams", Type: "teams", On: []string{"failure"}, Teams: &config.TeamsNotifier{WebhookURL: "env:T"}},
		secretsMap(map[string]string{"env:T": srv.URL}))
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Send(context.Background(), sampleEvent(EventFailure)); err != nil {
		t.Fatal(err)
	}
	var p struct {
		Type        string `json:"type"`
		Attachments []struct {
			ContentType string `json:"contentType"`
			Content     struct {
				Type    string           `json:"type"`
				Version string           `json:"version"`
				Body    []map[string]any `json:"body"`
				Actions []map[string]any `json:"actions"`
			} `json:"content"`
		} `json:"attachments"`
	}
	if err := json.Unmarshal(c.bodies[0], &p); err != nil {
		t.Fatal(err)
	}
	if p.Type != "message" || len(p.Attachments) != 1 || p.Attachments[0].ContentType != "application/vnd.microsoft.card.adaptive" {
		t.Fatalf("bad envelope: %s", c.bodies[0])
	}
	card := p.Attachments[0].Content
	if card.Type != "AdaptiveCard" || card.Body[0]["color"] != "Attention" || len(card.Actions) != 1 {
		t.Fatalf("bad card: %s", c.bodies[0])
	}
}

func TestWebhookSignature(t *testing.T) {
	c := &capture{}
	srv := newServer(c)
	defer srv.Close()
	n, err := New(context.Background(), config.Notifier{Name: "hook", Type: "webhook", On: []string{"success"}, Webhook: &config.WebhookNotifier{
		URL: srv.URL, Secret: "env:HMAC", Headers: map[string]config.SecretRef{"Authorization": "env:AUTH"},
	}}, secretsMap(map[string]string{"env:HMAC": "hmac-EXAMPLE-secret", "env:AUTH": "Bearer EXAMPLE"}))
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Send(context.Background(), sampleEvent(EventSuccess)); err != nil {
		t.Fatal(err)
	}
	body, h := c.bodies[0], c.headers[0]
	if !VerifySignature("hmac-EXAMPLE-secret", body, h.Get("X-Bilge-Pump-Signature")) {
		t.Fatalf("signature mismatch: %s", h.Get("X-Bilge-Pump-Signature"))
	}
	if VerifySignature("wrong", body, h.Get("X-Bilge-Pump-Signature")) {
		t.Fatal("signature verified with wrong secret")
	}
	if h.Get("Authorization") != "Bearer EXAMPLE" || h.Get("X-Bilge-Pump-Timestamp") == "" || h.Get("X-Bilge-Pump-Event") != "success" {
		t.Fatalf("headers: %v", h)
	}
	var p WebhookPayload
	if err := json.Unmarshal(body, &p); err != nil || p.Version != 1 || p.Event.RunID != "run-1" {
		t.Fatalf("payload: %s %v", body, err)
	}
}

func TestPagerDutyTriggerResolve(t *testing.T) {
	c := &capture{status: []int{http.StatusAccepted}}
	srv := newServer(c)
	defer srv.Close()
	n, err := New(context.Background(), config.Notifier{Name: "pd", Type: "pagerduty", On: []string{"failure", "success", "drill-failure"},
		PagerDuty: &config.PagerDuty{RoutingKey: "env:PD", Severity: "critical"}}, secretsMap(map[string]string{"env:PD": "R0UTINGKEYEXAMPLE"}))
	if err != nil {
		t.Fatal(err)
	}
	n.(*pagerDuty).endpoint = srv.URL
	ctx := context.Background()
	for _, ev := range []Event{sampleEvent(EventFailure), sampleEvent(EventSuccess), sampleEvent(EventDrillFailure)} {
		if err := n.Send(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	type pd struct {
		RoutingKey  string         `json:"routing_key"`
		EventAction string         `json:"event_action"`
		DedupKey    string         `json:"dedup_key"`
		Payload     map[string]any `json:"payload"`
	}
	var got []pd
	for _, b := range c.bodies {
		var p pd
		if err := json.Unmarshal(b, &p); err != nil {
			t.Fatal(err)
		}
		got = append(got, p)
	}
	if got[0].EventAction != "trigger" || got[0].DedupKey != "bilge-pump-nightly" || got[0].Payload["severity"] != "critical" || got[0].RoutingKey != "R0UTINGKEYEXAMPLE" {
		t.Fatalf("trigger: %+v", got[0])
	}
	if got[1].EventAction != "resolve" || got[1].DedupKey != "bilge-pump-nightly" || got[1].Payload != nil {
		t.Fatalf("resolve: %+v", got[1])
	}
	if got[2].DedupKey != "bilge-pump-nightly-drill" {
		t.Fatalf("drill dedup key: %+v", got[2])
	}
}

func TestDispatcherRetriesAndFilters(t *testing.T) {
	flaky := &capture{status: []int{500, 502, 200}}
	srvF := newServer(flaky)
	defer srvF.Close()
	bad := &capture{status: []int{400}}
	srvB := newServer(bad)
	defer srvB.Close()
	quiet := &capture{}
	srvQ := newServer(quiet)
	defer srvQ.Close()

	cfg := &config.Config{Notifications: []config.Notifier{
		{Name: "flaky", Type: "webhook", On: []string{"failure"}, Webhook: &config.WebhookNotifier{URL: srvF.URL}},
		{Name: "bad", Type: "webhook", On: []string{"failure"}, Webhook: &config.WebhookNotifier{URL: srvB.URL}},
		{Name: "quiet", Type: "webhook", On: []string{"success"}, Webhook: &config.WebhookNotifier{URL: srvQ.URL}},
	}}
	d, err := NewDispatcher(context.Background(), cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := d.Names(); len(got) != 3 {
		t.Fatalf("names = %v", got)
	}
	errs := d.Notify(context.Background(), []string{"flaky", "bad", "quiet", "missing"}, Event{Type: EventFailure, Title: "x"})
	if flaky.calls.Load() != 3 {
		t.Fatalf("flaky called %d times, want 3", flaky.calls.Load())
	}
	if bad.calls.Load() != 1 {
		t.Fatalf("4xx must not be retried (calls=%d)", bad.calls.Load())
	}
	if quiet.calls.Load() != 0 {
		t.Fatal("unsubscribed notifier was called")
	}
	if len(errs) != 2 {
		t.Fatalf("errs = %v", errs)
	}
	var se *SendError
	found := false
	for _, e := range errs {
		if errors.As(e, &se) && se.Status == 400 {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected a 400 SendError in %v", errs)
	}
	if err := d.Test(context.Background(), "quiet"); err != nil || quiet.calls.Load() != 1 {
		t.Fatalf("Test(): %v", err)
	}
}

func TestNewValidation(t *testing.T) {
	bad := []config.Notifier{
		{Name: "a", Type: "slack"},
		{Name: "b", Type: "nope"},
		{Name: "c", Type: "email", Email: &config.EmailNotifier{Host: "smtp.example.com", From: "bilge-pump@example.com", To: []string{"ops@example.com"}, TLS: "none", Username: "u", Password: "env:P"}},
		{Name: "d", Type: "email", Email: &config.EmailNotifier{Host: "smtp.example.com", From: "not an address", To: []string{"ops@example.com"}}},
	}
	for _, c := range bad {
		if _, err := New(context.Background(), c, nil); err == nil {
			t.Errorf("%s: expected error", c.Name)
		}
	}
	if _, err := NewDispatcher(context.Background(), &config.Config{Notifications: bad[:1]}, nil, nil); err == nil {
		t.Error("dispatcher should reject invalid notifiers")
	}
}

// --- fake SMTP server ---

type smtpRecord struct {
	auth     string
	from     string
	rcpt     []string
	data     string
	startTLS bool
}

type fakeSMTP struct {
	ln       net.Listener
	tlsCfg   *tls.Config
	starttls bool
	mu       sync.Mutex
	got      []smtpRecord
}

func newFakeSMTP(t *testing.T, starttls bool) (*fakeSMTP, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "fake-smtp"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeSMTP{ln: ln, starttls: starttls, tlsCfg: &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}, MinVersion: tls.VersionTLS12}}
	go f.serve()
	t.Cleanup(func() { ln.Close() })
	return f, pool
}

func (f *fakeSMTP) port() int { return f.ln.Addr().(*net.TCPAddr).Port }

func (f *fakeSMTP) serve() {
	for {
		c, err := f.ln.Accept()
		if err != nil {
			return
		}
		go f.handle(c)
	}
}

func (f *fakeSMTP) handle(conn net.Conn) {
	defer conn.Close()
	tp := textproto.NewConn(conn)
	rec := smtpRecord{}
	_ = tp.PrintfLine("220 fake ESMTP")
	for {
		line, err := tp.ReadLine()
		if err != nil {
			return
		}
		cmd := strings.ToUpper(line)
		switch {
		case strings.HasPrefix(cmd, "EHLO"):
			if f.starttls && !rec.startTLS {
				_ = tp.PrintfLine("250-fake\r\n250-STARTTLS\r\n250 AUTH PLAIN")
			} else {
				_ = tp.PrintfLine("250-fake\r\n250 AUTH PLAIN")
			}
		case cmd == "STARTTLS":
			_ = tp.PrintfLine("220 go ahead")
			tc := tls.Server(conn, f.tlsCfg)
			if err := tc.Handshake(); err != nil {
				return
			}
			conn = tc
			tp = textproto.NewConn(tc)
			rec.startTLS = true
		case strings.HasPrefix(cmd, "AUTH PLAIN"):
			parts := strings.Fields(line)
			if len(parts) == 3 {
				b, _ := base64.StdEncoding.DecodeString(parts[2])
				rec.auth = string(b)
			}
			_ = tp.PrintfLine("235 ok")
		case strings.HasPrefix(cmd, "MAIL FROM:"):
			rec.from = line[10:]
			_ = tp.PrintfLine("250 ok")
		case strings.HasPrefix(cmd, "RCPT TO:"):
			rec.rcpt = append(rec.rcpt, line[8:])
			_ = tp.PrintfLine("250 ok")
		case cmd == "DATA":
			_ = tp.PrintfLine("354 send")
			b, err := tp.ReadDotBytes()
			if err != nil {
				return
			}
			rec.data = string(b)
			_ = tp.PrintfLine("250 queued")
		case cmd == "QUIT":
			// Record it first: the client returns as soon as it has the reply.
			f.mu.Lock()
			f.got = append(f.got, rec)
			f.mu.Unlock()
			_ = tp.PrintfLine("221 bye")
			return
		default:
			_ = tp.PrintfLine("250 ok")
		}
	}
}

func (f *fakeSMTP) records() []smtpRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]smtpRecord(nil), f.got...)
}

func TestEmailStartTLSAuth(t *testing.T) {
	f, pool := newFakeSMTP(t, true)
	n, err := New(context.Background(), config.Notifier{Name: "mail", Type: "email", On: []string{"failure"}, Email: &config.EmailNotifier{
		Host: "127.0.0.1", Port: f.port(), Username: "bilge-pump", Password: "env:SMTP",
		From: "bilge-pump <bilge-pump@example.com>", To: []string{"ops@example.com", "Oncall <oncall@example.org>"}, TLS: "starttls",
	}}, secretsMap(map[string]string{"env:SMTP": "smtp-EXAMPLE-pw"}))
	if err != nil {
		t.Fatal(err)
	}
	n.(*email).tlsConfig = &tls.Config{RootCAs: pool, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12}
	if err := n.Send(context.Background(), sampleEvent(EventFailure)); err != nil {
		t.Fatal(err)
	}
	recs := f.records()
	if len(recs) != 1 {
		t.Fatalf("records = %d", len(recs))
	}
	r := recs[0]
	if !r.startTLS || r.auth != "\x00bilge-pump\x00smtp-EXAMPLE-pw" || r.from != "<bilge-pump@example.com>" || len(r.rcpt) != 2 {
		t.Fatalf("record: %+v", r)
	}
	tr := textproto.NewReader(bufio.NewReader(strings.NewReader(r.data)))
	h, err := tr.ReadMIMEHeader()
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"From", "To", "Subject", "Date", "Message-Id", "Mime-Version"} {
		if h.Get(k) == "" {
			t.Errorf("missing header %s", k)
		}
	}
	if !strings.HasPrefix(h.Get("Content-Type"), "multipart/alternative") {
		t.Errorf("content type %q", h.Get("Content-Type"))
	}
	if !strings.Contains(r.data, "text/plain") || !strings.Contains(r.data, "text/html") || !strings.Contains(r.data, "example-org/a: timeout") {
		t.Error("body parts missing")
	}
}

func TestEmailRequiresStartTLS(t *testing.T) {
	f, _ := newFakeSMTP(t, false)
	n, err := New(context.Background(), config.Notifier{Name: "mail", Type: "email", On: []string{"failure"}, Email: &config.EmailNotifier{
		Host: "127.0.0.1", Port: f.port(), From: "bilge-pump@example.com", To: []string{"ops@example.com"}, TLS: "starttls",
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	err = n.Send(context.Background(), sampleEvent(EventFailure))
	if err == nil || !strings.Contains(err.Error(), "STARTTLS") || isRetryable(err) {
		t.Fatalf("expected non-retryable STARTTLS error, got %v", err)
	}
}

func TestEmailPlainNoAuth(t *testing.T) {
	f, _ := newFakeSMTP(t, false)
	n, err := New(context.Background(), config.Notifier{Name: "mail", Type: "email", On: []string{"failure"}, Email: &config.EmailNotifier{
		Host: "127.0.0.1", Port: f.port(), From: "bilge-pump@example.com", To: []string{"ops@example.com"}, TLS: "none",
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Send(context.Background(), sampleEvent(EventSuccess)); err != nil {
		t.Fatal(err)
	}
	if recs := f.records(); len(recs) != 1 || recs[0].auth != "" {
		t.Fatalf("records: %+v", recs)
	}
}
