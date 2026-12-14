package secret

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	vault "github.com/hashicorp/vault/api"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/redact"
)

func TestEnvFilePlain(t *testing.T) {
	ctx := context.Background()
	t.Setenv("BILGE_PUMP_TEST_SECRET", "env-EXAMPLE-value")
	dir := t.TempDir()
	p := filepath.Join(dir, "s.txt")
	if err := os.WriteFile(p, []byte("file-EXAMPLE-value\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := NewResolver()
	var plainWarned string
	r.OnPlain = func(ref string) { plainWarned = ref }

	cases := map[config.SecretRef]string{
		"env:BILGE_PUMP_TEST_SECRET":  "env-EXAMPLE-value",
		config.SecretRef("file:" + p): "file-EXAMPLE-value",
		"plain:literal-EXAMPLE":       "literal-EXAMPLE",
		"":                            "",
	}
	for ref, want := range cases {
		got, err := r.Resolve(ctx, ref)
		if err != nil || got != want {
			t.Errorf("Resolve(%q) = %q, %v; want %q", ref, got, err, want)
		}
	}
	if plainWarned != "plain:literal-EXAMPLE" {
		t.Errorf("OnPlain not called: %q", plainWarned)
	}
	if _, err := r.Resolve(ctx, "env:BILGE_PUMP_TEST_UNSET_VAR"); err == nil {
		t.Error("expected unset env error")
	}
	if _, err := r.Resolve(ctx, "nope:x"); err == nil || !strings.Contains(err.Error(), "unsupported secret scheme") {
		t.Errorf("expected unsupported scheme error, got %v", err)
	}
	if _, err := r.Resolve(ctx, "noscheme"); err == nil {
		t.Error("expected missing scheme error")
	}
}

func TestResolverCachesAndRedacts(t *testing.T) {
	var calls atomic.Int32
	Register("test-count", BackendFunc(func(_ context.Context, v string) (string, error) {
		calls.Add(1)
		return "counted-" + v + "-EXAMPLESECRET", nil
	}))
	r := NewResolver()
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		v, err := r.Resolve(ctx, "test-count:abc")
		if err != nil || v != "counted-abc-EXAMPLESECRET" {
			t.Fatalf("got %q %v", v, err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("backend called %d times, want 1", calls.Load())
	}
	if got := redact.String("token is counted-abc-EXAMPLESECRET!"); strings.Contains(got, "EXAMPLESECRET") {
		t.Fatalf("resolved value not registered for redaction: %q", got)
	}
	lookup, err := r.Lookup(ctx, "test-count:abc")
	if err != nil || lookup != "counted-abc-EXAMPLESECRET" {
		t.Fatalf("Lookup = %q %v", lookup, err)
	}
}

func TestResolveErrorDoesNotLeakValue(t *testing.T) {
	Register("test-fail", BackendFunc(func(context.Context, string) (string, error) {
		return "", errors.New("upstream failure")
	}))
	_, err := NewResolver().Resolve(context.Background(), "test-fail:ref")
	if err == nil || !strings.Contains(err.Error(), "test-fail:ref") || !strings.Contains(err.Error(), "upstream failure") {
		t.Fatalf("unexpected error %v", err)
	}
}

func TestParsers(t *testing.T) {
	if s, a, err := parseKeyringRef("bilge-pump/github/token"); err != nil || s != "bilge-pump" || a != "github/token" {
		t.Errorf("keyring parse: %q %q %v", s, a, err)
	}
	if _, _, err := parseKeyringRef("nope"); err == nil {
		t.Error("expected keyring parse error")
	}
	if m, p, f, err := parseVaultRef("secret/app/github#token"); err != nil || m != "secret" || p != "app/github" || f != "token" {
		t.Errorf("vault parse: %q %q %q %v", m, p, f, err)
	}
	if _, _, f, _ := parseVaultRef("secret/app"); f != "value" {
		t.Errorf("default vault field = %q", f)
	}
	if _, _, _, err := parseVaultRef("secret"); err == nil {
		t.Error("expected vault parse error")
	}
	u, n, v, err := parseAzureKVRef("contoso-kv/github-token/abc123")
	if err != nil || u != "https://contoso-kv.vault.azure.net" || n != "github-token" || v != "abc123" {
		t.Errorf("azure parse: %q %q %q %v", u, n, v, err)
	}
	if u, _, _, _ := parseAzureKVRef("contoso.vault.usgovcloudapi.net/s"); u != "https://contoso.vault.usgovcloudapi.net" {
		t.Errorf("sovereign host: %q", u)
	}
	if _, _, _, err := parseAzureKVRef("only"); err == nil {
		t.Error("expected azure parse error")
	}
	if g, err := normalizeGCPSecret("projects/p/secrets/s"); err != nil || g != "projects/p/secrets/s/versions/latest" {
		t.Errorf("gcp normalize: %q %v", g, err)
	}
	if g, err := normalizeGCPSecret("projects/p/secrets/s/versions/7"); err != nil || g != "projects/p/secrets/s/versions/7" {
		t.Errorf("gcp normalize version: %q %v", g, err)
	}
	if _, err := normalizeGCPSecret("secrets/s"); err == nil {
		t.Error("expected gcp parse error")
	}
	if r := regionFromARN("arn:aws:secretsmanager:eu-west-1:123456789012:secret:x"); r != "eu-west-1" {
		t.Errorf("regionFromARN = %q", r)
	}
	if r := regionFromARN("plain-name"); r != "" {
		t.Errorf("regionFromARN(plain) = %q", r)
	}
}

func TestVaultKV2(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Vault-Token") != "s.EXAMPLE" {
			http.Error(w, `{"errors":["permission denied"]}`, http.StatusForbidden)
			return
		}
		if r.URL.Path != "/v1/secret/data/app/github" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
			"data":     map[string]any{"token": "kv-EXAMPLE-token", "count": 3},
			"metadata": map[string]any{"version": 1, "created_time": "2026-01-01T00:00:00Z", "deletion_time": "", "destroyed": false},
		}})
	}))
	defer srv.Close()
	b := &vaultBackend{newClient: func() (*vault.Client, error) {
		cfg := vault.DefaultConfig()
		cfg.Address = srv.URL
		c, err := vault.NewClient(cfg)
		if err != nil {
			return nil, err
		}
		c.SetToken("s.EXAMPLE")
		return c, nil
	}}
	ctx := context.Background()
	v, err := b.Resolve(ctx, "secret/app/github#token")
	if err != nil || v != "kv-EXAMPLE-token" {
		t.Fatalf("got %q %v", v, err)
	}
	if _, err := b.Resolve(ctx, "secret/app/github#missing"); err == nil {
		t.Fatal("expected missing field error")
	}
	if _, err := b.Resolve(ctx, "secret/app/github#count"); err == nil {
		t.Fatal("expected non-string field error")
	}
	if _, err := b.Resolve(ctx, "secret/app/other"); err == nil {
		t.Fatal("expected not found error")
	}
}

