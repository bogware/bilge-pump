package notify

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"strconv"
	"strings"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
)

// email sends multipart (plain + HTML) messages over SMTP.
type email struct {
	base
	cfg  config.EmailNotifier
	from *mail.Address
	to   []*mail.Address
	pw   lazyValue
	// tlsConfig overrides TLS settings (tests).
	tlsConfig *tls.Config
}

func newEmail(b base, c config.EmailNotifier) (*email, error) {
	if c.Host == "" {
		return nil, errors.New("email.host is required")
	}
	if c.Port == 0 {
		c.Port = 587
	}
	if c.TLS == "" {
		c.TLS = "starttls"
	}
	switch c.TLS {
	case "starttls", "tls", "none":
	default:
		return nil, fmt.Errorf("email.tls must be starttls, tls or none (got %q)", c.TLS)
	}
	if c.TLS == "none" && (c.Username != "" || c.Password != "") {
		return nil, errors.New("email: refusing to send SMTP credentials without TLS; set tls to starttls or tls")
	}
	from, err := mail.ParseAddress(c.From)
	if err != nil {
		return nil, fmt.Errorf("email.from: %w", err)
	}
	if len(c.To) == 0 {
		return nil, errors.New("email.to is required")
	}
	e := &email{base: b, cfg: c, from: from}
	for _, t := range c.To {
		a, err := mail.ParseAddress(t)
		if err != nil {
			return nil, fmt.Errorf("email.to %q: %w", t, err)
		}
		e.to = append(e.to, a)
	}
	return e, nil
}

func (e *email) Send(ctx context.Context, ev Event) error {
	msg, err := e.buildMessage(ev)
	if err != nil {
		return &SendError{Notifier: e.name, Err: err}
	}
	if err := e.deliver(ctx, msg); err != nil {
		var se *SendError
		if errors.As(err, &se) {
			return err
		}
		var tpErr *textproto.Error
		retry := true
		if errors.As(err, &tpErr) {
			retry = tpErr.Code >= 400 && tpErr.Code < 500 // 4xx = transient
		}
		return &SendError{Notifier: e.name, Retryable: retry, Err: err}
	}
	return nil
}

func (e *email) tlsConf() *tls.Config {
	if e.tlsConfig != nil {
		return e.tlsConfig.Clone()
	}
	return &tls.Config{ServerName: e.cfg.Host, MinVersion: tls.VersionTLS12}
}

func (e *email) deliver(ctx context.Context, msg []byte) error {
	addr := net.JoinHostPort(e.cfg.Host, strconv.Itoa(e.cfg.Port))
	d := &net.Dialer{Timeout: 15 * time.Second}
	var conn net.Conn
	var err error
	if e.cfg.TLS == "tls" {
		conn, err = (&tls.Dialer{NetDialer: d, Config: e.tlsConf()}).DialContext(ctx, "tcp", addr)
	} else {
		conn, err = d.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("connecting to SMTP server: %w", err)
	}
	deadline := time.Now().Add(60 * time.Second)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetDeadline(deadline)
	c, err := smtp.NewClient(conn, e.cfg.Host)
	if err != nil {
		conn.Close()
		return fmt.Errorf("SMTP handshake: %w", err)
	}
	defer c.Close()
	if err := c.Hello(helloName(e.from.Address)); err != nil {
		return fmt.Errorf("SMTP EHLO: %w", err)
	}
	if e.cfg.TLS == "starttls" {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return &SendError{Notifier: e.name, Err: errors.New("SMTP server does not offer STARTTLS; refusing to continue without TLS")}
		}
		if err := c.StartTLS(e.tlsConf()); err != nil {
			return fmt.Errorf("SMTP STARTTLS: %w", err)
		}
	}
	if e.cfg.Username != "" {
		pw, err := e.pw.get(ctx, &e.base, e.cfg.Password)
		if err != nil {
			return &SendError{Notifier: e.name, Err: err}
		}
		// net/smtp's PlainAuth refuses non-TLS connections (except localhost);
		// tls=none with credentials is rejected at construction.
		if err := c.Auth(smtp.PlainAuth("", e.cfg.Username, pw, e.cfg.Host)); err != nil {
			return &SendError{Notifier: e.name, Err: fmt.Errorf("SMTP authentication failed: %w", err)}
		}
	}
	if err := c.Mail(e.from.Address); err != nil {
		return fmt.Errorf("SMTP MAIL FROM: %w", err)
	}
	for _, t := range e.to {
		if err := c.Rcpt(t.Address); err != nil {
			return fmt.Errorf("SMTP RCPT TO: %w", err)
		}
	}
	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("SMTP DATA: %w", err)
	}
	if _, err := w.Write(msg); err != nil {
		return fmt.Errorf("SMTP write: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("SMTP DATA end: %w", err)
	}
	return c.Quit()
}

