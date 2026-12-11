//go:build integration

package azure

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/bloberror"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/storage"
	"github.com/bogware/bilge-pump/internal/storage/storagetest"
)

// Azurite's publicly documented development account (not a secret).
const (
	azuriteAccount = "devstoreaccount1"
	azuriteKey     = "Eby8vdM02xNOcqFlqUwJPLlmEtlCDXJ1OUzFT50uSRZ6IFsuFq2UVErCz4I6tq/K1SZFPTOtr/KBHBeksoGMGw==" // gitleaks:allow
)

func plainLookup(_ context.Context, ref string) (string, error) {
	return strings.TrimPrefix(ref, "plain:"), nil
}

func itBackend(t *testing.T) storage.Backend {
	t.Helper()
	ep := os.Getenv("BILGE_IT_AZURE_ENDPOINT")
	if ep == "" {
		t.Skip("BILGE_IT_AZURE_ENDPOINT not set")
	}
	cfg := config.Storage{Type: "azure", Prefix: "it", Azure: &config.AzureStorage{
		AccountName: azuriteAccount, Container: "bilge-it", Endpoint: ep,
		Auth: config.AzureAuth{Method: "shared-key", AccountKey: "plain:" + azuriteKey},
	}}
	// Create the container through a backend-independent client.
	ctx := context.Background()
	if err := createContainer(ctx, *cfg.Azure); err != nil {
		t.Fatal(err)
	}
	b, err := storage.Open(ctx, "azure-it", cfg, plainLookup)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func createContainer(ctx context.Context, cfg config.AzureStorage) error {
	curl, err := ContainerURL(cfg)
	if err != nil {
		return err
	}
	cred, err := sharedKey(cfg.AccountName, azuriteKey)
	if err != nil {
		return err
	}
	cc, err := newSharedKeyContainer(curl, cred)
	if err != nil {
		return err
	}
	if _, err := cc.Create(ctx, nil); err != nil && !bloberror.HasCode(err, bloberror.ContainerAlreadyExists) {
		return err
	}
	return nil
}

func TestIntegrationConformance(t *testing.T) {
	storagetest.Run(t, itBackend)
}
