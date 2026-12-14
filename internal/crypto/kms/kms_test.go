package kms

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"filippo.io/age"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/crypto/keyring"
)

func staticSecrets(m map[string]string) SecretFunc {
	return func(_ context.Context, r config.SecretRef) (string, error) {
		if r == "" {
			return "", nil
		}
		v, ok := m[string(r)]
		if !ok {
			return "", errors.New("unknown secret " + string(r))
		}
		return v, nil
	}
}

func roundTrip(t *testing.T, w keyring.Wrapper) {
	t.Helper()
	ctx := context.Background()
	pt := []byte("AGE-SECRET-KEY-1EXAMPLEPAYLOAD")
	ct, err := w.Wrap(ctx, pt)
	if err != nil {
		t.Fatalf("wrap: %v", err)
	}
	if bytes.Contains(ct, pt) {
		t.Fatal("ciphertext contains plaintext")
	}
	got, err := w.Unwrap(ctx, ct)
	if err != nil {
		t.Fatalf("unwrap: %v", err)
	}
	if !bytes.Equal(got, pt) {
		t.Fatalf("round trip mismatch: %q", got)
	}
}

func TestWrappersPassphraseAndAge(t *testing.T) {
	id, err := age.GenerateX25519Identity() //nolint:staticcheck // keyring identities are X25519 by design (see keyring package)
	if err != nil {
		t.Fatal(err)
	}
	enc := config.Encryption{Mode: "age", Wrappers: []config.KeyWrapper{
		{Type: "passphrase", Passphrase: "env:PASS"},
		{Type: "age", Recipients: []string{id.Recipient().String()}, Identity: "env:ID"},
	}}
	ws, err := Wrappers(context.Background(), enc, staticSecrets(map[string]string{
		"env:PASS": "correct horse battery staple",
		"env:ID":   id.String(),
	}))
	if err != nil {
		t.Fatal(err)
	}
	if len(ws) != 2 || ws[0].Type() != "passphrase" || ws[1].Type() != "age" {
		t.Fatalf("unexpected wrappers: %v", ws)
	}
	for _, w := range ws {
		roundTrip(t, w)
	}

	// The wrappers are usable end-to-end in a keyring.
	k, err := keyring.Create(context.Background(), ws)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := keyring.Unlock(context.Background(), k.File(), ws[1:]); err != nil {
		t.Fatalf("unlock with age wrapper: %v", err)
	}
}

func TestWrappersNoneAndErrors(t *testing.T) {
	ws, err := Wrappers(context.Background(), config.Encryption{Mode: "none"}, nil)
	if err != nil || ws != nil {
		t.Fatalf("mode none: %v %v", ws, err)
	}
	_, err = Wrappers(context.Background(), config.Encryption{Mode: "age", Wrappers: []config.KeyWrapper{{Type: "passphrase", Passphrase: "env:SHORT"}}},
		staticSecrets(map[string]string{"env:SHORT": "short"}))
	if err == nil || !strings.Contains(err.Error(), "12 characters") {
		t.Fatalf("expected short passphrase error, got %v", err)
	}
	if strings.Contains(err.Error(), "short\"") {
		t.Fatal("error leaks passphrase")
	}
	_, err = Wrappers(context.Background(), config.Encryption{Mode: "age", Wrappers: []config.KeyWrapper{{Type: "bogus"}}}, nil)
	if err == nil {
		t.Fatal("expected unknown type error")
	}
}

// fakeVault implements Vault transit encrypt/decrypt with a trivial reversible
// transform and checks the token.
func fakeVault(t *testing.T, token string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Vault-Token") != token {
			http.Error(w, `{"errors":["permission denied"]}`, http.StatusForbidden)
			return
		}
		if ns := r.Header.Get("X-Vault-Namespace"); ns != "team-a" {
			http.Error(w, `{"errors":["bad namespace"]}`, http.StatusBadRequest)
			return
		}
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/kv-transit/encrypt/bilge-pump-key":
			pt, _ := base64.StdEncoding.DecodeString(body["plaintext"])
			ct := "vault:v1:" + base64.StdEncoding.EncodeToString(reverse(pt))
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"ciphertext": ct}})
		case "/v1/kv-transit/decrypt/bilge-pump-key":
			raw, ok := strings.CutPrefix(body["ciphertext"], "vault:v1:")
			if !ok {
				http.Error(w, `{"errors":["invalid ciphertext"]}`, http.StatusBadRequest)
				return
			}
			b, _ := base64.StdEncoding.DecodeString(raw)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"plaintext": base64.StdEncoding.EncodeToString(reverse(b))}})
		default:
			http.NotFound(w, r)
		}
	}))
}

func reverse(b []byte) []byte {
	out := make([]byte, len(b))
	for i := range b {
		out[len(b)-1-i] = b[i] ^ 0x5a
	}
	return out
}

