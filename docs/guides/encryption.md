# Encryption

bilge encrypts on the client, **before** anything reaches storage. Storage
providers and anyone with bucket access see only ciphertext.

## Design

Each encrypted destination has a **keyring** at `<prefix>/bilge/keyring.json`:

```mermaid
flowchart TB
  K[keyring.json]
  K --> I1[identity #1<br/>age identity — genesis]
  K --> I2[identity #2<br/>age identity — current]
  I2 --> W1[wrapped by AWS KMS]
  I2 --> W2[wrapped by passphrase]
  I2 --> W3[wrapped to offline age key]
```

- **Identities** are age keys: post-quantum hybrid (ML-KEM-768 + X25519) for new keyrings, with classic X25519 still accepted. Decrypting with the `age` CLI needs v1.3 or later. The newest one encrypts new data;
  older ones remain so that old snapshots stay readable.
- Each identity is **wrapped** by every configured key wrapper, and **any
  one** wrapper can unlock it.
- **bundle**, **archive** and **mirror** payloads are standard
  [age](https://age-encryption.org) files.
- **kopia** repositories are encrypted by kopia itself, with a password
  derived from the genesis identity (see the
  [restore runbook](restore.md#kopia-format)).
- The keyring contains no plaintext keys. Every change also writes a copy
  to `bilge/keyring-history/`.

## Key wrappers

```yaml
encryption:
  mode: age            # default; "none" disables encryption (warned and recorded)
  wrappers:
    - type: passphrase
      passphrase: keyring:bilge/s3-primary      # 12+ characters
    - type: age                                 # escrow / break-glass (age1pq1... or age1... recipients)
      recipients: [age1...]
      # identity: file:/secure/break-glass.txt  # only needed to unlock with this wrapper
    - type: aws-kms
      keyId: arn:aws:kms:us-east-1:111111111111:key/...
    - type: azure-keyvault
      keyId: https://example-kv.vault.azure.net/keys/bilge
      azure: {method: managed-identity}
    - type: gcp-kms
      keyId: projects/example/locations/global/keyRings/bilge/cryptoKeys/keyring
    - type: vault-transit
      vaultAddress: https://vault.example.com
      vaultToken: env:VAULT_TOKEN
      keyId: bilge-keyring
```

For `aws-kms`, `region` defaults to the region in a key or alias ARN, then
to the default AWS region. Set it when `keyId` is a bare key ID or alias
name in a region other than your default one.

**Recommended:** a KMS wrapper for day-to-day automation, plus an **offline
age recipient** whose private key is stored in a safe (or split with
Shamir's scheme). Then, losing the KMS key or the cloud account doesn't
mean losing your backups.

Wrappers you add to the configuration are added to the keyring
automatically on the next run.

## Operations

```sh
bilge keys status --destination s3-primary
bilge keys rotate --destination s3-primary                  # new identity for new data
bilge keys export-identities --destination s3-primary -O ids.txt   # break-glass; mode 0600; audit-logged
```

- **Rotation** adds a new identity, and new snapshots use it. Old snapshots
  stay readable with the old identities, which remain in the keyring.
  Re-encrypting old data isn't necessary. It ages out through retention.
- **Removing a wrapper**: remove it from the configuration and rotate. The
  keyring refuses to remove the last wrapper of any identity.
- **Compromised wrapper**: rotate immediately, revoke the wrapper (disable
  the KMS key grant, change the passphrase), and consider writing a fresh
  full copy to a new destination.

## Decrypting without bilge

```sh
age -d -i ids.txt object.age | zstd -d > object
```

See [Restoring without bilge](restore.md#restoring-without-bilge).

## Transport and at rest

- All provider and storage traffic uses TLS. `insecure`, `insecureSkipVerify`
  and plain-HTTP endpoints exist only for local emulators.
- Server-side encryption (SSE-S3/SSE-KMS, Azure SSE, GCS CMEK) can be
  layered on top for defence in depth.
