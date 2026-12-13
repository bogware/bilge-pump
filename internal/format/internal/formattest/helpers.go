package formattest

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"
	"github.com/klauspost/compress/zstd"

	"github.com/bogware/bilge-pump/internal/crypto/keyring"
	"github.com/bogware/bilge-pump/internal/format"
	"github.com/bogware/bilge-pump/internal/gitx"
	"github.com/bogware/bilge-pump/internal/storage"
	"github.com/bogware/bilge-pump/internal/storage/memory"
)

// Doc is a raw snapshot document as stored, for tamper tests.
type Doc map[string]any

// DocKeyOf returns the storage key of a snapshot's snapshot.json.
func DocKeyOf(t *testing.T, b *memory.Backend, id string) string {
	t.Helper()
	for _, k := range b.Keys() {
		if strings.HasSuffix(k, "/snapshots/"+id+"/snapshot.json") {
			return k
		}
	}
	t.Fatalf("no snapshot.json for %s", id)
	return ""
}

// ReadRaw returns an object's stored bytes.
func ReadRaw(t *testing.T, b storage.Backend, key string) []byte {
	t.Helper()
	rc, err := b.Get(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// PutRaw overwrites an object.
func PutRaw(t *testing.T, b storage.Backend, key string, data []byte) {
	t.Helper()
	if err := b.Put(context.Background(), key, bytes.NewReader(data), int64(len(data)), storage.PutOptions{}); err != nil {
		t.Fatal(err)
	}
}

// ReadDoc decodes a snapshot's stored snapshot.json.
func ReadDoc(t *testing.T, b *memory.Backend, id string) (string, Doc) {
	t.Helper()
	key := DocKeyOf(t, b, id)
	var d Doc
	if err := json.Unmarshal(ReadRaw(t, b, key), &d); err != nil {
		t.Fatal(err)
	}
	return key, d
}

// WriteDoc stores a (tampered) snapshot document.
func WriteDoc(t *testing.T, b *memory.Backend, key string, d Doc) {
	t.Helper()
	data, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	PutRaw(t, b, key, data)
}

// Objects returns the document's object list.
func (d Doc) Objects() []map[string]any {
	raw, _ := d["objects"].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, o := range raw {
		if m, ok := o.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// Object returns the object entry with the given logical name.
func (d Doc) Object(t *testing.T, name string) map[string]any {
	t.Helper()
	for _, o := range d.Objects() {
		if o["name"] == name {
			return o
		}
	}
	t.Fatalf("snapshot has no object %s", name)
	return nil
}

// ReplaceObject stores data as the object's new content and updates its
// size, hash and codec in the document, as a storage writer could.
func ReplaceObject(t *testing.T, b storage.Backend, obj map[string]any, data []byte, codec string) {
	t.Helper()
	PutRaw(t, b, obj["key"].(string), data)
	sum := sha256.Sum256(data)
	obj["sha256"] = hex.EncodeToString(sum[:])
	obj["size"] = len(data)
	obj["codec"] = codec
}

// TarEntry is one entry of a test archive.
type TarEntry struct {
	Name, Body string
}

// Tar builds a tar archive.
func Tar(t *testing.T, entries ...TarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: e.Name, Size: int64(len(e.Body)), Mode: 0o755}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(tw, e.Body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// Zstd compresses data.
func Zstd(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// SealToRecipient compresses and age-encrypts data to the keyring's public
// recipient: what anyone with write access to storage can produce.
func SealToRecipient(t *testing.T, k *keyring.Keyring, data []byte) []byte {
	t.Helper()
	r, err := age.ParseHybridRecipient(k.Recipient())
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	w, err := age.Encrypt(&buf, r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(Zstd(t, data)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// Reopen opens the format again with an empty cache, as another host (or a
// restore after a disaster) would.
func Reopen(t *testing.T, kind string, b storage.Backend, k *keyring.Keyring, g gitx.Engine) format.Format {
	t.Helper()
	fm, err := format.Open(context.Background(), Options(t, kind, b, k, g))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fm.Close() })
	return fm
}

// ExpectFailClosed asserts that restoring and verifying a snapshot fail.
func ExpectFailClosed(t *testing.T, fm format.Format, id string) {
	t.Helper()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "restore")
	if err := fm.Materialize(ctx, id, dir, nil); err == nil {
		t.Fatal("materialize of tampered snapshot succeeded")
	}
	rep, err := fm.Verify(ctx, format.VerifyOptions{ReadDataPercent: 100})
	if err == nil && rep.OK() {
		t.Fatal("verify of tampered snapshot succeeded")
	}
}
