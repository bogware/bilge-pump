package github

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/crypto/nacl/box"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/guard"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
)

// seedSource registers the example-org/widgets repository on f.
func seedSource(t *testing.T, f *fakeGitHub) {
	t.Helper()
	var assetAuth atomic.Value
	assetAuth.Store("")
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assetAuth.Store(r.Header.Get("Authorization"))
		_, _ = io.WriteString(w, "BINARY-CONTENT")
	}))
	t.Cleanup(storage.Close)
	t.Cleanup(func() {
		if a := assetAuth.Load().(string); a != "" {
			t.Errorf("asset storage received credentials %q", a)
		}
	})

	base := "/repos/example-org/widgets"
	f.json(http.MethodGet, base, 200, repoJSON(f, "example-org", "widgets", map[string]any{"description": "Widgets", "homepage": "https://widgets.example.com"}))
	f.json(http.MethodGet, base+"/topics", 200, map[string]any{"names": []string{"go", "widgets"}})
	f.pages(base+"/labels",
		[]any{map[string]any{"name": "bug", "color": "d73a4a", "description": "Something is broken"}},
		[]any{map[string]any{"name": "enhancement", "color": "a2eeef"}},
	)
	f.list(base+"/milestones", map[string]any{"number": 3, "title": "v1.0", "state": "open", "description": "first"},
		map[string]any{"number": 5, "title": "v2.0", "state": "open"})
	f.list(base+"/issues",
		map[string]any{"number": 1, "title": "Crash on start", "body": "It crashes, cc @octo-user", "state": "closed", "state_reason": "completed",
			"user": map[string]any{"login": "octo-user"}, "labels": []any{map[string]any{"name": "bug"}}, "milestone": map[string]any{"number": 3},
			"created_at": "2024-02-01T10:00:00Z", "html_url": "https://github.example/example-org/widgets/issues/1", "comments": 1},
		map[string]any{"number": 2, "title": "PR as issue item", "pull_request": map[string]any{"url": "x"}, "user": map[string]any{"login": "octo-user"}},
		map[string]any{"number": 4, "title": "Second issue", "body": "Another one", "state": "open",
			"user": map[string]any{"login": "octo-user"}, "milestone": map[string]any{"number": 5},
			"created_at": "2024-02-03T10:00:00Z", "html_url": "https://github.example/example-org/widgets/issues/4", "comments": 1},
	)
	f.list(base+"/issues/comments", map[string]any{"id": 11, "body": "Confirmed", "user": map[string]any{"login": "hubot"},
		"issue_url": f.srv.URL + "/api/v3" + base + "/issues/1", "created_at": "2024-02-02T10:00:00Z"},
		map[string]any{"id": 12, "body": "Reply on the second issue", "user": map[string]any{"login": "hubot"},
			"issue_url": f.srv.URL + "/api/v3" + base + "/issues/4", "created_at": "2024-02-04T10:00:00Z"})
	f.list(base + "/issues/events")
	f.list(base + "/pulls")
	f.list(base + "/pulls/comments")
	f.list(base+"/releases", map[string]any{"id": 5, "tag_name": "v1.0.0", "name": "First", "body": "Notes", "draft": false,
		"author": map[string]any{"login": "octo-user"}, "created_at": "2024-03-01T00:00:00Z",
		"assets": []any{map[string]any{"id": 9, "name": "widget.tar.gz", "url": f.srv.URL + "/api/v3" + base + "/releases/assets/9"}}})
	f.handle(http.MethodGet, base+"/releases/assets/9", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") != "application/octet-stream" {
			t.Errorf("asset Accept %q", r.Header.Get("Accept"))
		}
		http.Redirect(w, r, storage.URL+"/bucket/asset?X-Amz-Signature=abc", http.StatusFound)
	})
	f.list(base+"/hooks", map[string]any{"id": 1, "name": "web", "active": true, "events": []string{"push"},
		"config": map[string]any{"url": "https://ci.example.com/hook", "content_type": "json", "secret": "********"}})
	f.json(http.MethodGet, base+"/actions/secrets", 200, map[string]any{"total_count": 1, "secrets": []any{map[string]any{"name": "DEPLOY_TOKEN", "created_at": "2024-01-01T00:00:00Z"}}})
	f.json(http.MethodGet, base+"/dependabot/secrets", 200, map[string]any{"total_count": 0, "secrets": []any{}})
	f.json(http.MethodGet, base+"/codespaces/secrets", 403, map[string]any{"message": "Resource not accessible by integration"})
	f.json(http.MethodGet, base+"/code-scanning/alerts", 403, map[string]any{"message": "Advanced Security must be enabled"})
	f.json(http.MethodGet, base+"/dependabot/alerts", 403, map[string]any{"message": "Dependabot alerts are disabled"})
	f.list(base+"/secret-scanning/alerts", map[string]any{"number": 1, "state": "open", "secret": "ghp_leaked", "secret_type": "github_personal_access_token"})
}

