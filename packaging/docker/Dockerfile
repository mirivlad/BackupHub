# syntax=docker/dockerfile:1
ARG NODE_IMAGE=node:22-bookworm-slim
ARG GO_IMAGE=golang:1.27-bookworm
ARG RUNTIME_IMAGE=debian:trixie-slim

FROM ${NODE_IMAGE} AS web
WORKDIR /src/web
COPY web/package.json web/package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY web/ ./
ARG VITE_BUILD_COMMIT=dev
ENV VITE_BUILD_COMMIT=${VITE_BUILD_COMMIT}
RUN npm run check && npm run build

FROM ${GO_IMAGE} AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
ARG BUILD_COMMIT=
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath \
    -ldflags="-s -w -X github.com/mirivlad/BackupHub/internal/httpapi.BuildCommitOverride=${BUILD_COMMIT}" \
    -o /out/backuphub ./cmd/backuphub

FROM ${RUNTIME_IMAGE}
ARG VERSION=0.9.2
ARG BUILD_COMMIT=
ARG VITE_BUILD_COMMIT=dev
LABEL org.opencontainers.image.title="BackupHub" \
      org.opencontainers.image.description="Self-hosted backup, version history and restoration system" \
      org.opencontainers.image.source="https://github.com/mirivlad/BackupHub" \
      org.opencontainers.image.url="https://github.com/mirivlad/BackupHub" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${BUILD_COMMIT}"
RUN apt-get update && apt-get install -y --no-install-recommends \
      adduser ca-certificates curl openssl passwd restic postgresql-client \
      cifs-utils sshfs putty-tools smbclient \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd --gid 1000 backuphub \
    && useradd --uid 1000 --gid 1000 --home-dir /var/lib/backuphub --no-create-home --shell /usr/sbin/nologin backuphub \
    && install -d -o backuphub -g backuphub -m 0700 /var/lib/backuphub /var/cache/backuphub /etc/backuphub
COPY --from=build /out/backuphub /usr/bin/backuphub
COPY --from=web /src/web/dist/ /usr/share/backuphub/web/
COPY packaging/docker/entrypoint.sh /usr/local/bin/backuphub-entrypoint
RUN chmod 0755 /usr/local/bin/backuphub-entrypoint \
    && chown -R root:root /usr/bin/backuphub /usr/share/backuphub
USER backuphub
ENV BACKUPHUB_DATA_DIR=/var/lib/backuphub \
    BACKUPHUB_LISTEN=0.0.0.0:8443
VOLUME ["/var/lib/backuphub"]
EXPOSE 8443
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s --retries=3 \
  CMD curl -fsSk https://127.0.0.1:8443/api/v1/health >/dev/null || exit 1
ENTRYPOINT ["/usr/local/bin/backuphub-entrypoint"]