func TestAWSSecretsManagerAndSSM(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		switch r.Header.Get("X-Amz-Target") {
		case "secretsmanager.GetSecretValue":
			switch req["SecretId"] {
			case "bilge-pump/github":
				_ = json.NewEncoder(w).Encode(map[string]any{"Name": "bilge-pump/github", "SecretString": `{"token":"sm-EXAMPLE-token","n":5}`})
			case "bilge-pump/plain":
				_ = json.NewEncoder(w).Encode(map[string]any{"Name": "bilge-pump/plain", "SecretString": "plain-EXAMPLE"})
			default:
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"__type":"ResourceNotFoundException","message":"not found"}`))
			}
		case "AmazonSSM.GetParameter":
			if req["WithDecryption"] != true {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"__type":"ValidationException","message":"decryption required"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Parameter": map[string]any{"Name": req["Name"], "Type": "SecureString", "Value": "ssm-EXAMPLE-value"}})
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDEXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "EXAMPLEKEYEXAMPLEKEY")
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_CONFIG_FILE", "testdata-does-not-exist")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "testdata-does-not-exist")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")

	s := &awsSession{}
	sm := &awsSMBackend{s: s}
	ps := &awsSSMBackend{s: s}
	ctx := context.Background()

	if v, err := sm.Resolve(ctx, "bilge-pump/github#token"); err != nil || v != "sm-EXAMPLE-token" {
		t.Fatalf("sm field: %q %v", v, err)
	}
	if v, err := sm.Resolve(ctx, "bilge-pump/github#n"); err != nil || v != "5" {
		t.Fatalf("sm numeric field: %q %v", v, err)
	}
	if v, err := sm.Resolve(ctx, "bilge-pump/plain"); err != nil || v != "plain-EXAMPLE" {
		t.Fatalf("sm whole: %q %v", v, err)
	}
	if _, err := sm.Resolve(ctx, "bilge-pump/plain#field"); err == nil {
		t.Fatal("expected not-JSON error")
	}
	if _, err := sm.Resolve(ctx, "bilge-pump/missing"); err == nil {
		t.Fatal("expected not found error")
	}
	if v, err := ps.Resolve(ctx, "/bilge-pump/github/token"); err != nil || v != "ssm-EXAMPLE-value" {
		t.Fatalf("ssm: %q %v", v, err)
	}
}

func TestSchemesRegistered(t *testing.T) {
	have := map[string]bool{}
	for _, s := range Schemes() {
		have[s] = true
	}
	for _, s := range config.SecretSchemes {
		if !have[s] {
			t.Errorf("scheme %q from config.SecretSchemes is not registered", s)
		}
	}
}
