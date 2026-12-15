# Supply chain security

How bilge-pump releases are built, what protects them, and how to check it
yourself. The commands to verify a download are in
[Install](../install.md#verifying-releases).

## How a release is built

A release starts from a `v*` tag, which only repository admins can create. It
runs in [`release.yml`](https://github.com/bogware/bilge-pump/blob/main/.github/workflows/release.yml)
as separate jobs, each on its own fresh GitHub-hosted machine:

| Job | Does | Has access to |
|-----|------|---------------|
| Build | Compiles the archives, image and chart, and creates a draft release | Draft release and container registry. No signing identity, no keys |
| Reproduce | Builds the archives again on another CPU architecture and compares them | Nothing |
| Sign | Checks the draft's files, then signs the checksums, image and chart with cosign | Signing identity |
| Attest | Records build provenance for files, image and chart | Signing identity |
| Homebrew and Scoop | Pushes the two package manifests | The two deploy keys |

If the second build differs by a single byte, nothing is signed. A maintainer
then checks the draft and publishes it. Published releases are immutable:
GitHub refuses to change their files or move their tag.

Other protections:

- No release job restores a cache, so other workflow runs cannot influence
  what is released.
- Release jobs can only connect to a fixed list of hosts.
- Every action is pinned by commit, and base and builder images by digest.
  Dependencies are updated by hand, never on a schedule.

## SLSA levels

[SLSA](https://slsa.dev/spec/v1.2/) describes how well a build is protected
against tampering. These are our own assessments, not a certification.

From the release after 0.6.1, the archives, SBOMs, container image and Helm
chart all have Build Level 3 provenance. Up to 0.6.1 the archives have
provenance from `slsa-github-generator` (check it with `slsa-verifier`), the
image has Level 2 provenance and the chart is only signed.

Level 3 is the highest level of the Build track. It asks for builds that are
isolated from each other, and for provenance that the build itself cannot
forge. That is why the Attest job is a
[separate workflow](https://github.com/bogware/bilge-pump/blob/main/.github/workflows/attest.yml)
that never runs build code.

We don't claim a level of the Source track. `main` only accepts pull requests
that pass every check, but the project doesn't publish source attestations, and
changes don't need a second reviewer yet.

## Require the provenance

Check that a file was built by this repository and attested by that workflow:

```sh
gh attestation verify FILE --repo bogware/bilge-pump \
  --signer-workflow bogware/bilge-pump/.github/workflows/attest.yml \
  --source-ref refs/tags/vX.Y.Z
```

For machines without internet access, pass the `bilge-pump.intoto.jsonl` file of
the release with `--bundle`, and a trusted root saved with
`gh attestation trusted-root` with `--custom-trusted-root`.

In Kubernetes, an admission controller such as the Sigstore policy controller
or Kyverno can require the same identity for the image.

## Rebuild a release yourself

You need git, the Go version in `go.mod` and the GoReleaser version in
`release.yml`:

```sh
git clone --branch vX.Y.Z https://github.com/bogware/bilge-pump
cd bilge-pump
goreleaser release --clean --skip=publish,announce,sbom,docker
sha256sum dist/*.tar.gz dist/*.zip   # compare with the release's checksums.txt
```

The archives are reproducible from the release after 0.6.1. The container
image is not: it installs the current Alpine security updates when it is
built. The binary inside it is the one from the archive.
