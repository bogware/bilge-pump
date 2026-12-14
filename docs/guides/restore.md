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
       `bilge-pump snapshots hold <id> --destination <dest>`.

## Finding the right snapshot

```sh
bilge-pump snapshots list --unit github/github.com/example-org/repo/widgets
bilge-pump snapshots list --unit github/github.com/example-org/ --before 2026-12-01T00:00:00Z
bilge-pump snapshots show <snapshot-id> --destination s3-primary
```

`--unit` takes a full unit key, or a prefix ending in `/` to cover a whole
organization. Each snapshot records its refs, artifact counts and tags, so
you can confirm that it predates the incident.

## Restore targets

```sh
# Working tree (default) or bare mirror
bilge-pump restore --snapshot <id> --to local:./widgets
bilge-pump restore --snapshot <id> --to local:./widgets.git --bare

# Any git server
bilge-pump restore --snapshot <id> --to git:https://git.example.com/team/widgets.git \
  --git-username bilge-pump --git-password env:TARGET_TOKEN

# A configured provider source: creates the repository, pushes git, LFS and
# wiki, and imports metadata
bilge-pump restore --snapshot <id> --to provider:github/example-org/widgets --create

# Point in time: newest snapshot at or before --at
bilge-pump restore --unit github/github.com/example-org/repo/widgets --at 2026-12-01T09:00:00Z \
  --to provider:github/example-org/widgets-restored --create

# Only some artifacts, into a repository an earlier bilge-pump restore created
bilge-pump restore --snapshot <id> --to provider:github/example-org/widgets-restored --kinds issues,labels --allow-existing

# Rehearse without changing anything
bilge-pump restore --snapshot <id> --to provider:github/example-org/widgets --create --dry-run
```

Useful flags:

- `--include-pull-refs` pushes `refs/pull/*` as `refs/bilge-pump/pull/*`.
  Platforms do not allow writing `refs/pull/*` directly.
- `--force` allows non-fast-forward updates into a repository bilge-pump created
  earlier. It never overrides the [write guard](safety.md).
- `--notify-users` lets a provider restore assign people and send
  notifications. By default restores are quiet.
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
| Secrets | Created with `BILGE_PUMP_PLACEHOLDER_<NAME>`. **You must set the real values.** |
| Teams and permissions | Re-applied where the users exist in the target. Unmapped users are reported. |
| Webhooks | Recreated without their secrets, and **inactive**, until you re-enter the secrets. |
| Azure Boards work items | Recreated with fields, history (as comments), links and attachments. IDs change, and a mapping is written to the report. |

Authors and timestamps can't be forged through platform APIs. Attribution
notes preserve them as text.

### Restoring as another account or a GitHub App

A provider restore writes with the credentials of the source named in
`--to provider:NAME/...`. To restore with different credentials, such as a
GitHub App or a dedicated restore account, add a **restore-only source**.
bilge-pump never backs it up, and the [write guard](safety.md) still refuses
writes to anything another source backs up:

```yaml
sources:
  - name: gh-restore
    type: github
    restoreOnly: true
    github:
      auth:
        method: app
        appId: 12345
        privateKey: file:/run/secrets/restore-app.pem
```

```sh
bilge-pump restore --unit github/github.com/example-org/repo/widgets \
  --to provider:gh-restore/example-sandbox/widgets --create
```

#### GitHub refuses the push: "GH007: Your push would publish a private email address"

GitHub refuses a push when the newest commit of a pushed branch or tag was
authored with an email address of the pushing account, if the account keeps
its addresses private and has **Block command line pushes that expose my
email** turned on. A restore can't rewrite
the commits: their hashes would change and the restore would no longer match
the backup. Any of these works:

1. **Push as a GitHub App.** Pushes by an app are not checked. Use a
   restore-only source with `method: app`, as above.
2. **Push as another account.** Use a restore-only source with that account's
   token, for example a dedicated restore account.
3. **Turn the setting off** for the pushing account
   (*Settings → Emails*) while the restore runs, then turn it back on.

`restore --dry-run` warns when a restored branch or tag points at a commit
authored with the pushing account's private address, if the token can read the account's email addresses
(classic tokens: the `user:email` scope; fine-grained tokens: the *Email
addresses* permission). GitHub does not show whether the block is on, so the
warning says the push *may* be refused.

