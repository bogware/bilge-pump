# Plain git servers

The `plaingit` source backs up any git remote reachable over HTTPS or SSH:
self-hosted Gitea/Forgejo, cgit, Gerrit, Bitbucket Data Center (until the
native provider lands) or bare SSH servers. Only git data (refs, LFS and an
optional wiki URL) is captured.

```yaml
sources:
  - name: legacy
    type: plaingit
    plaingit:
      repositories:
        - name: platform/firmware            # used for the unit key; derived from the URL if omitted
          url: ssh://git@git.example.com/platform/firmware.git
          sshKey: file:/etc/bilge-pump/keys/legacy
          knownHosts: /etc/bilge-pump/known_hosts
        - name: platform/tools
          url: https://git.example.com/platform/tools.git
          username: bilge-pump-backup
          password: env:LEGACY_GIT_TOKEN
          wikiUrl: https://git.example.com/platform/tools.wiki.git
```

- SSH host keys are always checked against `knownHosts`, or against the
  user's `~/.ssh/known_hosts` when the field is empty.
- Credentials reach git through bilge-pump's askpass helper, using environment
  variables only. They never appear in process arguments, so other users
  on the host can't see them in `ps`.
- Restoring to a plain git server uses `--to git:URL`.
