# Safety: bilge-pump never changes what it backs up

bilge-pump holds credentials for the systems it protects, so it is built to be
unable to damage them. The rule is simple:

> **bilge-pump never writes to a backup source. It writes only to resources it
> created itself, or that you explicitly adopt.**

Protection always wins: a repository that was ever backed up can't be
written to, even if something also marks it as owned.

## What counts as a source

Everything a configured source covers, and every unit a backup has read:

- An organization, user account or Azure DevOps organization listed in a
  source is protected **with everything in it**: bilge-pump won't change it and
  won't add to it (a new repository or project there would become part of
  the next backup).
- An Azure DevOps project listed under `projects:` is protected with
  everything in it, but the rest of its organization isn't. Backing up two
  projects of an organization still lets bilge-pump create a separate restore
  project there.
- A single repository listed or discovered is protected; a new repository
  next to it is not part of any source and may be created.

## What that means in practice

| Operation | What bilge-pump may change |
|---|---|
| `backup`, `discover`, `verify`, `doctor`, `sources check` | Nothing on GitHub, Azure DevOps or git remotes. Every unit read is recorded as protected. |
| `restore` to a provider | Creates a new repository (and, on Azure DevOps, a new project when needed) and fills it. Refuses existing repositories bilge-pump did not create. |
| `restore --to git:URL` | Pushes only to an empty repository (which bilge-pump then owns) or one bilge-pump populated before. |
| `drill` | Creates `*-bilge-pump-drill-*` repositories and deletes only those, after re-checking their immutable ID. |
| `git-remote` replicas | Pushes only to replicas bilge-pump created (`createWith`) or claimed while empty. Never to a source. |

`--force` and `--allow-existing` never override these rules. They only
apply to repositories bilge-pump already owns.

## How it is enforced

Four independent layers, each failing closed (details in
[ADR 0005](../architecture/decisions/0005-write-guard.md)):

1. Every GitHub and Azure DevOps API request is classified. Any request that
   can change something needs explicit permission for that exact resource,
   or it is refused before it leaves the process.
2. Every git push is checked against the ledger; every URL a backup fetches
   from becomes protected. A remote known only by its URL is also mapped to
   the GitHub or Azure DevOps repository it names, so an empty repository
   inside a backed-up organization or project can't be claimed through a
   `git:` target or a replica URL either.
3. The engine decides restore targets: new, empty, or owned with a matching
   immutable ID. A restore also protects every unit stored on the
   destination, so a freshly installed disaster-recovery host is as safe as
   the original one.
4. `bilge-pump doctor` warns when a source credential could write.

## The ledger

The ledger at `<cacheDir>/guard/ledger.json` records owned resources and
protected sources:

```sh
bilge-pump guard list
bilge-pump guard list -o json
```

Protect something before its first backup:

```sh
bilge-pump guard protect github:example-org
```

## Dedicated restore targets

To restore organization-level settings, or into an existing empty
organization or project, adopt it first:

```sh
bilge-pump guard adopt github:example-restore-sandbox --note "DR sandbox"
bilge-pump guard adopt azuredevops:contoso/restore-sandbox
```

Adoption is refused for anything a configured source covers or that was ever
backed up. Adopted resources can be written to but are never deleted.
`bilge-pump guard forget RESOURCE` reverses an adoption (protection can't be
removed).

## Quiet restores

Provider restores don't notify people by default: restored issues, pull
requests and work items aren't assigned to anyone unless your `--user-map`
maps the user, review requests aren't sent, Azure DevOps work item updates
use `suppressNotifications`, and @mentions are neutralized. Pass
`--notify-users` to restore assignments and notifications.

## References back to the source

Restored text and history usually mention the repository they came from:
`fixes example-org/widgets#12` in a commit, or a link to
`https://github.com/example-org/widgets/pull/7` in an issue. GitHub turns
such references into events on the referenced issue ("mentioned this",
"referenced this issue in a commit"), and a closing keyword in a pushed
commit can close it. Left alone, a restore would write into the source
through the server, out of the guard's reach.

- **Restored text** (issues, pull requests, comments, reviews, discussions,
  releases): references to any repository other than the restore target
  get an invisible word joiner, so they read the same but no longer resolve.
  References within the restored repository are kept.
- **Restored history**: commit messages can't be changed without rewriting
  every commit, so before pushing to GitHub (a provider target, or a git
  target on github.com or ghe.com) bilge-pump scans them. If any reference an
  issue in another repository on that server, the restore stops before
  anything is created and names the references. A dry run reports them as
  a warning. Restore to a different server, or pass
  `--allow-commit-references` once those issues may receive the events.
  Git targets on GitHub Enterprise Server hosts aren't scanned; restore to
  them through a GitHub source instead.
- **Azure Repos history**: a commit message that mentions `#12` links the
  commit to work item 12 *of the organization it is pushed to*, and
  "fixes #12" resolves it. Those numbers never name the restored copies, so
  in an organization that already has work items they would change
  unrelated ones. Before pushing into a repository it created or owns,
  bilge-pump turns off **Commit mention linking** and **Commit mention work item
  resolution** in the repository's settings and reads them back. If that
  fails, or the target is a git URL on dev.azure.com or visualstudio.com
  (where a push can't change settings), the restore refuses to push history
  that mentions work items unless you pass `--allow-commit-references`.
  These settings have no REST API; bilge-pump uses the endpoint the repository
  settings page uses, which a PAT with Code (read & write) scope can call.
- **git-remote replicas** push on every backup, so they get the same check
  before each push: a replica on GitHub (including GitHub Enterprise Server
  hosts of configured sources) or Azure Repos whose history references
  items outside it is refused, unless the destination sets
  `gitRemote.allowCommitReferences`. Replicas created through an Azure
  DevOps source have commit mention linking turned off first.

## Hosts

The guard knows organizations and projects by provider and host
(`github.com`, a GitHub Enterprise Server hostname, `dev.azure.com`). Give
a restore source the same API URL as the backup source for the same server.
If it reaches that server through a proxy or another hostname, the guard
can't tell that it's the same server, and `bilge-pump doctor` warns about it.

## Git hardening

Repository content and configuration aren't trusted. Every git command
bilge-pump runs disables hooks, refuses the `ext::` and `fd::` transports, and
turns off fsmonitor. LFS transfers are pinned to the endpoint derived from
the remote URL, so a `.lfsconfig` committed to a source repository can't
redirect them. Credentials are only offered to the remote's own host.

## Credentials

bilge-pump needs only read access to back up. Use read-only credentials for
sources (fine-grained GitHub tokens with read permissions, Azure DevOps PATs
with read scopes) and, if you restore through bilge-pump, a separate source entry
with write access to your restore targets only.
