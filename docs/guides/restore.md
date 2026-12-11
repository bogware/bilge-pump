# Restore and disaster recovery runbook

This is the page to open during an incident. Read it once **before** you
need it, and run [drills](verify-and-drills.md) so you know it works.

!!! tip "Before you start"
    1. Have the configuration file and access to at least **one key wrapper**
       (passphrase, KMS access, or the break-glass age identity).
    2. Stop scheduled backups of affected sources (`schedule.enabled: false`
       or pause the server's schedules). This keeps retention from pruning
       the snapshots you need and stops corrupted state from being backed
       up again.
    3. Consider placing a **legal hold** on the last known-good snapshots:
       `bilge snapshots hold <id> --destination <dest>`.

## Finding the right snapshot

```sh
bilge snapshots list --unit github/github.com/example-org/repo/widgets
bilge snapshots list --unit github/github.com/example-org/ --before 2026-12-01T00:00:00Z
bilge snapshots show <snapshot-id> --destination s3-primary
```

`--unit` takes a full unit key, or a prefix ending in `/` to cover a whole
organization. Each snapshot records its refs, artifact counts and tags, so
you can confirm that it predates the incident.

## Restore targets

```sh
# Working tree (default) or bare mirror
bilge restore --snapshot <id> --to local:./widgets
bilge restore --snapshot <id> --to local:./widgets.git --bare

# Any git server
bilge restore --snapshot <id> --to git:https://git.example.com/team/widgets.git \
  --git-username bilge --git-password env:TARGET_TOKEN

# A configured provider source: creates the repository, pushes git, LFS and
# wiki, and imports metadata
bilge restore --snapshot <id> --to provider:github/example-org/widgets --create

# Point in time: newest snapshot at or before --at
bilge restore --unit github/github.com/example-org/repo/widgets --at 2026-12-01T09:00:00Z \
  --to provider:github/example-org/widgets-restored --create

# Only some artifacts
bilge restore --snapshot <id> --to provider:github/example-org/widgets --kinds issues,labels --allow-existing

# Rehearse without changing anything
bilge restore --snapshot <id> --to provider:github/example-org/widgets --create --dry-run
```

Useful flags:

- `--include-pull-refs` pushes `refs/pull/*` as `refs/bilge/pull/*`.
  Platforms do not allow writing `refs/pull/*` directly.
- `--force` allows non-fast-forward updates. Use it when you are rolling
  back a force-push.
- `--user-map users.yaml` maps source logins to target logins for metadata
  attribution.
- `--visibility private|internal|public` sets the visibility of created
  repositories.

Every restore ends with a **report** listing what was restored, what was
skipped, the **placeholder secrets** you must set, and any manual steps,
such as re-adding webhook secrets or reinstalling apps.

### What metadata restore can and cannot do

| Restored | Notes |
|----------|-------|
| Git data, tags, notes, LFS, wiki | Exact. SHAs are identical. |
| Labels, milestones | Exact. |
| Issues and comments | Recreated with an attribution header ("Originally opened by @user on DATE"). Numbers may differ unless the target is empty and restored in order. |
| Pull requests | Open PRs are recreated when their branches exist. Merged and closed PRs are recreated as reference issues with their full conversation. |
| Releases and assets | Recreated, with assets uploaded. |
| Branch protection, rulesets, policies, settings | Re-applied. Review them afterwards. |
| Actions/pipeline variables | Restored with their values. |
| Secrets | Created with `BILGE_PLACEHOLDER_<NAME>`. **You must set the real values.** |
| Teams and permissions | Re-applied where the users exist in the target. Unmapped users are reported. |
| Webhooks | Recreated without their secrets, and **inactive**, until you re-enter the secrets. |
| Azure Boards work items | Recreated with fields, history (as comments), links and attachments. IDs change, and a mapping is written to the report. |

Authors and timestamps can't be forged through platform APIs. Attribution
notes preserve them as text.

## Scenarios

### 1. A repository was deleted

1. On GitHub, check whether the repository can still be restored natively:
   organization owners have 90 days, for most repositories. If not:
2. Find the snapshot:
   `bilge snapshots list --unit github/github.com/example-org/repo/widgets`
3. Restore it in place:
   ```sh
   bilge restore --unit github/github.com/example-org/repo/widgets \
     --to provider:github/example-org/widgets --create
   ```
4. Work through the report: set the placeholder secrets, re-enter webhook
   secrets, reinstall apps and re-check the branch protection.

### 2. A force-push or ransomware rewrote history

1. Find the last good snapshot: compare the `refs` shown by `snapshots show`
   with the known-good commits.
2. Restore to a **new** repository first, and check it:
   ```sh
   bilge restore --snapshot <good-id> --to local:./widgets-good
   ```
3. Push the good refs back over the damaged repository:
   ```sh
   bilge restore --snapshot <good-id> --to provider:github/example-org/widgets \
     --allow-existing --force --kinds git,lfs,wiki
   ```
4. Rotate any credentials that might have been involved, and review the
   audit logs.

Immutable destinations are what make this scenario survivable. An attacker
with platform admin rights can't delete locked snapshots. See
[Retention & immutability](retention.md).

### 3. An organization or project was compromised or wiped

1. **Freeze.** Pause schedules, and place legal holds on the latest snapshots
   from before the compromise:
   ```sh
   for id in $(bilge snapshots list --unit github/github.com/example-org/ --before 2026-12-01T00:00:00Z -o json | jq -r '.[].id'); do
     bilge snapshots hold "$id" --destination s3-primary
   done
   ```
2. **Rebuild the organization shell.** Create the organization (or a fresh
   one), along with its teams and SSO, out of band.
3. **Restore org-level metadata**: teams, permissions, rulesets, org
   variables, and secret names as placeholders.
   ```sh
   bilge restore --unit github/github.com/example-org/org --to provider:github/example-org --allow-existing
   ```
4. **Restore repositories** in priority order. Script it from
   `snapshots list -o json`, or use the server API, which queues restores as
   jobs.
5. Set the placeholder secrets, reinstall apps, re-enable webhooks and
   re-run CI.

### 4. A platform outage

Hot-standby options:

- A `git-remote` destination keeps an up-to-date mirror on another platform
  (for example GitHub → Azure DevOps, see
  [examples/cross-provider-replica](https://github.com/bogware/bilge-pump/tree/main/examples/cross-provider-replica)).
  Point CI and developers at the replica.
- Restore critical repositories to any git server: `--to git:URL`.
- For read access to code, restore to local working trees.

### 5. Migrating GitHub → Azure DevOps (or back)

```sh
bilge restore --snapshot <id> --to provider:ado-target/contoso/Platform/widgets --create
```

Cross-provider restores map what each platform supports:

- Git, LFS and wikis transfer exactly.
- Issues become work items, and PR discussions are attached as comments.
- Branch protection is translated into ADO branch policies where an
  equivalent exists.
- Anything that cannot be mapped is listed under manual steps.

Run a `--dry-run` first.

### 6. bilge itself is gone (lost server, lost config)

Snapshots describe themselves. With access to the storage and a key
wrapper:

1. Recreate a minimal configuration with the destination (storage, format and
   encryption wrappers). Sources are not needed for local or git restores.
2. Run `bilge snapshots list` to rediscover everything on the destination.
3. Restore as usual.

## Restoring without bilge

Every format can be read with standard tools.

### Getting the key

You need the destination's data identity: an age secret key (`AGE-SECRET-KEY-...`). New keyrings use post-quantum hybrid identities (ML-KEM-768 + X25519), which need the `age` CLI v1.3 or later. With
bilge available and a working wrapper:

```sh
bilge keys export-identities --destination s3-primary -O identities.txt   # mode 0600; audit-logged
```

Keep break-glass identities offline. If you configured an `age` key wrapper
with an offline recipient, you can unwrap the identity from the keyring with
the `age` CLI alone. The keyring is stored at `<prefix>/bilge/keyring.json`.
Each wrapped copy is a base64-encoded age file in
`.identities[].wraps[].ciphertext`:

```sh
jq -r '.identities[-1].wraps[] | select(.type=="age") | .ciphertext' keyring.json \
  | base64 -d | age -d -i break-glass.txt > identities.txt
```

Passphrase wraps decrypt the same way with `age -d` (it prompts for the
passphrase).

### kopia format

Kopia blobs live under `<prefix>/kopia/`. Each unit is a kopia snapshot
source `bilge@bilge:/<unit key>`. The repository password is derived from
the **oldest** identity in the keyring:

```text
password = hex( HKDF-SHA256( ikm  = "<AGE-SECRET-KEY-... of identities[0]>",
                             salt = "bilge-keyring-v1",
                             info = "bilge:kopia-repository",
                             len  = 32 ) )
```

```sh
IKM=$(grep -m1 '^AGE-SECRET-KEY-' identities.txt)   # identities[0] is listed first
PASS=$(openssl kdf -keylen 32 -kdfopt digest:SHA256 -kdfopt "key:$IKM" \
  -kdfopt salt:bilge-keyring-v1 -kdfopt info:bilge:kopia-repository HKDF | tr -d ':' | tr 'A-F' 'a-f')
kopia repository connect s3 --bucket example-bilge-backups --prefix github/kopia/ --password "$PASS"
kopia snapshot list --all
kopia restore <kopia-snapshot-id> ./widgets-workspace
git clone ./widgets-workspace/repo.git widgets
```

With `encryption: none`, the kopia password is the public constant
`bilge-pump-unencrypted-repository-v1`.

### bundle, archive and mirror formats

These formats store plain objects under the destination prefix:

```text
<prefix>/bilge/keyring.json                         keyring (wrapped identities)
<prefix>/index/<snapshot-id>.json                   snapshot index
<prefix>/units/<unit key>/snapshots/<id>/snapshot.json   snapshot document (plain JSON)
<prefix>/units/<unit key>/snapshots/<id>/<object><ext>   payload objects
```

The unit key looks like `github/<source>/<owner>/repo/<name>`;
`snapshot.json` lists every payload object with its size and SHA-256. The
extension `<ext>` records the codec chain, applied left to right on write
(`.zst.age` = zstd, then age). With `encryption: none` there is no `.age`;
with compression off there is no `.zst` (or `.gz`/`.s2`). Decode right to
left:

```sh
age -d -i identities.txt repo.bundle.zst.age | zstd -d > repo.bundle
```

!!! note "Filesystem destinations"
    The filesystem backend keeps each object's metadata in a sidecar tree
    `<path>/.bilge-meta/…`; ignore it when recovering by hand.

- **bundle.** Objects per snapshot: `repo.bundle`, `wiki.bundle` (if any),
  `lfs.tar` + `lfs.idx` (LFS objects), `metadata.tar`, `manifest.json`.
  A snapshot is either a *full* bundle or a *differential* against the
  newest full before it (`snapshot.json` has `"full": true`, or names the
  base in `"parent"`), so a restore needs
  at most two bundles:
  ```sh
  git clone --mirror full/repo.bundle widgets.git
  git -C widgets.git fetch ../diff/repo.bundle '+refs/*:refs/*'   # only if differential
  git clone widgets.git widgets
  ```
  Branches deleted between the full and the differential remain after the
  fetch; `manifest.json` lists the exact refs of the snapshot.
- **archive.** One object per snapshot, `archive.tar<ext>`, containing the
  whole unit workspace:
  ```sh
  age -d -i identities.txt archive.tar.zst.age | zstd -d | tar -x -C ./widgets-workspace
  git clone ./widgets-workspace/repo.git widgets
  ```
- **mirror.** Repository files are stored once and shared by all snapshots
  under `units/<unit key>/mirror/{repo,wiki}/<path>` and LFS objects under
  `units/<unit key>/mirror/lfs/objects/…`. Each snapshot has `files.json<ext>`
  (the files that make up that snapshot), `metadata.tar<ext>` and, on
  encrypted destinations, `manifest.json<ext>`. Without encryption or
  immutability the mirror is a browsable bare repository you can `git clone`
  directly. Otherwise each file is age-encrypted individually (never
  compressed): decrypt the files listed in `files.json` into a directory,
  then set the refs recorded in the snapshot's manifest.

The unit workspace layout inside every format is the same:

```text
repo.git/        bare mirror (all refs)
wiki.git/        wiki mirror
lfs/objects/…    LFS objects
metadata/*.jsonl metadata, one JSON record per line
metadata/attachments/…
manifest.json    refs, artifacts, counts, SHA-256 checksums
```
