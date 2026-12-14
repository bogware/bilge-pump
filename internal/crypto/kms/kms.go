// Package kms builds keyring.Wrapper implementations from configuration:
// passphrase and age wrappers (delegating to package keyring) plus cloud key
// management services — AWS KMS, Azure Key Vault, Google Cloud KMS and
// HashiCorp Vault Transit.
//
// KMS wrappers only ever see the destination's age identity (74 bytes); bulk
// data never leaves the host. Every wrapper binds its ciphertext to bilge-pump
// through an encryption context / additional authenticated data where the
// service supports it.
package kms

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/crypto/keyring"
)

// SecretFunc resolves secret references.
type SecretFunc func(context.Context, config.SecretRef) (string, error)

// aad is bound to every KMS ciphertext (encryption context / AAD).
const aad = "bilge-pump"

// Wrappers builds one keyring.Wrapper per configured key wrapper. It returns
// nil when encryption is disabled.
func Wrappers(ctx context.Context, enc config.Encryption, secrets SecretFunc) ([]keyring.Wrapper, error) {
	if enc.Mode == "none" {
		return nil, nil
	}
	if secrets == nil {
		secrets = func(context.Context, config.SecretRef) (string, error) {
			return "", errors.New("no secret resolver configured")
		}
	}
	out := make([]keyring.Wrapper, 0, len(enc.Wrappers))
	for i, w := range enc.Wrappers {
		kw, err := New(ctx, w, secrets)
		if err != nil {
			return nil, fmt.Errorf("encryption.wrappers[%d] (%s): %w", i, w.Type, err)
		}
		out = append(out, kw)
	}
	return out, nil
}

// New builds a single wrapper.
func New(ctx context.Context, w config.KeyWrapper, secrets SecretFunc) (keyring.Wrapper, error) {
	switch w.Type {
	case "passphrase":
		p, err := secrets(ctx, w.Passphrase)
		if err != nil {
			return nil, err
		}
		if p == "" {
			return nil, errors.New("passphrase is empty")
		}
		return keyring.NewPassphraseWrapper(p)
	case "age":
		id, err := secrets(ctx, w.Identity)
		if err != nil {
			return nil, err
		}
		return keyring.NewAgeWrapper(w.Recipients, id)
	case "aws-kms":
		return newAWS(w)
	case "azure-keyvault":
		return newAzure(ctx, w, secrets)
	case "gcp-kms":
		return newGCP(ctx, w, secrets)
	case "vault-transit":
		return newVault(ctx, w, secrets)
	default:
		return nil, fmt.Errorf("unknown key wrapper type %q", w.Type)
	}
}

// Describe returns a human readable, secret-free description of a wrapper
// for the wizard and web console.
func Describe(w config.KeyWrapper) string {
	switch w.Type {
	case "passphrase":
		return "Passphrase (" + refScheme(w.Passphrase) + ")"
	case "age":
		n := len(w.Recipients)
		s := fmt.Sprintf("age recipients (%d key", n)
		if n != 1 {
			s += "s"
		}
		s += ")"
		if w.Identity == "" {
			s += ", wrap-only"
		}
		return s
	case "aws-kms":
		r := w.Region
		if r == "" {
			r = regionFromKeyARN(w.KeyID)
		}
		if r == "" {
			r = "default region"
		}
		return fmt.Sprintf("AWS KMS key %s (%s)", w.KeyID, r)
	case "azure-keyvault":
		return "Azure Key Vault key " + w.KeyID
	case "gcp-kms":
		return "Google Cloud KMS key " + w.KeyID
	case "vault-transit":
		m := w.VaultMount
		if m == "" {
			m = "transit"
		}
		return fmt.Sprintf("Vault Transit key %s/%s at %s", m, w.KeyID, w.VaultAddress)
	default:
		return w.Type
	}
}

func refScheme(r config.SecretRef) string {
	s, _, ok := strings.Cut(string(r), ":")
	if !ok || s == "" {
		return "unset"
	}
	return "from " + s
}
