# Docker

The image `ghcr.io/bogware/bilge-pump` contains `bilge-pump`, git, git-lfs,
openssh-client, CA certificates and tzdata. It runs as uid/gid **65532**,
uses `/data` as the cache volume, and starts `bilge-pump server` by default.

## Server

The quickest start needs no configuration file. The server starts in
database mode with a SQLite store in `/data`, creates an `admin` account
and prints its one-time password in the log:

```sh
docker run -d --name bilge-pump -p 8080:8080 -v bilge-pump-data:/data ghcr.io/bogware/bilge-pump:0.6.2
docker logs bilge-pump 2>&1 | grep "one-time password"
```

Open `http://localhost:8080`, sign in, change the password, and set up
sources, destinations and policies in the console.

For production, mount a configuration file with OIDC, a session secret and
(for more than one replica) PostgreSQL, and harden the container:

```sh
docker volume create bilge-pump-data
docker run -d --name bilge-pump \
  -p 8080:8080 \
  -v bilge-pump-data:/data \
  -v "$PWD/bilge-pump.yaml:/etc/bilge-pump/bilge-pump.yaml:ro" \
  -e BILGE_PUMP_CONFIG=/etc/bilge-pump/bilge-pump.yaml \
  -e BILGE_PUMP_ADMIN_PASSWORD \
  --read-only --tmpfs /tmp:size=2g \
  --cap-drop ALL --security-opt no-new-privileges \
  ghcr.io/bogware/bilge-pump:0.6.2
```

## One-shot backups

```sh
docker run --rm \
  -v bilge-pump-data:/data \
  -v "$PWD/bilge-pump.yaml:/etc/bilge-pump/bilge-pump.yaml:ro" \
  -e BILGE_PUMP_CONFIG=/etc/bilge-pump/bilge-pump.yaml \
  -e GITHUB_TOKEN -e BILGE_PUMP_PASSPHRASE \
  ghcr.io/bogware/bilge-pump:0.6.2 backup --policy nightly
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

`deploy/docker/compose.yaml` starts bilge-pump, PostgreSQL and MinIO with
**dev-only** credentials:

```sh
docker compose -f deploy/docker/compose.yaml up --build
```

## Extending the image

```dockerfile
FROM ghcr.io/bogware/bilge-pump:0.6.2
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
  -t bilge-pump:dev .
```
