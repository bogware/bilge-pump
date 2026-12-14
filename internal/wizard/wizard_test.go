package wizard

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/engine"
	"github.com/bogware/bilge-pump/internal/model"
)

func fullAnswers() InitAnswers {
	return InitAnswers{
		Sources: []SourceAnswers{
			{Name: "github", Type: "github", GitHubInstance: "github.com", GitHubAuth: "app", AppID: 12345, Secret: SecretAnswer{"file", "/run/secrets/app.pem"},
				Organizations: []string{"example-org, another-org"}, Gists: true, Exclude: []string{"example-org/sandbox-*"}, IncludeForks: false, IncludeArchived: true},
			{Name: "ghes", Type: "github", GitHubInstance: "server", GitHubHost: "ghe.example.com", GitHubAuth: "token", Secret: SecretAnswer{"keyring", "bilge-pump/ghes"},
				Users: []string{"octo-user"}, IncludeForks: true, IncludeArchived: true},
			{Name: "ado", Type: "azuredevops", ADOInstance: "services", ADOAuth: "service-principal", TenantID: "00000000-0000-0000-0000-000000000000", ADOClientID: "11111111-1111-1111-1111-111111111111",
				ADOSecret: SecretAnswer{"azure-kv", "vault/sp-secret"}, ADOOrgs: []string{"contoso"}, IncludeForks: true, IncludeArchived: false},
			{Name: "git", Type: "plaingit", PlainURLs: []string{"https://git.example.com/a.git", "ssh://git@git.example.com/b.git"}, PlainSSHKey: SecretAnswer{"file", "/keys/id"}, IncludeForks: true, IncludeArchived: true},
		},
		Destinations: []DestinationAnswers{
			{Name: "s3", StorageType: "s3", Format: "kopia", Bucket: "example-bucket", Region: "us-east-1", Encryption: "aws-kms", KeyID: "arn:aws:kms:us-east-1:111122223333:key/EXAMPLE",
				EscrowRecipients: []string{"age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p"}, Compression: "zstd", Immutability: "compliance", ImmutabilityPeriod: "30d"},
			{Name: "nas", StorageType: "filesystem", Format: "bundle", Path: "/mnt/backups", Encryption: "passphrase", Passphrase: SecretAnswer{"env", "BILGE_PUMP_PASSPHRASE"}, Compression: "gzip"},
			{Name: "blob", StorageType: "azure", Format: "archive", AccountName: "examplestore", Container: "bilge-pump", AzureAuth: "shared-key", AzureSecret: SecretAnswer{"env", "AZ_KEY"}, Encryption: "none"},
			{Name: "replica", Format: "git-remote", GitRemoteURLTemplate: "https://git.example.com/{owner_path}/{name}.git", GitRemotePassword: SecretAnswer{"env", "GIT_TOKEN"}},
			{Name: "sftp", StorageType: "sftp", Format: "archive", SFTPHost: "backup.example.com", SFTPPort: 22, SFTPUser: "bilge-pump", SFTPPath: "/srv/bilge-pump", SFTPKnownHosts: "/etc/ssh/known_hosts",
				SFTPKey: SecretAnswer{"file", "/keys/sftp"}, Encryption: "age", AgeRecipients: []string{"age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p"}},
		},
		Artifacts:   []string{"git", "lfs", "issues", "packages"},
		PolicyName:  "nightly",
		Retention:   "compliance",
		Schedule:    "custom",
		CustomCron:  "30 1 * * *",
		Timezone:    "Europe/Berlin",
		Fsck:        true,
		Drill:       true,
		DrillSample: 3,
		Concurrency: 8,
		Notifications: []NotificationAnswers{
			{Name: "ops", Type: "slack", Secret: SecretAnswer{"env", "SLACK_URL"}, On: []string{"failure", "drill-failure"}},
			{Name: "mail", Type: "email", SMTPHost: "smtp.example.com", SMTPPort: 587, From: "bilge-pump@example.com", To: []string{"ops@example.com, sec@example.com"}},
			{Name: "pd", Type: "pagerduty", Secret: SecretAnswer{"aws-sm", "bilge-pump/pd#key"}},
			{Name: "hook", Type: "webhook", URL: "https://hooks.example.com/bilge-pump", Secret: SecretAnswer{"env", "HOOK_SECRET"}},
		},
	}
}

