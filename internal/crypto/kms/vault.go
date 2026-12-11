package kms

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"

	vault "github.com/hashicorp/vault/api"

	"github.com/bogware/bilge-pump/internal/config"
)

// vaultWrapper wraps with Vault's Transit secrets engine. The ciphertext is
// Vault's "vault:vN:..." string, which carries the key version, so
// unwrapping keeps working after `vault write transit/keys/K/rotate`.
type vaultWrapper struct {
	cfg     config.KeyWrapper
	mount   string
	secrets SecretFunc

	once   sync.Once
	client *vault.Client
	err    error
}

func newVault(_ context.Context, w config.KeyWrapper, secrets SecretFunc) (*vaultWrapper, error) {
	if w.KeyID == "" {
		return nil, errors.New("keyId (transit key name) is required")
	}
	if w.VaultAddress == "" {
		return nil, errors.New("vaultAddress is required")
	}
	m := strings.Trim(w.VaultMount, "/")
	if m == "" {
		m = "transit"
	}
	return &vaultWrapper{cfg: w, mount: m, secrets: secrets}, nil
}

func (v *vaultWrapper) Type() string { return "vault-transit" }

// ID includes the address and mount so the same key name on different
// Vault clusters is not confused.
func (v *vaultWrapper) ID() string {
	return "vault-transit:" + strings.TrimRight(v.cfg.VaultAddress, "/") + "/" + v.mount + "/" + v.cfg.KeyID
}

func (v *vaultWrapper) vault(ctx context.Context) (*vault.Client, error) {
	v.once.Do(func() {
		vc := vault.DefaultConfig()
		if vc.Error != nil {
			v.err = fmt.Errorf("vault config: %w", vc.Error)
			return
		}
		vc.Address = v.cfg.VaultAddress
		c, err := vault.NewClient(vc)
		if err != nil {
			v.err = fmt.Errorf("vault client: %w", err)
			return
		}
		if v.cfg.VaultToken != "" {
			if v.secrets == nil {
				v.err = errors.New("no secret resolver configured")
				return
			}
			tok, err := v.secrets(ctx, v.cfg.VaultToken)
			if err != nil {
				v.err = err
				return
			}
			c.SetToken(tok)
		}
		if c.Token() == "" {
			v.err = errors.New("no Vault token: set vaultToken or VAULT_TOKEN")
			return
		}
		if v.cfg.VaultNamespace != "" {
			c.SetNamespace(v.cfg.VaultNamespace)
		}
		v.client = c
	})
	return v.client, v.err
}

func (v *vaultWrapper) Wrap(ctx context.Context, plaintext []byte) ([]byte, error) {
	c, err := v.vault(ctx)
	if err != nil {
		return nil, err
	}
	s, err := c.Logical().WriteWithContext(ctx, v.mount+"/encrypt/"+v.cfg.KeyID, map[string]any{
		"plaintext": base64.StdEncoding.EncodeToString(plaintext),
	})
	if err != nil {
		return nil, fmt.Errorf("vault transit encrypt: %w", err)
	}
	if s == nil || s.Data == nil {
		return nil, errors.New("vault transit encrypt: empty response")
	}
	ct, ok := s.Data["ciphertext"].(string)
	if !ok || !strings.HasPrefix(ct, "vault:") {
		return nil, errors.New("vault transit encrypt: response has no ciphertext")
	}
	return []byte(ct), nil
}

func (v *vaultWrapper) Unwrap(ctx context.Context, ciphertext []byte) ([]byte, error) {
	c, err := v.vault(ctx)
	if err != nil {
		return nil, err
	}
	s, err := c.Logical().WriteWithContext(ctx, v.mount+"/decrypt/"+v.cfg.KeyID, map[string]any{
		"ciphertext": string(ciphertext),
	})
	if err != nil {
		return nil, fmt.Errorf("vault transit decrypt: %w", err)
	}
	if s == nil || s.Data == nil {
		return nil, errors.New("vault transit decrypt: empty response")
	}
	b64, ok := s.Data["plaintext"].(string)
	if !ok {
		return nil, errors.New("vault transit decrypt: response has no plaintext")
	}
	pt, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("vault transit decrypt: invalid plaintext encoding: %w", err)
	}
	return pt, nil
}