## Scenarios

### 1. A repository was deleted

1. On GitHub, check whether the repository can still be restored natively:
   organization owners have 90 days, for most repositories. If not:
2. Find the snapshot:
   `bilge-pump snapshots list --unit github/github.com/example-org/repo/widgets`
3. Restore it in place:
   ```sh
   bilge-pump restore --unit github/github.com/example-org/repo/widgets \
     --to provider:github/example-org/widgets --create
   ```
4. Work through the report: set the placeholder secrets, re-enter webhook
   secrets, reinstall apps and re-check the branch protection.

### 2. A force-push or ransomware rewrote history

1. Find the last good snapshot: compare the `refs` shown by `snapshots show`
   with the known-good commits.
2. Restore to a **new** repository first, and check it:
   ```sh
   bilge-pump restore --snapshot <good-id> --to local:./widgets-good
   ```
3. Restore the good snapshot into a **new** repository, check it, then swap
   it in: rename the damaged repository (e.g. `widgets-damaged`) and rename
   the restored one to `widgets`. bilge-pump never writes over a repository it
   backs up (see [Safety](safety.md)), so the damaged one stays untouched as
   evidence.
   ```sh
   bilge-pump restore --snapshot <good-id> --to provider:github/example-org/widgets-restored --create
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
   for id in $(bilge-pump snapshots list --unit github/github.com/example-org/ --before 2026-12-01T00:00:00Z -o json | jq -r '.[].id'); do
     bilge-pump snapshots hold "$id" --destination s3-primary
   done
   ```
2. **Rebuild the organization shell.** Create the organization (or a fresh
   one), along with its teams and SSO, out of band.
3. **Restore org-level metadata**: teams, permissions, rulesets, org
   variables, and secret names as placeholders. bilge-pump writes org-level
   settings only into an organization it owns, so restore into the fresh
   organization after adopting it (a backed-up organization can't be
   adopted; there, apply the org settings from the restore report by hand):
   ```sh
   bilge-pump guard adopt github:example-org-restored
   bilge-pump restore --unit github/github.com/example-org/org --to provider:github/example-org-restored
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
bilge-pump restore --snapshot <id> --to provider:ado-target/contoso/Platform/widgets --create
```

Cross-provider restores map what each platform supports:

- Git, LFS and wikis transfer exactly.
- Issues become work items, and PR discussions are attached as comments.
- Branch protection is translated into ADO branch policies where an
  equivalent exists.
- Anything that cannot be mapped is listed under manual steps.

Run a `--dry-run` first.

### 6. bilge-pump itself is gone (lost server, lost config)

Snapshots describe themselves. With access to the storage and a key
wrapper:

1. Recreate a minimal configuration with the destination (storage, format and
   encryption wrappers). Sources are not needed for local or git restores.
2. Run `bilge-pump snapshots list` to rediscover everything on the destination.
3. Restore as usual.

## Restoring without bilge-pump

Every format can be read with standard tools: the `age` CLI (v1.3 or
later), `zstd`, `tar`, `git` (plus `git-lfs` for LFS content), `jq` and,
for the kopia format, the `kopia` CLI and `openssl` 3. The steps below were
written for a POSIX shell (Linux, macOS, Git Bash on Windows).

