# ADR 0002: age-based envelope encryption keyring

- **Status:** Accepted
- **Date:** 2026-12-10

## Context

Enterprises need client-side encryption with flexible key custody:
passphrases for small setups, cloud KMS for automation, HSM-backed Vault
Transit for on-premises use, and offline escrow keys for break-glass
recovery. Data must remain decryptable with standard tools even if bilge
disappears. Rolling our own cryptographic constructions is not acceptable.

## Decision

Each encrypted destination stores a **keyring** (`bilge/keyring.json`)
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
- Every keyring change is also written to `bilge/keyring-history/`.

## Consequences

- One audited primitive (age), interoperable with the `age` CLI. Break-glass
  recovery needs only the identity and standard tools.
- Several custody models at once, with no single point of key loss.
- Wrapping with KMS means every run needs KMS reachability (the KMS call
  happens once per process).
- Old data is not re-encrypted on rotation. It ages out through retention.
