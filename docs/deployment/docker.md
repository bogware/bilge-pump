# Docker

The image `ghcr.io/bogware/bilge` contains `bilge`, git, git-lfs,
openssh-client, CA certificates and tzdata. It runs as uid/gid **65532**,
uses `/data` as the cache volume, and starts `bilge server` by default.

## Server

```sh
docker volume create bilge-data
docker run -d --name bilge \
  -p 8080:8080 \
  -v bilge-data:/data \
  -v "$PWD/bilge.yaml:/etc/bilge/bilge.yaml:ro" \
  -e BILGE_CONFIG=/etc/bilge/bilge.yaml \
  -e BILGE_ADMIN_PASSWORD \
  --read-only --tmpfs /tmp:size=2g \
  --cap-drop ALL --security-opt no-new-privileges \
  ghcr.io/bogware/bilge:0.1.0
```

## One-shot backups

```sh
docker run --rm \
  -v bilge-data:/data \
  -v "$PWD/bilge.yaml:/etc/bilge/bilge.yaml:ro" \
  -e BILGE_CONFIG=/etc/bilge/bilge.yaml \
  -e GITHUB_TOKEN -e BILGE_PASSPHRASE \
  ghcr.io/bogware/bilge:0.1.0 backup --policy nightly
```

Keep `/data` on a persistent volume: it holds the git mirrors that make runs
incremental, and the SQLite database in server mode.

## Health checks

The image doesn't define a `HEALTHCHECK`, because the same image runs
one-shot CLI jobs. For the server, probe `GET /healthz` (liveness) and
`GET /readyz` (readiness, which checks the store and scheduler). With
Docker Compose:

```yaml
healthcheck:
  test: ["CMD", "wget", "-q", "-O", "/dev/null", "http://127.0.0.1:8080/healthz"]
  interval: 30s
```

## Local development stack

`deploy/docker/compose.yaml` starts bilge, PostgreSQL and MinIO with
**dev-only** credentials:

```sh
docker compose -f deploy/docker/compose.yaml up --build
```

## Extending the image

```dockerfile
FROM ghcr.io/bogware/bilge:0.1.0
USER root
RUN apk add --no-cache rclone
USER 65532:65532
```

## Building

```sh
docker build -f deploy/docker/Dockerfile \
  --build-arg VERSION=$(git describe --tags --always) \
  --build-arg COMMIT=$(git rev-parse HEAD) \
  --build-arg DATE=$(date -u +%Y-%m-%dT%H:%M:%SZ) \
  -t bilge:dev .
```
