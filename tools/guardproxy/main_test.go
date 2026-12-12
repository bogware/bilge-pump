package main

import (
	"net/http"
	"strings"
	"testing"
)

func TestPolicy(t *testing.T) {
	ro := &proxy{pol: &policy{githubOwner: map[string]bool{}, adoOrg: map[string]bool{}}}
	rw := &proxy{pol: &policy{restore: true, githubOwner: map[string]bool{"example-sandbox": true}, adoOrg: map[string]bool{"fabrikam-sandbox": true}}}
	cases := []struct {
		p           *proxy
		method, url string
		body        string
		want        bool
	}{
		{ro, "GET", "https://api.github.com/repos/example-org/widgets", "", true},
		{ro, "GET", "https://github.com/example-org/widgets.git/info/refs?service=git-upload-pack", "", true},
		{ro, "POST", "https://github.com/example-org/widgets.git/git-upload-pack", "", true}, // git fetch
		{ro, "POST", "https://dev.azure.com/contoso/proj/_git/repo/git-upload-pack", "", true},
		{ro, "GET", "https://github.com/example-sandbox/x.git/info/refs?service=git-receive-pack", "", false},
		{ro, "POST", "https://api.github.com/graphql", `{"query":"query { viewer { login } }"}`, true},
		{ro, "POST", "https://api.github.com/graphql", `{"query":"mutation { addStar(input:{}) { clientMutationId } }"}`, false},
		{ro, "POST", "https://github.com/example-org/widgets.git/info/lfs/objects/batch", `{"operation":"download"}`, true},
		{ro, "POST", "https://github.com/example-org/widgets.git/info/lfs/objects/batch", `{"operation":"upload"}`, false},
		{ro, "PATCH", "https://api.github.com/repos/example-sandbox/x", "{}", false},
		{ro, "POST", "https://dev.azure.com/contoso/proj/_apis/wit/wiql", "{}", true},
		{ro, "PATCH", "https://dev.azure.com/fabrikam-sandbox/proj/_apis/wit/workitems/1", "{}", false},

		{rw, "POST", "https://api.github.com/orgs/example-sandbox/repos", "{}", true},
		{rw, "POST", "https://api.github.com/orgs/example-org/repos", "{}", false},
		{rw, "DELETE", "https://api.github.com/repos/example-org/widgets", "", false},
		{rw, "PATCH", "https://api.github.com/repos/Example-Sandbox/restored", "{}", true},
		{rw, "POST", "https://github.com/example-sandbox/restored.git/git-receive-pack", "", true},
		{rw, "POST", "https://github.com/example-org/widgets.git/git-receive-pack", "", false},
		{rw, "POST", "https://github.com/example-org/widgets.git/info/lfs/objects/batch", `{"operation":"upload"}`, false},
		{rw, "POST", "https://dev.azure.com/fabrikam-sandbox/_apis/projects", "{}", true},
		{rw, "POST", "https://dev.azure.com/contoso/_apis/projects", "{}", false},
		{rw, "POST", "https://dev.azure.com/contoso/proj/_git/repo/git-receive-pack", "", false},
		{rw, "PATCH", "https://contoso.visualstudio.com/proj/_apis/wit/workitems/1", "{}", false},
		{rw, "PUT", "https://example.com/anything", "{}", false},
	}
	for _, c := range cases {
		req, _ := http.NewRequest(c.method, c.url, strings.NewReader(c.body))
		got, reason, err := c.p.allowed(req)
		if err != nil {
			got = false
		}
		if got != c.want {
			t.Errorf("%s %s (restore=%v) = %v (%s), want %v", c.method, c.url, c.p.pol.restore, got, reason, c.want)
		}
	}
}
