package cli

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/engine"
	"github.com/bogware/bilge-pump/internal/provider"
)

var update = flag.Bool("update", false, "regenerate golden files (schema/bilge-pump.schema.json)")

func TestParseTarget(t *testing.T) {
	cases := []struct {
		in   string
		want engine.RestoreTarget
	}{
		{"local:./out", engine.RestoreTarget{Type: "local", Path: "./out"}},
		{`local:C:\restore\x`, engine.RestoreTarget{Type: "local", Path: `C:\restore\x`}},
		{"git:https://git.example.com/a/b.git", engine.RestoreTarget{Type: "git", URL: "https://git.example.com/a/b.git"}},
		{"git:git@git.example.com:a/b.git", engine.RestoreTarget{Type: "git", URL: "git@git.example.com:a/b.git"}},
		{"provider:gh/example-org/widgets", engine.RestoreTarget{Type: "provider", Source: "gh", Owner: "example-org", Name: "widgets"}},
		{"provider:ado/contoso/Fabrikam/widgets", engine.RestoreTarget{Type: "provider", Source: "ado", Owner: "contoso/Fabrikam", Name: "widgets"}},
	}
	for _, c := range cases {
		got, err := ParseTarget(c.in)
		if err != nil || got != c.want {
			t.Errorf("ParseTarget(%q) = %+v, %v; want %+v", c.in, got, err, c.want)
		}
	}
	for _, bad := range []string{"", "./out", "local:", "provider:gh/x", "s3:bucket", "provider:gh//x"} {
		if _, err := ParseTarget(bad); err == nil {
			t.Errorf("ParseTarget(%q) expected error", bad)
		}
	}
}

func TestBuildRestoreRequest(t *testing.T) {
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	f := restoreFlags{destination: "d", unit: "u", at: "1d ago", to: "git:https://x.example.com/r.git", gitUser: "bot", gitPassword: "env:TOKEN", includePull: true}
	req, err := buildRestoreRequest(f, now)
	if err != nil {
		t.Fatal(err)
	}
	if !req.At.Equal(now.Add(-24*time.Hour)) || req.Target.Password != "env:TOKEN" || !req.Target.IncludePullRefs || req.Target.Username != "bot" {
		t.Fatalf("unexpected %+v", req)
	}
	bad := []restoreFlags{
		{to: "local:x"}, // no snapshot/unit
		{snapshot: "s", unit: "u", to: "local:x"}, // both
		{snapshot: "s"},                              // no target
		{snapshot: "s", to: "git:u", bare: true},     // bare on git
		{snapshot: "s", to: "local:x", create: true}, // create on local
		{snapshot: "s", to: "local:x", kinds: []string{"nope"}},
		{snapshot: "s", to: "git:u", gitPassword: "hunter2"}, // literal secret
		{unit: "u", at: "whenever", to: "local:x"},
		{snapshot: "s", to: "provider:a/b/c", visibility: "secret"},
	}
	for i, b := range bad {
		if _, err := buildRestoreRequest(b, now); err == nil {
			t.Errorf("case %d: expected error for %+v", i, b)
		}
	}
}

func TestTableAlignment(t *testing.T) {
	var buf bytes.Buffer
	p := &printer{out: &buf}
	tb := newTable("A", "LONGHEADER")
	tb.add("xxxxx", "1")
	tb.add("y", "22")
	p.Table(tb)
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("lines: %q", lines)
	}
	col := strings.Index(lines[0], "LONGHEADER")
	for _, l := range lines[1:] {
		if strings.IndexAny(l[col:col+1], "12") != 0 {
			t.Errorf("misaligned %q (col %d)", l, col)
		}
	}
}

func TestTableRedacts(t *testing.T) {
	var buf bytes.Buffer
	p := &printer{out: &buf}
	tb := newTable("URL")
	tb.add("https://user:supersecret@git.example.com/x.git")
	p.Table(tb)
	if strings.Contains(buf.String(), "supersecret") {
		t.Fatalf("secret leaked: %q", buf.String())
	}
}

