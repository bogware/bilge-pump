package config

import (
	"strings"
	"testing"
	"time"

	"github.com/bogware/bilge-pump/internal/model"
)

const sampleYAML = `
version: 1
sources:
  - name: gh
    type: github
    github:
      auth:
        method: token
        token: env:GITHUB_TOKEN
      organizations: [example-org]
    scope:
      exclude: ["example-org/archive-*"]
destinations:
  - name: s3
    storage:
      type: s3
      s3:
        bucket: ${BILGE_PUMP_TEST_BUCKET:-example-bucket}
        region: us-east-1
    encryption:
      wrappers:
        - type: passphrase
          passphrase: env:BILGE_PUMP_PASSPHRASE
    immutability:
      mode: governance
      period: 30d
policies:
  - name: nightly
    sources: [gh]
    destinations: [s3]
    schedule:
      cron: "0 2 * * *"
    retention:
      keepDaily: 7
      keepWithin: 2w
`

func TestParseYAMLAppliesDefaults(t *testing.T) {
	cfg, err := Parse([]byte(sampleYAML), YAML)
	if err != nil {
		t.Fatal(err)
	}
	d := cfg.Destinations[0]
	if d.Format != "kopia" || d.Encryption.Mode != "age" || d.Compression.Algorithm != "zstd" {
		t.Fatalf("defaults not applied: %+v", d)
	}
	if d.Storage.S3.Bucket != "example-bucket" {
		t.Fatalf("env default not expanded: %q", d.Storage.S3.Bucket)
	}
	if d.Immutability.Period.D() != 30*24*time.Hour {
		t.Fatalf("period = %v", d.Immutability.Period)
	}
	p := cfg.Policies[0]
	if p.Concurrency != DefaultConcurrency || !BoolOr(p.Verify.Fsck, false) || !BoolOr(p.Retention.Prune, false) {
		t.Fatalf("policy defaults not applied: %+v", p)
	}
	if p.Retention.KeepWithin.D() != 14*24*time.Hour {
		t.Fatalf("keepWithin = %v", p.Retention.KeepWithin)
	}
	set, err := p.Artifacts.ArtifactSet()
	if err != nil {
		t.Fatal(err)
	}
	if set.Has(model.ArtifactPackages) || !set.Has(model.ArtifactIssues) {
		t.Fatalf("default artifact set wrong: %v", set.Sorted())
	}
}

func TestRoundTripTOMLAndJSON(t *testing.T) {
	cfg, err := Parse([]byte(sampleYAML), YAML)
	if err != nil {
		t.Fatal(err)
	}
	for _, enc := range []Encoding{TOML, JSON, YAML} {
		b, err := Marshal(cfg, enc)
		if err != nil {
			t.Fatalf("%s marshal: %v", enc, err)
		}
		back, err := Parse(b, enc)
		if err != nil {
			t.Fatalf("%s parse: %v\n%s", enc, err, b)
		}
		if back.Policies[0].Retention.KeepWithin != cfg.Policies[0].Retention.KeepWithin {
			t.Fatalf("%s round trip changed keepWithin", enc)
		}
		if back.Sources[0].GitHub.Auth.Token != "env:GITHUB_TOKEN" {
			t.Fatalf("%s round trip changed token ref", enc)
		}
	}
}

func TestValidationErrors(t *testing.T) {
	cases := map[string]string{
		"literal secret": strings.Replace(sampleYAML, "env:GITHUB_TOKEN", "ghp_EXAMPLEEXAMPLEEXAMPLEEXAMPLE0000", 1),
		"unknown source": strings.Replace(sampleYAML, "sources: [gh]", "sources: [nope]", 1),
		"bad name":       strings.Replace(sampleYAML, "name: nightly", "name: Night Ly", 1),
		"no wrappers":    strings.Replace(sampleYAML, "        - type: passphrase\n          passphrase: env:BILGE_PUMP_PASSPHRASE\n", "", 1),
		"unknown field":  strings.Replace(sampleYAML, "region: us-east-1", "regoin: us-east-1", 1),
		"bad immut":      strings.Replace(sampleYAML, "period: 30d", "period: 0s", 1),
	}
	for name, doc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(doc), YAML); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestExpandEnv(t *testing.T) {
	lookup := func(k string) (string, bool) {
		if k == "SET" {
			return "value", true
		}
		if k == "EMPTY" {
			return "", true
		}
		return "", false
	}
	got, err := ExpandEnv("a=${SET} b=${UNSET:-dflt} c=${EMPTY:-dflt} d=$$ e=$NOBRACE", lookup)
	if err != nil {
		t.Fatal(err)
	}
	if want := "a=value b=dflt c=dflt d=$ e=$NOBRACE"; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	if _, err := ExpandEnv("${MISSING}", lookup); err == nil {
		t.Fatal("expected error for unset variable")
	}
}

