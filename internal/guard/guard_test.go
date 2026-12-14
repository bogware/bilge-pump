package guard

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bogware/bilge-pump/internal/gitx"
	"github.com/bogware/bilge-pump/internal/model"
)

func repo(owner, name, id string, urls ...string) Resource {
	return Resource{Provider: "github", Host: "github.com", Kind: KindRepo, Owner: owner, Name: name, ID: id, URLs: urls}
}

func mustDeny(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied, got %v", err)
	}
}

func mustAllow(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("expected allowed, got %v", err)
	}
}

func TestReadOnlyRefusesEverything(t *testing.T) {
	g := New(ReadOnly, nil, "run1")
	r := repo("example-org", "widgets", "1")
	mustDeny(t, g.CheckCreate(r))
	mustDeny(t, g.Created(r))
	mustDeny(t, g.CheckWrite(r))
	mustDeny(t, g.CheckDelete(r))
	mustDeny(t, g.CheckPush("https://github.com/example-org/widgets.git"))
	var nilGuard *Guard
	mustDeny(t, nilGuard.CheckWrite(r))
	mustDeny(t, nilGuard.CheckPush("https://github.com/example-org/widgets.git"))
}

func TestWriteOnlyToCreatedResources(t *testing.T) {
	g := New(Write, nil, "run1")
	existing := repo("example-org", "widgets", "100")
	mustDeny(t, g.CheckWrite(existing)) // exists, not created by bilge-pump
	mustDeny(t, g.CheckPush("https://github.com/example-org/widgets.git"))

	fresh := repo("example-org", "widgets-restored", "200", "https://github.com/example-org/widgets-restored.git")
	mustAllow(t, g.CheckCreate(fresh))
	mustAllow(t, g.Created(fresh))
	mustAllow(t, g.CheckWrite(fresh))
	mustAllow(t, g.CheckWrite(repo("Example-Org", "WIDGETS-RESTORED", ""))) // by name, any case
	mustAllow(t, g.CheckPush("https://x-access-token:secret@github.com/example-org/widgets-restored"))
	mustAllow(t, g.CheckPush("git@github.com:example-org/widgets-restored.git"))
	mustAllow(t, g.CheckDelete(fresh))

	// Same name, different immutable ID: someone deleted and re-created it.
	mustDeny(t, g.CheckWrite(repo("example-org", "widgets-restored", "999")))
	mustDeny(t, g.CheckDelete(repo("example-org", "widgets-restored", "999")))
	// Unknown ID cannot be confirmed for deletion.
	mustDeny(t, g.CheckDelete(repo("example-org", "widgets-restored", "")))
}

func TestProtectionWinsOverOwnership(t *testing.T) {
	l := NewMemoryLedger()
	src := repo("example-org", "widgets", "100", "https://github.com/example-org/widgets.git")
	backup := NewCapture(l, "b1")
	mustAllow(t, backup.Protect(true, src))

	g := New(Write, l, "r1")
	mustDeny(t, g.CheckCreate(src))
	mustDeny(t, g.CheckCreate(repo("example-org", "widgets", ""))) // by name only
	// Even if something wrongly recorded the source as owned:
	mustAllow(t, l.Own(Entry{Resource: src, How: HowCreated}))
	mustDeny(t, g.CheckWrite(src))
	mustDeny(t, g.CheckDelete(src))
	mustDeny(t, g.CheckPush("ssh://git@github.com:22/Example-Org/widgets.git"))
	mustDeny(t, l.Adopt(src, "test"))
	// A renamed source stays protected by ID.
	mustDeny(t, g.CheckWrite(repo("example-org", "widgets-renamed", "100")))
}

func TestRunScopedProtection(t *testing.T) {
	g := New(Write, nil, "r1")
	src := repo("example-org", "widgets", "100")
	mustAllow(t, g.Protect(false, src))
	mustDeny(t, g.CheckCreate(src))
	if len(g.Ledger().Entries()) != 0 {
		t.Fatal("run-scoped protection must not be persisted")
	}
}

