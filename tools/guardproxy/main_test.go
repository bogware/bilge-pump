package main

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestPolicy(t *testing.T) {
	ro := &proxy{pol: &policy{githubOwner: map[string]bool{}, adoOrg: map[string]bool{}}}
	rw := &proxy{pol: &policy{restore: true, githubOwner: map[string]bool{"example-sandbox": true}, adoOrg: map[string]bool{"fabrikam-sandbox": true},
		deny: map[string]bool{"legacy": true, "0f1e2d3c-0000-4000-8000-000000000001": true}, adoMaxWorkItem: 3}}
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
		// Existing resources inside the sandbox organization stay read-only.
		{rw, "POST", "https://dev.azure.com/fabrikam-sandbox/Restore-Test/_apis/wit/workitems/$Task", "{}", true},
		{rw, "POST", "https://dev.azure.com/fabrikam-sandbox/Legacy/_apis/wit/workitems/$Task", "{}", false},
		{rw, "GET", "https://dev.azure.com/fabrikam-sandbox/Legacy/_apis/wit/workitems/1", "", true},
		{rw, "PATCH", "https://dev.azure.com/fabrikam-sandbox/_apis/git/repositories/0F1E2D3C-0000-4000-8000-000000000001", "{}", false},
		{rw, "POST", "https://dev.azure.com/fabrikam-sandbox/_apis/policy/configurations?repositoryId=0f1e2d3c-0000-4000-8000-000000000001", "{}", false},
		{rw, "PATCH", "https://dev.azure.com/fabrikam-sandbox/_apis/wit/workitems/2", "[]", false},
		{rw, "PATCH", "https://dev.azure.com/fabrikam-sandbox/_apis/wit/workitems/7", "[]", true},
		{rw, "POST", "https://dev.azure.com/fabrikam-sandbox/Restore-Test/_git/Legacy/git-receive-pack", "", false},
		// The authenticated user's account is a source: no repos or gists.
		{rw, "POST", "https://api.github.com/user/repos", "{}", false},
		{rw, "POST", "https://api.github.com/gists", "{}", false},
	}
	// A link pointing at a pre-existing work item adds the reverse link to it.
	link := `[{"op":"add","path":"/relations/-","value":{"rel":"System.LinkTypes.Related","url":"https://dev.azure.com/fabrikam-sandbox/_apis/wit/workItems/3"}}]`
	cases = append(cases, struct {
		p      *proxy
		method string
		url    string
		body   string
		want   bool
	}{rw, "PATCH", "https://dev.azure.com/fabrikam-sandbox/_apis/wit/workitems/9", link, false})
	for _, c := range cases {
		req, _ := http.NewRequest(c.method, c.url, strings.NewReader(c.body))
		if strings.HasPrefix(c.body, "[") || strings.HasPrefix(c.body, "{") {
			req.Header.Set("Content-Type", "application/json-patch+json")
		}
		got, reason, err := c.p.allowed(req)
		if err != nil {
			got = false
		}
		if got != c.want {
			t.Errorf("%s %s (restore=%v) = %v (%s), want %v", c.method, c.url, c.p.pol.restore, got, reason, c.want)
		}
	}
}

// Presigned LFS storage URLs are allowed only when an allowed upload batch
// response handed them out, and only once.
func TestLFSHrefs(t *testing.T) {
	p := &proxy{pol: &policy{restore: true, githubOwner: map[string]bool{"example-sandbox": true}}, lfsHrefs: map[string]bool{}}
	upload := "https://storage.example.com/media/ab/cd?X-Amz-Signature=sig"
	put := func() bool {
		req, _ := http.NewRequest(http.MethodPut, upload, strings.NewReader("data"))
		req.URL.Host += ":443" // as intercepted requests carry it
		ok, _, err := p.allowed(req)
		return ok && err == nil
	}
	if put() {
		t.Fatal("unknown storage URL allowed")
	}
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{},
		Body: io.NopCloser(strings.NewReader(`{"objects":[{"oid":"ab","actions":{"upload":{"href":"` + upload + `"}}}]}`))}
	p.rememberLFSHrefs(resp)
	if body, _ := io.ReadAll(resp.Body); !strings.Contains(string(body), upload) {
		t.Fatalf("response body not kept: %q", body)
	}
	if !put() {
		t.Fatal("handed-out storage URL refused")
	}
	if put() {
		t.Fatal("storage URL allowed twice")
	}
	// A gzip-compressed batch response (the client asked for gzip) is
	// parsed too, and relayed unchanged.
	var zb bytes.Buffer
	zw := gzip.NewWriter(&zb)
	_, _ = zw.Write([]byte(`{"objects":[{"actions":{"upload":{"href":"` + upload + `"}}}]}`))
	_ = zw.Close()
	compressed := zb.Bytes()
	resp = &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Encoding": {"gzip"}}, Body: io.NopCloser(bytes.NewReader(compressed))}
	p.rememberLFSHrefs(resp)
	if body, _ := io.ReadAll(resp.Body); !bytes.Equal(body, compressed) {
		t.Fatal("compressed body changed")
	}
	if !put() {
		t.Fatal("storage URL from a compressed batch refused")
	}
}