func TestBuildConfigFull(t *testing.T) {
	cfg, err := BuildConfig(fullAnswers())
	if err != nil {
		t.Fatal(err)
	}
	gh := cfg.Sources[0].GitHub
	if gh.Auth.Method != "app" || gh.Auth.AppID != 12345 || gh.Auth.PrivateKey != "file:/run/secrets/app.pem" || len(gh.Organizations) != 2 {
		t.Errorf("github: %+v", gh)
	}
	if cfg.Sources[0].Scope.IncludeForks == nil || *cfg.Sources[0].Scope.IncludeForks {
		t.Error("includeForks=false not written")
	}
	if cfg.Sources[0].Scope.IncludeArchived != nil {
		t.Error("default includeArchived should be omitted")
	}
	if got := cfg.Sources[1].GitHub.APIURL; got != "https://ghe.example.com/api/v3" {
		t.Errorf("GHES API URL %q", got)
	}
	if a := cfg.Sources[2].AzureDevOps.Auth; a.Method != "service-principal" || a.ClientSecret != "azure-kv:vault/sp-secret" {
		t.Errorf("ado auth %+v", a)
	}
	if n := len(cfg.Sources[3].PlainGit.Repositories); n != 2 {
		t.Errorf("plaingit repos %d", n)
	}
	s3 := cfg.Destinations[0]
	if len(s3.Encryption.Wrappers) != 2 || s3.Encryption.Wrappers[1].Type != "age" || s3.Immutability.Mode != "compliance" || s3.Immutability.Period.D() != 30*24*time.Hour {
		t.Errorf("s3 destination %+v", s3)
	}
	if s3.Compression.Algorithm != "" {
		t.Error("default compression should be omitted")
	}
	if cfg.Destinations[2].Encryption.Mode != "none" {
		t.Error("encryption none not written")
	}
	p := cfg.Policies[0]
	if p.Schedule.Cron != "30 1 * * *" || p.Schedule.Timezone != "Europe/Berlin" || p.Retention.KeepYearly != 7 || !p.Drill.Enabled || p.Drill.Schedule != DefaultDrillSchedule || p.Concurrency != 8 {
		t.Errorf("policy %+v", p)
	}
	if len(p.Artifacts.Include) != 4 || len(p.Sources) != 4 || len(p.Destinations) != 5 || len(p.Notifications) != 4 {
		t.Errorf("policy refs %+v", p)
	}
	if to := cfg.Notifications[1].Email.To; len(to) != 2 {
		t.Errorf("email to %v", to)
	}
}

func TestBuildConfigRoundTrip(t *testing.T) {
	cfg, err := BuildConfig(fullAnswers())
	if err != nil {
		t.Fatal(err)
	}
	for _, enc := range []config.Encoding{config.YAML, config.TOML, config.JSON} {
		b, err := Render(cfg, enc)
		if err != nil {
			t.Fatalf("%s render: %v", enc, err)
		}
		got, err := config.Parse(b, enc)
		if err != nil {
			t.Fatalf("%s parse: %v\n%s", enc, err, b)
		}
		if len(got.Sources) != 4 || len(got.Destinations) != 5 || got.Policies[0].Schedule.Cron != "30 1 * * *" {
			t.Errorf("%s round trip lost data", enc)
		}
		if on := got.Notifications[0].On; len(on) != 2 || on[0] != "failure" {
			t.Errorf("%s: notification events lost: %v", enc, on)
		}
		if strings.Contains(string(b), "keepWeekly: 0") || strings.Contains(string(b), "fsck") {
			t.Errorf("%s output contains defaults:\n%s", enc, b)
		}
	}
}

func TestBuildConfigMinimal(t *testing.T) {
	a := InitAnswers{
		Sources:      []SourceAnswers{{Name: "gh", Type: "github", GitHubAuth: "token", Secret: SecretAnswer{"env", "GITHUB_TOKEN"}, AuthenticatedUser: true, IncludeForks: true, IncludeArchived: true}},
		Destinations: []DestinationAnswers{{Name: "local", StorageType: "filesystem", Path: "/backups", Format: "kopia", Encryption: "passphrase", Passphrase: SecretAnswer{"env", "P"}}},
		Fsck:         true,
	}
	cfg, err := BuildConfig(a)
	if err != nil {
		t.Fatal(err)
	}
	p := cfg.Policies[0]
	if p.Name != "default" || p.Schedule.Cron != "" || p.Retention.KeepDaily != 7 || p.Verify.Fsck != nil || len(p.Artifacts.Include) != 0 {
		t.Errorf("minimal policy %+v", p)
	}
}

