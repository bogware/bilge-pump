// Package keyring implements bilge-pump's envelope encryption.
//
// Each encrypted destination owns a keyring: one or more age identities
// (post-quantum hybrid ML-KEM-768+X25519 for new keyrings; classic X25519
// identities remain readable) (the newest encrypts new data, older ones remain for reading old
// data). Every identity is wrapped by one or more Wrappers (passphrase, age
// recipients, cloud KMS, Vault Transit). Unlocking needs any single wrapper.
//
// Payloads are standard age files, so with an unwrapped identity they can be
// decrypted with the age CLI and no bilge-pump software (see `bilge-pump keys export`).
//
// age is not sender-authenticated and the recipients are public, so anyone
// who can write to the destination could add an identity of their own to
// keyring.json. Every identity after the first therefore carries an
// endorsement: an HMAC by the previous identity (see auth.go). Unlock only
// trusts identities whose endorsement chain leads back to the genesis
// identity, and refuses a keyring with a forged or missing endorsement.
package keyring

import (
	"bytes"
	"context"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"filippo.io/age"
)

// FormatVersion of keyring.json. Version 2 added identity endorsements.
const FormatVersion = 2

// ObjectKey is where the keyring is stored on a destination.
const ObjectKey = "bilge-pump/keyring.json"

// ErrNoWrapper means none of the configured wrappers could unlock the keyring.
var ErrNoWrapper = errors.New("none of the configured key wrappers can unlock this keyring")

// Wrapper protects identity material.
type Wrapper interface {
	// Type is the wrapper type, e.g. "aws-kms".
	Type() string
	// ID identifies this wrapper instance stably across runs (e.g.
	// "aws-kms:arn:aws:kms:..."). It is stored in the keyring file to pick
	// the matching wrapped copy.
	ID() string
	// Wrap encrypts plaintext.
	Wrap(ctx context.Context, plaintext []byte) ([]byte, error)
	// Unwrap decrypts ciphertext produced by Wrap. Wrappers that can only
	// wrap (age recipients without an identity) return ErrCannotUnwrap.
	Unwrap(ctx context.Context, ciphertext []byte) ([]byte, error)
}

// ErrCannotUnwrap is returned by wrap-only wrappers.
var ErrCannotUnwrap = errors.New("wrapper cannot unwrap (no private key configured)")

// File is the persisted keyring document. It contains no plaintext keys.
type File struct {
	FormatVersion int              `json:"formatVersion"`
	Created       time.Time        `json:"created"`
	Updated       time.Time        `json:"updated"`
	Identities    []IdentityRecord `json:"identities"`
}

// IdentityRecord is one generation of the data key.
type IdentityRecord struct {
	ID        string       `json:"id"`
	Recipient string       `json:"recipient"` // age1... public key
	Created   time.Time    `json:"created"`
	Wraps     []WrapRecord `json:"wraps"`
	// Endorsement authenticates every identity after the genesis identity:
	// the previous identity vouches for this one.
	Endorsement *Endorsement `json:"endorsement,omitempty"`
}

// WrapRecord is one wrapped copy of an identity.
type WrapRecord struct {
	Type       string    `json:"type"`
	ID         string    `json:"id"`
	Ciphertext []byte    `json:"ciphertext"`
	Created    time.Time `json:"created"`
}

// Keyring is an unlocked keyring.
type Keyring struct {
	file File
	// identities holds the unlocked identities that are trusted: genesis,
	// and every identity whose endorsement chain was verified.
	identities map[string]*keyIdentity // by IdentityRecord.ID
	order      []string                // oldest first
	// trusted lists the IDs of the verified prefix of the identity chain,
	// unlocked or not.
	trusted []string
	// newestUnusable is the newest identity in the file when it is locked
	// or could not be verified; encryption is refused then, rather than
	// silently falling back to an older identity.
	newestUnusable string
}

// keyIdentity is an unlocked identity of either supported age type.
type keyIdentity struct {
	identity  age.Identity
	recipient age.Recipient
	secret    string // AGE-SECRET-KEY-... encoding
	public    string // age1... encoding
}

