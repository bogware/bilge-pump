package keyring

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ErrTampered reports a keyring whose identity chain does not verify: an
// identity was added, replaced or reordered by someone who does not hold
// the previous identity.
var ErrTampered = errors.New("keyring failed verification (tampered?)")

// Endorsement is the previous identity's HMAC over a new identity record.
//
//	key = HKDF-SHA256(ikm  = <AGE-SECRET-KEY-... of identity By>,
//	                  salt = "bilge-pump-mac-v1",
//	                  info = "bilge-pump:keyring-endorsement", len = 32)
//	mac = hex(HMAC-SHA256(key, EndorsementMessage(...)))
type Endorsement struct {
	// By is the ID of the endorsing identity (always the previous one).
	By  string `json:"by"`
	MAC string `json:"mac"`
}

// MAC purposes. Each derives an independent key from an identity.
const (
	purposeEndorsement = "keyring-endorsement"
	// PurposeSnapshotDocument authenticates snapshot documents.
	PurposeSnapshotDocument = "snapshot-document"
)

// macSalt separates MAC keys from DerivedSecret outputs (which use the salt
// "bilge-pump-keyring-v1").
const macSalt = "bilge-pump-mac-v1"

func macKey(id *keyIdentity, purpose string) ([]byte, error) {
	return hkdf.Key(sha256.New, []byte(id.secret), []byte(macSalt), "bilge-pump:"+purpose, 32)
}

// EndorsementMessage is the byte string an endorsement authenticates: the
// keyring's genesis identity, the position of the new identity, the
// endorser, and the new identity's ID and recipient.
func EndorsementMessage(genesis string, index int, by string, rec IdentityRecord) []byte {
	var b strings.Builder
	b.WriteString("bilge-pump keyring endorsement v1\n")
	b.WriteString("genesis " + genesis + "\n")
	b.WriteString("index " + strconv.Itoa(index) + "\n")
	b.WriteString("by " + by + "\n")
	b.WriteString("id " + rec.ID + "\n")
	b.WriteString("recipient " + rec.Recipient + "\n")
	return []byte(b.String())
}

func endorsementMAC(endorser *keyIdentity, genesis string, index int, by string, rec IdentityRecord) ([]byte, error) {
	key, err := macKey(endorser, purposeEndorsement)
	if err != nil {
		return nil, err
	}
	m := hmac.New(sha256.New, key)
	m.Write(EndorsementMessage(genesis, index, by, rec))
	return m.Sum(nil), nil
}

func endorse(endorser *keyIdentity, genesis string, index int, by string, rec IdentityRecord) (*Endorsement, error) {
	sum, err := endorsementMAC(endorser, genesis, index, by, rec)
	if err != nil {
		return nil, err
	}
	return &Endorsement{By: by, MAC: hex.EncodeToString(sum)}, nil
}

// checkRecords validates the structure of the identity list: IDs must be
// the fingerprint of their recipient and unique.
func checkRecords(recs []IdentityRecord) error {
	seen := map[string]bool{}
	for i, rec := range recs {
		if rec.ID != identityID(rec.Recipient) {
			return fmt.Errorf("%w: identity #%d has ID %q, which is not the fingerprint of its recipient", ErrTampered, i, rec.ID)
		}
		if seen[rec.ID] {
			return fmt.Errorf("%w: identity %s is listed twice", ErrTampered, rec.ID)
		}
		seen[rec.ID] = true
		if i == 0 && rec.Endorsement != nil {
			return fmt.Errorf("%w: the genesis identity %s carries an endorsement", ErrTampered, rec.ID)
		}
	}
	return nil
}

