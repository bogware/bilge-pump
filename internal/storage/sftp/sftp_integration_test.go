//go:build integration

package sftp

import (
	"context"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/storage"
	"github.com/bogware/bilge-pump/internal/storage/internal/vfs"
	"github.com/bogware/bilge-pump/internal/storage/storagetest"
)

func itBackend(t *testing.T) storage.Backend {
	t.Helper()
	addr := os.Getenv("BILGE_PUMP_IT_SFTP_ADDR")
	if addr == "" {
		t.Skip("BILGE_PUMP_IT_SFTP_ADDR not set")
	}
	host, portS, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(portS)
	// Throwaway credentials of the emulator in deploy/docker/compose.test.yaml.
	b, err := storage.Open(context.Background(), "sftp-it", config.Storage{Type: "sftp", Prefix: "it", SFTP: &config.SFTPStorage{
		Host: host, Port: port, Username: "bilgepumptest", Password: "plain:bilge-pump-test-only",
		Path: "/upload", InsecureIgnoreHostKey: true,
	}}, lookup)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestIntegrationConformance(t *testing.T) {
	storagetest.Run(t, itBackend)
}

func TestIntegrationReconnect(t *testing.T) {
	b := itBackend(t)
	defer b.Close()
	ctx := context.Background()
	if err := b.Put(ctx, "reconnect/a", stringsReader("one"), 3, storage.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	d := b.(interface{ Driver() vfs.Driver }).Driver().(*driver)
	d.mu.Lock()
	d.conn.Close() // simulate a dropped connection
	d.mu.Unlock()
	if _, err := b.Stat(ctx, "reconnect/a"); err != nil {
		t.Fatalf("stat after drop: %v", err)
	}
	if err := b.Put(ctx, "reconnect/b", stringsReader("two"), 3, storage.PutOptions{}); err != nil {
		t.Fatalf("put after reconnect: %v", err)
	}
	_ = b.Delete(ctx, "reconnect/a")
	_ = b.Delete(ctx, "reconnect/b")
}

func stringsReader(s string) *strings.Reader { return strings.NewReader(s) }