// parseKeyIdentity parses an X25519 or hybrid post-quantum identity.
func parseKeyIdentity(s string) (*keyIdentity, error) {
	ids, err := age.ParseIdentities(strings.NewReader(strings.TrimSpace(s)))
	if err != nil {
		return nil, err
	}
	if len(ids) != 1 {
		return nil, errors.New("expected exactly one identity")
	}
	switch id := ids[0].(type) {
	case *age.HybridIdentity:
		return &keyIdentity{identity: id, recipient: id.Recipient(), secret: id.String(), public: id.Recipient().String()}, nil
	case *age.X25519Identity:
		return &keyIdentity{identity: id, recipient: id.Recipient(), secret: id.String(), public: id.Recipient().String()}, nil
	default:
		return nil, fmt.Errorf("unsupported identity type %T", ids[0])
	}
}

func identityID(public string) string {
	sum := sha256.Sum256([]byte(public))
	return hex.EncodeToString(sum[:8])
}

// Create generates a new keyring with one identity wrapped by all wrappers.
func Create(ctx context.Context, wrappers []Wrapper) (*Keyring, error) {
	if len(wrappers) == 0 {
		return nil, errors.New("at least one key wrapper is required")
	}
	now := time.Now().UTC()
	k := &Keyring{
		file:       File{FormatVersion: FormatVersion, Created: now, Updated: now},
		identities: map[string]*keyIdentity{},
	}
	if err := k.addIdentity(ctx, wrappers); err != nil {
		return nil, err
	}
	return k, nil
}

func (k *Keyring) addIdentity(ctx context.Context, wrappers []Wrapper) error {
	hid, err := age.GenerateHybridIdentity()
	if err != nil {
		return fmt.Errorf("generating identity: %w", err)
	}
	id, err := parseKeyIdentity(hid.String())
	if err != nil {
		return err
	}
	rec := IdentityRecord{ID: identityID(id.public), Recipient: id.public, Created: time.Now().UTC()}
	if n := len(k.file.Identities); n > 0 {
		prev := k.file.Identities[n-1]
		pid, ok := k.identities[prev.ID]
		if !ok || k.newestUnusable != "" {
			return fmt.Errorf("the newest identity %s is not unlocked and verified; unlock it with a wrapper that covers it before rotating", prev.ID)
		}
		e, err := endorse(pid, k.file.Identities[0].ID, n, prev.ID, rec)
		if err != nil {
			return err
		}
		rec.Endorsement = e
	}
	for _, w := range wrappers {
		ct, err := w.Wrap(ctx, []byte(id.secret))
		if err != nil {
			return fmt.Errorf("wrapping identity with %s: %w", w.ID(), err)
		}
		rec.Wraps = append(rec.Wraps, WrapRecord{Type: w.Type(), ID: w.ID(), Ciphertext: ct, Created: time.Now().UTC()})
	}
	k.file.Identities = append(k.file.Identities, rec)
	k.identities[rec.ID] = id
	k.order = append(k.order, rec.ID)
	k.trusted = append(k.trusted, rec.ID)
	k.file.Updated = time.Now().UTC()
	return nil
}

