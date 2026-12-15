package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/engine"
	"github.com/bogware/bilge-pump/internal/guard"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
)

// fakeEngine records requests and returns canned results.
type fakeEngine struct {
	cfg        *config.Config
	backupRes  *engine.RunResult
	backupReq  engine.BackupRequest
	restoreReq engine.RestoreRequest
	snaps      []model.SnapshotInfo
	forgotten  []string
	err        error
}

func (f *fakeEngine) Config() *config.Config { return f.cfg }
func (f *fakeEngine) Close() error           { return nil }
func (f *fakeEngine) Discover(context.Context, string, []string) ([]model.Unit, error) {
	return []model.Unit{{Type: model.UnitRepo, Provider: "plaingit", Source: "git", Host: "git.example.com", Owner: "example-org", Name: "widgets", Repo: &model.RepoInfo{Visibility: "private", SizeKB: 2048}}}, f.err
}
func (f *fakeEngine) Backup(_ context.Context, req engine.BackupRequest) (*engine.RunResult, error) {
	f.backupReq = req
	return f.backupRes, f.err
}
func (f *fakeEngine) Snapshots(_ context.Context, dest string, _ model.SnapshotFilter) ([]model.SnapshotInfo, error) {
	return f.snaps, f.err
}
func (f *fakeEngine) Snapshot(_ context.Context, _, id string) (model.SnapshotInfo, error) {
	for _, s := range f.snaps {
		if s.ID == id {
			return s, nil
		}
	}
	return model.SnapshotInfo{}, errors.New("snapshot not found")
}
func (f *fakeEngine) Forget(_ context.Context, _, id string) error {
	f.forgotten = append(f.forgotten, id)
	return f.err
}
func (f *fakeEngine) SetLegalHold(context.Context, string, string, bool) error { return f.err }
func (f *fakeEngine) Prune(_ context.Context, req engine.PruneRequest) ([]engine.PruneResult, error) {
	return []engine.PruneResult{{Destination: "local", DryRun: req.DryRun}}, f.err
}
func (f *fakeEngine) Restore(_ context.Context, req engine.RestoreRequest) (*engine.RestoreResult, error) {
	f.restoreReq = req
	return &engine.RestoreResult{RunID: "r1", Status: engine.StatusSuccess, Target: req.Target,
		Import: &provider.ImportReport{Created: map[model.ArtifactKind]int{model.ArtifactIssues: 3}, PlaceholderSecrets: []string{"repo: DEPLOY_KEY"}}}, f.err
}
func (f *fakeEngine) RestoreFile(_ context.Context, _, _, _, _ string, w io.Writer) error {
	_, err := w.Write([]byte("file-content"))
	return err
}
func (f *fakeEngine) Verify(context.Context, engine.VerifyRequest) ([]engine.VerifyResult, error) {
	return []engine.VerifyResult{{Destination: "local", Status: engine.StatusSuccess}}, f.err
}
func (f *fakeEngine) Drill(context.Context, engine.DrillRequest) (*engine.DrillResult, error) {
	return &engine.DrillResult{RunID: "d1", Status: engine.StatusSuccess}, f.err
}
func (f *fakeEngine) Doctor(context.Context) *engine.DoctorReport {
	return &engine.DoctorReport{Version: "test", Checks: []engine.DoctorCheck{{Category: "tooling", Name: "git", Status: engine.CheckOK}}}
}
func (f *fakeEngine) CheckSource(context.Context, string) (provider.CheckResult, error) {
	return provider.CheckResult{Identity: "octo-user"}, f.err
}
func (f *fakeEngine) CheckDestination(context.Context, string) error { return f.err }
func (f *fakeEngine) KeyringStatus(_ context.Context, d string) (*engine.KeyringStatus, error) {
	return &engine.KeyringStatus{Destination: d}, f.err
}
func (f *fakeEngine) RotateKey(context.Context, string) error { return f.err }
func (f *fakeEngine) GuardEntries() []guard.Entry             { return nil }
func (f *fakeEngine) GuardAdopt(spec, _ string) (guard.Resource, error) {
	return guard.ParseSpec(spec)
}
func (f *fakeEngine) GuardForget(spec string) (guard.Resource, error) { return guard.ParseSpec(spec) }
func (f *fakeEngine) GuardProtect(spec string) (guard.Resource, error) {
	return guard.ParseSpec(spec)
}

