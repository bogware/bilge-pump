# Storage backends

Every destination has a `storage` block. `prefix` puts all objects in a
"folder" inside the bucket or container, so several destinations can share
one bucket.

## Filesystem (local disk, NAS, SMB)

```yaml
storage:
  type: filesystem
  filesystem:
    path: /srv/bilge-pump            # or //nas.example.com/backups (UNC) on Windows
    fsync: true                 # default true
    readOnlyFiles: true         # best-effort immutability (chmod a-w)
```

Use a dedicated mount, and back up the NAS itself to a second location.
Read-only files stop accidental deletion, but not a privileged attacker.

## Amazon S3 and S3-compatible

```yaml
storage:
  type: s3
  prefix: bilge-pump
  s3:
    bucket: example-bilge-pump-backups
    region: us-east-1
    storageClass: STANDARD_IA    # GLACIER_IR is fine for rarely restored data
    sse: aws:kms                 # "", AES256, aws:kms, aws:kms:dsse
    kmsKeyId: arn:aws:kms:...
    # Credentials: leave empty to use the default AWS chain (env, profile,
    # SSO, web identity / IRSA, ECS task role, instance profile).
    # roleArn: arn:aws:iam::111111111111:role/bilge-pump-writer
```

S3-compatible services need `endpoint`, and usually `usePathStyle: true`:

| Service | Endpoint example | Notes |
|---------|------------------|-------|
| MinIO | `https://minio.example.com` | Object Lock supported (create the bucket with `--with-lock`) |
| Wasabi | `https://s3.us-east-1.wasabisys.com` | Object Lock supported |
| Cloudflare R2 | `https://ACCOUNT.r2.cloudflarestorage.com` | `region: auto`; bucket locks only |
| Backblaze B2 | `https://s3.us-west-004.backblazeb2.com` | Object Lock supported |
| Ceph RGW | `https://rgw.example.com` | Object Lock supported |

### S3 Object Lock

1. Create the bucket **with Object Lock enabled**. This can't be turned on
   later for existing buckets without AWS support. Versioning is enabled
   automatically.
2. Set the destination's immutability:
   ```yaml
   immutability:
     mode: compliance      # or governance
     period: 35d           # lock each snapshot for this long after writing
     extendOnRetain: true  # keep locks rolling while retention keeps the snapshot
   ```
3. Grant `s3:PutObjectRetention`, `s3:GetObjectRetention`,
   `s3:PutObjectLegalHold` and `s3:GetObjectLegalHold`. **Don't** grant
   `s3:BypassGovernanceRetention` to the bilge-pump principal.
4. **Don't set a default retention rule on the bucket.** bilge-pump locks each
   snapshot object itself. A bucket default would also lock bilge-pump's
   short-lived housekeeping objects (unit write leases, keyring locks,
   `doctor` probes), which then can't be deleted or taken over until the
   default period ends: backups of a unit fail with "another writer is
   active" after the first run, and `doctor` reports the destination as
   failed.

Add a lifecycle rule that expires noncurrent versions after more than your
lock period. Otherwise deleted snapshots keep costing money.

The kopia format reads S3 credentials from the same default AWS chain
(including profiles, `~/.aws/credentials` and SSO). Kopia can't refresh
temporary credentials from a profile, SSO or `credential_process`; bilge-pump
warns about them. For long-running daemons, use an instance/task role, web
identity, environment variables or static keys instead.

## Azure Blob Storage

```yaml
storage:
  type: azure
  azure:
    accountName: examplebilgepump
    container: bilge-pump
    accessTier: Cool               # Hot | Cool | Cold | Archive
    auth:
      method: managed-identity     # shared-key | sas | connection-string | service-principal | certificate | managed-identity | workload-identity | azure-cli | default
```

For identity-based authentication, grant **Storage Blob Data Contributor** on
the container (without immutability). Use `endpoint` for Azurite or sovereign
clouds, or set `auth.cloud: AzureGovernment|AzureChina`.

The kopia format supports only `shared-key`, `sas`, `service-principal`,
`certificate` and `workload-identity` on Azure. For `managed-identity`,
`azure-cli`, `default` or `connection-string`, use the bundle or archive
format, or keep the account key in a secret store (for example
`accountKey: azure-kv:example-kv/storage-key`).

### Azure immutability

1. Enable **version-level immutability** on the storage account or the
   container. This also enables versioning.
2. Set `immutability.mode` (`governance` maps to *unlocked*, `compliance` to
   *locked* time-based policies) and `period`.
3. Grant **Storage Blob Data Owner** on the container. *Storage Blob Data
   Contributor* is not enough: it can't set immutability policies or legal
   holds (`AuthorizationPermissionMismatch`) and can't delete the blob
   versions that pruning removes. A custom role needs Contributor's data
   actions plus
   `Microsoft.Storage/storageAccounts/blobServices/containers/blobs/immutableStorage/runAsSuperUser/action`
   and `Microsoft.Storage/storageAccounts/blobServices/containers/blobs/deleteBlobVersion/action`.

In containers with version-level immutability, deleting a snapshot removes
every version of its blobs, and is refused while any version is still under
a policy or legal hold.

**Kopia format:** kopia applies Azure immutability policies in *locked* mode
regardless of `immutability.mode`, so `governance` behaves like `compliance`.
Kopia also requires a period of at least one day. Locked blob versions can't
be deleted, and neither can the container or storage account that holds them,
until the policies expire. Use bundle or archive if you need unlocked
(governance) policies.

## Google Cloud Storage

```yaml
storage:
  type: gcs
  gcs:
    bucket: example-bilge-pump
    storageClass: NEARLINE
    # credentials: file:/etc/bilge-pump/gcp-sa.json   # empty = Application Default Credentials / workload identity
```

### GCS retention

Enable **object retention lock** on the bucket (`gcloud storage buckets
create --enable-per-object-retention`). bilge-pump then sets each object's
retain-until time. A bucket-level retention policy also works, as a fixed
floor.

## SFTP

```yaml
storage:
  type: sftp
  sftp:
    host: backup.example.com
    port: 22
    username: bilge-pump
    privateKey: file:/etc/bilge-pump/keys/sftp
    knownHosts: /etc/bilge-pump/known_hosts   # required
    path: /srv/backups/bilge-pump
```

## WebDAV

```yaml
storage:
  type: webdav
  webdav:
    url: https://dav.example.com/remote.php/dav/files/bilge-pump/backups/
    username: bilge-pump
    password: env:WEBDAV_PASSWORD
```

## rclone (70+ services)

```yaml
storage:
  type: rclone
  rclone:
    remote: "mydrive:backups/bilge-pump"
    configFile: /etc/bilge-pump/rclone.conf
```

This requires the `rclone` binary. The container image doesn't include it;
see [Docker](../deployment/docker.md#extending-the-image).

## Capability matrix

| Backend | Object lock | Legal hold | Atomic create | Notes |
|---------|-------------|------------|---------------|-------|
| filesystem | best effort | — | ✅ | |
| s3 | ✅ | ✅ | ✅ | provider dependent for S3-compatibles |
| azure | ✅ | ✅ | ✅ | version-level immutability |
| gcs | ✅ | ✅ | ✅ | object retention lock |
| sftp | — | — | — | |
| webdav | — | — | — | |
| rclone | — | — | — | depends on the remote |
