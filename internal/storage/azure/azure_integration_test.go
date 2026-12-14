//go:build integration

package azure

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/bloberror"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/storage"
	"github.com/bogware/bilge-pump/internal/storage/storagetest"
)

// The suite runs against one of two targets:
//
//   - the Azurite emulator, selected by BILGE_PUMP_IT_AZURE_ENDPOINT. The
//     container is created on demand.
//   - a real storage account, selected by BILGE_PUMP_IT_AZURE_ACCOUNT and
//     BILGE_PUMP_IT_AZURE_CONTAINER (which must exist). BILGE_PUMP_IT_AZURE_AUTH picks
//     the Entra ID method (default "azure-cli"). Immutability tests need
//     version-level immutability support on the container; they only use
//     unlocked (governance) policies of a few seconds, so everything they
//     write can be cleaned up.
//
// Nothing account specific is hard-coded here.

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
	ctx := context.Background()
	var cfg config.Storage
	if ep := os.Getenv("BILGE_PUMP_IT_AZURE_ENDPOINT"); ep != "" {
		cfg = config.Storage{Type: "azure", Prefix: "it", Azure: &config.AzureStorage{
			AccountName: azuriteAccount, Container: "bilge-pump-it", Endpoint: ep,
			Auth: config.AzureAuth{Method: "shared-key", AccountKey: "plain:" + azuriteKey},
		}}
		// Create the container through a backend-independent client.
		if err := createContainer(ctx, *cfg.Azure); err != nil {
			t.Fatal(err)
		}
	} else {
		account, ctr := os.Getenv("BILGE_PUMP_IT_AZURE_ACCOUNT"), os.Getenv("BILGE_PUMP_IT_AZURE_CONTAINER")
		if account == "" || ctr == "" {
			t.Skip("neither BILGE_PUMP_IT_AZURE_ENDPOINT nor BILGE_PUMP_IT_AZURE_ACCOUNT/BILGE_PUMP_IT_AZURE_CONTAINER set")
		}
		method := os.Getenv("BILGE_PUMP_IT_AZURE_AUTH")
		if method == "" {
			method = "azure-cli"
		}
		cfg = config.Storage{Type: "azure", Prefix: "it", Azure: &config.AzureStorage{
			AccountName: account, Container: ctr, Auth: config.AzureAuth{Method: method},
		}}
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

func wormBackend(t *testing.T) *Backend {
	t.Helper()
	b := itBackend(t).(*Backend)
	if !b.Capabilities().ObjectLock {
		_ = b.Close()
		t.Skip("container does not have version-level immutability support")
	}
	return b
}

// blobVersions lists every version of a blob (current and previous).
func blobVersions(t *testing.T, b *Backend, key string) []string {
	t.Helper()
	name, err := b.blobName(key)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	pager := b.cc.NewListBlobsFlatPager(&container.ListBlobsFlatOptions{
		Prefix: to.Ptr(name), Include: container.ListBlobsInclude{Versions: true},
	})
	for pager.More() {
		page, err := pager.NextPage(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range page.Segment.BlobItems {
			if it.Name != nil && *it.Name == name && it.VersionID != nil {
				out = append(out, *it.VersionID)
			}
		}
	}
	return out
}

func TestIntegrationConformance(t *testing.T) {
	storagetest.Run(t, itBackend)
}

func TestIntegrationImmutable(t *testing.T) {
	storagetest.RunImmutable(t, func(t *testing.T) storage.Backend { return wormBackend(t) }, 5*time.Second)
}

// TestIntegrationDeleteRemovesVersions checks that Delete on a versioned
// container removes previous versions too, like the S3 backend does;
// otherwise deleted snapshots keep accruing storage charges.
func TestIntegrationDeleteRemovesVersions(t *testing.T) {
	b := wormBackend(t)
	defer b.Close()
	ctx := context.Background()
	key := "versions/" + time.Now().Format("20060102T150405.000000000")
	for _, s := range []string{"v1", "v2", "v3"} {
		if err := b.Put(ctx, key, strings.NewReader(s), int64(len(s)), storage.PutOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(blobVersions(t, b, key)); n < 3 {
		t.Fatalf("expected 3 versions before delete, found %d", n)
	}
	if err := b.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	if vs := blobVersions(t, b, key); len(vs) != 0 {
		t.Fatalf("%d versions left after Delete", len(vs))
	}
}

// TestIntegrationLockedPreviousVersion: overwriting a locked blob keeps the
// locked data as a previous version; Delete must refuse (ErrImmutable)
// rather than report success while protected data remains.
func TestIntegrationLockedPreviousVersion(t *testing.T) {
	b := wormBackend(t)
	defer b.Close()
	ctx := context.Background()
	key := "locked-prev/" + time.Now().Format("20060102T150405.000000000")
	until := time.Now().Add(6 * time.Second).Truncate(time.Second).Add(time.Second)
	if err := b.Put(ctx, key, strings.NewReader("locked"), 6, storage.PutOptions{Retention: storage.RetentionGovernance, RetainUntil: until}); err != nil {
		t.Fatal(err)
	}
	if err := b.Put(ctx, key, strings.NewReader("new"), 3, storage.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := b.Delete(ctx, key); !errors.Is(err, storage.ErrImmutable) {
		t.Fatalf("Delete with a locked previous version: want ErrImmutable, got %v", err)
	}
	time.Sleep(time.Until(until) + 2*time.Second)
	if err := b.Delete(ctx, key); err != nil {
		t.Fatalf("Delete after expiry: %v", err)
	}
	if vs := blobVersions(t, b, key); len(vs) != 0 {
		t.Fatalf("%d versions left after Delete", len(vs))
	}
}

// TestIntegrationLockIsEnforced proves the service itself refuses to delete
// a blob version under an active policy (not only bilge-pump's pre-check).
func TestIntegrationLockIsEnforced(t *testing.T) {
	b := wormBackend(t)
	defer b.Close()
	ctx := context.Background()
	key := "lock-enforced/" + time.Now().Format("20060102T150405.000000000")
	until := time.Now().Add(6 * time.Second).Truncate(time.Second).Add(time.Second)
	if err := b.Put(ctx, key, strings.NewReader("x"), 1, storage.PutOptions{Retention: storage.RetentionGovernance, RetainUntil: until}); err != nil {
		t.Fatal(err)
	}
	vs := blobVersions(t, b, key)
	if len(vs) != 1 {
		t.Fatalf("versions = %v", vs)
	}
	name, _ := b.blobName(key)
	// A plain delete of the base blob must be refused by the service.
	if _, err := b.cc.NewBlobClient(name).Delete(ctx, nil); err == nil {
		// Some service versions turn the protected current version into a
		// previous version instead; that version must then be undeletable.
		vc, verr := b.cc.NewBlobClient(name).WithVersionID(vs[0])
		if verr != nil {
			t.Fatal(verr)
		}
		if _, err := vc.Delete(ctx, nil); err == nil {
			t.Fatal("service accepted deleting a locked blob version")
		} else if !errors.Is(mapErr(err), storage.ErrImmutable) {
			t.Fatalf("version delete: want an immutability error from the service, got %v", err)
		}
	} else if !errors.Is(mapErr(err), storage.ErrImmutable) {
		t.Fatalf("want an immutability error from the service, got %v", err)
	}
	time.Sleep(time.Until(until) + 2*time.Second)
	if err := b.Delete(ctx, key); err != nil {
		t.Fatalf("Delete after expiry: %v", err)
	}
}