func TestHumanFormats(t *testing.T) {
	for in, want := range map[int64]string{0: "0 B", 1023: "1023 B", 1024: "1.0 KiB", 5 << 20: "5.0 MiB", 3 << 40: "3.0 TiB"} {
		if got := humanBytes(in); got != want {
			t.Errorf("humanBytes(%d)=%q want %q", in, got, want)
		}
	}
	if got := humanDuration(90 * time.Second); got != "1m30s" {
		t.Errorf("humanDuration=%q", got)
	}
	if truncate("abcdefgh", 5) != "ab..." || truncate("abc", 5) != "abc" {
		t.Error("truncate")
	}
}

func TestDisplayKey(t *testing.T) {
	cases := map[string]string{
		"github/github.com/example-org/repo/widgets":          "example-org/widgets",
		"azuredevops/dev.azure.com/contoso/Fabrikam/repo/app": "contoso/Fabrikam/app",
		"github/github.com/example-org/org":                   "example-org (org)",
		"github/github.com/octo-user/gist/abc123":             "octo-user/abc123",
		"weird": "weird",
	}
	for in, want := range cases {
		if got := displayKey(in); got != want {
			t.Errorf("displayKey(%q)=%q want %q", in, got, want)
		}
	}
}

func TestProgressPlain(t *testing.T) {
	var buf bytes.Buffer
	s := newProgressSink(&buf, false, false, false, false)
	s.Emit(engine.Event{Type: engine.EvDiscover, Message: "discovered 2 units", Fields: map[string]any{"units": 2}})
	s.Emit(engine.Event{Type: engine.EvUnitStart, UnitKey: "github/github.com/example-org/repo/a"})
	s.Emit(engine.Event{Type: engine.EvUnitDone, UnitKey: "github/github.com/example-org/repo/a", Fields: map[string]any{"status": "success"}})
	s.Emit(engine.Event{Type: engine.EvUnitDone, UnitKey: "github/github.com/example-org/repo/b", Level: "error", Fields: map[string]any{"status": "failed", "error": "token ghp_EXAMPLEEXAMPLEEXAMPLEEXAMPLE0000 rejected"}})
	s.Emit(engine.Event{Type: engine.EvWarning, Message: "rate limited"})
	s.Close()
	out := buf.String()
	for _, want := range []string{"discovered 2 units", "[1/2] success", "example-org/a", "[2/2] failed", "warning: rate limited"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %q", want, out)
		}
	}
	if strings.Contains(out, "ghp_EXAMPLE") || strings.Contains(out, "\x1b") {
		t.Errorf("unredacted or styled output in plain mode: %q", out)
	}

	buf.Reset()
	q := newProgressSink(&buf, false, false, true, false)
	q.Emit(engine.Event{Type: engine.EvUnitDone, UnitKey: "k", Fields: map[string]any{"status": "success"}})
	q.Emit(engine.Event{Type: engine.EvError, Message: "boom"})
	if strings.Contains(buf.String(), "success") || !strings.Contains(buf.String(), "boom") {
		t.Errorf("quiet mode output %q", buf.String())
	}
}

// TestProgressTotalAcrossSources: the total is the sum over sources, not
// the last source's count.
func TestProgressTotalAcrossSources(t *testing.T) {
	var buf bytes.Buffer
	s := newProgressSink(&buf, false, false, false, false)
	s.Emit(engine.Event{Type: engine.EvDiscover, Fields: map[string]any{"source": "gh", "units": 3}})
	s.Emit(engine.Event{Type: engine.EvDiscover, Fields: map[string]any{"source": "ado", "units": 2}})
	s.Emit(engine.Event{Type: engine.EvUnitDone, UnitKey: "github/github.com/example-org/repo/a", Fields: map[string]any{"status": "success"}})
	s.Close()
	if !strings.Contains(buf.String(), "[1/5] success") {
		t.Fatalf("progress total not summed over sources: %q", buf.String())
	}
}

func TestParseKeyringRef(t *testing.T) {
	s, a, err := parseKeyringRef("keyring:bilge-pump/github-x")
	if err != nil || s != "bilge-pump" || a != "github-x" {
		t.Fatalf("%q %q %v", s, a, err)
	}
	for _, bad := range []string{"env:X", "keyring:", "keyring:svc", "keyring:/acct"} {
		if _, _, err := parseKeyringRef(bad); err == nil {
			t.Errorf("%q: expected error", bad)
		}
	}
}

