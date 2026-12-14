//go:build integration

package webdav

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/storage"
	"github.com/bogware/bilge-pump/internal/storage/storagetest"
)

func itBackend(t *testing.T) storage.Backend {
	t.Helper()
	u := os.Getenv("BILGE_PUMP_IT_WEBDAV_URL")
	if u == "" {
		t.Skip("BILGE_PUMP_IT_WEBDAV_URL not set")
	}
	// Throwaway credentials of the emulator in deploy/docker/compose.test.yaml.
	b, err := storage.Open(context.Background(), "webdav-it", config.Storage{Type: "webdav", Prefix: "it", WebDAV: &config.WebDAVStorage{
		URL: u, Username: "bilgepumptest", Password: "plain:bilge-pump-test-only",
	}}, func(_ context.Context, ref string) (string, error) { return strings.TrimPrefix(ref, "plain:"), nil })
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestIntegrationConformance(t *testing.T) {
	storagetest.Run(t, itBackend)
}
