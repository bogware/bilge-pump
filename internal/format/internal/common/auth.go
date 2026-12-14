package common

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/bogware/bilge-pump/internal/crypto/keyring"
	"github.com/bogware/bilge-pump/internal/format"
)

// ErrUnauthenticated reports a snapshot document on an encrypted
// destination that does not carry a valid MAC.
var ErrUnauthenticated = errors.New("snapshot document failed authentication (tampered, or written without the destination keyring)")

// docMACDomain prefixes the MAC input so it cannot be confused with any
// other use of the same key.
const docMACDomain = "bilge-pump snapshot document v1\n"

// DocMACInput returns the bytes a document's MAC is computed over: the
// domain string followed by the compact JSON encoding of the document
// without its mac field. The JSON is re-encoded from the parsed document,
// so the MAC covers exactly the values bilge-pump reads.
func DocMACInput(d *SnapshotDoc) ([]byte, error) {
	c := *d
	c.MAC = ""
	b, err := json.Marshal(&c)
	if err != nil {
		return nil, err
	}
	return append([]byte(docMACDomain), b...), nil
}

// DocMAC computes the document MAC with the key of identity d.KeyID:
//
//	key = HKDF-SHA256(<identity>, salt "bilge-pump-mac-v1", info "bilge-pump:snapshot-document")
//	mac = HMAC-SHA256(key, DocMACInput(d))
func DocMAC(k *keyring.Keyring, d *SnapshotDoc) ([]byte, error) {
	key, err := k.MACKey(d.KeyID, keyring.PurposeSnapshotDocument)
	if err != nil {
		return nil, err
	}
	in, err := DocMACInput(d)
	if err != nil {
		return nil, err
	}
	m := hmac.New(sha256.New, key)
	m.Write(in)
	return m.Sum(nil), nil
}

// signDoc records the current identity and the MAC in d.
func signDoc(k *keyring.Keyring, d *SnapshotDoc) error {
	d.KeyID = k.CurrentID()
	d.MAC = ""
	sum, err := DocMAC(k, d)
	if err != nil {
		return fmt.Errorf("authenticating snapshot document: %w", err)
	}
	d.MAC = hex.EncodeToString(sum)
	return nil
}

// authenticateDoc verifies a document read from an encrypted destination:
// its MAC, and that everything it references is encrypted and hashed, so a
// storage writer can neither forge, alter nor downgrade a snapshot.
func authenticateDoc(k *keyring.Keyring, d *SnapshotDoc) error {
	if !d.Encrypted || d.KeyID == "" || d.MAC == "" {
		return fmt.Errorf("snapshot %s: %w: it is not marked as encrypted and authenticated", d.ID, ErrUnauthenticated)
	}
	want, err := DocMAC(k, d)
	if err != nil {
		return fmt.Errorf("snapshot %s: %w: %w", d.ID, ErrUnauthenticated, err)
	}
	got, err := hex.DecodeString(d.MAC)
	if err != nil || !hmac.Equal(got, want) {
		return fmt.Errorf("snapshot %s: %w: MAC mismatch", d.ID, ErrUnauthenticated)
	}
	// The MAC is genuine; the checks below catch documents a buggy writer
	// could have produced, and keep the read path fail-closed.
	if d.Manifest != nil || d.ManifestObject == nil {
		return fmt.Errorf("snapshot %s: %w: an encrypted snapshot must reference an encrypted manifest", d.ID, ErrUnauthenticated)
	}
	refs := append([]ObjectRef{*d.ManifestObject}, d.Objects...)
	for _, o := range refs {
		if !format.CodecEncrypted(o.Codec) {
			return fmt.Errorf("snapshot %s: object %s: codec %q: %w", d.ID, o.Key, o.Codec, format.ErrNotEncrypted)
		}
		if o.SHA256 == "" {
			return fmt.Errorf("snapshot %s: %w: object %s has no checksum", d.ID, ErrUnauthenticated, o.Key)
		}
	}
	return nil
}