// Unlock decrypts every identity in f using the first wrapper that works.
func Unlock(ctx context.Context, f File, wrappers []Wrapper) (*Keyring, error) {
	if f.FormatVersion > FormatVersion {
		return nil, fmt.Errorf("keyring format version %d is newer than supported %d; upgrade bilge-pump", f.FormatVersion, FormatVersion)
	}
	if len(f.Identities) == 0 {
		return nil, errors.New("keyring has no identities")
	}
	if err := checkRecords(f.Identities); err != nil {
		return nil, err
	}
	unlocked := map[string]*keyIdentity{}
	var errs []error
	for _, rec := range f.Identities {
		id, err := unwrapRecord(ctx, rec, wrappers)
		if err != nil {
			errs = append(errs, fmt.Errorf("identity %s: %w", rec.ID, err))
			continue
		}
		unlocked[rec.ID] = id
	}
	if len(unlocked) == 0 {
		return nil, fmt.Errorf("%w: %w", ErrNoWrapper, errors.Join(errs...))
	}
	trusted, err := verifyChain(f.Identities, unlocked)
	if err != nil {
		return nil, err
	}
	k := &Keyring{file: f, identities: map[string]*keyIdentity{}}
	for _, rec := range f.Identities {
		if !trusted[rec.ID] {
			continue
		}
		k.trusted = append(k.trusted, rec.ID)
		if id, ok := unlocked[rec.ID]; ok {
			k.identities[rec.ID] = id
			k.order = append(k.order, rec.ID)
		}
	}
	if len(k.identities) == 0 {
		return nil, fmt.Errorf("%w: no unlocked identity can be verified back to the genesis identity %s (unlock the older identities too)", ErrNoWrapper, f.Identities[0].ID)
	}
	if last := f.Identities[len(f.Identities)-1].ID; k.identities[last] == nil {
		k.newestUnusable = last
	}
	return k, nil
}

func unwrapRecord(ctx context.Context, rec IdentityRecord, wrappers []Wrapper) (*keyIdentity, error) {
	var errs []error
	for _, w := range wrappers {
		for _, wr := range rec.Wraps {
			if wr.ID != w.ID() {
				continue
			}
			pt, err := w.Unwrap(ctx, wr.Ciphertext)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", w.ID(), err))
				continue
			}
			id, err := parseKeyIdentity(string(pt))
			if err != nil {
				return nil, fmt.Errorf("unwrapped identity is invalid: %w", err)
			}
			if id.public != rec.Recipient {
				return nil, errors.New("unwrapped identity does not match recorded recipient (keyring tampered?)")
			}
			return id, nil
		}
	}
	if len(errs) == 0 {
		have := make([]string, 0, len(rec.Wraps))
		for _, wr := range rec.Wraps {
			have = append(have, wr.ID)
		}
		return nil, fmt.Errorf("%w (keyring is wrapped by: %s)", ErrNoWrapper, strings.Join(have, ", "))
	}
	return nil, errors.Join(errs...)
}

// File returns the persistable keyring document.
func (k *Keyring) File() File { return k.file }

// current returns the newest trusted identity and its ID.
func (k *Keyring) current() (string, *keyIdentity) {
	// File order is creation order; pick the newest one that is trusted.
	for i := len(k.file.Identities) - 1; i >= 0; i-- {
		rid := k.file.Identities[i].ID
		if id, ok := k.identities[rid]; ok {
			return rid, id
		}
	}
	return "", nil
}

// Recipient returns the public key new data is encrypted to.
func (k *Keyring) Recipient() string {
	if _, id := k.current(); id != nil {
		return id.public
	}
	return ""
}

// CurrentID returns the ID of the identity new data is encrypted to.
func (k *Keyring) CurrentID() string {
	rid, _ := k.current()
	return rid
}

// Encrypt returns a writer producing an age file encrypted to the current
// identity. Extra recipients (escrow keys) may be supplied. It fails when
// the newest identity of the keyring could not be verified, rather than
// encrypting to an older identity.
func (k *Keyring) Encrypt(w io.Writer, extra ...age.Recipient) (io.WriteCloser, error) {
	if k.newestUnusable != "" {
		return nil, fmt.Errorf("the newest keyring identity %s is locked or cannot be verified with the configured key wrappers; refusing to encrypt to an older identity", k.newestUnusable)
	}
	_, cur := k.current()
	if cur == nil {
		return nil, errors.New("keyring has no usable identity")
	}
	rs := append([]age.Recipient{cur.recipient}, extra...)
	return age.Encrypt(w, rs...)
}

// Decrypt returns a reader decrypting an age file with any trusted identity.
func (k *Keyring) Decrypt(r io.Reader) (io.Reader, error) {
	ids := make([]age.Identity, 0, len(k.identities))
	for _, rid := range k.order {
		ids = append(ids, k.identities[rid].identity)
	}
	return age.Decrypt(r, ids...)
}

