//go:build integration

package gcs

import (
	"context"
	"os"
	"testing"

	gstorage "cloud.google.com/go/storage"
	"google.golang.org/api/option"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/storage"
	"github.com/bogware/bilge-pump/internal/storage/storagetest"
)

func itBackend(t *testing.T) storage.Backend {
	t.Helper()
	ep := os.Getenv("BILGE_PUMP_IT_GCS_ENDPOINT")
	if ep == "" {
		t.Skip("BILGE_PUMP_IT_GCS_ENDPOINT not set")
	}
	ctx := context.Background()
	c, err := gstorage.NewClient(ctx, option.WithEndpoint(ep), option.WithoutAuthentication(), gstorage.WithJSONReads())
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Bucket("bilge-pump-it").Create(ctx, "bilge-pump-test-project", nil) // ignore "already exists"
	c.Close()
	b, err := storage.Open(ctx, "gcs-it", config.Storage{Type: "gcs", Prefix: "it", GCS: &config.GCSStorage{Bucket: "bilge-pump-it", Endpoint: ep}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestIntegrationConformance(t *testing.T) {
	storagetest.Run(t, itBackend)
}
