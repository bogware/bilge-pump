package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/guard"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
)

// testHost is the resource host of providers built by newTestProvider.
const testHost = "127.0.0.1"

func writeCtx(l *guard.Ledger) context.Context {
	return guard.WithGuard(context.Background(), guard.New(guard.Write, l, "restore-1"))
}

func repoRes(owner, name, id string) guard.Resource {
	return guard.Resource{Provider: Kind, Host: testHost, Kind: guard.KindRepo, Owner: owner, Name: name, ID: id}
}

func mustDeny(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, guard.ErrDenied) {
		t.Fatalf("expected a write guard refusal, got %v", err)
	}
}

// mutatingCalls returns the requests that reached f and could change state
// (GraphQL queries are reads).
func mutatingCalls(f *fakeGitHub) []call {
	var out []call
	for _, c := range f.allCalls() {
		if !guard.IsMutatingMethod(c.Method) {
			continue
		}
		if c.Path == "/api/graphql" {
			if q, err := graphqlQueryField(c.Body); err == nil {
				if op, err := graphqlOperation(q); err == nil && op == "query" {
					continue
				}
			}
		}
		out = append(out, c)
	}
	return out
}

func noWrites(t *testing.T, f *fakeGitHub) {
	t.Helper()
	if m := mutatingCalls(f); len(m) != 0 {
		var s []string
		for _, c := range m {
			s = append(s, c.Method+" "+c.Path)
		}
		t.Fatalf("mutating requests reached GitHub: %v", s)
	}
}