func TestDuration(t *testing.T) {
	cases := map[string]time.Duration{
		"30d":   30 * 24 * time.Hour,
		"1y":    365 * 24 * time.Hour,
		"2w":    14 * 24 * time.Hour,
		"1d12h": 36 * time.Hour,
		"90m":   90 * time.Minute,
		"0":     0,
	}
	for in, want := range cases {
		d, err := ParseDuration(in)
		if err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if d.D() != want {
			t.Fatalf("%s = %v, want %v", in, d.D(), want)
		}
		back, err := ParseDuration(d.String())
		if err != nil || back != d {
			t.Fatalf("%s did not round trip via %q", in, d.String())
		}
	}
	if _, err := ParseDuration("abc"); err == nil {
		t.Fatal("expected error")
	}
}

func TestArtifactSelection(t *testing.T) {
	s, err := ArtifactSelection{Include: []string{"all"}, Exclude: []string{"git"}}.ArtifactSet()
	if err != nil {
		t.Fatal(err)
	}
	if s.Has(model.ArtifactGit) || s.Has(model.ArtifactLFS) || !s.Has(model.ArtifactPackages) {
		t.Fatalf("unexpected set %v", s.Sorted())
	}
	if _, err := (ArtifactSelection{Include: []string{"nonsense"}}).ArtifactSet(); err == nil {
		t.Fatal("expected error for unknown kind")
	}
}

func TestNotificationEventAliases(t *testing.T) {
	base := sampleYAML + `
notifications:
  - name: hook
    type: webhook
    webhook:
      url: https://hooks.example.com/bilge-pump
    %s: [failure, success]
`
	for _, key := range []string{"events", "on", `"on"`} {
		cfg, err := Parse([]byte(strings.Replace(base, "%s", key, 1)), YAML)
		if err != nil {
			t.Fatalf("%s: %v", key, err)
		}
		if got := cfg.Notifications[0].On; len(got) != 2 || got[1] != "success" {
			t.Fatalf("%s: events = %v", key, got)
		}
	}
}

func TestNegativeDurationsRejected(t *testing.T) {
	y := strings.Replace(sampleYAML, "keepWithin: 2w", "keepWithin: -30d", 1)
	y = strings.Replace(y, "period: 30d", "period: -1h", 1)
	_, err := Parse([]byte(y), YAML)
	if err == nil {
		t.Fatal("negative durations accepted")
	}
	for _, want := range []string{"policies[0].retention.keepWithin", "destinations[0].immutability.period"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not name %s:\n%v", want, err)
		}
	}
}

func TestKopiaAzureAuthValidated(t *testing.T) {
	y := `
version: 1
destinations:
  - name: az
    format: kopia
    storage:
      type: azure
      azure:
        accountName: examplestore
        container: backups
        auth:
          method: managed-identity
    encryption:
      wrappers:
        - type: passphrase
          passphrase: env:BILGE_PUMP_PASSPHRASE
`
	_, err := Parse([]byte(y), YAML)
	if err == nil || !strings.Contains(err.Error(), "not supported by the kopia format") {
		t.Fatalf("kopia with managed-identity: %v", err)
	}
}

func TestRestoreOnlySource(t *testing.T) {
	restoreSrc := `  - name: gh-restore
    type: github
    restoreOnly: true
    github:
      auth:
        method: app
        appId: 12345
        privateKey: env:GITHUB_APP_KEY
destinations:`
	ok := strings.Replace(sampleYAML, "destinations:", restoreSrc, 1)
	c, err := Parse([]byte(ok), YAML)
	if err != nil {
		t.Fatalf("restore-only source without scope: %v", err)
	}
	if s, _ := c.Source("gh-restore"); s == nil || !s.RestoreOnly {
		t.Fatal("restoreOnly not parsed")
	}
	cases := map[string]struct{ doc, want string }{
		"scope on restore-only": {strings.Replace(ok, "        privateKey: env:GITHUB_APP_KEY\n", "        privateKey: env:GITHUB_APP_KEY\n      organizations: [example-sandbox]\n", 1), "never backed up"},
		"policy uses it":        {strings.Replace(ok, "sources: [gh]", "sources: [gh, gh-restore]", 1), "cannot be backed up"},
		"no scope otherwise":    {strings.Replace(ok, "    restoreOnly: true\n", "", 1), "restoreOnly: true for a source used only to restore"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(tc.doc), YAML)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}
