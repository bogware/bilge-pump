# Upgrades and compatibility

## Compatibility promise

**Every backup written by any released version of bilge-pump stays restorable by
every later version.**

- Every manifest, keyring and format object records its `formatVersion`.
- Readers for old versions are never removed.
- Format changes need an architecture decision record and approval from two
  maintainers (see
  [GOVERNANCE.md](https://github.com/bogware/bilge-pump/blob/main/GOVERNANCE.md)).
- Older bilge-pump versions refuse to read data written in a newer format, with
  an "upgrade bilge-pump" message, instead of misreading it.

## Versioning

bilge-pump follows [Semantic Versioning](https://semver.org/). Before 1.0, minor
releases may change CLI flags or configuration fields; any such change is
called out under *Breaking changes* in the release notes. The configuration
document has its own `version` field (currently `1`).

## Upgrade procedure

1. Read the release notes.
2. Verify the new release (see [Install](../install.md#verifying-releases)).
3. Run `bilge-pump config validate` with the new binary.
4. **Server:** back up the database. Migrations run automatically at
   startup and only move forward. With several replicas, upgrade them all
   to the same version; migrations are guarded by an advisory lock.
5. Run a backup and a drill, and check the dashboards.

## Downgrades

Binaries can be downgraded within the same minor version. Server database
migrations aren't reversible, so restore the database backup taken in
step 4 if you need to roll back across a migration.
