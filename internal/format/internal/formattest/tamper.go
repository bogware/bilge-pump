package formattest

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bogware/bilge-pump/internal/crypto/keyring"
	"github.com/bogware/bilge-pump/internal/storage/memory"
)

// Tamper checks that a storage writer without the keys cannot alter,
// forge or downgrade snapshots on an encrypted destination: restore and
// verify must fail.
func Tamper(t *testing.T, kind string) {
	setup := func(t *testing.T) (*Fixture, *memory.Backend, *keyring.Keyring, string) {
		ctx := context.Background()
		fx := NewFixture(t)
		b := memory.New("mem")
		k := Keyring(t)
		fm := Reopen(t, kind, b, k, fx.Git)
		c := fx.Capture(map[string]string{"issues.jsonl": "{\"n\":1}\n"}, nil)
		info, err := fm.Write(ctx, fx.Request(c, c.Manifest.CapturedAt))
		if err != nil {
			t.Fatal(err)
		}
		// Untampered, a fresh reader restores it.
		dir := filepath.Join(t.TempDir(), "ok")
		if err := Reopen(t, kind, b, k, fx.Git).Materialize(ctx, info.ID, dir, nil); err != nil {
			t.Fatalf("untampered restore: %v", err)
		}
		AssertMaterialized(t, fx.Git, dir, c)
		return fx, b, k, info.ID
	}
	evilTar := func(t *testing.T) []byte {
		return Tar(t, TarEntry{"metadata/issues.jsonl", "{}\n"}, TarEntry{"repo.git/hooks/pre-push", "#!/bin/sh\necho pwned\n"})
	}
	cases := map[string]func(t *testing.T, b *memory.Backend, k *keyring.Keyring, d Doc){
		"field changed": func(_ *testing.T, _ *memory.Backend, _ *keyring.Keyring, d Doc) {
			d["tags"] = map[string]any{"policy": "forged"}
		},
		"object replaced with ciphertext to the public recipient": func(t *testing.T, b *memory.Backend, k *keyring.Keyring, d Doc) {
			obj := d.Objects()[len(d.Objects())-1]
			ReplaceObject(t, b, obj, SealToRecipient(t, k, evilTar(t)), obj["codec"].(string))
		},
		"codec downgraded to plaintext": func(t *testing.T, b *memory.Backend, _ *keyring.Keyring, d Doc) {
			for _, obj := range d.Objects() {
				ReplaceObject(t, b, obj, Zstd(t, evilTar(t)), "zstd")
			}
			d["codec"] = "zstd"
		},
		"plaintext manifest embedded": func(_ *testing.T, _ *memory.Backend, _ *keyring.Keyring, d Doc) {
			delete(d, "manifestObject")
			d["manifest"] = map[string]any{"formatVersion": 1, "refs": map[string]any{"refs/heads/main": strings.Repeat("0", 40)}}
		},
		"mac removed": func(_ *testing.T, _ *memory.Backend, _ *keyring.Keyring, d Doc) {
			delete(d, "mac")
			delete(d, "keyId")
			d["encrypted"] = false
		},
		"mac by another identity": func(t *testing.T, _ *memory.Backend, _ *keyring.Keyring, d Doc) {
			other := Keyring(t)
			d["tags"] = map[string]any{"policy": "forged"}
			d["keyId"] = other.CurrentID()
			signRaw(t, other, d)
		},
	}
	for name, tamper := range cases {
		t.Run(name, func(t *testing.T) {
			fx, b, k, id := setup(t)
			key, d := ReadDoc(t, b, id)
			tamper(t, b, k, d)
			WriteDoc(t, b, key, d)
			ExpectFailClosed(t, Reopen(t, kind, b, k, fx.Git), id)
		})
	}
}

// signRaw recomputes the MAC of a raw document with k's identity d.keyId,
// mimicking the MAC construction (the attacker's own key).
func signRaw(t *testing.T, k *keyring.Keyring, d Doc) {
	t.Helper()
	key, err := k.MACKey(d["keyId"].(string), keyring.PurposeSnapshotDocument)
	if err != nil {
		t.Fatal(err)
	}
	delete(d, "mac")
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	m := hmac.New(sha256.New, key)
	m.Write(append([]byte("bilge-pump snapshot document v1\n"), b...))
	d["mac"] = hex.EncodeToString(m.Sum(nil))
}