func readJSONL(t *testing.T, dir, name string) []map[string]any {
	t.Helper()
	fh, err := os.Open(filepath.Join(dir, model.WorkspaceMetadataDir, name+".jsonl"))
	if err != nil {
		t.Fatalf("stream %s: %v", name, err)
	}
	defer fh.Close()
	var out []map[string]any
	sc := bufio.NewScanner(fh)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		out = append(out, m)
	}
	return out
}

var roundTripKinds = model.NewArtifactSet(
	model.ArtifactSettings, model.ArtifactRepoTopics, model.ArtifactLabels, model.ArtifactIssues,
	model.ArtifactPullRequests, model.ArtifactReleases, model.ArtifactReleaseAssets,
	model.ArtifactWebhooks, model.ArtifactSecrets, model.ArtifactSecurity,
)

func exportWidgets(t *testing.T) string {
	t.Helper()
	f := newFakeGitHub(t)
	seedSource(t, f)
	p := newTestProvider(t, f, config.GitHubSource{Organizations: []string{"example-org"}}, nil)
	dir := t.TempDir()
	w, err := provider.NewWorkspaceWriter(dir)
	if err != nil {
		t.Fatal(err)
	}
	u := model.Unit{Type: model.UnitRepo, Provider: Kind, Source: "gh", Host: "127.0.0.1", Owner: "example-org", Name: "widgets",
		Repo: &model.RepoInfo{Extra: map[string]string{"hasDiscussions": "false"}}}
	if err := p.Export(context.Background(), u, roundTripKinds, w); err != nil {
		t.Fatal(err)
	}
	_, skipped, _ := w.Result()
	for _, s := range skipped {
		if s.Kind == model.ArtifactSecurity {
			t.Errorf("security should be partially captured (secret scanning), skipped: %s", s.Reason)
		}
	}
	return dir
}

