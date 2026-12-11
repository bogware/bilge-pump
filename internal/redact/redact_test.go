package redact

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func TestRegisteredValuesAndPatterns(t *testing.T) {
	Register("super-secret-value-123")
	Register("abc") // too short, ignored
	cases := map[string]string{
		"token super-secret-value-123 used":                                        "token [REDACTED] used",
		"https://user:pa55w0rd@git.example.com/repo.git":                           "https://[REDACTED]@git.example.com/repo.git",
		"ghp_EXAMPLEEXAMPLEEXAMPLEEXAMPLE0000 leaked":                              "[REDACTED] leaked",
		"Authorization: Bearer abc.def.ghi":                                        "Authorization: Bearer [REDACTED]",
		"key AKIAEXAMPLEEXAMPLE12 here":                                            "key [REDACTED] here",
		"DefaultEndpointsProtocol=https;AccountKey=EXAMPLEKEYEXAMPLEKEYEXAMPLE==;": "DefaultEndpointsProtocol=https;[REDACTED];",
		"abc stays": "abc stays",
	}
	for in, want := range cases {
		if got := String(in); got != want {
			t.Errorf("String(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestURL(t *testing.T) {
	got := URL("https://u:p@acct.blob.core.windows.net/c?sv=1&sig=EXAMPLESIGNATUREVALUE&x=1")
	if strings.Contains(got, "EXAMPLESIGNATURE") || strings.Contains(got, "u:p") {
		t.Fatalf("not redacted: %s", got)
	}
}

func TestHandlerRedactsAttributes(t *testing.T) {
	Register("handler-secret-xyz")
	var buf bytes.Buffer
	log := slog.New(Handler(slog.NewTextHandler(&buf, nil)))
	log.Info("msg handler-secret-xyz", "k", "v handler-secret-xyz", "err", errors.New("boom handler-secret-xyz"),
		slog.Group("g", slog.String("inner", "handler-secret-xyz")))
	if strings.Contains(buf.String(), "handler-secret-xyz") {
		t.Fatalf("secret leaked: %s", buf.String())
	}
}