func TestJobsFromConfig(t *testing.T) {
	cfg := testConfigStruct()
	jobs := jobsFromConfig(cfg)
	kinds := map[string]bool{}
	for _, j := range jobs {
		kinds[j.Kind] = true
		if j.Kind == "backup" && !j.CatchUp {
			t.Error("missed-runs run-once not mapped to catch-up")
		}
	}
	if !kinds["backup"] || !kinds["verify"] || !kinds["drill"] {
		t.Fatalf("jobs: %+v", jobs)
	}
}

func TestDaemonStateRoundTrip(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "state.json")
	st := daemonState{LastRun: map[string]time.Time{"backup:x": time.Unix(1700000000, 0).UTC()}}
	if err := st.save(p); err != nil {
		t.Fatal(err)
	}
	got := loadDaemonState(p)
	if !got.LastRun["backup:x"].Equal(st.LastRun["backup:x"]) {
		t.Fatalf("got %+v", got)
	}
	if empty := loadDaemonState(filepath.Join(t.TempDir(), "none.json")); empty.LastRun == nil {
		t.Fatal("nil map for missing state")
	}
}

func TestGenerateSchema(t *testing.T) {
	b, err := GenerateSchema()
	if err != nil {
		t.Fatal(err)
	}
	var s map[string]any
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	if s["$id"] != SchemaID || !strings.Contains(s["$schema"].(string), "2020-12") {
		t.Fatalf("header: %v %v", s["$id"], s["$schema"])
	}
	defs := s["$defs"].(map[string]any)
	for _, name := range []string{"Config", "Source", "Destination", "Policy", "Retention", "KeyWrapper", "S3Storage"} {
		if _, ok := defs[name]; !ok {
			t.Errorf("missing definition %s", name)
		}
	}
	src := defs["Source"].(map[string]any)
	req, _ := src["required"].([]any)
	if len(req) != 2 || req[0] != "name" || req[1] != "type" {
		t.Errorf("Source.required = %v", req)
	}
	if !strings.Contains(string(b), `"pattern": "^(env|file|keyring`) {
		t.Error("SecretRef pattern missing")
	}

	golden := filepath.Join("..", "..", "schema", "bilge-pump.schema.json")
	want := append(b, '\n')
	if *update {
		if err := os.MkdirAll(filepath.Dir(golden), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(golden, want, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("reading %s (run `go test ./internal/cli -run TestGenerateSchema -update`): %v", golden, err)
	}
	if !bytes.Equal(bytes.ReplaceAll(got, []byte("\r\n"), []byte("\n")), want) {
		t.Fatalf("%s is out of date; run `go test ./internal/cli -run TestGenerateSchema -update` or `go run ./tools/ci schema`", golden)
	}
}

func testConfigStruct() *config.Config {
	return &config.Config{Policies: []config.Policy{{
		Name:     "nightly",
		Schedule: config.Schedule{Cron: "0 2 * * *", MissedRuns: "run-once"},
		Verify:   config.Verify{Schedule: "0 3 * * 6"},
		Drill:    config.Drill{Enabled: true, Schedule: "0 4 * * 0"},
	}, {
		Name:     "disabled",
		Schedule: config.Schedule{Cron: "0 2 * * *", Enabled: config.Bool(false)},
	}}}
}

// The engine merges the import's manual steps into the result; they are
// printed once.
func TestRenderRestoreManualStepsOnce(t *testing.T) {
	var buf bytes.Buffer
	step := "review the visibility of example-sandbox/widgets"
	RenderRestoreResult(&printer{out: &buf}, &engine.RestoreResult{
		Status: engine.StatusSuccess, ManualSteps: []string{step},
		Import: &provider.ImportReport{ManualSteps: []string{step}},
	})
	if n := strings.Count(buf.String(), step); n != 1 {
		t.Fatalf("manual step printed %d times:\n%s", n, buf.String())
	}
}