func TestExportRepository(t *testing.T) {
	dir := exportWidgets(t)
	if l := readJSONL(t, dir, "labels"); len(l) != 2 {
		t.Errorf("labels across pages: %d", len(l))
	}
	issues := readJSONL(t, dir, "issues")
	if len(issues) != 2 || issues[0]["title"] != "Crash on start" {
		t.Errorf("issues (pull requests must be excluded): %v", issues)
	}
	if c := readJSONL(t, dir, "issue_comments"); len(c) != 2 || c[0]["issue_number"] != float64(1) || c[1]["issue_number"] != float64(4) {
		t.Errorf("issue comments: %v", c)
	}
	rels := readJSONL(t, dir, "releases")
	asset := rels[0]["assets"].([]any)[0].(map[string]any)
	p, _ := asset["bilge_pump_attachment"].(string)
	b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(p)))
	if err != nil || string(b) != "BINARY-CONTENT" {
		t.Errorf("asset %q: %v %q", p, err, b)
	}
	hooks := readJSONL(t, dir, "webhooks")
	cfg := hooks[0]["config"].(map[string]any)
	if cfg["secret"] != nil || cfg["bilge_pump_secret_redacted"] != true {
		t.Errorf("webhook secret not removed: %v", cfg)
	}
	secrets := readJSONL(t, dir, "secrets")
	if len(secrets) != 1 || secrets[0]["name"] != "DEPLOY_TOKEN" || secrets[0]["scope"] != "actions" {
		t.Errorf("secrets: %v", secrets)
	}
	alerts := readJSONL(t, dir, "secret_scanning_alerts")
	if len(alerts) != 1 || strings.Contains(marshalJSON(alerts), "ghp_leaked") {
		t.Errorf("secret scanning alert value must be redacted: %v", alerts)
	}
	var topics map[string]any
	raw, err := os.ReadFile(filepath.Join(dir, model.WorkspaceMetadataDir, "topics.json"))
	if err != nil || json.Unmarshal(raw, &topics) != nil || len(topics["names"].([]any)) != 2 {
		t.Errorf("topics: %s %v", raw, err)
	}
}

func marshalJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// target is a minimal stateful fake for restores into example-org/widgets-restore.
type target struct {
	f        *fakeGitHub
	pub      *[32]byte
	priv     *[32]byte
	issues   []map[string]any
	comments map[string][]string // issue number -> comment bodies
	secrets  map[string]string   // name -> encrypted value
}

func newTarget(t *testing.T) *target {
	t.Helper()
	pub, priv, err := box.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tg := &target{f: newFakeGitHub(t), pub: pub, priv: priv, secrets: map[string]string{}, comments: map[string][]string{}}
	f := tg.f
	base := "/repos/example-org/widgets-restore"
	f.json(http.MethodGet, base, 200, repoJSON(f, "example-org", "widgets-restore", nil))
	f.json(http.MethodPatch, base, 200, map[string]any{})
	f.json(http.MethodPut, base+"/topics", 200, map[string]any{})
	f.list(base + "/labels")
	f.json(http.MethodPost, base+"/labels", 201, map[string]any{})
	f.list(base + "/milestones")
	milestones := 0
	f.handle(http.MethodPost, base+"/milestones", func(w http.ResponseWriter, _ *http.Request) {
		milestones++
		writeJSON(w, 201, map[string]any{"number": milestones})
	})
	f.handle(http.MethodGet, base+"/issues", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, tg.issues) })
	f.list(base + "/branches")
	f.handle(http.MethodPost, base+"/issues", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		body["number"] = len(tg.issues) + 1
		tg.issues = append(tg.issues, body)
		writeJSON(w, 201, body)
	})
	for _, n := range []string{"1", "2"} {
		f.handle(http.MethodPost, base+"/issues/"+n+"/comments", func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			b, _ := body["body"].(string)
			tg.comments[n] = append(tg.comments[n], b)
			writeJSON(w, 201, map[string]any{"id": 1})
		})
		f.json(http.MethodPatch, base+"/issues/"+n, 200, map[string]any{})
	}
	f.json(http.MethodGet, base+"/actions/secrets/public-key", 200, map[string]any{"key_id": "k1", "key": base64.StdEncoding.EncodeToString(pub[:])})
	f.handle(http.MethodPut, base+"/actions/secrets/DEPLOY_TOKEN", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["key_id"] != "k1" {
			t.Errorf("key id %q", body["key_id"])
		}
		tg.secrets["DEPLOY_TOKEN"] = body["encrypted_value"]
		writeJSON(w, 201, nil)
	})
	f.list(base + "/releases")
	f.json(http.MethodPost, base+"/releases", 201, map[string]any{"id": 77})
	f.handle(http.MethodPost, "/api/uploads"+base+"/releases/77/assets", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.URL.Query().Get("name") != "widget.tar.gz" || string(b) != "BINARY-CONTENT" {
			t.Errorf("asset upload name=%q body=%q", r.URL.Query().Get("name"), b)
		}
		writeJSON(w, 201, map[string]any{"id": 1})
	})
	f.list(base + "/hooks")
	f.json(http.MethodPost, base+"/hooks", 201, map[string]any{"id": 1})
	return tg
}

