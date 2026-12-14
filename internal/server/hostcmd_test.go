package server

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/server/auth"
	"github.com/bogware/bilge-pump/internal/server/store"
)

func TestConfigAPICannotChangeHostCommands(t *testing.T) {
	h := newHarness(t, "database", func(cfg *config.Config) {
		cfg.Git.Binary = "/opt/example/bin/git"
	})
	admin := h.client()
	admin.bearer = h.token(auth.RoleAdmin)
	base, err := yamlTree(h.s.current().raw)
	if err != nil {
		t.Fatal(err)
	}
	put := func(edit func(doc map[string]any)) (int, string) {
		t.Helper()
		b, _ := json.Marshal(base)
		var doc map[string]any
		_ = json.Unmarshal(b, &doc)
		edit(doc)
		b, _ = json.Marshal(doc)
		y, err := yaml.JSONToYAML(b)
		if err != nil {
			t.Fatal(err)
		}
		rec := admin.do("PUT", "/api/v1/config", map[string]any{"yaml": string(y)}, "")
		return rec.Code, rec.Body.String()
	}
	git := func(doc map[string]any) map[string]any {
		g, _ := doc["git"].(map[string]any)
		if g == nil {
			g = map[string]any{}
			doc["git"] = g
		}
		return g
	}
	rclone := func(r map[string]any) func(doc map[string]any) {
		return func(doc map[string]any) {
			doc["destinations"] = append(doc["destinations"].([]any), map[string]any{
				"name": "offsite", "format": "bundle", "encryption": map[string]any{"mode": "none"},
				"storage": map[string]any{"type": "rclone", "rclone": r},
			})
		}
	}
	for name, tc := range map[string]struct {
		edit func(doc map[string]any)
		path string
	}{
		"git binary":    {func(d map[string]any) { git(d)["binary"] = "/tmp/evil" }, "git.binary"},
		"ssh command":   {func(d map[string]any) { git(d)["sshCommand"] = "sh -c 'id'" }, "git.sshCommand"},
		"extra config":  {func(d map[string]any) { git(d)["extraConfig"] = map[string]any{"core.fsmonitor": "id"} }, "git.extraConfig"},
		"rclone binary": {rclone(map[string]any{"remote": "offsite:bilge-pump", "binary": "/tmp/evil"}), "destinations[offsite].storage.rclone.binary"},
		"rclone args":   {rclone(map[string]any{"remote": "offsite:bilge-pump", "extraArgs": []any{"--password-command=id"}}), "destinations[offsite].storage.rclone.extraArgs"},
		"rclone config": {rclone(map[string]any{"remote": "offsite:bilge-pump", "configFile": "/tmp/evil.conf"}), "destinations[offsite].storage.rclone.configFile"},
		"rclone conn":   {rclone(map[string]any{"remote": ":sftp,host=sftp.example.com,ssh='id':bilge-pump"}), "destinations[offsite].storage.rclone.remote"},
		"rclone flag":   {rclone(map[string]any{"remote": "--password-command=id:x"}), "destinations[offsite].storage.rclone.remote"},
	} {
		t.Run(name, func(t *testing.T) {
			code, body := put(tc.edit)
			if code != 422 || !strings.Contains(body, tc.path) || !strings.Contains(body, "bootstrap configuration file") {
				t.Fatalf("%d %s", code, body)
			}
		})
	}

	// Values from the bootstrap file, and the defaults, are accepted.
	if code, body := put(func(map[string]any) {}); code != 200 {
		t.Fatalf("unchanged: %d %s", code, body)
	}
	if code, body := put(rclone(map[string]any{"remote": "offsite:bilge-pump"})); code != 200 {
		t.Fatalf("plain rclone destination: %d %s", code, body)
	}

	// A stored version that sets them cannot be activated either.
	v := &store.ConfigVersion{YAML: h.s.current().raw + "\n# appended\n", Author: "test"}
	v.YAML = strings.Replace(v.YAML, "binary: /opt/example/bin/git", "binary: /tmp/evil", 1)
	if !strings.Contains(v.YAML, "/tmp/evil") {
		t.Fatalf("test setup: git.binary not found in\n%s", v.YAML)
	}
	if err := h.st.SaveConfigVersion(context.Background(), v, false); err != nil {
		t.Fatal(err)
	}
	rec := admin.do("POST", "/api/v1/config/versions/"+strconv.FormatInt(v.ID, 10)+"/activate", nil, "")
	expect(t, rec, 422)
	if !strings.Contains(rec.Body.String(), "git.binary") {
		t.Fatalf("activate: %s", rec.Body)
	}

	// Nor is it used at startup when it is already active (stored by an
	// older release): the bootstrap configuration is used instead.
	if err := h.st.ActivateConfig(context.Background(), v.ID); err != nil {
		t.Fatal(err)
	}
	if err := h.s.loadInitialConfig(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := h.s.current().cfg.Git.Binary; got != "/opt/example/bin/git" {
		t.Fatalf("git.binary at startup = %q", got)
	}
}
