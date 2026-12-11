package keyring

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"filippo.io/age"
)

// PassphraseWrapper wraps with age's scrypt passphrase encryption.
type PassphraseWrapper struct {
	passphrase string
	// WorkFactor is the scrypt log2(N); 0 uses age's default (18).
	WorkFactor int
}

// NewPassphraseWrapper returns a passphrase wrapper. Passphrases shorter than
// 12 characters are rejected.
func NewPassphraseWrapper(passphrase string) (*PassphraseWrapper, error) {
	if len([]rune(passphrase)) < 12 {
		return nil, errors.New("passphrase must be at least 12 characters")
	}
	return &PassphraseWrapper{passphrase: passphrase}, nil
}

// Type implements Wrapper.
func (*PassphraseWrapper) Type() string { return "passphrase" }

// ID implements Wrapper. Only one passphrase wrapper is supported per keyring.
func (*PassphraseWrapper) ID() string { return "passphrase" }

// Wrap implements Wrapper.
func (p *PassphraseWrapper) Wrap(_ context.Context, plaintext []byte) ([]byte, error) {
	r, err := age.NewScryptRecipient(p.passphrase)
	if err != nil {
		return nil, err
	}
	if p.WorkFactor > 0 {
		r.SetWorkFactor(p.WorkFactor)
	}
	return ageSeal(plaintext, r)
}

// Unwrap implements Wrapper.
func (p *PassphraseWrapper) Unwrap(_ context.Context, ct []byte) ([]byte, error) {
	id, err := age.NewScryptIdentity(p.passphrase)
	if err != nil {
		return nil, err
	}
	return ageOpen(ct, id)
}

// AgeWrapper wraps to one or more age recipients (escrow / break-glass keys).
// Unwrapping requires a matching identity.
type AgeWrapper struct {
	recipients []age.Recipient
	keys       []string
	identities []age.Identity
}

// NewAgeWrapper parses recipients ("age1...") and optional identities
// ("AGE-SECRET-KEY-1...", one per line).
func NewAgeWrapper(recipients []string, identities string) (*AgeWrapper, error) {
	if len(recipients) == 0 {
		return nil, errors.New("age wrapper needs at least one recipient")
	}
	w := &AgeWrapper{}
	for _, r := range recipients {
		rec, key, err := parseRecipient(strings.TrimSpace(r))
		if err != nil {
			return nil, fmt.Errorf("invalid age recipient %q: %w", r, err)
		}
		w.recipients = append(w.recipients, rec)
		w.keys = append(w.keys, key)
	}
	sort.Strings(w.keys)
	if strings.TrimSpace(identities) != "" {
		ids, err := age.ParseIdentities(strings.NewReader(identities))
		if err != nil {
			return nil, fmt.Errorf("invalid age identity: %w", err)
		}
		w.identities = ids
	}
	return w, nil
}

// Type implements Wrapper.
func (*AgeWrapper) Type() string { return "age" }

// ID implements Wrapper: a fingerprint of the recipient set.
func (w *AgeWrapper) ID() string {
	sum := sha256.Sum256([]byte(strings.Join(w.keys, ",")))
	return "age:" + hex.EncodeToString(sum[:8])
}

// Wrap implements Wrapper.
func (w *AgeWrapper) Wrap(_ context.Context, plaintext []byte) ([]byte, error) {
	return ageSeal(plaintext, w.recipients...)
}

// Unwrap implements Wrapper.
func (w *AgeWrapper) Unwrap(_ context.Context, ct []byte) ([]byte, error) {
	if len(w.identities) == 0 {
		return nil, ErrCannotUnwrap
	}
	return ageOpen(ct, w.identities...)
}

func ageSeal(pt []byte, rs ...age.Recipient) ([]byte, error) {
	var buf bytes.Buffer
	w, err := age.Encrypt(&buf, rs...)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(pt); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func ageOpen(ct []byte, ids ...age.Identity) ([]byte, error) {
	r, err := age.Decrypt(bytes.NewReader(ct), ids...)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

// parseRecipient accepts post-quantum hybrid recipients (age1pq1...) and,
// for compatibility with existing escrow keys, classic X25519 recipients.
func parseRecipient(s string) (age.Recipient, string, error) {
	if h, err := age.ParseHybridRecipient(s); err == nil {
		return h, h.String(), nil
	}
	x, err := age.ParseX25519Recipient(s) //nolint:staticcheck // classic escrow keys are still accepted; new keyring identities are post-quantum
	if err != nil {
		return nil, "", err
	}
	return x, x.String(), nil
}
