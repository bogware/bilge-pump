package gitrefs

import (
	"reflect"
	"strings"
	"testing"
)

func TestGitHub(t *testing.T) {
	text := strings.Join([]string{
		"Fixes example-org/widgets#90 (completes the fix)",
		"see example-org/restored#4 and #12 and GH-3",
		"https://github.com/example-org/widgets/pull/15 and https://GITHUB.com/Example-Org/Widgets/issues/15",
		"https://ghes.example.com/example-org/widgets/issues/7 https://github.com:443/example-org/widgets/issues/16",
		"https://github.com/example-org/widgets/commit/abc123 and https://github.com/example-org/widgets/blob/main/x.go#L12",
		"https://example.com/docs/page#12 and a.b/c#5 and @octo/team#1",
	}, "\n")
	got := GitHub("github.com", "example-org", "restored", text)
	want := []string{"example-org/widgets#90", "example-org/widgets#15", "example-org/widgets#16"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ForeignReferences = %q, want %q", got, want)
	}
	// With widgets as the target, its own references are not foreign.
	if got := GitHub("github.com", "Example-Org", "Widgets", text); !reflect.DeepEqual(got, []string{"example-org/restored#4"}) {
		t.Fatalf("target widgets: %q", got)
	}
}

func TestNeutralizeGitHub(t *testing.T) {
	in := "Fixes example-org/widgets#90; ours example-org/restored#4 #12\n" +
		"[PR](https://github.com/example-org/widgets/pull/15) https://github.com/example-org/restored/issues/2 https://other.example.com/example-org/widgets/issues/1"
	out := NeutralizeGitHub("github.com", "example-org", "restored", in)
	if len(GitHub("github.com", "example-org", "restored", out)) != 0 {
		t.Fatalf("still resolvable after neutralizing: %q", out)
	}
	for _, keep := range []string{"example-org/restored#4", "#12", "https://github.com/example-org/restored/issues/2", "https://other.example.com/example-org/widgets/issues/1"} {
		if !strings.Contains(out, keep) {
			t.Errorf("%q was changed: %q", keep, out)
		}
	}
	if strings.ReplaceAll(out, "\u2060", "") != in {
		t.Errorf("visible text changed: %q", out)
	}
}

func TestGitHubHost(t *testing.T) {
	for h, want := range map[string]bool{"github.com": true, "GitHub.com:443": true, "contoso.ghe.com": true, "ghes.example.com": false, "dev.azure.com": false} {
		if GitHubHost(h) != want {
			t.Errorf("GitHubHost(%q) != %v", h, want)
		}
	}
}

func TestAzureDevOps(t *testing.T) {
	msg := "Fixes #2, see #03 and (#2); not a#5, AB#7, &#39;, page#frag or #x\n#41 done"
	got := strings.Join(AzureDevOps(msg), " ")
	if got != "#2 #3 #41" {
		t.Errorf("AzureDevOps = %q", got)
	}
	for host, want := range map[string]bool{
		"dev.azure.com": true, "ssh.dev.azure.com:22": true, "contoso.visualstudio.com": true,
		"vs-ssh.visualstudio.com": true, "github.com": false, "azure.com": false,
	} {
		if AzureDevOpsHost(host) != want {
			t.Errorf("AzureDevOpsHost(%q) != %v", host, want)
		}
	}
}