// verifyChain returns the identities that are trusted: the genesis
// identity, and each later identity endorsed by its trusted predecessor.
// An endorsement that can be checked (the predecessor is unlocked) but is
// missing or wrong fails the whole keyring. When a predecessor is locked,
// the chain cannot be followed further and later identities are untrusted.
func verifyChain(recs []IdentityRecord, unlocked map[string]*keyIdentity) (map[string]bool, error) {
	trusted := map[string]bool{}
	if len(recs) == 0 {
		return trusted, nil
	}
	genesis := recs[0].ID
	trusted[genesis] = true
	for i := 1; i < len(recs); i++ {
		prev, rec := recs[i-1], recs[i]
		endorser, ok := unlocked[prev.ID]
		if !ok || !trusted[prev.ID] {
			break // cannot verify from here on
		}
		if rec.Endorsement == nil {
			return nil, fmt.Errorf("%w: identity %s was added without an endorsement by identity %s", ErrTampered, rec.ID, prev.ID)
		}
		if rec.Endorsement.By != prev.ID {
			return nil, fmt.Errorf("%w: identity %s claims endorsement by %s, but must be endorsed by the previous identity %s", ErrTampered, rec.ID, rec.Endorsement.By, prev.ID)
		}
		want, err := endorsementMAC(endorser, genesis, i, prev.ID, rec)
		if err != nil {
			return nil, err
		}
		got, err := hex.DecodeString(rec.Endorsement.MAC)
		if err != nil || !hmac.Equal(got, want) {
			return nil, fmt.Errorf("%w: the endorsement of identity %s by %s does not verify", ErrTampered, rec.ID, prev.ID)
		}
		trusted[rec.ID] = true
	}
	return trusted, nil
}

// MACKey derives a purpose-specific 32-byte MAC key from the trusted
// identity with the given ID. Only holders of that identity can derive it:
//
//	key = HKDF-SHA256(ikm = <AGE-SECRET-KEY-...>, salt = "bilge-pump-mac-v1",
//	                  info = "bilge-pump:" + purpose, len = 32)
func (k *Keyring) MACKey(identityID, purpose string) ([]byte, error) {
	id, ok := k.identities[identityID]
	if !ok {
		return nil, fmt.Errorf("identity %s is not a trusted, unlocked identity of this keyring", identityID)
	}
	return macKey(id, purpose)
}

// TrustState is a host's local record of a destination keyring, used to
// detect a keyring that was replaced or rolled back on storage (which the
// endorsement chain alone cannot detect: a replacement brings its own
// genesis identity).
type TrustState struct {
	Genesis    string    `json:"genesis"`
	Identities []string  `json:"identities"`
	Updated    time.Time `json:"updated"`
}

// TrustChange describes how the keyring differs from the host's record.
type TrustChange struct {
	// First is set when the host had no record yet.
	First bool
	// Added lists identities that are new since the last check.
	Added []string
}

// CheckTrust compares the keyring with the trust state stored at path and
// updates the state. It fails when the genesis identity differs (the
// keyring was replaced) or when identities this host has seen are missing
// or reordered (the keyring was rolled back).
func (k *Keyring) CheckTrust(path string) (TrustChange, error) {
	// Trusted identities form a prefix of the file's list (the verified
	// part of the endorsement chain).
	ids := slices.Clone(k.trusted)
	if len(ids) == 0 {
		return TrustChange{}, errors.New("keyring has no trusted identity")
	}
	var st TrustState
	b, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return TrustChange{First: true, Added: ids}, writeTrust(path, ids)
	case err != nil:
		return TrustChange{}, fmt.Errorf("reading keyring trust state: %w", err)
	}
	if err := json.Unmarshal(b, &st); err != nil || st.Genesis == "" {
		return TrustChange{}, fmt.Errorf("keyring trust state %s is unreadable; delete it to trust the current keyring again", path)
	}
	if st.Genesis != ids[0] {
		return TrustChange{}, fmt.Errorf("%w: the keyring's genesis identity is %s, but this host has used genesis identity %s with this destination: the keyring was replaced. If that was intended, delete %s", ErrTampered, ids[0], st.Genesis, path)
	}
	if len(st.Identities) > len(ids) || !slices.Equal(st.Identities, ids[:len(st.Identities)]) {
		return TrustChange{}, fmt.Errorf("%w: identities this host has seen (%s) are missing from the keyring (%s): the keyring was rolled back. If that was intended, delete %s", ErrTampered, strings.Join(st.Identities, ", "), strings.Join(ids, ", "), path)
	}
	ch := TrustChange{Added: ids[len(st.Identities):]}
	if len(ch.Added) == 0 {
		return ch, nil
	}
	return ch, writeTrust(path, ids)
}

func writeTrust(path string, ids []string) error {
	b, err := json.MarshalIndent(TrustState{Genesis: ids[0], Identities: ids, Updated: time.Now().UTC()}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
