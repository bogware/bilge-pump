package sftp

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/bogware/bilge-pump/internal/config"
)

func lookup(_ context.Context, ref string) (string, error) {
	return strings.TrimPrefix(ref, "plain:"), nil
}

func TestSSHConfigRequiresHostKeyPolicy(t *testing.T) {
	_, err := SSHConfig(context.Background(), config.SFTPStorage{Username: "u", Password: "plain:pw-example"}, lookup)
	if err == nil || !strings.Contains(err.Error(), "knownHosts") {
		t.Fatalf("expected knownHosts error, got %v", err)
	}
	if _, err := SSHConfig(context.Background(), config.SFTPStorage{Username: "u", InsecureIgnoreHostKey: true}, lookup); err == nil {
		t.Fatal("expected error without credentials")
	}
}

func TestSSHConfigPrivateKey(t *testing.T) {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	blk, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := string(pem.EncodeToMemory(blk))
	sc, err := SSHConfig(context.Background(), config.SFTPStorage{Username: "u", PrivateKey: config.SecretRef("plain:" + keyPEM), InsecureIgnoreHostKey: true}, lookup)
	if err != nil {
		t.Fatal(err)
	}
	if sc.User != "u" || len(sc.Auth) != 1 {
		t.Fatalf("unexpected config: %+v", sc)
	}
	if _, err := SSHConfig(context.Background(), config.SFTPStorage{Username: "u", PrivateKey: "plain:garbage", InsecureIgnoreHostKey: true}, lookup); err == nil {
		t.Fatal("expected parse error")
	}
}
