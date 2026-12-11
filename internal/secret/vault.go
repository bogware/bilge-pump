package secret

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	vault "github.com/hashicorp/vault/api"
)

// vaultBackend reads HashiCorp Vault KV v2 secrets. Reference format:
//
//	vault:mount/path/to/secret#field   (field defaults to "value")
//
// The client is configured from the standard environment: VAULT_ADDR,
// VAULT_TOKEN, VAULT_NAMESPACE, VAULT_CACERT, etc.
type vaultBackend struct {
	once   sync.Once
	client *vault.Client
	err    error
	// newClient is overridable in tests.
	newClient func() (*vault.Client, error)
}

func defaultVaultClient() (*vault.Client, error) {
	cfg := vault.DefaultConfig()
	if cfg.Error != nil {
		return nil, cfg.Error
	}
	c, err := vault.NewClient(cfg)
	if err != nil {
		return nil, err
	}
	if c.Token() == "" {
		return nil, errors.New("VAULT_TOKEN is not set")
	}
	return c, nil
}

// parseVaultRef splits "mount/path#field".
func parseVaultRef(v string) (mount, path, field string, err error) {
	ref, field, _ := strings.Cut(v, "#")
	if field == "" {
		field = "value"
	}
	mount, path, ok := strings.Cut(strings.Trim(ref, "/"), "/")
	if !ok || mount == "" || path == "" {
		return "", "", "", errors.New("vault reference must look like vault:mount/path#field")
	}
	return mount, path, field, nil
}

func (b *vaultBackend) Resolve(ctx context.Context, v string) (string, error) {
	mount, path, field, err := parseVaultRef(v)
	if err != nil {
		return "", err
	}
	b.once.Do(func() {
		nc := b.newClient
		if nc == nil {
			nc = defaultVaultClient
		}
		b.client, b.err = nc()
	})
	if b.err != nil {
		return "", fmt.Errorf("vault client: %w", b.err)
	}
	s, err := b.client.KVv2(mount).Get(ctx, path)
	if err != nil {
		return "", fmt.Errorf("reading vault secret: %w", err)
	}
	raw, ok := s.Data[field]
	if !ok {
		return "", fmt.Errorf("vault secret has no field %q", field)
	}
	str, ok := raw.(string)
	if !ok {
		return "", fmt.Errorf("vault secret field %q is not a string", field)
	}
	return str, nil
}

func init() { Register("vault", &vaultBackend{}) }
