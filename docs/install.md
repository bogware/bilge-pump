# Install

bilge-pump ships as a single static binary for Linux, macOS and Windows
(amd64 and arm64), and as a multi-arch container image.

## Requirements

- **git 2.40+** and **git-lfs 3.x** on the `PATH`, for the default *system*
  git engine. Without them, bilge-pump falls back to its built-in pure-Go engine,
  which does not support LFS, bundles or `fsck --full`. See
  [ADR 0004](architecture/decisions/0004-system-git-default.md).
- **rclone**, only if you use the rclone storage backend.
- Free disk space for the workspace cache. It holds a bare mirror of every
  repository, so plan for roughly the total size of your repositories plus
  LFS objects.

`bilge-pump doctor` checks all of the above.

## Package managers

Homebrew, on macOS and Linux:

```sh
brew install --cask bogware/tap/bilge-pump
```

Scoop, on Windows:

```powershell
scoop bucket add bogware https://github.com/bogware/scoop-bucket
scoop install bogware/bilge-pump
```

A winget package is planned.

## Binaries

Download the archive for your platform from the
[releases page](https://github.com/bogware/bilge-pump/releases), verify it
(see below), and put `bilge-pump` on your `PATH`.

```sh
VERSION=0.6.2
curl -LO https://github.com/bogware/bilge-pump/releases/download/v${VERSION}/bilge-pump_${VERSION}_linux_amd64.tar.gz
curl -LO https://github.com/bogware/bilge-pump/releases/download/v${VERSION}/checksums.txt
curl -LO https://github.com/bogware/bilge-pump/releases/download/v${VERSION}/checksums.txt.sigstore.json
tar -xzf bilge-pump_${VERSION}_linux_amd64.tar.gz bilge-pump
sudo install -m 0755 bilge-pump /usr/local/bin/bilge-pump
bilge-pump version
```

### From source

With Go 1.26 or later:

```sh
go install github.com/bogware/bilge-pump/cmd/bilge-pump@latest
```

Or build from a checkout:

```sh
git clone https://github.com/bogware/bilge-pump
cd bilge-pump
go run ./tools/ci build   # produces ./bin/bilge-pump
```

## Container image

```sh
docker pull ghcr.io/bogware/bilge-pump:0.6.2
docker run --rm ghcr.io/bogware/bilge-pump:0.6.2 version
```

The image runs as uid 65532, uses `/data` as its cache volume
(`BILGE_PUMP_CACHE_DIR=/data`), and starts `bilge-pump server` by default. Pass any
other command to run the CLI instead, for example
`docker run ... ghcr.io/bogware/bilge-pump backup --policy nightly`. See
[Docker deployment](deployment/docker.md).

## Helm

```sh
helm install bilge-pump oci://ghcr.io/bogware/charts/bilge-pump --version 0.6.2 -n bilge-pump --create-namespace
```

The chart is signed with cosign, like the image. You can also install it
from a checkout with `helm install bilge-pump deploy/helm/bilge-pump`. See
[Kubernetes deployment](deployment/kubernetes.md).

## Verifying releases

Every release publishes a `checksums.txt` signed with
[Sigstore cosign](https://docs.sigstore.dev/) (keyless), SBOMs for each
archive and SLSA build provenance (as GitHub artifact attestations).
[Supply chain security](operations/supply-chain.md) explains what each one
proves.

```sh
# 1. The checksum file was produced by the official release workflow:
cosign verify-blob checksums.txt \
  --bundle checksums.txt.sigstore.json \
  --certificate-identity-regexp '^https://github.com/bogware/bilge-pump/\.github/workflows/release\.yml@' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com

# 2. Your download matches the signed checksums:
sha256sum --ignore-missing -c checksums.txt

# 3. (optional) Build provenance:
gh attestation verify bilge-pump_0.6.2_linux_amd64.tar.gz --repo bogware/bilge-pump
```

Container images are signed and attested as well:

```sh
gh attestation verify oci://ghcr.io/bogware/bilge-pump:0.6.2 --repo bogware/bilge-pump
cosign verify ghcr.io/bogware/bilge-pump:0.6.2 \
  --certificate-identity-regexp '^https://github.com/bogware/bilge-pump/\.github/workflows/release\.yml@' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

Releases from 0.6.2 on also have provenance for the Helm chart, and their
provenance is signed by a workflow that runs apart from the build. Require
that workflow with `--signer-workflow`:

```sh
gh attestation verify oci://ghcr.io/bogware/charts/bilge-pump:VERSION --repo bogware/bilge-pump \
  --signer-workflow bogware/bilge-pump/.github/workflows/attest.yml
```

## Shell completion

```sh
bilge-pump completion bash > /etc/bash_completion.d/bilge-pump
bilge-pump completion zsh  > "${fpath[1]}/_bilge-pump"
bilge-pump completion fish > ~/.config/fish/completions/bilge-pump.fish
bilge-pump completion powershell | Out-String | Invoke-Expression
```

## A shorter command

The command is `bilge-pump`. If you type it often, add a shell alias:

```sh
alias bp=bilge-pump                          # bash, zsh (add to ~/.bashrc or ~/.zshrc)
```

```powershell
Set-Alias bp bilge-pump                      # PowerShell (add to $PROFILE)
```