func TestBuildConfigDefaultArtifactsOmitted(t *testing.T) {
	a := fullAnswers()
	a.Artifacts = nil
	for k := range model.DefaultArtifacts() {
		a.Artifacts = append(a.Artifacts, string(k))
	}
	cfg, err := BuildConfig(a)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Policies[0].Artifacts.Include) != 0 {
		t.Error("default artifact selection should be omitted")
	}
}

func TestBuildConfigErrors(t *testing.T) {
	cases := map[string]func(*InitAnswers){
		"no sources":        func(a *InitAnswers) { a.Sources = nil },
		"no destinations":   func(a *InitAnswers) { a.Destinations = nil },
		"bad retention":     func(a *InitAnswers) { a.Retention = "forever" },
		"bad schedule":      func(a *InitAnswers) { a.Schedule = "sometimes" },
		"ghe no host":       func(a *InitAnswers) { a.Sources[1].GitHubHost = ""; a.Sources[1].GitHubInstance = "ghe.com" },
		"bad immutability":  func(a *InitAnswers) { a.Destinations[0].ImmutabilityPeriod = "soon" },
		"missing secret":    func(a *InitAnswers) { a.Sources[0].Secret = SecretAnswer{} },
		"bad name":          func(a *InitAnswers) { a.Sources[0].Name = "Not Valid" },
		"unknown storage":   func(a *InitAnswers) { a.Destinations[1].StorageType = "tape" },
		"bad notification":  func(a *InitAnswers) { a.Notifications[0].Type = "pigeon" },
		"empty scope ado":   func(a *InitAnswers) { a.Sources[2].ADOOrgs = nil },
		"bad artifact kind": func(a *InitAnswers) { a.Artifacts = []string{"git", "everything"} },
	}
	for name, mutate := range cases {
		a := fullAnswers()
		mutate(&a)
		if _, err := BuildConfig(a); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestGitHubAPIURL(t *testing.T) {
	cases := map[[2]string]string{
		{"github.com", ""}:                       "",
		{"ghe.com", "contoso"}:                   "https://api.contoso.ghe.com",
		{"ghe.com", "contoso.ghe.com"}:           "https://api.contoso.ghe.com",
		{"server", "ghe.example.com"}:            "https://ghe.example.com/api/v3",
		{"server", "https://ghe.example.com/x/"}: "https://ghe.example.com/api/v3",
		{"server", "http://10.0.0.5:8080"}:       "http://10.0.0.5:8080/api/v3",
	}
	for in, want := range cases {
		got, err := githubAPIURL(SourceAnswers{GitHubInstance: in[0], GitHubHost: in[1]})
		if err != nil || got != want {
			t.Errorf("%v: %q, %v; want %q", in, got, err, want)
		}
	}
}

func TestSecretAnswerRef(t *testing.T) {
	if (SecretAnswer{"env", " TOKEN "}).Ref() != "env:TOKEN" || (SecretAnswer{"env", ""}).Ref() != "" || (SecretAnswer{"", "x"}).Ref() != "" {
		t.Fatal("Ref")
	}
	for _, k := range SecretKinds {
		if err := config.ValidateSecretRef(SecretAnswer{k.Kind, "x"}.Ref()); err != nil {
			t.Errorf("kind %s not accepted by config: %v", k.Kind, err)
		}
	}
}

func TestExampleConfig(t *testing.T) {
	for _, enc := range []config.Encoding{config.YAML, config.TOML, config.JSON} {
		b, err := ExampleConfig(enc)
		if err != nil {
			t.Fatalf("%s: %v", enc, err)
		}
		cfg, err := config.Parse(b, enc)
		if err != nil {
			t.Fatalf("%s example invalid: %v", enc, err)
		}
		if len(cfg.Sources) != 2 || len(cfg.Notifications[0].On) != 4 {
			t.Errorf("%s example content: %+v", enc, cfg.Notifications)
		}
	}
	if b, _ := ExampleConfig(config.YAML); !strings.Contains(string(b), "# Secrets are NEVER written here") {
		t.Error("YAML example lost its comments")
	}
}

func TestWriteConfigFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "nested", "bilge-pump.yaml")
	if err := WriteConfigFile(p, []byte("a"), false); err != nil {
		t.Fatal(err)
	}
	if err := WriteConfigFile(p, []byte("b"), false); err == nil {
		t.Fatal("overwrote without force")
	}
	if err := WriteConfigFile(p, []byte("b"), true); err != nil {
		t.Fatal(err)
	}
}