func (f *fakeEngine) ExportIdentities(context.Context, string) (string, error) {
	return "AGE-SECRET-KEY-1EXAMPLE\n", f.err
}

func testConfig(t *testing.T, policies ...string) string {
	t.Helper()
	dir := t.TempDir()
	if len(policies) == 0 {
		policies = []string{"nightly"}
	}
	cfg := map[string]any{
		"version":   1,
		"workspace": map[string]any{"cacheDir": filepath.ToSlash(filepath.Join(dir, "cache"))},
		"sources": []any{map[string]any{"name": "git", "type": "plaingit", "plaingit": map[string]any{
			"repositories": []any{map[string]any{"url": "https://git.example.com/example-org/widgets.git"}},
		}}},
		"destinations": []any{map[string]any{"name": "local", "format": "bundle", "storage": map[string]any{
			"type": "filesystem", "filesystem": map[string]any{"path": filepath.ToSlash(filepath.Join(dir, "backups"))},
		}, "encryption": map[string]any{"mode": "none"}}},
	}
	var pols []any
	for _, p := range policies {
		pols = append(pols, map[string]any{"name": p, "sources": []string{"git"}, "destinations": []string{"local"}})
	}
	cfg["policies"] = pols
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "bilge-pump.json")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func run(t *testing.T, fe *fakeEngine, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	hooks := Hooks{NewEngine: func(_ context.Context, o engine.Options) (EngineAPI, error) {
		if fe == nil {
			return nil, errors.New("no engine in this test")
		}
		fe.cfg = o.Config
		return fe, nil
	}}
	code := ExecuteArgs(context.Background(), args, IO{In: strings.NewReader(""), Out: &out, Err: &errb}, hooks)
	return code, out.String(), errb.String()
}

func TestVersion(t *testing.T) {
	code, out, _ := run(t, nil, "version")
	if code != 0 || !strings.HasPrefix(out, "bilge-pump ") {
		t.Fatalf("code=%d out=%q", code, out)
	}
	code, out, _ = run(t, nil, "version", "--json")
	var v map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &v) != nil || v["version"] == nil {
		t.Fatalf("json version: code=%d out=%q", code, out)
	}
}

func TestHelpForEveryCommand(t *testing.T) {
	a := &app{hooks: Hooks{}.withDefaults(), io: IO{In: strings.NewReader(""), Out: io.Discard, Err: io.Discard}}
	root := a.rootCmd()
	var walk func(c *cobra.Command, path []string)
	walk = func(c *cobra.Command, path []string) {
		for _, sub := range c.Commands() {
			if sub.Hidden {
				continue
			}
			p := append(append([]string{}, path...), sub.Name())
			code, out, errOut := run(t, nil, append(p, "--help")...)
			if code != 0 || !strings.Contains(out, "Usage:") {
				t.Errorf("%v --help: code=%d out=%q err=%q", p, code, out, errOut)
			}
			walk(sub, p)
		}
	}
	walk(root, nil)
}

func TestUsageErrors(t *testing.T) {
	for _, args := range [][]string{
		{"no-such-command"},
		{"backup", "--no-such-flag"},
		{"version", "--output", "yaml"},
		{"snapshots", "show"},
		{"restore", "--log-level", "loud"},
	} {
		if code, _, errOut := run(t, nil, args...); code != ExitUsage {
			t.Errorf("%v: code=%d want %d (stderr %q)", args, code, ExitUsage, errOut)
		}
	}
}

