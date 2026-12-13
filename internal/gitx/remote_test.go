package gitx

import (
	"strings"
	"testing"
)

func TestRemoteHost(t *testing.T) {
	for in, want := range map[string]string{
		"https://GitHub.com/example-org/r.git":       "github.com",
		"https://example.com:443/r.git":              "example.com",
		"https://example.com:8443/r.git":             "example.com:8443",
		"ssh://git@example.com:2222/example-org/r":   "example.com:2222",
		"git@example.com:example-org/r.git":          "example.com",
		"/srv/git/r.git":                             "",
		`C:\git\r.git`:                               "",
		"file:///srv/git/r.git":                      "",
		"https://dev.azure.com/example-org/p/_git/r": "dev.azure.com",
	} {
		if got := remoteHost(in); got != want {
			t.Errorf("remoteHost(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLFSEndpoint(t *testing.T) {
	for in, want := range map[string]string{
		"https://github.com/example-org/r.git":       "https://github.com/example-org/r.git/info/lfs",
		"https://github.com/example-org/r":           "https://github.com/example-org/r.git/info/lfs",
		"https://github.com/example-org/r/":          "https://github.com/example-org/r.git/info/lfs",
		"https://dev.azure.com/example-org/p/_git/r": "https://dev.azure.com/example-org/p/_git/r.git/info/lfs",
		"ssh://git@example.com/example-org/r.git":    "ssh://git@example.com/example-org/r.git",
		"git@example.com:example-org/r.git":          "git@example.com:example-org/r.git",
	} {
		if got := lfsEndpoint(in); got != want {
			t.Errorf("lfsEndpoint(%q) = %q, want %q", in, got, want)
		}
	}
	if got := lfsEndpoint("/srv/git/r.git"); !strings.HasPrefix(got, "file:///") || !strings.HasSuffix(got, "/srv/git/r.git") {
		t.Errorf("local path endpoint = %q", got)
	}
}

func TestHTTPOrigin(t *testing.T) {
	got, err := httpOrigin("https://dev.azure.com/example-org/p/_git/r")
	if err != nil || got != "https://dev.azure.com/" {
		t.Fatalf("httpOrigin = %q, %v", got, err)
	}
	if _, err := httpOrigin("git@example.com:r.git"); err == nil {
		t.Fatal("an ssh remote has no http origin")
	}
}