func TestContainment(t *testing.T) {
	l := NewMemoryLedger()
	g := New(Write, l, "r1")
	proj := Resource{Provider: "azuredevops", Host: "dev.azure.com", Kind: KindProject, Owner: "contoso", Name: "restore-test", ID: "p-1"}
	mustAllow(t, g.Created(proj))
	inProj := Resource{Provider: "azuredevops", Host: "dev.azure.com", Kind: KindRepo, Owner: "contoso/restore-test", Name: "anything"}
	mustAllow(t, g.CheckWrite(inProj))
	mustDeny(t, g.CheckDelete(inProj)) // containment never allows deleting
	other := Resource{Provider: "azuredevops", Host: "dev.azure.com", Kind: KindRepo, Owner: "contoso/production", Name: "anything"}
	mustDeny(t, g.CheckWrite(other))
	// A protected repo inside an owned project stays protected.
	mustAllow(t, g.Protect(false, inProj))
	mustDeny(t, g.CheckWrite(inProj))
}

func TestAdoptedNeverDeleted(t *testing.T) {
	l := NewMemoryLedger()
	org := Resource{Provider: "github", Host: "github.com", Kind: KindOrg, Owner: "example-sandbox", ID: "42"}
	mustAllow(t, l.Adopt(org, "dedicated restore target"))
	g := New(Write, l, "r1")
	mustAllow(t, g.CheckWrite(org))
	mustAllow(t, g.CheckWrite(repo("example-sandbox", "new-repo", "")))
	mustDeny(t, g.CheckDelete(org))
}

func TestClaimEmptyRemote(t *testing.T) {
	l := NewMemoryLedger()
	mustAllow(t, NewCapture(l, "b").ProtectURL("https://git.example.com/team/src.git"))
	g := New(Write, l, "r")
	mustDeny(t, g.ClaimEmptyRemote("https://git.example.com/team/src"))
	mustAllow(t, g.ClaimEmptyRemote("https://git.example.com/backups/src.git"))
	mustAllow(t, g.CheckPush("https://git.example.com/backups/src.git"))
}

// A remote known only by URL is checked against protection recorded by name:
// an empty repository inside a backed-up organization or project can be
// neither claimed nor pushed to.
func TestRemoteInsideProtectedContainer(t *testing.T) {
	l := NewMemoryLedger()
	mustAllow(t, l.Protect("b",
		Resource{Provider: "github", Host: "github.com", Kind: KindOrg, Owner: "example-org"},
		Resource{Provider: "azuredevops", Host: "dev.azure.com", Kind: KindProject, Owner: "example-ado", Name: "Platform"},
		Resource{Provider: "azuredevops", Host: "dev.azure.com", Kind: KindOrg, Owner: "example-whole"},
	))
	g := New(Write, l, "r")
	for _, u := range []string{
		"https://github.com/example-org/new-empty-repo.git",
		"git@github.com:Example-Org/new-empty-repo.git",
		"https://github.com/example-org/new-empty-repo.wiki.git",
		"https://dev.azure.com/example-ado/Platform/_git/new-repo",
		"https://example-ado@dev.azure.com/example-ado/platform/_git/new-repo",
		"git@ssh.dev.azure.com:v3/example-ado/Platform/new-repo",
		"https://example-ado.visualstudio.com/Platform/_git/new-repo",
		"https://dev.azure.com/example-whole/AnyProject/_git/any",
		"https://dev.azure.com/example-whole/_git/any",
	} {
		mustDeny(t, g.ClaimEmptyRemote(u))
		mustDeny(t, g.CheckPush(u))
	}
	for _, u := range []string{
		"https://github.com/example-sandbox/new-empty-repo.git",
		"https://dev.azure.com/example-ado/Sandbox/_git/new-repo",
		"https://git.example.com/team/sub/group/repo.git",
	} {
		mustAllow(t, g.ClaimEmptyRemote(u))
		mustAllow(t, g.CheckPush(u))
	}
}