func TestBackupExitCodes(t *testing.T) {
	cfg := testConfig(t)
	cases := map[engine.Status]int{engine.StatusSuccess: 0, engine.StatusPartial: ExitPartial, engine.StatusSkipped: ExitSkipped, engine.StatusFailed: ExitFailure}
	for st, want := range cases {
		fe := &fakeEngine{backupRes: &engine.RunResult{RunID: "run1", Policy: "nightly", Status: st, StartedAt: time.Now(), FinishedAt: time.Now(),
			Units: []engine.UnitResult{{UnitKey: "plaingit/git.example.com/example-org/repo/widgets", Status: engine.StatusSuccess, Snapshots: map[string]string{"local": "s1"}}}}}
		code, out, errOut := run(t, fe, "-c", cfg, "backup", "--tag", "reason=test", "--unit", "example-org/*", "--shard", "2/4")
		if code != want {
			t.Errorf("status %s: code=%d want %d (out %q err %q)", st, code, want, out, errOut)
		}
		if fe.backupReq.Policy != "nightly" || fe.backupReq.Tags["reason"] != "test" || fe.backupReq.Trigger != engine.TriggerManual || fe.backupReq.Units[0] != "example-org/*" || fe.backupReq.Shard != "2/4" {
			t.Errorf("request not mapped: %+v", fe.backupReq)
		}
		if !strings.Contains(out, "example-org/widgets") {
			t.Errorf("unit table missing: %q", out)
		}
	}
}

func TestBackupJSON(t *testing.T) {
	cfg := testConfig(t)
	fe := &fakeEngine{backupRes: &engine.RunResult{RunID: "run1", Status: engine.StatusSuccess}}
	code, out, _ := run(t, fe, "-c", cfg, "-o", "json", "backup")
	var res engine.RunResult
	if code != 0 || json.Unmarshal([]byte(out), &res) != nil || res.RunID != "run1" {
		t.Fatalf("code=%d out=%q", code, out)
	}
}

func TestPolicyRequiredWhenAmbiguous(t *testing.T) {
	cfg := testConfig(t, "a", "b")
	code, _, errOut := run(t, &fakeEngine{}, "-c", cfg, "backup")
	if code != ExitUsage || !strings.Contains(errOut, "--policy") {
		t.Fatalf("code=%d err=%q", code, errOut)
	}
}

func TestBadTag(t *testing.T) {
	cfg := testConfig(t)
	if code, _, _ := run(t, &fakeEngine{}, "-c", cfg, "backup", "--tag", "novalue"); code != ExitUsage {
		t.Fatalf("code=%d", code)
	}
}

func TestRestoreCommand(t *testing.T) {
	cfg := testConfig(t)
	fe := &fakeEngine{}
	code, out, errOut := run(t, fe, "-c", cfg, "restore", "--unit", "plaingit/git.example.com/example-org/repo/widgets", "--at", "2d ago", "--to", "local:./out", "--bare", "--kinds", "git,lfs")
	if code != 0 {
		t.Fatalf("code=%d out=%q err=%q", code, out, errOut)
	}
	r := fe.restoreReq
	if r.Destination != "local" || r.Target.Type != engine.TargetLocal || !r.Target.Bare || r.At.IsZero() || len(r.Kinds) != 2 {
		t.Fatalf("bad request: %+v", r)
	}
	if !strings.Contains(out, "DEPLOY_KEY") {
		t.Errorf("placeholder secrets not rendered: %q", out)
	}
	// Provider restores require confirmation when not interactive.
	code, _, errOut = run(t, fe, "-c", cfg, "restore", "--snapshot", "s1", "--to", "provider:git/example-org/widgets")
	if code != ExitUsage || !strings.Contains(errOut, "--yes") {
		t.Fatalf("provider restore without --yes: code=%d err=%q", code, errOut)
	}
}