// DerivedSecret derives a stable secret for a purpose (e.g. the kopia
// repository password) from the genesis identity, so it survives rotation.
func (k *Keyring) DerivedSecret(purpose string) (string, error) {
	genesis := k.file.Identities[0].ID
	id, ok := k.identities[genesis]
	if !ok {
		return "", errors.New("genesis identity is not unlocked; cannot derive repository secret")
	}
	key, err := hkdf.Key(sha256.New, []byte(id.secret), []byte("bilge-pump-keyring-v1"), "bilge-pump:"+purpose, 32)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(key), nil
}

// ExportIdentities returns the unlocked identities in age identity-file
// format, for break-glass recovery with the age CLI. Handle with care.
func (k *Keyring) ExportIdentities() string {
	var b strings.Builder
	b.WriteString("# bilge-pump keyring identities — anyone holding this can decrypt the backups\n")
	for _, rec := range k.file.Identities {
		if id, ok := k.identities[rec.ID]; ok {
			fmt.Fprintf(&b, "# id %s created %s recipient %s\n%s\n", rec.ID, rec.Created.Format(time.RFC3339), rec.Recipient, id.secret)
		}
	}
	return b.String()
}

// AddWrapper wraps every unlocked identity with w (replacing an existing wrap
// with the same ID).
func (k *Keyring) AddWrapper(ctx context.Context, w Wrapper) error {
	for i := range k.file.Identities {
		rec := &k.file.Identities[i]
		id, ok := k.identities[rec.ID]
		if !ok {
			return fmt.Errorf("identity %s is not unlocked; unlock with a wrapper that covers all identities first", rec.ID)
		}
		ct, err := w.Wrap(ctx, []byte(id.secret))
		if err != nil {
			return fmt.Errorf("wrapping with %s: %w", w.ID(), err)
		}
		wraps := rec.Wraps[:0:0]
		for _, wr := range rec.Wraps {
			if wr.ID != w.ID() {
				wraps = append(wraps, wr)
			}
		}
		rec.Wraps = append(wraps, WrapRecord{Type: w.Type(), ID: w.ID(), Ciphertext: ct, Created: time.Now().UTC()})
	}
	k.file.Updated = time.Now().UTC()
	return nil
}

// RemoveWrapper removes a wrapper by ID. It refuses to remove the last
// wrapper of any identity.
func (k *Keyring) RemoveWrapper(wrapperID string) error {
	for i := range k.file.Identities {
		rec := &k.file.Identities[i]
		var kept []WrapRecord
		for _, wr := range rec.Wraps {
			if wr.ID != wrapperID {
				kept = append(kept, wr)
			}
		}
		if len(kept) == 0 {
			return fmt.Errorf("refusing to remove %s: it is the only wrapper of identity %s", wrapperID, rec.ID)
		}
		rec.Wraps = kept
	}
	k.file.Updated = time.Now().UTC()
	return nil
}

// Rotate adds a new identity (wrapped by wrappers) that encrypts all new
// data. Existing identities stay readable.
func (k *Keyring) Rotate(ctx context.Context, wrappers []Wrapper) error {
	return k.addIdentity(ctx, wrappers)
}

// Wrappers lists wrapper IDs covering the current identity.
func (k *Keyring) Wrappers() []string {
	cur := k.file.Identities[len(k.file.Identities)-1]
	out := make([]string, 0, len(cur.Wraps))
	for _, w := range cur.Wraps {
		out = append(out, w.ID)
	}
	return out
}

// Marshal encodes the keyring file as JSON.
func Marshal(f File) ([]byte, error) { return json.MarshalIndent(f, "", "  ") }

// Unmarshal decodes a keyring file.
func Unmarshal(b []byte) (File, error) {
	var f File
	if err := json.NewDecoder(bytes.NewReader(b)).Decode(&f); err != nil {
		return File{}, fmt.Errorf("parsing keyring: %w", err)
	}
	return f, nil
}
