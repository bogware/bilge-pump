package objkey

import (
	"errors"
	"testing"
	"time"

	"github.com/bogware/bilge-pump/internal/storage"
)

func TestValidate(t *testing.T) {
	good := []string{"a", "a/b/c.json", "units/github/x.y/repo/w~2F", ".hidden/x", "a b/c"}
	for _, k := range good {
		if err := Validate(k); err != nil {
			t.Errorf("Validate(%q) = %v", k, err)
		}
	}
	bad := []string{"", "/a", "a/", "a//b", "a/../b", "..", ".", "./a", "C:/x", "c:\\x", "a\x00b"}
	for _, k := range bad {
		if err := Validate(k); !errors.Is(err, ErrInvalidKey) {
			t.Errorf("Validate(%q) = %v, want ErrInvalidKey", k, err)
		}
	}
}

func TestEncodeRoundTrip(t *testing.T) {
	cases := map[string]string{
		"plain":            "plain",
		"a:b":              "a%3Ab",
		"100%":             "100%25",
		"CON":              "%43ON",
		"nul.txt":          "%6Eul.txt",
		"console":          "console",
		"trail.":           "trail%2E",
		"space ":           "space%20",
		".bilge-pump-meta": "%2Ebilge-pump-meta",
		".hidden":          ".hidden",
		"q?*\"<>|\\":       "q%3F%2A%22%3C%3E%7C%5C",
		"ünï":              "ünï",
		"tab\there":        "tab%09here",
		"COM1.backup.x":    "%43OM1.backup.x",
	}
	for in, want := range cases {
		got := EncodeSegment(in)
		if got != want {
			t.Errorf("EncodeSegment(%q) = %q, want %q", in, got, want)
		}
		back, err := DecodeSegment(got)
		if err != nil || back != in {
			t.Errorf("DecodeSegment(%q) = %q, %v", got, back, err)
		}
	}
	if _, err := DecodeSegment("bad%zz"); err == nil {
		t.Error("expected error for bad escape")
	}
}

func TestNormalizePrefixAndListDir(t *testing.T) {
	for in, want := range map[string]string{"": "", "/": "", "a": "a/", "/a/b/": "a/b/", "a\\b": "a/b/"} {
		got, err := NormalizePrefix(in)
		if err != nil || got != want {
			t.Errorf("NormalizePrefix(%q) = %q, %v", in, got, err)
		}
	}
	if _, err := NormalizePrefix("a/../b"); err == nil {
		t.Error("expected error")
	}
	for in, want := range map[string]string{"": "", "abc": "", "a/b": "a", "a/b/": "a/b"} {
		if got := ListDir(in); got != want {
			t.Errorf("ListDir(%q) = %q", in, got)
		}
	}
}

func TestRetentionChange(t *testing.T) {
	now := time.Now()
	cur := Sidecar{Retention: storage.RetentionCompliance, RetainUntil: now.Add(time.Hour)}
	if err := CheckRetentionChange(cur, storage.RetentionCompliance, now.Add(time.Minute), now); !errors.Is(err, storage.ErrImmutable) {
		t.Fatal("shortening compliance must fail")
	}
	if err := CheckRetentionChange(cur, storage.RetentionCompliance, now.Add(2*time.Hour), now); err != nil {
		t.Fatal(err)
	}
	gov := Sidecar{Retention: storage.RetentionGovernance, RetainUntil: now.Add(time.Hour)}
	if err := CheckRetentionChange(gov, storage.RetentionGovernance, now, now); err != nil {
		t.Fatal("governance may be shortened by privileged callers")
	}
}

func TestWrapRedactsAndUnwraps(t *testing.T) {
	err := Wrap("s3", "get", "k", Mark(storage.ErrNotFound, errors.New("https://user:pw@example.com/x")))
	if !errors.Is(err, storage.ErrNotFound) {
		t.Fatal("lost sentinel")
	}
	if got := err.Error(); got == "" || contains(got, "user:pw") {
		t.Fatalf("not redacted: %s", got)
	}
}

func contains(s, sub string) bool {
	return len(sub) > 0 && len(s) >= len(sub) && (s == sub || indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
