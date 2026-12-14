//go:build integration

package kms

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"

	"github.com/bogware/bilge-pump/internal/config"
)

// Integration tests against real cloud key services. They are configured
// only through environment variables (nothing account specific is
// hard-coded) and skip when unset:
//
//	BILGE_PUMP_IT_AWS_KMS_KEY        key ARN of a symmetric AWS KMS key
//	BILGE_PUMP_IT_AWS_KMS_ALIAS      optional alias (alias/NAME) of the same key
//	BILGE_PUMP_IT_AZURE_KV_KEY       Key Vault RSA key URL (https://VAULT.vault.azure.net/keys/NAME)
//	BILGE_PUMP_IT_AZURE_KV_AUTH      optional auth method for the Key Vault wrapper (default "default")
//
// AWS credentials come from the default chain, Azure from the selected method.

func itRoundTrip(t *testing.T, w config.KeyWrapper) []byte {
	t.Helper()
	ctx := context.Background()
	kw, err := New(ctx, w, nil)
	if err != nil {
		t.Fatal(err)
	}
	pt := []byte("AGE-SECRET-KEY-1INTEGRATIONTESTPAYLOAD0123456789ABCDEFGHIJKLMNOPQRSTUVWX")
	ct, err := kw.Wrap(ctx, pt)
	if err != nil {
		t.Fatalf("wrap: %v", err)
	}
	if bytes.Contains(ct, pt) {
		t.Fatal("ciphertext contains plaintext")
	}
	got, err := kw.Unwrap(ctx, ct)
	if err != nil {
		t.Fatalf("unwrap: %v", err)
	}
	if !bytes.Equal(got, pt) {
		t.Fatal("round trip mismatch")
	}
	return ct
}

func TestIntegrationAWSKMS(t *testing.T) {
	key := os.Getenv("BILGE_PUMP_IT_AWS_KMS_KEY")
	if key == "" {
		t.Skip("BILGE_PUMP_IT_AWS_KMS_KEY not set")
	}
	region := regionFromKeyARN(key)
	ct := itRoundTrip(t, config.KeyWrapper{Type: "aws-kms", KeyID: key, Region: region})

	t.Run("RegionFromARN", func(t *testing.T) {
		// A key ARN carries its region; the wrapper must not depend on the
		// ambient default region (which may point elsewhere).
		other := "eu-west-1"
		if region == other {
			other = "us-west-2"
		}
		t.Setenv("AWS_REGION", other)
		t.Setenv("AWS_DEFAULT_REGION", other)
		kw, err := New(context.Background(), config.KeyWrapper{Type: "aws-kms", KeyID: key}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := kw.Unwrap(context.Background(), ct); err != nil {
			t.Fatalf("unwrap with ambient region %s: %v", other, err)
		}
	})

	if alias := os.Getenv("BILGE_PUMP_IT_AWS_KMS_ALIAS"); alias != "" {
		t.Run("Alias", func(t *testing.T) {
			kw, err := New(context.Background(), config.KeyWrapper{Type: "aws-kms", KeyID: alias, Region: region}, nil)
			if err != nil {
				t.Fatal(err)
			}
			// Ciphertext made with the key ARN unwraps through the alias.
			if _, err := kw.Unwrap(context.Background(), ct); err != nil {
				t.Fatalf("unwrap via alias: %v", err)
			}
			itRoundTrip(t, config.KeyWrapper{Type: "aws-kms", KeyID: alias, Region: region})
		})
	}

	t.Run("TamperedCiphertextRejected", func(t *testing.T) {
		kw, _ := New(context.Background(), config.KeyWrapper{Type: "aws-kms", KeyID: key, Region: region}, nil)
		bad := append([]byte(nil), ct...)
		bad[len(bad)/2] ^= 0xff
		if _, err := kw.Unwrap(context.Background(), bad); err == nil {
			t.Fatal("tampered ciphertext unwrapped")
		}
	})
}

func TestIntegrationAzureKeyVault(t *testing.T) {
	key := os.Getenv("BILGE_PUMP_IT_AZURE_KV_KEY")
	if key == "" {
		t.Skip("BILGE_PUMP_IT_AZURE_KV_KEY not set")
	}
	auth := &config.AzureAuth{Method: os.Getenv("BILGE_PUMP_IT_AZURE_KV_AUTH")}
	ct := itRoundTrip(t, config.KeyWrapper{Type: "azure-keyvault", KeyID: key, Azure: auth})
	if !strings.Contains(string(ct), `"v":"`) {
		t.Fatalf("envelope does not record the key version: %s", ct)
	}
	t.Run("VersionlessURLUnwrapsAfterRotation", func(t *testing.T) {
		// The envelope pins the key version, so a wrapper configured with a
		// versionless URL still unwraps old ciphertexts.
		kw, err := New(context.Background(), config.KeyWrapper{Type: "azure-keyvault", KeyID: strings.TrimRight(key, "/"), Azure: auth}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := kw.Unwrap(context.Background(), ct); err != nil {
			t.Fatal(err)
		}
	})
}
