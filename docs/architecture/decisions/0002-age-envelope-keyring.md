# ADR 0002: age-based envelope encryption keyring

- **Status:** Accepted
- **Date:** 2026-12-10

## Context

Enterprises need client-side encryption with flexible key custody:
passphrases for small setups, cloud KMS for automation, HSM-backed Vault
Transit for on-premises use, and offline escrow keys for break-glass
recovery. Data must remain decryptable with standard tools even if bilge-pump
disappears. Rolling our own cryptographic constructions is not acceptable.

## Decision

Each encrypted destination stores a **keyring** (`bilge-pump/keyring.json`)
containing one or more [age](https://age-encryption.org) identities. New
keyrings use post-quantum hybrid identities (ML-KEM-768 + X25519); classic
X25519 is still accepted. Each identity is wrapped by every configured
**key wrapper**: passphrase (age scrypt), age recipients, AWS KMS, Azure Key
Vault, GCP KMS or Vault Transit. Any one wrapper unlocks the keyring.

- Payloads in the bundle, archive and mirror formats are standard age
  files.
- The kopia repository password is derived with HKDF-SHA256 from the genesis
  identity, so it stays stable across rotations.
- Rotation adds a new identity for new data; older identities stay for
  reading old data.
- Every keyring change is also written to `bilge-pump/keyring-history/`.
- age is not sender-authenticated and the recipients are public, so
  encryption alone does not stop a storage writer from forging data or
  adding an identity of their own. Therefore:
  - every identity after the genesis identity carries an **endorsement**,
    an HMAC by the previous identity over the genesis ID, its position, its
    ID and its recipient; a keyring whose chain does not verify is refused;
  - each host **pins** the trusted identities of each destination locally
    and refuses a keyring whose genesis identity changed or that lost
    identities (replacement, rollback);
  - **snapshot documents** of the bundle, archive and mirror formats carry
    an HMAC keyed from the identity that wrote them, covering the hashes of
    all their objects; plaintext codecs and embedded manifests are refused
    on encrypted destinations.
- MAC keys are HKDF-SHA256 outputs of an identity with salt
  `bilge-pump-mac-v1` and info `bilge-pump:<purpose>`, separate from the kopia
  password derivation (salt `bilge-pump-keyring-v1`).

## Consequences

- One audited primitive (age), interoperable with the `age` CLI. Break-glass
  recovery needs only the identity and standard tools.
- Several custody models at once, with no single point of key loss.
- Wrapping with KMS means every run needs KMS reachability (the KMS call
  happens once per process).
- Old data is not re-encrypted on rotation. It ages out through retention.
- Rotation needs the newest identity unlocked, and a host that has never
  seen a destination trusts its keyring on first use. Re-creating a
  destination's keyring requires removing each host's pin.
- `state.json` (legal hold, extended retention) is not authenticated. It
  only decides what bilge-pump deletes, which a storage writer could delete
  directly anyway; storage-level locks still apply.