func helloName(from string) string {
	if i := strings.LastIndex(from, "@"); i >= 0 && i+1 < len(from) {
		return from[i+1:]
	}
	return "localhost"
}

var htmlTmpl = template.Must(template.New("email").Parse(`<!DOCTYPE html>
<html><body style="font-family:-apple-system,Segoe UI,Helvetica,Arial,sans-serif;color:#1f2328">
<h2 style="margin:0 0 8px">{{.Title}}</h2>
<p>{{.Summary}}</p>
{{if .Facts}}<table cellpadding="4" style="border-collapse:collapse">{{range .Facts}}<tr><td style="color:#59636e">{{.Name}}</td><td><strong>{{.Value}}</strong></td></tr>{{end}}</table>{{end}}
{{if .Failures}}<h3>{{.FailuresTitle}}</h3><ul>{{range .Failures}}<li>{{.}}</li>{{end}}</ul>{{end}}
{{if .URL}}<p><a href="{{.URL}}">Open in bilge-pump</a></p>{{end}}
<p style="color:#59636e;font-size:12px">bilge-pump · {{.Type}} · {{.TimeStr}}</p>
</body></html>`))

// plainText renders ev for mail clients and SNS with at most maxItems
// failures.
func plainText(ev Event, maxItems int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n\n%s\n\n", ev.Title, ev.Summary)
	for _, f := range ev.Facts {
		fmt.Fprintf(&b, "%s: %s\n", f.Name, f.Value)
	}
	if len(ev.Failures) > 0 {
		fmt.Fprintf(&b, "\n%s:\n", ev.FailuresTitle())
		for _, f := range truncate(ev.Failures, maxItems) {
			fmt.Fprintf(&b, "  - %s\n", f)
		}
	}
	if ev.URL != "" {
		fmt.Fprintf(&b, "\n%s\n", ev.URL)
	}
	fmt.Fprintf(&b, "\nbilge-pump · %s · %s\n", ev.Type, ev.Time.UTC().Format(time.RFC3339))
	return b.String()
}

func (e *email) buildMessage(ev Event) ([]byte, error) {
	view := struct {
		Event
		TimeStr string
	}{ev, ev.Time.UTC().Format(time.RFC3339)}
	view.Failures = truncate(ev.Failures, 50)

	plain := plainText(ev, 50)

	var htmlBuf bytes.Buffer
	if err := htmlTmpl.Execute(&htmlBuf, view); err != nil {
		return nil, err
	}

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	tos := make([]string, len(e.to))
	for i, t := range e.to {
		tos[i] = t.String()
	}
	var rnd [12]byte
	_, _ = rand.Read(rnd[:])
	hdr := []struct{ k, v string }{
		{"From", e.from.String()},
		{"To", strings.Join(tos, ", ")},
		{"Subject", mime.QEncoding.Encode("utf-8", "[bilge-pump] "+ev.Title)},
		{"Date", time.Now().Format(time.RFC1123Z)},
		{"Message-ID", "<" + hex.EncodeToString(rnd[:]) + "@" + helloName(e.from.Address) + ">"},
		{"MIME-Version", "1.0"},
		{"Auto-Submitted", "auto-generated"},
		{"X-Bilge-Pump-Event", ev.Type},
		{"Content-Type", `multipart/alternative; boundary="` + mw.Boundary() + `"`},
	}
	var head bytes.Buffer
	for _, h := range hdr {
		fmt.Fprintf(&head, "%s: %s\r\n", h.k, h.v)
	}
	head.WriteString("\r\n")

	for _, part := range []struct{ ct, body string }{
		{"text/plain; charset=utf-8", plain},
		{"text/html; charset=utf-8", htmlBuf.String()},
	} {
		pw, err := mw.CreatePart(textproto.MIMEHeader{
			"Content-Type":              {part.ct},
			"Content-Transfer-Encoding": {"quoted-printable"},
		})
		if err != nil {
			return nil, err
		}
		qw := quotedprintable.NewWriter(pw)
		if _, err := qw.Write([]byte(part.body)); err != nil {
			return nil, err
		}
		if err := qw.Close(); err != nil {
			return nil, err
		}
	}
	if err := mw.Close(); err != nil {
		return nil, err
	}
	return append(head.Bytes(), buf.Bytes()...), nil
}
