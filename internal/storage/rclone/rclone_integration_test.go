//go:build integration

package rclone

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/storage"
	"github.com/bogware/bilge-pump/internal/storage/storagetest"
)

// TestIntegrationRealRclone runs the conformance suite through a real rclone
// binary using its on-the-fly ":local:" remote.
func TestIntegrationRealRclone(t *testing.T) {
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Skip("rclone not installed")
	}
	storagetest.Run(t, func(t *testing.T) storage.Backend {
		b, err := storage.Open(context.Background(), "rclone-it", config.Storage{Type: "rclone", Rclone: &config.RcloneStorage{
			Remote: ":local:" + filepath.ToSlash(t.TempDir()),
		}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return b
	})
}