func TestImportRoundTrip(t *testing.T) {
	dir := exportWidgets(t)
	tg := newTarget(t)
	p := newTestProvider(t, tg.f, config.GitHubSource{Organizations: []string{"example-org"}}, nil)
	l := guard.NewMemoryLedger()
	ctx := writeCtx(l)
	tu := createTarget(t, p, tg.f, ctx)
	src := model.Unit{Type: model.UnitRepo, Owner: "example-org", Name: "widgets"}
	rep, err := p.Import(ctx, tu, roundTripKinds, provider.NewWorkspaceReader(dir), provider.ImportOptions{Attribution: true, SourceUnit: src})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Created[model.ArtifactLabels] != 4 { // 2 labels + 2 milestones
		t.Errorf("labels created: %v (warnings %v)", rep.Created, rep.Warnings)
	}
	if rep.Created[model.ArtifactReleases] != 1 || rep.Created[model.ArtifactReleaseAssets] != 1 {
		t.Errorf("releases: %v (warnings %v)", rep.Created, rep.Warnings)
	}
	if len(tg.issues) != 2 {
		t.Fatalf("issues created: %v (warnings %v)", tg.issues, rep.Warnings)
	}
	// Each restored issue gets its own milestone and comments, not another's.
	if tg.issues[1]["milestone"] != float64(2) {
		t.Errorf("second milestone not mapped: %v", tg.issues[1]["milestone"])
	}
	if c := tg.comments["1"]; len(c) != 1 || !strings.Contains(c[0], "Confirmed") {
		t.Errorf("comments on issue 1: %q", c)
	}
	if c := tg.comments["2"]; len(c) != 1 || !strings.Contains(c[0], "Reply on the second issue") {
		t.Errorf("comments on issue 2: %q", c)
	}
	body := tg.issues[0]["body"].(string)
	if !strings.Contains(body, "Originally created by `@octo-user`") || !strings.Contains(body, "<!-- bilge-pump:source=https://github.example/example-org/widgets/issues/1 -->") {
		t.Errorf("issue body lacks attribution/marker: %q", body)
	}
	if strings.Contains(body, "cc @octo-user") {
		t.Errorf("mention not neutralized: %q", body)
	}
	if tg.issues[0]["milestone"] != float64(1) {
		t.Errorf("milestone not mapped: %v", tg.issues[0]["milestone"])
	}
	// Secret placeholder decrypts with the target's private key.
	enc, err := base64.StdEncoding.DecodeString(tg.secrets["DEPLOY_TOKEN"])
	if err != nil {
		t.Fatal(err)
	}
	plain, ok := box.OpenAnonymous(nil, enc, tg.pub, tg.priv)
	if !ok || string(plain) != model.SecretPlaceholder("DEPLOY_TOKEN") {
		t.Errorf("sealed box: ok=%v plain=%q", ok, plain)
	}
	if len(rep.PlaceholderSecrets) != 1 || !strings.HasSuffix(rep.PlaceholderSecrets[0], "DEPLOY_TOKEN") {
		t.Errorf("placeholder report: %v", rep.PlaceholderSecrets)
	}
	// Webhook recreated inactive with a placeholder secret.
	hooks := tg.f.callsMatching(http.MethodPost, "/repos/example-org/widgets-restore/hooks")
	var hook map[string]any
	if len(hooks) != 1 || json.Unmarshal(hooks[0].Body, &hook) != nil || hook["active"] != false {
		t.Fatalf("hook: %s", hooks)
	}
	if hook["config"].(map[string]any)["secret"] != model.SecretPlaceholder("WEBHOOK_SECRET") {
		t.Errorf("hook secret: %v", hook["config"])
	}
	if len(rep.ManualSteps) == 0 {
		t.Error("expected manual steps (webhook activation, security)")
	}

	// Re-running is idempotent for issues (marker detection).
	rep2, err := p.Import(ctx, tu, model.NewArtifactSet(model.ArtifactIssues), provider.NewWorkspaceReader(dir), provider.ImportOptions{Attribution: true, SourceUnit: src})
	if err != nil {
		t.Fatal(err)
	}
	if len(tg.issues) != 2 || rep2.Skipped[model.ArtifactIssues] != 2 {
		t.Errorf("rerun created duplicates: issues=%d report=%+v", len(tg.issues), rep2)
	}
}