func TestRestoreFile(t *testing.T) {
	cfg := testConfig(t)
	code, out, _ := run(t, &fakeEngine{}, "-c", cfg, "restore", "file", "--snapshot", "s1", "--ref", "main", "--path", "go.mod")
	if code != 0 || out != "file-content" {
		t.Fatalf("code=%d out=%q", code, out)
	}
	dst := filepath.Join(t.TempDir(), "go.mod")
	if code, _, _ := run(t, &fakeEngine{}, "-c", cfg, "restore", "file", "--snapshot", "s1", "--ref", "main", "--path", "go.mod", "-O", dst); code != 0 {
		t.Fatalf("code=%d", code)
	}
	if b, _ := os.ReadFile(dst); string(b) != "file-content" {
		t.Fatalf("file content %q", b)
	}
	// Refuses to overwrite.
	if code, _, _ := run(t, &fakeEngine{}, "-c", cfg, "restore", "file", "--snapshot", "s1", "--ref", "main", "--path", "go.mod", "-O", dst); code != ExitFailure {
		t.Fatalf("overwrite: code=%d", code)
	}
}

func TestSnapshotsCommands(t *testing.T) {
	cfg := testConfig(t)
	fe := &fakeEngine{snaps: []model.SnapshotInfo{{ID: "20260101T000000Z-abcd1234", UnitKey: "plaingit/git.example.com/example-org/repo/widgets", Time: time.Now(), Size: 4096, LegalHold: true}}}
	code, out, _ := run(t, fe, "-c", cfg, "snapshots", "list")
	if code != 0 || !strings.Contains(out, "20260101T000000Z-abcd1234") || !strings.Contains(out, "hold") {
		t.Fatalf("list: code=%d out=%q", code, out)
	}
	code, out, _ = run(t, fe, "-c", cfg, "snapshots", "show", "20260101T000000Z-abcd1234")
	if code != 0 || !strings.Contains(out, "example-org") {
		t.Fatalf("show: code=%d out=%q", code, out)
	}
	if code, _, _ = run(t, fe, "-c", cfg, "snapshots", "forget", "x"); code != ExitUsage {
		t.Fatalf("forget without --yes should need confirmation, code=%d", code)
	}
	if code, _, _ = run(t, fe, "-c", cfg, "-y", "snapshots", "forget", "x", "y"); code != 0 || len(fe.forgotten) != 2 {
		t.Fatalf("forget: code=%d forgotten=%v", code, fe.forgotten)
	}
}

func TestOtherCommands(t *testing.T) {
	cfg := testConfig(t)
	for _, args := range [][]string{
		{"discover"}, {"verify"}, {"drill"}, {"doctor"}, {"prune", "--dry-run"},
		{"sources", "list"}, {"sources", "check"}, {"destinations", "list"}, {"destinations", "check"},
		{"destinations", "init", "local"}, {"keys", "status"}, {"-y", "keys", "rotate"},
		{"config", "validate"}, {"config", "show"}, {"config", "show", "--resolved=false"},
		{"config", "export", "--format", "toml"},
	} {
		code, out, errOut := run(t, &fakeEngine{}, append([]string{"-c", cfg}, args...)...)
		if code != 0 {
			t.Errorf("%v: code=%d out=%q err=%q", args, code, out, errOut)
		}
	}
	// JSON output is valid JSON for data commands.
	for _, args := range [][]string{{"discover"}, {"verify"}, {"doctor"}, {"sources", "list"}, {"config", "validate"}} {
		code, out, _ := run(t, &fakeEngine{}, append([]string{"-c", cfg, "-o", "json"}, args...)...)
		if code != 0 || !json.Valid([]byte(out)) {
			t.Errorf("%v json: code=%d out=%q", args, code, out)
		}
	}
	// Engine errors map to exit 1.
	if code, _, _ := run(t, &fakeEngine{err: errors.New("boom")}, "-c", cfg, "sources", "check"); code != ExitFailure {
		t.Errorf("sources check failure code=%d", code)
	}
}

