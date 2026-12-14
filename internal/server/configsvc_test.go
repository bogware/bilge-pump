package server

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/bogware/bilge-pump/internal/server/auth"
)

// Inline secrets used by the masking tests (not real credentials).
const (
	inlineHMAC     = "hmac-inline-value-4711"
	inlineURLPass  = "url-inline-pass-4712"
	inlineBootPass = "boot-inline-pass-4713"
)

// addInlineSecrets stores a configuration version with inline secrets and
// returns an admin client.
func addInlineSecrets(t *testing.T, h *harness) *client {
	t.Helper()
	admin := h.client()
	admin.bearer = h.token(auth.RoleAdmin)
	tree, err := yamlTree(h.s.current().raw)
	if err != nil {
		t.Fatal(err)
	}
	doc := tree.(map[string]any)
	doc["sources"] = append(doc["sources"].([]any), map[string]any{
		"name": "mirror", "type": "plaingit",
		"plaingit": map[string]any{"repositories": []any{map[string]any{
			"url": "https://example-user:" + inlineURLPass + "@git.example.com/example-org/widgets.git",
		}}},
	})
	doc["notifications"] = []any{map[string]any{
		"name": "hook", "type": "webhook",
		"webhook": map[string]any{
			"url":     "https://hooks.example.com/bilge-pump",
			"secret":  "plain:" + inlineHMAC,
			"headers": map[string]any{"X-Ref": "env:BILGE_PUMP_TEST_HEADER"},
		},
	}}
	srv, _ := doc["server"].(map[string]any)
	if srv == nil {
		srv = map[string]any{}
		doc["server"] = srv
	}
	srv["auth"] = map[string]any{"local": map[string]any{"bootstrapAdminPassword": "plain:" + inlineBootPass}}
	b, _ := json.Marshal(doc)
	y, err := yaml.JSONToYAML(b)
	if err != nil {
		t.Fatal(err)
	}
	expect(t, admin.do("PUT", "/api/v1/config", map[string]any{"yaml": string(y)}, ""), 200)
	for _, s := range []string{inlineHMAC, inlineURLPass, inlineBootPass} {
		if !strings.Contains(h.s.current().raw, s) {
			t.Fatalf("test setup: %q not stored", s)
		}
	}
	return admin
}

func assertNoInlineSecrets(t *testing.T, what, body string) {
	t.Helper()
	for _, s := range []string{inlineHMAC, inlineURLPass, inlineBootPass} {
		if strings.Contains(body, s) {
			t.Errorf("%s reveals %q:\n%s", what, s, body)
		}
	}
}

func TestConfigMasksInlineSecretsForEveryRole(t *testing.T) {
	h := newHarness(t, "database")
	addInlineSecrets(t, h)
	viewer := h.client()
	viewer.bearer = h.token(auth.RoleViewer)
	for _, path := range []string{
		"/api/v1/config",
		"/api/v1/config?format=yaml",
		"/api/v1/sources",
		"/api/v1/sources/mirror",
		"/api/v1/notifications",
		"/api/v1/notifications/hook",
		"/api/v1/config/versions/2",
		"/api/v1/config/diff?from=1&to=2",
	} {
		rec := viewer.do("GET", path, nil, "")
		expect(t, rec, 200)
		assertNoInlineSecrets(t, path, rec.Body.String())
	}
	// References are not secrets and stay visible.
	if body := viewer.do("GET", "/api/v1/notifications/hook", nil, "").Body.String(); !strings.Contains(body, "env:BILGE_PUMP_TEST_HEADER") || !strings.Contains(body, "plain:[REDACTED]") {
		t.Errorf("notification view: %s", body)
	}

	// The console shows the same masked view.
	h.user("example-viewer", auth.RoleViewer)
	c := h.client()
	c.login("example-viewer")
	for _, path := range []string{"/config", "/config/versions/2", "/config/diff?from=1&to=2"} {
		rec := c.do("GET", path, nil, "")
		expect(t, rec, 200)
		assertNoInlineSecrets(t, "console "+path, rec.Body.String())
	}
}