func TestImportDryRunMakesNoChanges(t *testing.T) {
	dir := exportWidgets(t)
	tg := newTarget(t)
	p := newTestProvider(t, tg.f, config.GitHubSource{Organizations: []string{"example-org"}}, nil)
	tu := model.Unit{Type: model.UnitRepo, Owner: "example-org", Name: "widgets-restore"}
	// No guard on the context: a dry run only reads, and reports that a
	// real restore would be refused.
	rep, err := p.Import(context.Background(), tu, roundTripKinds, provider.NewWorkspaceReader(dir), provider.ImportOptions{DryRun: true, Attribution: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(rep.Warnings, "\n"), "would be refused") {
		t.Errorf("dry run should report the guard verdict: %v", rep.Warnings)
	}
	for _, c := range tg.f.allCalls() {
		if c.Method != http.MethodGet && c.Method != http.MethodHead {
			t.Errorf("dry run sent %s %s", c.Method, c.Path)
		}
	}
	if rep.Created[model.ArtifactLabels] == 0 || rep.Created[model.ArtifactIssues] == 0 {
		t.Errorf("dry run should still count planned work: %+v", rep.Created)
	}
}

// A dry run against a repository a real restore would create first reads
// it as empty: no requests for it, no not-found warnings, full counts.
func TestImportDryRunMissingTarget(t *testing.T) {
	dir := exportWidgets(t)
	tg := newTarget(t)
	p := newTestProvider(t, tg.f, config.GitHubSource{Organizations: []string{"example-org"}}, nil)
	tu := model.Unit{Type: model.UnitRepo, Owner: "example-org", Name: "not-created-yet"}
	rep, err := p.Import(context.Background(), tu, roundTripKinds, provider.NewWorkspaceReader(dir), provider.ImportOptions{DryRun: true, Attribution: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range rep.Warnings {
		if strings.Contains(w, "404") || strings.Contains(w, "Not Found") {
			t.Errorf("not-found warning for a target that does not exist yet: %s", w)
		}
	}
	for _, c := range tg.f.allCalls() {
		if strings.Contains(c.Path, "/repos/example-org/not-created-yet/") {
			t.Errorf("dry run queried the missing target: %s %s", c.Method, c.Path)
		}
	}
	if rep.Created[model.ArtifactLabels] == 0 || rep.Created[model.ArtifactIssues] == 0 || rep.Created[model.ArtifactReleases] == 0 {
		t.Errorf("dry run should count planned work: %+v (skipped %+v)", rep.Created, rep.Skipped)
	}
}

func TestSealSecret(t *testing.T) {
	pub, priv, _ := box.GenerateKey(rand.Reader)
	enc, err := sealSecret(base64.StdEncoding.EncodeToString(pub[:]), "value")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := base64.StdEncoding.DecodeString(enc)
	if out, ok := box.OpenAnonymous(nil, raw, pub, priv); !ok || string(out) != "value" {
		t.Fatal("round trip failed")
	}
	if _, err := sealSecret("c2hvcnQ=", "x"); err == nil {
		t.Fatal("short key accepted")
	}
}