// createTarget makes example-org/widgets-restore missing until EnsureRepo
// creates it, and returns the created unit.
func createTarget(t *testing.T, p *Provider, f *fakeGitHub, ctx context.Context) model.Unit {
	t.Helper()
	var created atomic.Bool
	obj := repoJSON(f, "example-org", "widgets-restore", map[string]any{"size": 0})
	f.handle(http.MethodGet, "/repos/example-org/widgets-restore", func(w http.ResponseWriter, _ *http.Request) {
		if !created.Load() {
			writeJSON(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
			return
		}
		writeJSON(w, http.StatusOK, obj)
	})
	f.handle(http.MethodPost, "/orgs/example-org/repos", func(w http.ResponseWriter, r *http.Request) {
		created.Store(true)
		writeJSON(w, http.StatusCreated, obj)
	})
	f.json(http.MethodGet, "/user", 200, map[string]any{"login": "octo-user"})
	u, err := p.EnsureRepo(ctx, providerTarget("example-org", "widgets-restore", true), nil)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// ---------------------------------------------------------------------------
// Classifier
// ---------------------------------------------------------------------------

func verdict(r guard.Request, err error) string {
	switch {
	case err != nil:
		return "error"
	case !r.Mutating:
		return "read"
	case r.Create != nil:
		return fmt.Sprintf("create %s %s/%s@%s", r.Create.Kind, r.Create.Owner, r.Create.Name, r.Create.Host)
	case r.Target != nil && r.Delete:
		return fmt.Sprintf("delete %s %s/%s#%s@%s", r.Target.Kind, r.Target.Owner, r.Target.Name, r.Target.ID, r.Target.Host)
	case r.Target != nil:
		return fmt.Sprintf("target %s %s/%s#%s@%s", r.Target.Kind, r.Target.Owner, r.Target.Name, r.Target.ID, r.Target.Host)
	case r.UseScope:
		return "scope"
	}
	return "unidentified"
}

func gqlBody(q string) string {
	b, _ := json.Marshal(map[string]any{"query": q, "variables": map[string]any{}})
	return string(b)
}

func TestClassifier(t *testing.T) {
	cls := map[string]*classifier{}
	for name, api := range map[string]string{"dotcom": "", "ghes": "https://ghe.example.com/api/v3", "residency": "https://api.example-corp.ghe.com"} {
		ep, err := deriveEndpoints(api, "")
		if err != nil {
			t.Fatal(err)
		}
		if cls[name], err = newClassifier(ep); err != nil {
			t.Fatal(err)
		}
	}
	mutation := gqlBody("mutation($id:ID!){closeDiscussion(input:{discussionId:$id}){clientMutationId}}")
	query := gqlBody("query{viewer{login}}")
	cases := []struct {
		cls, method, url, body, want string
	}{
		// REST on github.com.
		{"dotcom", "GET", "https://api.github.com/repos/example-org/widgets", "", "read"},
		{"dotcom", "HEAD", "https://api.github.com/orgs/example-org", "", "read"},
		{"dotcom", "PATCH", "https://api.github.com/repos/Example-Org/widgets", "{}", "target repo Example-Org/widgets#@github.com"},
		{"dotcom", "POST", "https://api.github.com/repos/example-org/widgets/issues/1/comments", "{}", "target repo example-org/widgets#@github.com"},
		{"dotcom", "PUT", "https://api.github.com/repos/example-org/widgets/labels/a%2Fb", "{}", "target repo example-org/widgets#@github.com"},
		{"dotcom", "POST", "https://uploads.github.com/repos/example-org/widgets/releases/1/assets?name=x", "bin", "target repo example-org/widgets#@github.com"},
		{"dotcom", "POST", "https://api.github.com/orgs/example-org/repos", `{"name":"restored"}`, "create repo example-org/restored@github.com"},
		{"dotcom", "POST", "https://api.github.com/orgs/example-org/repos", `{"private":true}`, "error"},
		{"dotcom", "POST", "https://api.github.com/user/repos", `{"name":"restored"}`, "create repo /restored@github.com"},
		{"dotcom", "POST", "https://api.github.com/gists", `{"files":{}}`, "create gist /@github.com"},
		{"dotcom", "PATCH", "https://api.github.com/gists/abc123", "{}", "target gist /#abc123@github.com"},
		{"dotcom", "POST", "https://api.github.com/gists/abc123/comments", "{}", "target gist /#abc123@github.com"},
		{"dotcom", "PATCH", "https://api.github.com/orgs/example-org", "{}", "target org example-org/#@github.com"},
		{"dotcom", "PUT", "https://api.github.com/orgs/example-org/teams/core/repos/example-org/widgets", "{}", "target org example-org/#@github.com"},
		{"dotcom", "DELETE", "https://api.github.com/user/keys/1", "", "unidentified"},
		{"dotcom", "PUT", "https://api.github.com/user/starred/example-org/widgets", "", "unidentified"},
		{"dotcom", "POST", "https://api.github.com/app/installations/1/access_tokens", "", "unidentified"},
		{"dotcom", "POST", "https://example.com/repos/example-org/widgets/issues", "{}", "unidentified"},
		{"dotcom", "POST", "https://github.com/login/device/code", "", "unidentified"},
		{"dotcom", "POST", "https://api.github.com/repos/example-org/widgets/../../orgs/other", "{}", "error"},
		{"dotcom", "POST", "https://api.github.com/repos/example-org/a%2Fb/issues", "{}", "error"},
		{"dotcom", "POST", "https://api.github.com/repos//widgets/issues", "{}", "error"},
		{"dotcom", "DELETE", "https://api.github.com/repos/example-org", "", "unidentified"},
		{"dotcom", "DELETE", "https://api.github.com/repos/example-org/widgets", "", "delete repo example-org/widgets#@github.com"},
		{"dotcom", "DELETE", "https://api.github.com/repos/example-org/widgets/labels/bug", "", "target repo example-org/widgets#@github.com"},
		{"dotcom", "DELETE", "https://api.github.com/gists/abc123", "", "delete gist /#abc123@github.com"},
		{"dotcom", "DELETE", "https://api.github.com/gists/abc123/star", "", "target gist /#abc123@github.com"},
		// GraphQL on github.com.
		{"dotcom", "POST", "https://api.github.com/graphql", query, "read"},
		{"dotcom", "POST", "https://api.github.com/graphql", mutation, "scope"},
		{"dotcom", "POST", "https://api.github.com/graphql", gqlBody("# mutation {x}\n  query { viewer { login } }"), "read"},
		{"dotcom", "POST", "https://api.github.com/graphql", gqlBody("# leading comment\nmutation { addStar(input:{starrableId:\"x\"}) { clientMutationId } }"), "scope"},
		{"dotcom", "POST", "https://api.github.com/graphql", gqlBody("fragment F on Repository { id }\nquery { repository(owner:\"o\",name:\"n\") { ...F } }"), "read"},
		{"dotcom", "POST", "https://api.github.com/graphql", gqlBody("fragment F on Repository @x(a: {b: 1}) { id }\nmutation M { y }"), "scope"},
		{"dotcom", "POST", "https://api.github.com/graphql", `[` + query + `]`, "error"},
		{"dotcom", "POST", "https://api.github.com/graphql", `{"query":"query{a}","query":"mutation{b}"}`, "error"},
		{"dotcom", "POST", "https://api.github.com/graphql", `{"variables":{}}`, "error"},
		{"dotcom", "POST", "https://api.github.com/graphql", gqlBody("subscription { x }"), "error"},
		{"dotcom", "POST", "https://api.github.com/graphql", gqlBody("not graphql"), "error"},
		{"dotcom", "GET", "https://api.github.com/graphql?query=mutation", "", "read"},
		// GitHub Enterprise Server.
		{"ghes", "POST", "https://ghe.example.com/api/v3/repos/example-org/widgets/issues", "{}", "target repo example-org/widgets#@ghe.example.com"},
		{"ghes", "POST", "https://GHE.example.com:443/api/v3/orgs/example-org/repos", `{"name":"r"}`, "create repo example-org/r@ghe.example.com"},
		{"ghes", "POST", "https://ghe.example.com/api/uploads/repos/example-org/widgets/releases/1/assets", "bin", "target repo example-org/widgets#@ghe.example.com"},
		{"ghes", "POST", "https://ghe.example.com/api/graphql", mutation, "scope"},
		{"ghes", "POST", "https://ghe.example.com/api/graphql", query, "read"},
		{"ghes", "POST", "https://ghe.example.com/repos/example-org/widgets/issues", "{}", "unidentified"},
		{"ghes", "POST", "https://ghe.example.com:8443/api/v3/repos/example-org/widgets/issues", "{}", "unidentified"},
		{"ghes", "POST", "http://ghe.example.com/api/v3/repos/example-org/widgets/issues", "{}", "unidentified"},
		// ghe.com data residency.
		{"residency", "POST", "https://api.example-corp.ghe.com/orgs/example-org/repos", `{"name":"r"}`, "create repo example-org/r@example-corp.ghe.com"},
		{"residency", "POST", "https://uploads.example-corp.ghe.com/repos/example-org/w/releases/1/assets", "bin", "target repo example-org/w#@example-corp.ghe.com"},
		{"residency", "POST", "https://api.example-corp.ghe.com/graphql", mutation, "scope"},
		{"residency", "POST", "https://api.github.com/repos/example-org/w/issues", "{}", "unidentified"},
	}
	for _, c := range cases {
		var body *strings.Reader
		if c.body != "" {
			body = strings.NewReader(c.body)
		}
		var req *http.Request
		var err error
		if body != nil {
			req, err = http.NewRequest(c.method, c.url, body)
		} else {
			req, err = http.NewRequest(c.method, c.url, nil)
		}
		if err != nil {
			t.Fatal(err)
		}
		if got := verdict(cls[c.cls].classify(req)); got != c.want {
			t.Errorf("%s %s %s (%s): got %q, want %q", c.cls, c.method, c.url, c.body, got, c.want)
		}
		if req.Body != nil {
			// The classifier must not consume the body.
			b := make([]byte, len(c.body)+1)
			n, _ := req.Body.Read(b)
			if string(b[:n]) != c.body[:min(len(c.body), n)] || (n == 0 && c.body != "") {
				t.Errorf("%s %s: body consumed by classifier", c.method, c.url)
			}
		}
	}
}

func TestGraphQLOperation(t *testing.T) {
	cases := []struct{ doc, want string }{
		{"query { viewer { login } }", "query"},
		{"{ viewer { login } }", "query"},
		{"\uFEFF  ,, { a }", "query"},
		{"query Q($a: String = \"mutation\") { a(b: $a) }", "query"},
		{`query { a(b: """ block "" mutation { x } \""" still """) }`, "query"},
		{"query { a(b: \"} mutation {\") }", "query"},
		{"# mutation { x }\nquery { a }", "query"},
		{"query { a } # trailing\n", "query"},
		{"fragment A on T { a ...B } fragment B on T { b } query { ...A }", "query"},
		{"mutation { a }", "mutation"},
		{"mutation M($i: In = {a: [1, {b: 2}]}) @d(x: {y: 1}) { a(input: $i) { b } }", "mutation"},
		{"query A { a } mutation B { b }", "mutation"},
		{"fragment F on T { a }\n#c\nmutation { b { ...F } }", "mutation"},
		{"subscription { a }", "error"},
		{"query A { a } subscription B { b }", "error"},
		{"", "error"},
		{"# only a comment", "error"},
		{"fragment F on T { a }", "error"},
		{"type Query { a: String }", "error"},
		{"query { a", "error"},
		{"query { a(b: \"unterminated) }", "error"},
		{"query { a(b: \"x\ny\") }", "error"},
		{"query { a } }", "error"},
		{"query ) { a }", "error"},
		{"query { a } ü", "error"},
		{"..", "error"},
	}
	for _, c := range cases {
		got, err := graphqlOperation(c.doc)
		if err != nil {
			got = "error"
		}
		if got != c.want {
			t.Errorf("%q: got %s (%v), want %s", c.doc, got, err, c.want)
		}
	}
}

func TestAuthClassifier(t *testing.T) {
	for _, api := range []string{"", "https://ghe.example.com/api/v3"} {
		ep, _ := deriveEndpoints(api, "")
		c, err := newClassifier(ep)
		if err != nil {
			t.Fatal(err)
		}
		cases := []struct{ method, url, want string }{
			{"POST", ep.API + "app/installations/42/access_tokens", "read"},
			{"POST", ep.Web + "/login/device/code", "read"},
			{"POST", ep.Web + "/login/oauth/access_token", "read"},
			{"GET", ep.API + "app/installations", "read"},
			{"GET", ep.API + "orgs/example-org/installation", "read"},
			{"POST", ep.API + "app/installations/abc/access_tokens", "error"},
			{"POST", ep.API + "app/installations/42/access_tokens/extra", "error"},
			{"DELETE", ep.API + "app/installations/42", "error"},
			{"PUT", ep.API + "app/installations/42/access_tokens", "error"},
			{"POST", ep.API + "repos/example-org/widgets/issues", "error"},
			{"POST", ep.GraphQL, "error"},
			{"POST", "https://example.com/login/device/code", "error"},
			{"POST", "https://example.com/app/installations/42/access_tokens", "error"},
		}
		for _, tc := range cases {
			req, _ := http.NewRequest(tc.method, tc.url, nil)
			if got := verdict(c.classifyAuth(req)); got != tc.want {
				t.Errorf("%s %s: got %s, want %s", tc.method, tc.url, got, tc.want)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Backups never write
// ---------------------------------------------------------------------------

func TestExportUnderCaptureGuardSendsNoWrites(t *testing.T) {
	f := newFakeGitHub(t)
	seedSource(t, f)
	var gqlCalls atomic.Int32
	f.gql = func(*testing.T, string, map[string]any) any {
		gqlCalls.Add(1)
		return map[string]any{"data": map[string]any{"repository": nil, "organization": nil}}
	}
	f.json(http.MethodGet, "/orgs/example-org", 200, map[string]any{"login": "example-org", "id": 7})
	f.list("/orgs/example-org/teams", map[string]any{"slug": "core", "name": "Core", "id": 3})
	f.list("/orgs/example-org/members", map[string]any{"login": "octo-user"})
	f.json(http.MethodGet, "/gists/abc123", 200, map[string]any{"id": "abc123", "owner": map[string]any{"login": "octo-user"},
		"files": map[string]any{"a.md": map[string]any{"content": "x"}}, "git_pull_url": "https://gist.example.com/abc123.git"})
	f.list("/gists/abc123/comments", map[string]any{"id": 1, "body": "hi"})
	p := newTestProvider(t, f, config.GitHubSource{Organizations: []string{"example-org"}}, nil)
	l := guard.NewMemoryLedger()
	ctx := guard.WithGuard(context.Background(), guard.NewCapture(l, "backup-1"))
	all := p.Capabilities().Backup
	units := []model.Unit{
		{Type: model.UnitRepo, Provider: Kind, Source: "gh", Host: testHost, Owner: "example-org", Name: "widgets", ID: "1007", Repo: &model.RepoInfo{Extra: map[string]string{}}},
		{Type: model.UnitOrg, Provider: Kind, Source: "gh", Host: testHost, Owner: "example-org"},
		{Type: model.UnitGist, Provider: Kind, Source: "gh", Host: testHost, Owner: "octo-user", Name: "abc123", ID: "abc123", Repo: &model.RepoInfo{Extra: map[string]string{"owner": "octo-user"}}},
	}
	for _, u := range units {
		w, err := provider.NewWorkspaceWriter(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Export(ctx, u, all, w); err != nil {
			t.Fatalf("export %s: %v", u.Type, err)
		}
		_, skipped, warnings := w.Result()
		for _, s := range append(warnings, fmt.Sprint(skipped)) {
			if strings.Contains(s, "write guard") {
				t.Errorf("export %s attempted a write: %s", u.Type, s)
			}
		}
	}
	noWrites(t, f)
	if gqlCalls.Load() == 0 {
		t.Error("expected GraphQL queries to be allowed during export")
	}
	if len(f.allCalls()) < 20 {
		t.Errorf("export made suspiciously few requests: %d", len(f.allCalls()))
	}
}

// ---------------------------------------------------------------------------
// Restore targets
// ---------------------------------------------------------------------------

func TestRestoreIntoNewRepoIsOwned(t *testing.T) {
	dir := exportWidgets(t)
	tg := newTarget(t)
	p := newTestProvider(t, tg.f, config.GitHubSource{Organizations: []string{"example-org"}}, nil)
	l := guard.NewMemoryLedger()
	ctx := writeCtx(l)
	u := createTarget(t, p, tg.f, ctx)

	var owned []guard.Entry
	for _, e := range l.Entries() {
		if e.Role == guard.RoleOwned {
			owned = append(owned, e)
		}
	}
	wantID := strconv.Itoa(1000 + len("widgets-restore"))
	if len(owned) != 1 || owned[0].How != guard.HowCreated || owned[0].ID != wantID || owned[0].Kind != guard.KindRepo ||
		owned[0].Host != testHost || owned[0].Owner != "example-org" || owned[0].Name != "widgets-restore" {
		t.Fatalf("ledger: %+v", owned)
	}
	urls := strings.Join(owned[0].URLs, " ")
	for _, want := range []string{u.Repo.CloneURL, u.Repo.SSHURL, "widgets-restore.wiki.git"} {
		if !strings.Contains(urls, want) {
			t.Errorf("ledger URLs %q lack %q", urls, want)
		}
	}
	g := guard.FromContext(ctx)
	if err := g.CheckPush(u.Repo.CloneURL); err != nil {
		t.Errorf("push to the created repository: %v", err)
	}
	rep, err := p.Import(ctx, u, roundTripKinds, provider.NewWorkspaceReader(dir), provider.ImportOptions{Attribution: true})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Created[model.ArtifactIssues] != 2 || len(tg.issues) != 2 {
		t.Fatalf("import into created repository: %+v", rep)
	}
	for _, w := range rep.Warnings {
		if strings.Contains(w, "write guard") {
			t.Errorf("unexpected refusal: %s", w)
		}
	}
}

func TestRestoreIntoForeignRepoRefused(t *testing.T) {
	dir := exportWidgets(t)
	f := newFakeGitHub(t)
	f.json(http.MethodGet, "/user", 200, map[string]any{"login": "octo-user"})
	f.json(http.MethodGet, "/repos/example-org/busy", 200, repoJSON(f, "example-org", "busy", nil))
	f.list("/repos/example-org/busy/branches", map[string]any{"name": "main"})
	f.json(http.MethodGet, "/repos/example-org/blank", 200, repoJSON(f, "example-org", "blank", map[string]any{"size": 0}))
	f.json(http.MethodGet, "/repos/example-org/blank/branches", http.StatusConflict, map[string]any{"message": "Git Repository is empty."})
	p := newTestProvider(t, f, config.GitHubSource{Organizations: []string{"example-org"}}, nil)
	ctx := writeCtx(guard.NewMemoryLedger())
	for _, name := range []string{"busy", "blank"} {
		for _, allow := range []bool{false, true} {
			tgt := providerTarget("example-org", name, true)
			tgt.AllowExisting = allow
			_, err := p.EnsureRepo(ctx, tgt, nil)
			mustDeny(t, err)
			if !strings.Contains(err.Error(), "bilge-pump guard adopt") {
				t.Errorf("refusal should explain how to proceed: %v", err)
			}
		}
		_, err := p.Import(ctx, model.Unit{Type: model.UnitRepo, Owner: "example-org", Name: name}, roundTripKinds, provider.NewWorkspaceReader(dir), provider.ImportOptions{Attribution: true})
		mustDeny(t, err)
	}
	noWrites(t, f)
}

func TestRestoreIntoProtectedSourceRefused(t *testing.T) {
	dir := exportWidgets(t)
	f := newFakeGitHub(t)
	f.json(http.MethodGet, "/user", 200, map[string]any{"login": "octo-user"})
	f.json(http.MethodGet, "/repos/example-org/widgets", 200, repoJSON(f, "example-org", "widgets", nil))
	f.list("/repos/example-org/widgets/branches")
	p := newTestProvider(t, f, config.GitHubSource{Organizations: []string{"example-org"}}, nil)
	l := guard.NewMemoryLedger()
	src := p.unitResource(p.repoUnit(mustObj(t, repoJSON(f, "example-org", "widgets", nil))))
	if err := l.Protect("backup-1", src); err != nil {
		t.Fatal(err)
	}
	// Even a wrong ownership record does not make a source writable.
	if err := l.Own(guard.Entry{Resource: src, How: guard.HowCreated}); err != nil {
		t.Fatal(err)
	}
	ctx := writeCtx(l)
	tgt := providerTarget("example-org", "widgets", true)
	tgt.AllowExisting = true
	_, err := p.EnsureRepo(ctx, tgt, nil)
	mustDeny(t, err)
	_, err = p.Import(ctx, model.Unit{Type: model.UnitRepo, Owner: "example-org", Name: "widgets"}, roundTripKinds, provider.NewWorkspaceReader(dir), provider.ImportOptions{Attribution: true})
	mustDeny(t, err)
	// A deleted source is not re-created under its protected name.
	f.json(http.MethodGet, "/repos/example-org/widgets", http.StatusNotFound, map[string]any{"message": "Not Found"})
	_, err = p.EnsureRepo(ctx, tgt, nil)
	mustDeny(t, err)
	noWrites(t, f)
}

func mustObj(t *testing.T, m map[string]any) obj {
	t.Helper()
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	o, err := decodeObj(b)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func TestNoGuardRefusesEveryWrite(t *testing.T) {
	dir := exportWidgets(t)
	tg := newTarget(t)
	f := tg.f
	f.json(http.MethodGet, "/user", 200, map[string]any{"login": "octo-user"})
	f.json(http.MethodPost, "/orgs/example-org/repos", 201, repoJSON(f, "example-org", "fresh", nil))
	f.gql = func(*testing.T, string, map[string]any) any { return map[string]any{"data": map[string]any{}} }
	p := newTestProvider(t, f, config.GitHubSource{Organizations: []string{"example-org"}}, nil)
	ctx := context.Background()
	a := p.auth.tokAPI

	_, err := a.do(ctx, http.MethodPost, "repos/example-org/widgets-restore/issues", obj{"title": "x"}, nil)
	mustDeny(t, err)
	_, err = a.do(ctx, http.MethodPost, "orgs/example-org/repos", obj{"name": "fresh"}, nil)
	mustDeny(t, err)
	mustDeny(t, a.graphql(ctx, "mutation { a }", nil, nil))
	_, err = p.EnsureRepo(ctx, providerTarget("example-org", "fresh", true), nil)
	mustDeny(t, err)
	_, err = p.Import(ctx, model.Unit{Type: model.UnitRepo, Owner: "example-org", Name: "widgets-restore"}, roundTripKinds, provider.NewWorkspaceReader(dir), provider.ImportOptions{})
	mustDeny(t, err)
	// A read-only guard is no better.
	ro := guard.WithGuard(ctx, guard.New(guard.ReadOnly, guard.NewMemoryLedger(), "check"))
	_, err = a.do(ro, http.MethodPatch, "repos/example-org/widgets-restore", obj{}, nil)
	mustDeny(t, err)
	// Reads pass.
	if err := a.graphql(ctx, "query { viewer { login } }", nil, nil); err != nil {
		t.Fatal(err)
	}
	noWrites(t, f)
}

func TestTransportRefusesWritesOutsideOwnedTargets(t *testing.T) {
	f := newFakeGitHub(t)
	f.json(http.MethodPost, "/repos/example-org/restored/issues", 201, map[string]any{"number": 1})
	f.gql = func(*testing.T, string, map[string]any) any { return map[string]any{"data": map[string]any{}} }
	p := newTestProvider(t, f, config.GitHubSource{Organizations: []string{"example-org"}}, nil)
	l := guard.NewMemoryLedger()
	ctx := writeCtx(l)
	owned := repoRes("example-org", "restored", "5")
	if err := guard.FromContext(ctx).Created(owned); err != nil {
		t.Fatal(err)
	}
	a := p.auth.tokAPI
	// REST: not owned / owned / owned but outside the declared scope.
	_, err := a.do(ctx, http.MethodPost, "repos/example-org/other/issues", obj{}, nil)
	mustDeny(t, err)
	if _, err := a.do(ctx, http.MethodPost, "repos/example-org/restored/issues", obj{}, nil); err != nil {
		t.Fatal(err)
	}
	_, err = a.do(guard.WithScope(ctx, repoRes("example-org", "elsewhere", "")), http.MethodPost, "repos/example-org/restored/issues", obj{}, nil)
	mustDeny(t, err)
	// Organization changes need an owned organization.
	_, err = a.do(guard.WithScope(ctx, owned), http.MethodPut, "orgs/example-org/teams/core/repos/example-org/restored", obj{}, nil)
	mustDeny(t, err)

	// GraphQL mutations: without scope, with a foreign scope, with an owned one.
	before := len(f.callsMatching(http.MethodPost, "/api/graphql"))
	mustDeny(t, a.graphql(ctx, "mutation { a }", nil, nil))
	mustDeny(t, a.graphql(guard.WithScope(ctx, repoRes("example-org", "other", "")), "# c\nmutation { a }", nil, nil))
	if n := len(f.callsMatching(http.MethodPost, "/api/graphql")); n != before {
		t.Fatalf("refused mutations reached GitHub (%d calls)", n-before)
	}
	if err := a.graphql(guard.WithScope(ctx, owned), "fragment F on T { a }\nmutation { b { ...F } }", nil, nil); err != nil {
		t.Fatal(err)
	}
	if n := len(f.callsMatching(http.MethodPost, "/api/graphql")); n != before+1 {
		t.Fatalf("allowed mutation not sent: %d", n-before)
	}
}

func TestDeleteRepoGuard(t *testing.T) {
	const drill = "widgets-bilge-pump-drill-1"
	liveID := strconv.Itoa(1000 + len(drill))
	setup := func(t *testing.T) (*Provider, *fakeGitHub, *guard.Ledger, context.Context) {
		f := newFakeGitHub(t)
		f.json(http.MethodGet, "/repos/example-org/"+drill, 200, repoJSON(f, "example-org", drill, nil))
		f.json(http.MethodDelete, "/repos/example-org/"+drill, 204, nil)
		p := newTestProvider(t, f, config.GitHubSource{Organizations: []string{"example-org"}}, nil)
		l := guard.NewMemoryLedger()
		return p, f, l, writeCtx(l)
	}
	unit := model.Unit{Type: model.UnitRepo, Owner: "example-org", Name: drill}
	refused := map[string]func(*testing.T, *guard.Ledger){
		"not owned": func(*testing.T, *guard.Ledger) {},
		"adopted": func(t *testing.T, l *guard.Ledger) {
			if err := l.Adopt(repoRes("example-org", drill, liveID), "test"); err != nil {
				t.Fatal(err)
			}
		},
		"id mismatch": func(t *testing.T, l *guard.Ledger) {
			if err := guard.New(guard.Write, l, "r").Created(repoRes("example-org", drill, "999")); err != nil {
				t.Fatal(err)
			}
		},
		"protected": func(t *testing.T, l *guard.Ledger) {
			if err := guard.New(guard.Write, l, "r").Created(repoRes("example-org", drill, liveID)); err != nil {
				t.Fatal(err)
			}
			if err := l.Protect("b", repoRes("example-org", drill, liveID)); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, prep := range refused {
		t.Run(name, func(t *testing.T) {
			p, f, l, ctx := setup(t)
			prep(t, l)
			mustDeny(t, p.DeleteRepo(ctx, unit))
			if n := len(f.callsMatching(http.MethodDelete, "")); n != 0 {
				t.Fatalf("DELETE sent for refused repository")
			}
		})
	}
	t.Run("created", func(t *testing.T) {
		p, f, l, ctx := setup(t)
		if err := guard.New(guard.Write, l, "r").Created(repoRes("example-org", drill, liveID)); err != nil {
			t.Fatal(err)
		}
		if err := p.DeleteRepo(ctx, unit); err != nil {
			t.Fatal(err)
		}
		if n := len(f.callsMatching(http.MethodDelete, "/repos/example-org/"+drill)); n != 1 {
			t.Fatalf("expected one DELETE, got %d", n)
		}
		for _, e := range l.Entries() {
			if e.Role == guard.RoleOwned {
				t.Fatalf("deleted repository still owned: %+v", e)
			}
		}
	})
	t.Run("no guard", func(t *testing.T) {
		p, f, l, _ := setup(t)
		if err := guard.New(guard.Write, l, "r").Created(repoRes("example-org", drill, liveID)); err != nil {
			t.Fatal(err)
		}
		mustDeny(t, p.DeleteRepo(context.Background(), unit))
		if len(f.callsMatching(http.MethodDelete, "")) != 0 {
			t.Fatal("DELETE sent without a guard")
		}
	})
}

func TestGistRestoreGuard(t *testing.T) {
	f := newFakeGitHub(t)
	gist := map[string]any{"id": "f00d", "owner": map[string]any{"login": "octo-user"}, "public": false,
		"git_pull_url": "https://gist.example.com/f00d.git", "git_push_url": "https://gist.example.com/f00d.git", "html_url": "https://gist.example.com/f00d"}
	f.json(http.MethodPost, "/gists", 201, gist)
	f.json(http.MethodGet, "/gists/f00d", 200, gist)
	f.json(http.MethodPatch, "/gists/f00d", 200, gist)
	f.json(http.MethodGet, "/gists/beef", 200, map[string]any{"id": "beef", "owner": map[string]any{"login": "octo-user"}})
	f.json(http.MethodGet, "/user", 200, map[string]any{"login": "octo-user"})
	p := newTestProvider(t, f, config.GitHubSource{Users: []string{"octo-user"}}, nil)
	l := guard.NewMemoryLedger()
	ctx := writeCtx(l)
	dir := t.TempDir()
	w, err := provider.NewWorkspaceWriter(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Document(model.ArtifactSettings, "gist", map[string]any{"description": "notes"}); err != nil {
		t.Fatal(err)
	}
	src := &model.UnitManifest{Unit: model.Unit{Type: model.UnitGist, Repo: &model.RepoInfo{Description: "notes"}}}
	u, err := p.EnsureRepo(ctx, providerTarget("octo-user", "", true), src)
	if err != nil {
		t.Fatal(err)
	}
	if err := guard.FromContext(ctx).CheckPush(u.Repo.CloneURL); err != nil {
		t.Fatalf("push to created gist: %v", err)
	}
	kinds := model.NewArtifactSet(model.ArtifactSettings)
	if _, err := p.Import(ctx, u, kinds, provider.NewWorkspaceReader(dir), provider.ImportOptions{}); err != nil {
		t.Fatal(err)
	}
	if n := len(f.callsMatching(http.MethodPatch, "/gists/f00d")); n != 2 {
		t.Fatalf("expected description and placeholder updates, got %d", n)
	}
	// Someone else's gist is refused.
	foreign := model.Unit{Type: model.UnitGist, Owner: "octo-user", Name: "beef", ID: "beef", Repo: &model.RepoInfo{Extra: map[string]string{"owner": "octo-user"}}}
	_, err = p.Import(ctx, foreign, kinds, provider.NewWorkspaceReader(dir), provider.ImportOptions{})
	mustDeny(t, err)
	if len(f.callsMatching(http.MethodPatch, "/gists/beef")) != 0 {
		t.Fatal("foreign gist changed")
	}
}

// POST /gists creates the gist under the token's user, whatever the target
// names: the guard checks that account, and a target naming another owner is
// refused before anything is created.
func TestGistRestoreChecksTokenAccount(t *testing.T) {
	f := newFakeGitHub(t)
	f.json(http.MethodGet, "/user", 200, map[string]any{"login": "octo-user"})
	p := newTestProvider(t, f, config.GitHubSource{Users: []string{"octo-user"}}, nil)
	src := &model.UnitManifest{Unit: model.Unit{Type: model.UnitGist, Repo: &model.RepoInfo{}}}

	l := guard.NewMemoryLedger()
	if _, err := p.EnsureRepo(writeCtx(l), providerTarget("example-sandbox", "", true), src); err == nil {
		t.Fatal("a gist target naming another account than the token's must be refused")
	}
	// The token's account is a backup source: protected, so refused.
	if err := l.Protect("backup", guard.Resource{Provider: "github", Host: testHost, Kind: guard.KindOrg, Owner: "octo-user"}); err != nil {
		t.Fatal(err)
	}
	_, err := p.EnsureRepo(writeCtx(l), providerTarget("octo-user", "", true), src)
	mustDeny(t, err)
	if n := len(f.callsMatching(http.MethodPost, "/gists")); n != 0 {
		t.Fatalf("%d gists created", n)
	}
}

func TestOrgRestoreNeedsOwnedOrg(t *testing.T) {
	f := newFakeGitHub(t)
	f.json(http.MethodGet, "/orgs/example-org", 200, map[string]any{"login": "example-org", "id": 7})
	f.json(http.MethodPatch, "/orgs/example-org", 200, map[string]any{})
	p := newTestProvider(t, f, config.GitHubSource{Organizations: []string{"example-org"}}, nil)
	dir := t.TempDir()
	w, err := provider.NewWorkspaceWriter(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Document(model.ArtifactSettings, "organization", map[string]any{"description": "Example"}); err != nil {
		t.Fatal(err)
	}
	l := guard.NewMemoryLedger()
	ctx := writeCtx(l)
	org := model.Unit{Type: model.UnitOrg, Owner: "example-org"}
	kinds := model.NewArtifactSet(model.ArtifactSettings)
	_, err = p.Import(ctx, org, kinds, provider.NewWorkspaceReader(dir), provider.ImportOptions{})
	mustDeny(t, err)
	noWrites(t, f)
	if err := l.Adopt(guard.Resource{Provider: Kind, Host: testHost, Kind: guard.KindOrg, Owner: "example-org"}, "sandbox"); err != nil {
		t.Fatal(err)
	}
	rep, err := p.Import(ctx, org, kinds, provider.NewWorkspaceReader(dir), provider.ImportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Created[model.ArtifactSettings] != 1 || len(f.callsMatching(http.MethodPatch, "/orgs/example-org")) != 1 {
		t.Fatalf("adopted org settings not restored: %+v", rep)
	}
}

// ---------------------------------------------------------------------------
// Notifications
// ---------------------------------------------------------------------------

func TestNotifyUsers(t *testing.T) {
	dir := t.TempDir()
	w, err := provider.NewWorkspaceWriter(dir)
	if err != nil {
		t.Fatal(err)
	}
	write := func(kind model.ArtifactKind, name string, recs ...map[string]any) {
		rw, err := w.Records(kind, name)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range recs {
			if err := rw.Write(r); err != nil {
				t.Fatal(err)
			}
		}
		if err := rw.Close(); err != nil {
			t.Fatal(err)
		}
	}
	people := []any{map[string]any{"login": "octo-user"}, map[string]any{"login": "Hubot"}}
	write(model.ArtifactIssues, "issues", map[string]any{"number": 1, "title": "Bug (example-org/widgets#5)", "body": "cc @octo-user, see example-org/widgets#5 and https://127.0.0.1/example-org/widgets/pull/2", "state": "open",
		"user": map[string]any{"login": "octo-user"}, "assignees": people, "html_url": "https://github.example/example-org/widgets/issues/1"})
	write(model.ArtifactPullRequests, "pull_requests", map[string]any{"number": 2, "title": "Feature", "state": "open", "draft": false,
		"user": map[string]any{"login": "octo-user"}, "assignees": people, "html_url": "https://github.example/example-org/widgets/pull/2",
		"head": map[string]any{"ref": "feature", "sha": "abc", "repo": map[string]any{"full_name": "example-org/widgets"}},
		"base": map[string]any{"ref": "main"}})
	write(model.ArtifactPermissions, "collaborators",
		map[string]any{"login": "octo-user", "permissions": map[string]any{"push": true}},
		map[string]any{"login": "Hubot", "permissions": map[string]any{"pull": true}})
	kinds := model.NewArtifactSet(model.ArtifactIssues, model.ArtifactPullRequests, model.ArtifactPermissions)
	userMap := map[string]string{"hubot": "hubot-restored"}

	run := func(t *testing.T, notify bool) (issue, pull, patch map[string]any, collabs []string, rep *provider.ImportReport) {
		tg := newTarget(t)
		f := tg.f
		base := "/repos/example-org/widgets-restore"
		f.list(base+"/branches", map[string]any{"name": "main"}, map[string]any{"name": "feature"})
		f.handle(http.MethodPost, base+"/pulls", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewDecoder(r.Body).Decode(&pull)
			writeJSON(w, 201, map[string]any{"number": 2})
		})
		f.handle(http.MethodPatch, base+"/issues/2", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewDecoder(r.Body).Decode(&patch)
			writeJSON(w, 200, map[string]any{})
		})
		for _, login := range []string{"octo-user", "hubot-restored", "Hubot"} {
			f.handle(http.MethodPut, base+"/collaborators/"+login, func(w http.ResponseWriter, _ *http.Request) {
				collabs = append(collabs, login)
				writeJSON(w, 201, map[string]any{})
			})
		}
		p := newTestProvider(t, f, config.GitHubSource{Organizations: []string{"example-org"}}, nil)
		l := guard.NewMemoryLedger()
		ctx := writeCtx(l)
		u := createTarget(t, p, f, ctx)
		rep, err := p.Import(ctx, u, kinds, provider.NewWorkspaceReader(dir), provider.ImportOptions{
			Attribution: true, NotifyUsers: notify, UserMap: userMap,
			SourceUnit: model.Unit{Type: model.UnitRepo, Owner: "example-org", Name: "widgets"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(tg.issues) != 1 {
			t.Fatalf("issues: %v (warnings %v)", tg.issues, rep.Warnings)
		}
		return tg.issues[0], pull, patch, collabs, rep
	}

	t.Run("off", func(t *testing.T) {
		issue, pull, patch, collabs, rep := run(t, false)
		if got := fmt.Sprint(issue["assignees"]); got != "[hubot-restored]" {
			t.Errorf("issue assignees %s: only mapped users may be assigned", got)
		}
		if strings.Contains(issue["body"].(string), "cc @octo-user") {
			t.Errorf("mention not neutralized: %q", issue["body"])
		}
		// References to the source repository must not resolve: they would
		// add events to (or close) the source's issues.
		for _, f := range []string{"title", "body"} {
			text := issue[f].(string)
			if strings.Contains(text, "widgets#5") || strings.Contains(text, "https://127.0.0.1/example-org/widgets/pull/2") {
				t.Errorf("issue %s reference not neutralized: %q", f, text)
			}
		}
		if pull == nil || pull["draft"] != true {
			t.Errorf("open pull request must be restored as a draft: %v", pull)
		}
		if got := fmt.Sprint(patch["assignees"]); got != "[hubot-restored]" {
			t.Errorf("pull request assignees %s", got)
		}
		if fmt.Sprint(collabs) != "[hubot-restored]" {
			t.Errorf("collaborators added: %v", collabs)
		}
		steps := strings.Join(rep.ManualSteps, "\n")
		if !strings.Contains(steps, "#2") || !strings.Contains(steps, "grant octo-user") {
			t.Errorf("manual steps: %s", steps)
		}
	})
	t.Run("on", func(t *testing.T) {
		issue, pull, _, collabs, _ := run(t, true)
		if got := fmt.Sprint(issue["assignees"]); got != "[octo-user hubot-restored]" {
			t.Errorf("issue assignees %s", got)
		}
		if pull == nil || pull["draft"] != false {
			t.Errorf("pull request draft state not preserved: %v", pull)
		}
		if fmt.Sprint(collabs) != "[octo-user hubot-restored]" {
			t.Errorf("collaborators added: %v", collabs)
		}
	})
}

// ---------------------------------------------------------------------------
// Credential write access
// ---------------------------------------------------------------------------

func TestWriteAccess(t *testing.T) {
	cases := []struct {
		scopes          *string
		canWrite, known bool
		detail          string
	}{
		{ptr("repo, read:org"), true, true, "repo"},
		{ptr("read:org, read:user, read:packages"), false, true, "read-only"},
		{ptr("admin:org, write:packages, public_repo"), true, true, "admin:org, write:packages, public_repo"},
		{nil, false, false, "fine-grained"},
	}
	for _, c := range cases {
		f := newFakeGitHub(t)
		f.handle(http.MethodGet, "/user", func(w http.ResponseWriter, _ *http.Request) {
			if c.scopes != nil {
				w.Header().Set("X-OAuth-Scopes", *c.scopes)
			}
			writeJSON(w, 200, map[string]any{"login": "octo-user"})
		})
		p := newTestProvider(t, f, config.GitHubSource{Organizations: []string{"example-org"}}, nil)
		canWrite, known, detail, err := p.WriteAccess(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if canWrite != c.canWrite || known != c.known || !strings.Contains(detail, c.detail) || strings.Contains(detail, "read:org") {
			t.Errorf("%v: got %v %v %q", c.scopes, canWrite, known, detail)
		}
		noWrites(t, f)
	}
}

func ptr(s string) *string { return &s }

// TestDiscoverProtectsAuthenticatedUserAccount: with authenticatedUser, the
// whole account is a backup scope, so nothing may later be created in it.
func TestDiscoverProtectsAuthenticatedUserAccount(t *testing.T) {
	f := newFakeGitHub(t)
	f.json(http.MethodGet, "/user", 200, map[string]any{"login": "octo-user"})
	f.list("/user/repos", repoJSON(f, "octo-user", "dotfiles", nil))
	p := newTestProvider(t, f, config.GitHubSource{AuthenticatedUser: true}, nil)
	l := guard.NewMemoryLedger()
	ctx := guard.WithGuard(context.Background(), guard.NewCapture(l, "r"))
	if err := p.Discover(ctx, func(model.Unit) error { return nil }); err != nil {
		t.Fatal(err)
	}
	g := guard.New(guard.Write, l, "r2")
	err := g.CheckCreate(guard.Resource{Provider: Kind, Host: "127.0.0.1", Kind: guard.KindRepo, Owner: "octo-user", Name: "dotfiles-restored"})
	if !errors.Is(err, guard.ErrDenied) {
		t.Fatalf("creating a repository in the backed-up account: %v, want refusal", err)
	}
}