func TestURLResources(t *testing.T) {
	for in, want := range map[string]string{
		"https://github.com/example-org/widgets.git":          "github|github.com|repo|example-org|widgets",
		"https://dev.azure.com/example-ado/Platform/_git/api": "azuredevops|dev.azure.com|repo|example-ado/platform|api",
		"https://dev.azure.com/example-ado/_git/Platform":     "azuredevops|dev.azure.com|repo|example-ado/platform|platform",
		"https://tfs.example.com/tfs/Default/Proj/_git/r":     "azuredevops|tfs.example.com|repo|default/proj|r",
		"https://git.example.com/a/b/c.git":                   "",
		"/srv/git/widgets.git":                                "",
		"https://dev.azure.com/_git/x":                        "",
	} {
		got := ""
		if rs := URLResources(in); len(rs) == 1 {
			got = rs[0].nameKey()
		}
		if got != want {
			t.Errorf("URLResources(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLedgerPersistsAcrossOpens(t *testing.T) {
	path := filepath.Join(t.TempDir(), "guard", "ledger.json")
	l1, err := OpenLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	src := repo("example-org", "widgets", "100")
	mustAllow(t, l1.Protect("b1", src))
	mustAllow(t, New(Write, l1, "r1").Created(repo("example-org", "restored", "7")))

	l2, err := OpenLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	g := New(Write, l2, "r2")
	mustDeny(t, g.CheckWrite(src))
	mustAllow(t, g.CheckWrite(repo("example-org", "restored", "7")))
	// Changes made through one handle are seen by the other.
	mustAllow(t, l2.Forget(repo("example-org", "restored", "7")))
	mustDeny(t, New(Write, l1, "r3").CheckWrite(repo("example-org", "restored", "7")))
}

func TestNormalizeURL(t *testing.T) {
	same := [][]string{
		{"https://github.com/Example-Org/Widgets.git", "git@github.com:example-org/widgets", "ssh://git@github.com/example-org/widgets.git/", "https://tok:x@github.com:443/example-org/widgets"},
		{"https://contoso@dev.azure.com/contoso/Proj%20One/_git/Repo", "git@ssh.dev.azure.com:v3/contoso/Proj%20One/Repo", "https://contoso.visualstudio.com/DefaultCollection/Proj%20One/_git/Repo"},
	}
	for _, group := range same {
		want := NormalizeURL(group[0])
		for _, u := range group[1:] {
			if got := NormalizeURL(u); got != want {
				t.Errorf("NormalizeURL(%q) = %q, want %q", u, got, want)
			}
		}
	}
	if NormalizeURL("https://github.com/example-org/widgets") == NormalizeURL("https://github.com/example-org/widgets-restored") {
		t.Fatal("different repos normalized equal")
	}
}

type recordingRT struct{ calls int }

func (r *recordingRT) RoundTrip(req *http.Request) (*http.Response, error) {
	r.calls++
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}")), Request: req}, nil
}

func classifyTest(req *http.Request) (Request, error) {
	c := Request{Mutating: IsMutatingMethod(req.Method)}
	parts := strings.Split(strings.Trim(req.URL.Path, "/"), "/")
	switch {
	case req.URL.Path == "/graphql":
		b, err := PeekBody(req, 1<<20)
		if err != nil {
			return c, err
		}
		c.Mutating = strings.Contains(string(b), "mutation")
		c.UseScope = true
	case len(parts) >= 3 && parts[0] == "repos":
		r := repo(parts[1], parts[2], "")
		c.Target = &r
	case len(parts) == 3 && parts[0] == "orgs" && parts[2] == "repos":
		c.Create = &Resource{Provider: "github", Host: "github.com", Kind: KindRepo, Owner: parts[1]}
	}
	return c, nil
}

func TestTransport(t *testing.T) {
	l := NewMemoryLedger()
	src := repo("example-org", "widgets", "")
	mustAllow(t, l.Protect("b", src))
	next := &recordingRT{}
	hc := &http.Client{Transport: Transport(next, classifyTest)}
	do := func(ctx context.Context, method, path, body string) error {
		req, _ := http.NewRequestWithContext(ctx, method, "https://api.github.com"+path, strings.NewReader(body))
		resp, err := hc.Do(req)
		if err == nil {
			resp.Body.Close()
		}
		return err
	}
	bg := context.Background()
	mustAllow(t, do(bg, http.MethodGet, "/repos/example-org/widgets", ""))
	mustDeny(t, do(bg, http.MethodPatch, "/repos/example-org/widgets", "{}")) // no guard
	ro := WithGuard(bg, New(ReadOnly, l, "b"))
	mustDeny(t, do(ro, http.MethodPost, "/repos/example-org/other/issues", "{}"))
	mustAllow(t, do(ro, http.MethodPost, "/graphql", `{"query":"query { viewer { login } }"}`))
	mustDeny(t, do(ro, http.MethodPost, "/graphql", `{"query":"mutation { addStar }"}`))

	g := New(Write, l, "r")
	w := WithGuard(bg, g)
	mustDeny(t, do(w, http.MethodPatch, "/repos/example-org/widgets", "{}"))   // source
	mustDeny(t, do(w, http.MethodPost, "/repos/example-org/other/issues", "")) // not owned
	mustAllow(t, do(w, http.MethodPost, "/orgs/example-org/repos", `{"name":"restored"}`))
	mustAllow(t, g.Created(repo("example-org", "restored", "5")))
	mustAllow(t, do(w, http.MethodPost, "/repos/example-org/restored/issues", "{}"))
	mustDeny(t, do(w, http.MethodPost, "/graphql", `{"query":"mutation { x }"}`)) // no scope
	scoped := WithScope(w, repo("example-org", "restored", ""))
	mustAllow(t, do(scoped, http.MethodPost, "/graphql", `{"query":"mutation { x }"}`))
	mustDeny(t, do(WithScope(w, src), http.MethodPost, "/graphql", `{"query":"mutation { x }"}`))
	// A request outside the declared scope is refused even if owned.
	mustAllow(t, g.Created(repo("example-org", "restored-2", "6")))
	mustDeny(t, do(scoped, http.MethodPost, "/repos/example-org/restored-2/issues", "{}"))
	// Unidentified mutating request.
	mustDeny(t, do(w, http.MethodDelete, "/user/keys/1", ""))

	before := next.calls
	_ = do(w, http.MethodDelete, "/repos/example-org/widgets", "")
	if next.calls != before {
		t.Fatal("refused request reached the network")
	}
}

type fakeGit struct {
	gitx.Engine
	pushed, mirrored []string
}

func (f *fakeGit) Push(_ context.Context, _, url string, _ gitx.PushOptions) error {
	f.pushed = append(f.pushed, url)
	return nil
}

func (f *fakeGit) Mirror(_ context.Context, url, _ string, _ gitx.MirrorOptions) error {
	f.mirrored = append(f.mirrored, url)
	return nil
}

func TestGitWrapper(t *testing.T) {
	l := NewMemoryLedger()
	f := &fakeGit{}
	e := Git(f)
	src := "https://github.com/example-org/widgets.git"
	bg := context.Background()

	mustDeny(t, e.Push(bg, "d", "https://github.com/example-org/new.git", gitx.PushOptions{}))
	capture := WithGuard(bg, NewCapture(l, "b"))
	mustAllow(t, e.Mirror(capture, src, "d", gitx.MirrorOptions{}))
	mustDeny(t, e.Push(capture, "d", "https://github.com/example-org/new.git", gitx.PushOptions{}))

	g := New(Write, l, "r")
	w := WithGuard(bg, g)
	mustDeny(t, e.Push(w, "d", "git@github.com:example-org/widgets.git", gitx.PushOptions{})) // fetched source
	mustDeny(t, e.Push(w, "d", "https://github.com/example-org/new.git", gitx.PushOptions{})) // not owned
	mustAllow(t, g.Created(repo("example-org", "new", "9", "https://github.com/example-org/new.git")))
	mustAllow(t, e.Push(w, "d", "https://github.com/example-org/new.git", gitx.PushOptions{}))
	// Fetching in a write run does not protect (drill verification).
	mustAllow(t, e.Mirror(w, "https://github.com/example-org/new.git", "d", gitx.MirrorOptions{}))
	mustAllow(t, e.Push(w, "d", "https://github.com/example-org/new.git", gitx.PushOptions{}))
	if len(f.pushed) != 2 {
		t.Fatalf("pushes reaching git = %v", f.pushed)
	}
}

func TestNothingAddedInsideProtectedContainers(t *testing.T) {
	l := NewMemoryLedger()
	// Backing up a repo protects it; its org is protected as a source scope.
	mustAllow(t, l.Protect("b", repo("example-org", "widgets", "1"),
		Resource{Provider: "github", Host: "github.com", Kind: KindOrg, Owner: "example-org"}))
	g := New(Write, l, "r")
	mustDeny(t, g.CheckCreate(repo("example-org", "widgets-restored", "")))
	mustDeny(t, l.Adopt(repo("example-org", "empty-one", ""), "x"))
	// A different (sandbox) org is fine.
	mustAllow(t, g.CheckCreate(repo("example-sandbox", "widgets-restored", "")))

	// Azure DevOps: a protected project protects its repos; a protected
	// organization protects its projects.
	ado := func(kind Kind, owner, name string) Resource {
		return Resource{Provider: "azuredevops", Host: "dev.azure.com", Kind: kind, Owner: owner, Name: name}
	}
	mustAllow(t, l.Protect("b", ado(KindProject, "contoso", "prod")))
	mustDeny(t, g.CheckCreate(ado(KindRepo, "contoso/prod", "new-repo")))
	mustAllow(t, g.CheckCreate(ado(KindProject, "contoso", "restore-test")))
	mustAllow(t, l.Protect("b", ado(KindOrg, "fabrikam", "")))
	mustDeny(t, g.CheckCreate(ado(KindProject, "fabrikam", "restore-test")))
	mustDeny(t, g.CheckCreate(ado(KindRepo, "fabrikam/any", "new-repo")))
}

func TestFromUnitAzureDevOpsProject(t *testing.T) {
	r := FromUnit(model.Unit{Type: model.UnitOrg, Provider: "azuredevops", Host: "dev.azure.com", Owner: "contoso/prod"})
	if r.Kind != KindProject || r.Owner != "contoso" || r.Name != "prod" {
		t.Fatalf("FromUnit(ADO project) = %+v", r)
	}
	r = FromUnit(model.Unit{Type: model.UnitOrg, Provider: "github", Host: "github.com", Owner: "example-org"})
	if r.Kind != KindOrg || r.Owner != "example-org" {
		t.Fatalf("FromUnit(GitHub org) = %+v", r)
	}
}

func TestOwnContained(t *testing.T) {
	l := NewMemoryLedger()
	g := New(Write, l, "r")
	proj := Resource{Provider: "azuredevops", Host: "dev.azure.com", Kind: KindProject, Owner: "contoso", Name: "restore-test", ID: "p"}
	mustAllow(t, g.Created(proj))
	r := Resource{Provider: "azuredevops", Host: "dev.azure.com", Kind: KindRepo, Owner: "contoso/restore-test", Name: "restore-test", ID: "r1",
		URLs: []string{"https://dev.azure.com/contoso/restore-test/_git/restore-test"}}
	mustDeny(t, g.CheckPush(r.URLs[0]))
	mustAllow(t, g.OwnContained(r))
	mustAllow(t, g.CheckPush(r.URLs[0]))
	mustDeny(t, g.CheckDelete(r)) // contained, not created
	// Not inside anything owned: refused.
	mustDeny(t, g.OwnContained(Resource{Provider: "azuredevops", Host: "dev.azure.com", Kind: KindRepo, Owner: "contoso/prod", Name: "x"}))
}

func TestTransportDeleteNeedsCreated(t *testing.T) {
	l := NewMemoryLedger()
	g := New(Write, l, "r")
	mustAllow(t, l.Adopt(repo("example-sandbox", "adopted", "3"), "x"))
	mustAllow(t, g.Created(repo("example-sandbox", "made", "4")))
	cls := func(name string) Classifier {
		return func(*http.Request) (Request, error) {
			r := repo("example-sandbox", name, "")
			return Request{Mutating: true, Target: &r, Delete: true}, nil
		}
	}
	ctx := WithGuard(context.Background(), g)
	req, _ := http.NewRequestWithContext(ctx, http.MethodDelete, "https://api.github.com/repos/example-sandbox/adopted", nil)
	mustDeny(t, Check(req, cls("adopted")))
	req2, _ := http.NewRequestWithContext(ctx, http.MethodDelete, "https://api.github.com/repos/example-sandbox/made", nil)
	// Created but the request carries no ID: deletion cannot be confirmed.
	mustDeny(t, Check(req2, cls("made")))
	// With a declared scope carrying the confirmed ID it is allowed; a
	// scope with another ID or naming another resource is not.
	scoped := func(r Resource) *http.Request {
		req, _ := http.NewRequestWithContext(WithScope(ctx, r), http.MethodDelete, "https://api.github.com/repos/example-sandbox/made", nil)
		return req
	}
	mustAllow(t, Check(scoped(repo("example-sandbox", "made", "4")), cls("made")))
	mustDeny(t, Check(scoped(repo("example-sandbox", "made", "99")), cls("made")))
	mustDeny(t, Check(scoped(repo("example-sandbox", "made", "4")), cls("adopted")))
	mustDeny(t, Check(scoped(repo("example-sandbox", "adopted", "3")), cls("adopted")))
}

// TestLedgerSeesRapidUpdates: another handle (process) must see every
// update, even when writes land within the file system's timestamp
// granularity.
func TestLedgerSeesRapidUpdates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.json")
	a, err := OpenLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	b, err := OpenLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 50 {
		r := repo("example-org", fmt.Sprintf("r%d", i), "")
		mustAllow(t, a.Protect("b", r))
		gb := New(Write, b, "x")
		mustDeny(t, gb.CheckCreate(r))
	}
}