func TestVaultTransit(t *testing.T) {
	srv := fakeVault(t, "s.EXAMPLETOKEN")
	defer srv.Close()
	t.Setenv("VAULT_TOKEN", "")
	w, err := New(context.Background(), config.KeyWrapper{
		Type: "vault-transit", KeyID: "bilge-pump-key", VaultAddress: srv.URL, VaultMount: "kv-transit",
		VaultToken: "env:VT", VaultNamespace: "team-a",
	}, staticSecrets(map[string]string{"env:VT": "s.EXAMPLETOKEN"}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(w.ID(), "vault-transit:"+srv.URL+"/kv-transit/bilge-pump-key") {
		t.Fatalf("unexpected ID %q", w.ID())
	}
	roundTrip(t, w)

	bad, _ := New(context.Background(), config.KeyWrapper{
		Type: "vault-transit", KeyID: "bilge-pump-key", VaultAddress: srv.URL, VaultMount: "kv-transit",
		VaultToken: "env:VT", VaultNamespace: "team-a",
	}, staticSecrets(map[string]string{"env:VT": "s.WRONGEXAMPLE"}))
	if _, err := bad.Wrap(context.Background(), []byte("x")); err == nil {
		t.Fatal("expected permission error")
	}
}

func TestVaultRequiresToken(t *testing.T) {
	t.Setenv("VAULT_TOKEN", "")
	w, err := New(context.Background(), config.KeyWrapper{Type: "vault-transit", KeyID: "k", VaultAddress: "http://127.0.0.1:1"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Wrap(context.Background(), []byte("x")); err == nil || !strings.Contains(err.Error(), "token") {
		t.Fatalf("expected missing token error, got %v", err)
	}
}

func TestAWSKMS(t *testing.T) {
	var mu sync.Mutex
	var targets []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := r.Header.Get("X-Amz-Target")
		mu.Lock()
		targets = append(targets, target)
		mu.Unlock()
		if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256") {
			http.Error(w, "unsigned", http.StatusForbidden)
			return
		}
		b, _ := io.ReadAll(r.Body)
		var req struct {
			KeyId             string
			Plaintext         []byte
			CiphertextBlob    []byte
			EncryptionContext map[string]string
		}
		if err := json.Unmarshal(b, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		if req.EncryptionContext["app"] != "bilge-pump" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"__type":"InvalidCiphertextException","message":"context mismatch"}`))
			return
		}
		switch target {
		case "TrentService.Encrypt":
			_ = json.NewEncoder(w).Encode(map[string]any{"KeyId": req.KeyId, "CiphertextBlob": reverse(req.Plaintext)})
		case "TrentService.Decrypt":
			_ = json.NewEncoder(w).Encode(map[string]any{"KeyId": req.KeyId, "Plaintext": reverse(req.CiphertextBlob)})
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	t.Setenv("AWS_ENDPOINT_URL_KMS", srv.URL)
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDEXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "EXAMPLEKEYEXAMPLEKEY")
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_CONFIG_FILE", "testdata-does-not-exist")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "testdata-does-not-exist")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")

	w, err := New(context.Background(), config.KeyWrapper{Type: "aws-kms", KeyID: "alias/bilge-pump", Region: "us-east-1"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if w.ID() != "aws-kms:alias/bilge-pump" {
		t.Fatalf("ID = %q", w.ID())
	}
	roundTrip(t, w)
	if len(targets) != 2 {
		t.Fatalf("expected encrypt+decrypt calls, got %v", targets)
	}
}

func TestAzureKeyURLParsing(t *testing.T) {
	r, err := parseAzureKeyURL("https://contoso.vault.azure.net/keys/bilge-pump/0123abcd")
	if err != nil || r.vaultURL != "https://contoso.vault.azure.net" || r.name != "bilge-pump" || r.version != "0123abcd" {
		t.Fatalf("parse with version: %+v %v", r, err)
	}
	r, err = parseAzureKeyURL("https://contoso.managedhsm.azure.net/keys/bilge-pump")
	if err != nil || r.version != "" || r.name != "bilge-pump" {
		t.Fatalf("parse without version: %+v %v", r, err)
	}
	for _, bad := range []string{"", "http://contoso.vault.azure.net/keys/x", "https://contoso.vault.azure.net/secrets/x", "https://contoso.vault.azure.net/keys/"} {
		if _, err := parseAzureKeyURL(bad); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
	w, err := New(context.Background(), config.KeyWrapper{Type: "azure-keyvault", KeyID: "https://contoso.vault.azure.net/keys/bilge-pump"}, nil)
	if err != nil || w.ID() != "azure-keyvault:https://contoso.vault.azure.net/keys/bilge-pump" {
		t.Fatalf("azure wrapper: %v %v", w, err)
	}
	if _, err := w.Unwrap(context.Background(), []byte("not json")); err == nil {
		t.Fatal("expected envelope error")
	}
}

func TestAzureCredentialMapping(t *testing.T) {
	ctx := context.Background()
	if _, err := AzureCloud("AzureGovernment"); err != nil {
		t.Fatal(err)
	}
	if _, err := AzureCloud("Mars"); err == nil {
		t.Fatal("expected unknown cloud error")
	}
	cases := []struct {
		name    string
		auth    config.AzureAuth
		wantErr string
	}{
		{"sp ok", config.AzureAuth{Method: "service-principal", TenantID: "00000000-0000-0000-0000-000000000000", ClientID: "11111111-1111-1111-1111-111111111111", ClientSecret: "env:S"}, ""},
		{"sp missing secret", config.AzureAuth{Method: "service-principal", TenantID: "00000000-0000-0000-0000-000000000000", ClientID: "c"}, "clientSecret"},
		{"sp missing tenant", config.AzureAuth{Method: "service-principal", ClientID: "c", ClientSecret: "env:S"}, "tenantId"},
		{"managed identity", config.AzureAuth{Method: "managed-identity", ClientID: "11111111-1111-1111-1111-111111111111"}, ""},
		{"cli", config.AzureAuth{Method: "azure-cli"}, ""},
		{"cert bad", config.AzureAuth{Method: "certificate", TenantID: "t", ClientID: "c", Certificate: "env:CERT"}, "parsing client certificate"},
		{"pat", config.AzureAuth{Method: "pat", Token: "env:S"}, "does not provide"},
		{"shared key", config.AzureAuth{Method: "shared-key"}, "does not provide"},
	}
	secrets := staticSecrets(map[string]string{"env:S": "EXAMPLE-secret-value", "env:CERT": "not a certificate"})
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cred, err := AzureCredential(ctx, c.auth, secrets)
			if c.wantErr == "" {
				if err != nil || cred == nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("want error containing %q, got %v", c.wantErr, err)
			}
			if strings.Contains(err.Error(), "EXAMPLE-secret-value") {
				t.Fatal("error leaks secret")
			}
		})
	}
}

func TestGCPKeyName(t *testing.T) {
	ck, err := parseGCPKeyName("projects/p/locations/global/keyRings/r/cryptoKeys/k/cryptoKeyVersions/3")
	if err != nil || ck != "projects/p/locations/global/keyRings/r/cryptoKeys/k" {
		t.Fatalf("got %q %v", ck, err)
	}
	if _, err := parseGCPKeyName("projects/p/keyRings/r"); err == nil {
		t.Fatal("expected error")
	}
	w, err := New(context.Background(), config.KeyWrapper{Type: "gcp-kms", KeyID: "projects/p/locations/global/keyRings/r/cryptoKeys/k"}, nil)
	if err != nil || w.ID() != "gcp-kms:projects/p/locations/global/keyRings/r/cryptoKeys/k" {
		t.Fatalf("gcp wrapper: %v %v", w, err)
	}
}

func TestDescribe(t *testing.T) {
	cases := map[string]config.KeyWrapper{
		"Passphrase (from env)":                                    {Type: "passphrase", Passphrase: "env:X"},
		"age recipients (1 key), wrap-only":                        {Type: "age", Recipients: []string{"age1x"}},
		"AWS KMS key alias/k (eu-west-1)":                          {Type: "aws-kms", KeyID: "alias/k", Region: "eu-west-1"},
		"Vault Transit key transit/k at https://vault.example.com": {Type: "vault-transit", KeyID: "k", VaultAddress: "https://vault.example.com"},
	}
	for want, w := range cases {
		if got := Describe(w); got != want {
			t.Errorf("Describe(%s) = %q, want %q", w.Type, got, want)
		}
	}
}

func TestAWSKMSRegionFromARN(t *testing.T) {
	cases := []struct{ keyID, region, want string }{
		{"arn:aws:kms:eu-central-1:111111111111:key/00000000-0000-0000-0000-000000000000", "", "eu-central-1"},
		{"arn:aws-us-gov:kms:us-gov-west-1:111111111111:alias/bilge-pump", "", "us-gov-west-1"},
		{"arn:aws:kms:eu-central-1:111111111111:key/x", "us-east-1", "us-east-1"}, // explicit wins
		{"alias/bilge-pump", "", ""},
		{"00000000-0000-0000-0000-000000000000", "", ""},
		{"arn:aws:s3:::bucket", "", ""},
	}
	for _, c := range cases {
		w, err := newAWS(config.KeyWrapper{Type: "aws-kms", KeyID: c.keyID, Region: c.region})
		if err != nil {
			t.Fatal(err)
		}
		if w.region != c.want {
			t.Errorf("newAWS(%q, region %q).region = %q, want %q", c.keyID, c.region, w.region, c.want)
		}
	}
	if d := Describe(config.KeyWrapper{Type: "aws-kms", KeyID: cases[0].keyID}); !strings.Contains(d, "(eu-central-1)") {
		t.Errorf("Describe = %q", d)
	}
}
