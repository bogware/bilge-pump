package format

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/crypto/keyring"
)

func testKeyring(t *testing.T) *keyring.Keyring {
	t.Helper()
	w, err := keyring.NewPassphraseWrapper("example-passphrase-for-tests")
	if err != nil {
		t.Fatal(err)
	}
	w.WorkFactor = 10
	k, err := keyring.Create(context.Background(), []keyring.Wrapper{w})
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestSealerCombinations(t *testing.T) {
	k := testKeyring(t)
	payload := []byte(strings.Repeat("bilge-pump pump sealer payload ", 5000))
	for _, alg := range []string{"zstd", "gzip", "s2", "none", ""} {
		for _, enc := range []bool{false, true} {
			var kr *keyring.Keyring
			if enc {
				kr = k
			}
			s, err := NewSealer(config.Compression{Algorithm: alg, Level: 3}, kr)
			if err != nil {
				t.Fatal(err)
			}
			var buf bytes.Buffer
			w, err := s.Seal(&buf)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.Write(payload); err != nil {
				t.Fatal(err)
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			codec := s.Codec()
			if enc != CodecEncrypted(codec) {
				t.Fatalf("codec %q encryption flag mismatch", codec)
			}
			if enc && bytes.Contains(buf.Bytes(), []byte("bilge-pump pump")) {
				t.Fatalf("%s: plaintext visible", codec)
			}
			r, err := s.Open(bytes.NewReader(buf.Bytes()), codec)
			if err != nil {
				t.Fatalf("%s: %v", codec, err)
			}
			got, err := io.ReadAll(r)
			r.Close()
			if err != nil || !bytes.Equal(got, payload) {
				t.Fatalf("%s: round trip failed: %v", codec, err)
			}
			if enc {
				if _, err := OpenCodec(bytes.NewReader(buf.Bytes()), codec, nil); err == nil {
					t.Fatalf("%s: decrypt without keyring should fail", codec)
				}
			}
		}
	}
}

func TestCodecParsing(t *testing.T) {
	cases := map[string]string{"zstd+age": ".zst.age", "gzip": ".gz", "age": ".age", "none": "", "s2+age": ".s2.age"}
	for c, ext := range cases {
		if _, err := ParseCodec(c); err != nil {
			t.Fatalf("%s: %v", c, err)
		}
		if got := CodecExt(c); got != ext {
			t.Fatalf("%s: ext %q want %q", c, got, ext)
		}
	}
	for _, bad := range []string{"age+zstd", "lz4", "zstd+gzip+age+x"} {
		if _, err := ParseCodec(bad); err == nil {
			t.Fatalf("%s should be rejected", bad)
		}
	}
	if _, err := NewSealer(config.Compression{Algorithm: "brotli"}, nil); err == nil {
		t.Fatal("unknown compression accepted")
	}
}

// On an encrypted destination (a keyring is present) plaintext codecs are
// refused: the codec is recorded in unauthenticated places.
func TestOpenCodecRequiresEncryptionWithKeyring(t *testing.T) {
	k := testKeyring(t)
	for _, codec := range []string{"", "none", "zstd", "gzip", "s2"} {
		if _, err := OpenCodec(bytes.NewReader([]byte("plaintext")), codec, k); !errors.Is(err, ErrNotEncrypted) {
			t.Errorf("codec %q accepted with a keyring: %v", codec, err)
		}
	}
	s, err := NewSealer(config.Compression{Algorithm: "zstd"}, k)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Open(bytes.NewReader(nil), "zstd"); !errors.Is(err, ErrNotEncrypted) {
		t.Errorf("sealer opened a plaintext codec: %v", err)
	}
	for codec, want := range map[string]bool{"zstd+age": true, "age": true, "zstd": false, "xage": false, "age+zstd": false} {
		if CodecEncrypted(codec) != want {
			t.Errorf("CodecEncrypted(%q) != %v", codec, want)
		}
	}
}