func TestKeysExportRequiresConfirmation(t *testing.T) {
	cfg := testConfig(t)
	if code, out, _ := run(t, &fakeEngine{}, "-c", cfg, "keys", "export-identities"); code != ExitUsage || strings.Contains(out, "AGE-SECRET") {
		t.Fatalf("code=%d out=%q", code, out)
	}
	dst := filepath.Join(t.TempDir(), "ids.txt")
	if code, _, _ := run(t, &fakeEngine{}, "-c", cfg, "-y", "keys", "export-identities", "-O", dst); code != 0 {
		t.Fatalf("export failed: %d", code)
	}
	if b, _ := os.ReadFile(dst); !strings.Contains(string(b), "AGE-SECRET-KEY") {
		t.Fatalf("export content %q", b)
	}
}

func TestConfigSchemaAndExportToFile(t *testing.T) {
	dir := t.TempDir()
	schema := filepath.Join(dir, "schema.json")
	if code, _, errOut := run(t, nil, "config", "schema", "--output", schema); code != 0 {
		t.Fatalf("schema: code=%d err=%q", code, errOut)
	}
	if b, _ := os.ReadFile(schema); !json.Valid(b) {
		t.Fatal("schema file is not valid JSON")
	}
	cfg := testConfig(t)
	out := filepath.Join(dir, "bilge-pump.toml")
	if code, _, errOut := run(t, nil, "-c", cfg, "config", "export", "--format", "toml", "--output", out); code != 0 {
		t.Fatalf("export: code=%d err=%q", code, errOut)
	}
	if _, err := config.Load(out); err != nil {
		t.Fatalf("exported TOML does not load: %v", err)
	}
}

func TestInitNonInteractive(t *testing.T) {
	for _, format := range []string{"yaml", "toml"} {
		out := filepath.Join(t.TempDir(), "bilge-pump."+format)
		code, _, errOut := run(t, nil, "init", "--non-interactive", "--format", format, "--output", out)
		if code != 0 {
			t.Fatalf("%s: code=%d err=%q", format, code, errOut)
		}
		if _, err := config.Load(out); err != nil {
			t.Fatalf("%s example does not load: %v", format, err)
		}
		if code, _, _ := run(t, nil, "init", "--non-interactive", "--format", format, "--output", out); code == 0 {
			t.Fatalf("%s: overwrote existing file without --force", format)
		}
	}
}

func TestMissingConfig(t *testing.T) {
	t.Setenv("BILGE_PUMP_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	if code, _, _ := run(t, &fakeEngine{}, "backup"); code != ExitFailure {
		t.Fatalf("code=%d", code)
	}
}

func TestServerStartsWithoutConfigFile(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("BILGE_PUMP_CONFIG", "")
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("AppData", dir)
	t.Setenv("HOME", dir)
	t.Setenv("BILGE_PUMP_CACHE_DIR", filepath.Join(dir, "cache"))

	var got ServerOptions
	runServer := func(_ context.Context, o ServerOptions) error {
		got = o
		return nil
	}
	exec := func(args ...string) (int, string) {
		var out, errb bytes.Buffer
		code := ExecuteArgs(context.Background(), args, IO{In: strings.NewReader(""), Out: &out, Err: &errb}, Hooks{RunServer: runServer})
		return code, errb.String()
	}

	if code, errOut := exec("server"); code != 0 {
		t.Fatalf("server without a config file: code=%d err=%q", code, errOut)
	}
	if got.Config == nil || got.ConfigPath != "" {
		t.Fatalf("expected a default config and no path, got config=%v path=%q", got.Config != nil, got.ConfigPath)
	}
	if got.Config.Server.ConfigMode != "database" {
		t.Errorf("default config mode = %q, want database", got.Config.Server.ConfigMode)
	}

	// Other commands still need a configuration file.
	if code, errOut := exec("sources", "list"); code == 0 || !strings.Contains(errOut, "no configuration file found") {
		t.Errorf("sources list without a config file: code=%d err=%q", code, errOut)
	}
	// An explicit path that does not exist is an error, not a fallback.
	got = ServerOptions{}
	if code, _ := exec("server", "-c", filepath.Join(dir, "missing.yaml")); code == 0 || got.Config != nil {
		t.Errorf("server with a missing explicit config: code=%d", code)
	}
}