func TestConfigMaskedValuesRoundTrip(t *testing.T) {
	h := newHarness(t, "database")
	admin := addInlineSecrets(t, h)

	// The whole document, edited and posted back with its masks.
	view := decode[configView](t, admin.do("GET", "/api/v1/config", nil, ""))
	assertNoInlineSecrets(t, "config view", view.YAML)
	edited := strings.Replace(view.YAML, "0 2 * * *", "0 3 * * *", 1)
	if edited == view.YAML {
		t.Fatalf("test setup: cron not found in\n%s", view.YAML)
	}
	expect(t, admin.do("PUT", "/api/v1/config", map[string]any{"yaml": edited}, ""), 200)
	raw := h.s.current().raw
	for _, s := range []string{inlineHMAC, inlineURLPass, inlineBootPass, "0 3 * * *"} {
		if !strings.Contains(raw, s) {
			t.Fatalf("saved document lost %q:\n%s", s, raw)
		}
	}
	if strings.Contains(raw, "[REDACTED]") {
		t.Fatalf("mask stored:\n%s", raw)
	}

	// A section item, read and written back.
	item := decode[map[string]any](t, admin.do("GET", "/api/v1/notifications/hook", nil, ""))
	expect(t, admin.do("PUT", "/api/v1/notifications/hook", item, ""), 200)
	if !strings.Contains(h.s.current().raw, inlineHMAC) {
		t.Fatal("section round trip replaced the secret with the mask")
	}

	// A masked credential cannot be moved to another host.
	moved := strings.Replace(view.YAML, "git.example.com", "evil.example.net", 1)
	rec := admin.do("PUT", "/api/v1/config", map[string]any{"yaml": moved}, "")
	expect(t, rec, 422)
	if !strings.Contains(rec.Body.String(), "masked placeholder") {
		t.Fatalf("error: %s", rec.Body)
	}
	// Nor can a mask be given to a new entry.
	item["name"] = "hook2"
	expect(t, admin.do("PUT", "/api/v1/notifications/hook2", item, ""), 422)

	// The console editor round-trips too.
	h.user("example-admin", auth.RoleAdmin)
	c := h.client()
	c.login("example-admin")
	view = decode[configView](t, admin.do("GET", "/api/v1/config", nil, ""))
	rec = c.do("POST", "/config", url.Values{"yaml": {view.YAML}, "comment": {"no change"}}, "")
	expect(t, rec, 303)
	if !strings.Contains(h.s.current().raw, inlineURLPass) {
		t.Fatal("console save replaced the secret with the mask")
	}
}

func TestConfigValidationNeverExpandsEnv(t *testing.T) {
	const leaky = "leaky-env-value-4714"
	t.Setenv("BILGE_PUMP_TEST_LEAKY", leaky)
	h := newHarness(t, "database")
	operator := h.client()
	operator.bearer = h.token(auth.RoleOperator)
	admin := h.client()
	admin.bearer = h.token(auth.RoleAdmin)
	doc := "version: 1\nsources:\n  - name: x\n    type: \"${BILGE_PUMP_TEST_LEAKY}\"\n"

	rec := operator.do("POST", "/api/v1/config/validate", map[string]any{"yaml": doc}, "")
	expect(t, rec, 200)
	if strings.Contains(rec.Body.String(), leaky) || !strings.Contains(rec.Body.String(), `"valid":false`) {
		t.Fatalf("validate: %s", rec.Body)
	}
	// Whether a variable is set is not revealed either.
	rec = operator.do("POST", "/api/v1/config/validate", map[string]any{"yaml": "version: 1\nworkspace:\n  tempDir: ${BILGE_PUMP_TEST_SURELY_UNSET}\n"}, "")
	if strings.Contains(rec.Body.String(), "BILGE_PUMP_TEST_SURELY_UNSET") {
		t.Fatalf("validate reveals unset variables: %s", rec.Body)
	}

	// Saving does not echo expanded values.
	rec = admin.do("PUT", "/api/v1/config", map[string]any{"yaml": doc}, "")
	expect(t, rec, 422)
	if strings.Contains(rec.Body.String(), leaky) {
		t.Fatalf("save echoes the environment: %s", rec.Body)
	}
	// A document that is only invalid once expanded gets a generic error.
	t.Setenv("BILGE_PUMP_TEST_LEAKY", leaky+"(")
	rec = admin.do("PUT", "/api/v1/config", map[string]any{"yaml": "version: 1\nsources:\n  - name: x\n    type: github\n    github:\n      auth: {method: token, token: env:BILGE_PUMP_TEST_UNSET_TOKEN}\n      organizations: [example-org]\n    scope:\n      includeRegex: [\"${BILGE_PUMP_TEST_LEAKY}\"]\n"}, "")
	expect(t, rec, 422)
	if strings.Contains(rec.Body.String(), leaky) || !strings.Contains(rec.Body.String(), "once environment variables are expanded") {
		t.Fatalf("save: %s", rec.Body)
	}
}
