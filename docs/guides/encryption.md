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

## Integrity and authenticity

age encryption keeps data confidential, but it does not prove who wrote it:
the keyring's recipients are public, so anyone who can write to the
storage could encrypt data of their own. bilge therefore also
authenticates what it reads back, so that someone with write access to the
storage but without a key wrapper cannot alter backups unnoticed or steer
bilge into encrypting to their key:

- **Keyring endorsements.** Every identity after the first (genesis)
  carries an endorsement: an HMAC by the previous identity. bilge refuses
  a keyring with an identity that was added, replaced or reordered without
  one. Rotation therefore needs the newest identity unlocked, and bilge
  refuses to encrypt while the newest identity is locked or unverified.
- **Keyring pinning.** Each host records the identities it has trusted in
  `<workspace.cacheDir>/destinations/<destination>/keyring-trust.json` and logs a warning
  when new identities appear (key rotation). A keyring whose genesis
  identity changed (the keyring was replaced) or that lost identities this
  host has seen (rolled back) is refused. If you really re-created the
  destination, delete that file on each host.
- **Authenticated snapshots.** On encrypted destinations `snapshot.json`
  records the identity that wrote it (`keyId`) and an HMAC (`mac`) keyed
  from that identity. It lists every object with the SHA-256 of its stored
  bytes, so the MAC covers the whole snapshot. bilge checks it on every
  list, restore and verify, checks each object's hash before decrypting
  it, and refuses plaintext objects or an embedded plaintext manifest on an
  encrypted destination. `state.json` (legal hold and extended retention)
  is not authenticated: it only decides what bilge deletes, and
  storage-level locks still apply.
- MAC keys are derived with HKDF-SHA256 from an identity
  (`salt = "bilge-mac-v1"`, `info = "bilge:<purpose>"`), so anyone who can
  unwrap that identity, including after a rotation, can verify.

On destinations with `encryption: none` nothing is authenticated: anyone
with write access to the storage can change what a restore produces.

Whatever the destination, a restore never takes a repository's
configuration or hooks from storage: bilge writes a fresh `config`, drops
`hooks/` and links to other repositories (`objects/info/alternates`,
`commondir`), and refuses archives that contain symlinks or entries outside
their directory.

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

- **Rotation** adds a new identity, endorsed by the previous one, and new
  snapshots use it. Old snapshots stay readable with the old identities,
  which remain in the keyring. Re-encrypting old data isn't necessary. It
  ages out through retention. Rotation needs a wrapper that unlocks every
  identity (bilge wraps every identity with every configured wrapper).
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
