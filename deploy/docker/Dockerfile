# syntax=docker/dockerfile:1.7
#
# bilge-pump container image: CLI + server (web console, API, scheduler).
#
#   docker build -t bilge-pump:dev -f deploy/docker/Dockerfile .
#   docker run --rm -p 8080:8080 -v bilge-pump-data:/data bilge-pump:dev            # server
#   docker run --rm -v bilge-pump-data:/data bilge-pump:dev backup --policy nightly  # one-shot
#
# No HEALTHCHECK is baked in: the same image runs one-shot CLI jobs and the
# long-running server. Orchestrators should probe /healthz (liveness) and
# /readyz (readiness) on the server port instead.
#
# rclone is not included to keep the image small. To use the rclone storage
# backend, extend the image:
#   FROM ghcr.io/bogware/bilge-pump:<version>
#   USER root
#   RUN apk add --no-cache rclone
#   USER 65532:65532

# Base images are pinned by digest; update the tag and digest together
# (docker buildx imagetools inspect <image>:<tag>).
FROM golang:1.26.12-alpine@sha256:d8fb4fff81351d1107e8cf6e1e542e556dcb78bb55e70631c65813e4a4e685dd AS build
WORKDIR /src
ENV CGO_ENABLED=0 GOFLAGS=-trimpath
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
ARG VERSION=dev
ARG COMMIT=unknown
ARG DATE=unknown
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    go build -ldflags "-s -w \
      -X github.com/bogware/bilge-pump/internal/version.Version=${VERSION} \
      -X github.com/bogware/bilge-pump/internal/version.Commit=${COMMIT} \
      -X github.com/bogware/bilge-pump/internal/version.Date=${DATE}" \
      -o /out/bilge-pump ./cmd/bilge-pump

FROM alpine:3.25@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc
ARG VERSION=dev
ARG COMMIT=unknown
ARG DATE=unknown
LABEL org.opencontainers.image.title="bilge-pump" \
      org.opencontainers.image.description="Backup and disaster recovery for GitHub, Azure DevOps and other VCS platforms" \
      org.opencontainers.image.source="https://github.com/bogware/bilge-pump" \
      org.opencontainers.image.url="https://github.com/bogware/bilge-pump" \
      org.opencontainers.image.documentation="https://github.com/bogware/bilge-pump/tree/main/docs" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.vendor="bogware" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${COMMIT}" \
      org.opencontainers.image.created="${DATE}"

# apk upgrade picks up security fixes published after the base image was built.
RUN apk upgrade --no-cache \
 && apk add --no-cache git git-lfs openssh-client ca-certificates tzdata \
 && git lfs install --system --skip-repo \
 && addgroup -g 65532 -S bilge-pump \
 && adduser -u 65532 -S -G bilge-pump -h /home/bilge-pump -s /sbin/nologin bilge-pump \
 && mkdir -p /data /etc/bilge-pump \
 && chown 65532:65532 /data

COPY --from=build /out/bilge-pump /usr/local/bin/bilge-pump

ENV BILGE_PUMP_CACHE_DIR=/data \
    HOME=/home/bilge-pump
# /tmp too: AWS Fargate mounts volumes owned by root unless the image declares
# them, and then uses the ownership they have here.
VOLUME ["/data", "/tmp"]
WORKDIR /data
EXPOSE 8080
USER 65532:65532
ENTRYPOINT ["bilge-pump"]
CMD ["server"]