func snap(id, unit string, t time.Time, counts map[model.ArtifactKind]int) model.SnapshotInfo {
	return model.SnapshotInfo{ID: id, UnitKey: unit, Time: t, Encrypted: true, ArtifactCounts: counts, Refs: map[string]string{"refs/heads/main": "abc"},
		Unit: model.Unit{Type: model.UnitRepo, Owner: "example-org", Name: strings.TrimPrefix(unit, "k/")}}
}

func TestGroupByUnitAndSnapshotAt(t *testing.T) {
	t0 := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	snaps := []model.SnapshotInfo{
		snap("1", "k/b", t0, nil), snap("2", "k/a", t0.Add(time.Hour), nil), snap("3", "k/b", t0.Add(2*time.Hour), nil),
	}
	g := GroupByUnit(snaps)
	if len(g) != 2 || g[0].Display != "example-org/a" || g[1].Count != 2 || g[1].Snapshots[0].ID != "3" || !g[1].Latest.Equal(t0.Add(2*time.Hour)) {
		t.Fatalf("groups %+v", g)
	}
	if s, ok := SnapshotAt(g[1].Snapshots, t0.Add(90*time.Minute)); !ok || s.ID != "1" {
		t.Errorf("SnapshotAt = %v %v", s.ID, ok)
	}
	if _, ok := SnapshotAt(g[1].Snapshots, t0.Add(-time.Minute)); ok {
		t.Error("expected no snapshot before the first")
	}
}

func TestAvailableKinds(t *testing.T) {
	s := snap("1", "k/a", time.Now(), map[model.ArtifactKind]int{model.ArtifactIssues: 4, model.ArtifactWiki: 1, model.ArtifactSecrets: 0})
	all := AvailableKinds(s, engine.TargetProvider)
	if len(all) != 3 || all[0] != model.ArtifactGit {
		t.Errorf("provider kinds %v", all)
	}
	git := AvailableKinds(s, engine.TargetGit)
	if len(git) != 2 || git[1] != model.ArtifactWiki {
		t.Errorf("git kinds %v", git)
	}
}

func TestBuildRestoreRequestAndWarnings(t *testing.T) {
	now := time.Date(2026, 3, 20, 0, 0, 0, 0, time.UTC)
	s := snap("snap1", "k/widgets", now.Add(-10*24*time.Hour), map[model.ArtifactKind]int{model.ArtifactSecrets: 2, model.ArtifactIssues: 5})
	a := RestoreAnswers{Destination: "d", Snapshot: s, TargetType: engine.TargetProvider, Source: "gh", Owner: "example-org-dr", Name: "widgets", Visibility: "private", Create: false, AllowExisting: true,
		Kinds: []model.ArtifactKind{model.ArtifactGit, model.ArtifactSecrets, model.ArtifactIssues}}
	req, err := BuildRestoreRequest(a)
	if err != nil {
		t.Fatal(err)
	}
	if req.SnapshotID != "snap1" || req.Target.Owner != "example-org-dr" || req.Target.Create || !req.Target.AllowExisting || len(req.Kinds) != 3 {
		t.Fatalf("request %+v", req)
	}
	w := strings.Join(RestoreWarnings(a, now), "\n")
	for _, want := range []string{"placeholder", "attribution", "must already exist", "existing repository", "10 days old"} {
		if !strings.Contains(w, want) {
			t.Errorf("warnings missing %q:\n%s", want, w)
		}
	}
	for _, bad := range []RestoreAnswers{
		{Destination: "d", Snapshot: s, TargetType: engine.TargetLocal},
		{Destination: "d", Snapshot: s, TargetType: engine.TargetGit},
		{Destination: "d", Snapshot: s, TargetType: engine.TargetProvider, Source: "gh"},
		{Destination: "d", Snapshot: s, TargetType: "ftp"},
		{Snapshot: s, TargetType: engine.TargetLocal, Path: "x"},
		{Destination: "d", Snapshot: s, TargetType: engine.TargetGit, URL: "u", GitPassword: SecretAnswer{"literal", "x"}},
	} {
		if _, err := BuildRestoreRequest(bad); err == nil {
			t.Errorf("expected error for %+v", bad.TargetType)
		}
	}
	local := RestoreAnswers{Destination: "d", Snapshot: s, TargetType: engine.TargetLocal, Path: "./w", Bare: true}
	if req, err := BuildRestoreRequest(local); err != nil || !req.Target.Bare || req.Target.Path != "./w" {
		t.Fatalf("local %+v %v", req, err)
	}
}
