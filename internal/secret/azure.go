package secret

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/security/keyvault/azsecrets"
)

// azureKVBackend resolves "azure-kv:vault-name/secret-name[/version]" using
// DefaultAzureCredential (environment, workload identity, managed identity,
// Azure CLI). vault-name may also be a full host name
// (e.g. "contoso.vault.usgovcloudapi.net") for sovereign clouds.
type azureKVBackend struct {
	credOnce sync.Once
	cred     azcore.TokenCredential
	credErr  error

	mu      sync.Mutex
	clients map[string]*azsecrets.Client
}

// parseAzureKVRef returns the vault URL, secret name and version.
func parseAzureKVRef(v string) (vaultURL, name, version string, err error) {
	parts := strings.Split(strings.Trim(v, "/"), "/")
	if len(parts) < 2 || len(parts) > 3 || parts[0] == "" || parts[1] == "" {
		return "", "", "", errors.New("azure-kv reference must look like azure-kv:vault-name/secret-name[/version]")
	}
	host := parts[0]
	if !strings.Contains(host, ".") {
		host += ".vault.azure.net"
	}
	if len(parts) == 3 {
		version = parts[2]
	}
	return "https://" + host, parts[1], version, nil
}

func (b *azureKVBackend) client(vaultURL string) (*azsecrets.Client, error) {
	b.credOnce.Do(func() {
		b.cred, b.credErr = azidentity.NewDefaultAzureCredential(nil)
	})
	if b.credErr != nil {
		return nil, fmt.Errorf("azure credential: %w", b.credErr)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.clients == nil {
		b.clients = map[string]*azsecrets.Client{}
	}
	if c, ok := b.clients[vaultURL]; ok {
		return c, nil
	}
	c, err := azsecrets.NewClient(vaultURL, b.cred, nil)
	if err != nil {
		return nil, err
	}
	b.clients[vaultURL] = c
	return c, nil
}

func (b *azureKVBackend) Resolve(ctx context.Context, v string) (string, error) {
	vaultURL, name, version, err := parseAzureKVRef(v)
	if err != nil {
		return "", err
	}
	c, err := b.client(vaultURL)
	if err != nil {
		return "", err
	}
	resp, err := c.GetSecret(ctx, name, version, nil)
	if err != nil {
		return "", fmt.Errorf("azure key vault: %w", err)
	}
	if resp.Value == nil {
		return "", errors.New("azure key vault returned an empty secret")
	}
	return *resp.Value, nil
}

func init() { Register("azure-kv", &azureKVBackend{}) }