!!! warning "Treat the storage as untrusted"
    bilge-pump authenticates encrypted snapshots (the `mac` in `snapshot.json`,
    see [Encryption](encryption.md#integrity-and-authenticity)) and never
    takes a repository's configuration or hooks from storage. These manual
    steps do neither. If someone else could have written to the storage,
    run `bilge-pump verify` first where possible, and before running any `git`
    command in a restored repository, remove its hooks and replace its
    configuration as shown in
    [From a workspace to a repository](#from-a-workspace-to-a-repository).

!!! note "Each destination has its own keyring"
    Every destination has its own keyring and its own identities. Use the
    `keyring.json` of the destination you are restoring from: identities
    from another destination will fail with
    `age: error: no identity matched any of the recipients`.

!!! tip "Windows"
    Windows builds of `jq` print CRLF line endings, which break the `while
    read` loops below. Add `-b` (`jq -r -b …`), or pipe through `tr -d '\r'`.

### Getting the key

You need the destination's data identities: age secret keys
(`AGE-SECRET-KEY-...`). New keyrings use post-quantum hybrid identities
(`AGE-SECRET-KEY-PQ-1…`, ML-KEM-768 + X25519), which need the `age` CLI
v1.3 or later. With bilge-pump available and a working wrapper:

```sh
bilge-pump keys export-identities --destination s3-primary -O identities.txt   # mode 0600; audit-logged
```

Without bilge-pump, unwrap the identities from the keyring with the `age` CLI.
The keyring is stored at `<prefix>/bilge-pump/keyring.json` (on a filesystem
destination, `<path>/bilge-pump/keyring.json`). It lists the identities oldest
first; each has one wrapped copy per key wrapper, a base64-encoded age file
in `.identities[].wraps[].ciphertext`. Unwrap **all** identities, not just
the newest: snapshots taken before a key rotation are encrypted to older
identities, and the kopia password is derived from the oldest. Each
unwrapped secret has no trailing newline, so add one:

```sh
# Offline (break-glass) age wrapper:
jq -r '.identities[].wraps[] | select(.type=="age") | .ciphertext' keyring.json |
  while read -r c; do printf '%s' "$c" | base64 -d | age -d -i break-glass.txt; echo; done > identities.txt

# Passphrase wrapper (age prompts for the passphrase once per identity):
jq -r '.identities[].wraps[] | select(.type=="passphrase") | .ciphertext' keyring.json |
  while read -r c; do printf '%s' "$c" | base64 -d > wrap.age; age -d wrap.age; echo; done > identities.txt
```

`age` reads a passphrase only from a terminal. For scripted recovery use the
`batchpass` plugin that ships with age v1.3+ (`age-plugin-batchpass` must be
on `PATH`):

```sh
export AGE_PASSPHRASE='...'
jq -r '.identities[].wraps[] | select(.type=="passphrase") | .ciphertext' keyring.json |
  while read -r c; do printf '%s' "$c" | base64 -d | age -d -j batchpass; echo; done > identities.txt
grep -c '^AGE-SECRET-KEY-' identities.txt   # one line per identity in the keyring
```

KMS wrappers (AWS, Azure, GCP, Vault) need bilge-pump or the provider's SDK;
keep a passphrase or offline age wrapper as well if you want to recover
with the `age` CLI alone.

### kopia format

Kopia blobs live under `<prefix>/kopia/` (on a filesystem destination,
`<path>/kopia/`). Each unit is a kopia snapshot source
`bilge-pump@bilge-pump:/<unit key>`. The repository password is derived from the
**oldest** identity in the keyring (`identities[0]`), so it survives key
rotation:

```text
password = hex( HKDF-SHA256( ikm  = "<AGE-SECRET-KEY-... of identities[0]>",
                             salt = "bilge-pump-keyring-v1",
                             info = "bilge-pump:kopia-repository",
                             len  = 32 ) )
```

```sh
IKM=$(grep -m1 '^AGE-SECRET-KEY-' identities.txt)   # identities[0] is listed first
PASS=$(openssl kdf -keylen 32 -kdfopt digest:SHA256 -kdfopt "key:$IKM" \
  -kdfopt salt:bilge-pump-keyring-v1 -kdfopt info:bilge-pump:kopia-repository HKDF | tr -d ':' | tr 'A-F' 'a-f')
kopia repository connect s3 --bucket example-bilge-pump-backups --prefix github/kopia/ --password "$PASS"
# or, for a filesystem destination:
kopia repository connect filesystem --path /srv/bilge-pump-backups/kopia --password "$PASS"
kopia snapshot list --all
kopia restore <kopia-snapshot-id> ./widgets-workspace
```

The restored directory is a [unit workspace](#unit-workspace). Turn it into a
repository as described in [From a workspace to a repository](#from-a-workspace-to-a-repository).
`kopia repository connect` remembers the password in the OS keychain; run
`kopia repository disconnect` when you are done.

With `encryption: none`, the kopia password is the public constant
`bilge-pump-unencrypted-repository-v1`.

### bundle, archive and mirror formats

These formats store plain objects under the destination prefix:

```text
<prefix>/bilge-pump/keyring.json                         keyring (wrapped identities)
<prefix>/index/<snapshot-id>.json                   snapshot index
<prefix>/units/<unit key>/snapshots/<id>/snapshot.json   snapshot document (plain JSON)
<prefix>/units/<unit key>/snapshots/<id>/<object><ext>   payload objects
```

The unit key looks like `<provider>/<host>/<owner>/repo/<name>`, for
example `github/github.com/example-org/repo/widgets`.
`snapshot.json` lists every payload object with its key, size and SHA-256
(of the stored bytes); check them with `sha256sum` before decoding. On
encrypted destinations it also carries `keyId` (the identity that wrote
it) and `mac`, which bilge-pump checks; ignore both by hand. The snapshot's manifest (the exact refs, `headRef`
and LFS counts) is embedded in `snapshot.json` as `.manifest` on unencrypted
destinations, and stored as the object `manifest.json<ext>`
(`.manifestObject` in `snapshot.json`) on encrypted ones. The extension
`<ext>` records the codec chain, applied left to right on write
(`.zst.age` = zstd, then age). With `encryption: none` there is no `.age`;
with compression off there is no `.zst` (or `.gz`/`.s2`). Decode right to
left:

```sh
age -d -i identities.txt repo.bundle.zst.age | zstd -d > repo.bundle
age -d -i identities.txt manifest.json.zst.age | zstd -d > manifest.json
```

!!! note "Filesystem destinations"
    The filesystem backend keeps each object's metadata in a sidecar tree
    `<path>/.bilge-pump-meta/…`; ignore it when recovering by hand.

#### bundle

Objects per snapshot: `repo.bundle`, `wiki.bundle` (if the unit has a
wiki), `lfs.tar` (LFS objects not already in the base full snapshot),
`lfs.idx` (JSON list of every LFS object in the snapshot), `metadata.tar`
and `manifest.json`. A differential snapshot omits `repo.bundle` or
`wiki.bundle` when there were no new git objects, and `lfs.tar` when there
were no new LFS objects.

A snapshot is either a *full* (`snapshot.json` has `"full": true`) or a
*differential* against the newest full before it (it names that full in
`"parent"`), so a restore needs at most two snapshots. Decode the objects of
the full into `full/` and, for a differential, those of the differential
into `diff/`, then:

```sh
git clone --mirror full/repo.bundle widgets.git
[ -f diff/repo.bundle ] && git -C widgets.git fetch ../diff/repo.bundle '+refs/*:refs/*'

# Make the refs exactly those of the snapshot. The fetch cannot delete
# branches or tags removed between the full and the differential.
M=diff/manifest.json   # full/manifest.json when restoring a full
jq -r '.refs | to_entries[] | "\(.key) \(.value)"' "$M" > snapshot-refs.txt
git -C widgets.git for-each-ref --format='%(refname)' | while read -r r; do
  grep -q "^$r " snapshot-refs.txt || git -C widgets.git update-ref -d "$r"
done
while read -r r sha; do git -C widgets.git update-ref "$r" "$sha"; done < snapshot-refs.txt
git -C widgets.git symbolic-ref HEAD "$(jq -r .headRef "$M")"

# LFS objects: the full's lfs.tar plus the differential's, if any. Every
# entry must be below lfs/ (the first command prints nothing).
for t in full/lfs.tar diff/lfs.tar; do [ -f "$t" ] && tar -tf "$t" | grep -v '^lfs/'; done
for t in full/lfs.tar diff/lfs.tar; do [ -f "$t" ] && tar -x -C widgets.git -f "$t"; done

git clone widgets.git widgets
```

The wiki is restored the same way from `wiki.bundle` (with `.wikiRefs` of
the manifest).

#### archive

One payload object per snapshot, `archive.tar<ext>`, containing the whole
[unit workspace](#unit-workspace) (plus `manifest.json<ext>` on encrypted
destinations):

```sh
mkdir widgets-workspace
age -d -i identities.txt archive.tar.zst.age | zstd -d | tar -x -C ./widgets-workspace
```

Then continue with [From a workspace to a repository](#from-a-workspace-to-a-repository).

#### mirror

Repository files are stored once and shared by all snapshots under
`units/<unit key>/mirror/{repo,wiki}/<path>` and LFS objects under
`units/<unit key>/mirror/lfs/objects/…`. Each snapshot has `files.json<ext>`
(the files that make up that snapshot), `metadata.tar<ext>` and, on
encrypted destinations, `manifest.json<ext>`.

Without encryption or immutability the mirror directory is a browsable bare
repository with the refs of the **latest** snapshot, which you can
`git clone` directly. For any other case, including point-in-time restores,
rebuild the repository from the snapshot's `files.json`. Its `.parts` maps
`repo`, `wiki` and `lfs` to the files of the snapshot, each with the object
`key` (relative to `<prefix>`) and `codec`. Mirror files are never
compressed: they are age-encrypted individually (codec `age`), or stored
as-is (codec `none`). Ref files are not part of `files.json`; refs come from
the manifest.

```sh
P=/srv/bilge-pump-backups                                    # destination prefix
S=$P/units/<unit key>/snapshots/<id>
age -d -i identities.txt $S/files.json.zst.age    | zstd -d > files.json
age -d -i identities.txt $S/manifest.json.zst.age | zstd -d > manifest.json

git init --bare widgets.git
jq -r '.parts | to_entries[] | .key as $p | .value | to_entries[] | "\($p) \(.key) \(.value.key)"' files.json |
  while read -r part rel key; do
    case $rel in objects/*..*|*/./*) echo "refusing $rel" >&2; continue ;; objects/*) ;; *) echo "refusing $rel" >&2; continue ;; esac
    case $part in repo) d=widgets.git ;; lfs) d=widgets.git/lfs ;; wiki) d=wiki.git ;; esac
    mkdir -p "$(dirname "$d/$rel")"
    age -d -i identities.txt "$P/$key" > "$d/$rel"     # codec "none": cp "$P/$key" "$d/$rel"
  done
jq -r '.refs | to_entries[] | "\(.key) \(.value)"' manifest.json |
  while read -r r sha; do git -C widgets.git update-ref "$r" "$sha"; done
git -C widgets.git symbolic-ref HEAD "$(jq -r .headRef manifest.json)"
git -C widgets.git fsck
git clone widgets.git widgets
```

For a wiki, run `git init --bare wiki.git` first and set its refs from
`.wikiRefs`.

#### Unit workspace

The unit workspace layout (restored by kopia, contained in archives) is:

```text
repo.git/        bare mirror (all refs)
wiki.git/        wiki mirror
lfs/objects/…    LFS objects
metadata/*.jsonl metadata, one JSON record per line
metadata/attachments/…
manifest.json    refs, artifacts, counts, SHA-256 checksums
```

#### From a workspace to a repository

First make the repository safe to run `git` in. A workspace from storage
may carry hooks, a configuration that runs programs (`core.fsmonitor`,
`core.sshCommand`, filter drivers, ...) and links to other repositories;
bilge-pump drops them on restore, so do the same, and check that the workspace
contains no symlinks:

```sh
R=widgets-workspace/repo.git
rm -rf "$R/hooks" "$R/objects/info/alternates" "$R/objects/info/http-alternates" "$R/commondir" "$R/gitdir"
printf '[core]\n\trepositoryformatversion = 0\n\tbare = true\n' > "$R/config"
# for a sha256 repository ("gitObjectFormat": "sha256" in manifest.json):
# printf '[core]\n\trepositoryformatversion = 1\n\tbare = true\n[extensions]\n\tobjectformat = sha256\n' > "$R/config"
find widgets-workspace -type l   # must print nothing
```

LFS objects are kept next to `repo.git`, not inside it, so a plain
`git clone` of `repo.git` fails to check out LFS files
(`remote missing object`). Put them where `git-lfs` looks for a local
remote's objects first:

```sh
cp -R widgets-workspace/lfs widgets-workspace/repo.git/
git clone widgets-workspace/repo.git widgets
git -C widgets show-ref; jq .refs widgets-workspace/manifest.json   # compare
```

To push the restored repository to a new server, push the bare mirror
(after the `cp` above) including all LFS objects:

```sh
git -C widgets-workspace/repo.git lfs push --all https://git.example.com/team/widgets.git
git -C widgets-workspace/repo.git push --mirror https://git.example.com/team/widgets.git
```
