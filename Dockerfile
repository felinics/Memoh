# syntax=docker/dockerfile:1.7

FROM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS builder

ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_TIME=unknown

WORKDIR /src

ENV CGO_ENABLED=0 \
    GOWORK=off

COPY go.mod go.sum ./
RUN go mod download

COPY api/gen ./api/gen
COPY cli/agentcli ./cli/agentcli
COPY cli/clikit ./cli/clikit
COPY cli/toolcli ./cli/toolcli
COPY server ./server

RUN --mount=type=cache,id=oss-gobuild,target=/root/.cache/go-build \
    go build -trimpath \
    -ldflags="-s -w -X github.com/felinics/memoh/v2/server/kernel/buildinfo.Version=${VERSION} -X github.com/felinics/memoh/v2/server/kernel/buildinfo.Commit=${COMMIT} -X github.com/felinics/memoh/v2/server/kernel/buildinfo.BuildTime=${BUILD_TIME}" \
    -o /out/memoh-oss ./server/cmd/memoh-oss && \
    mkdir -p /out/var/lib/memoh/avatars && \
    chmod 0750 /out/var/lib/memoh /out/var/lib/memoh/avatars

FROM builder AS cli-builder

ARG VERSION=dev

COPY cli ./cli
COPY daemon ./daemon

RUN --mount=type=cache,id=oss-gobuild,target=/root/.cache/go-build \
    set -eu; \
    mkdir -p /out/cli-assets /tmp/cli-stage; \
    for target in linux-amd64 linux-arm64 darwin-amd64 darwin-arm64 windows-amd64 windows-arm64; do \
      os="${target%-*}"; \
      arch="${target#*-}"; \
      ext=""; \
      if [ "${os}" = "windows" ]; then ext=".exe"; fi; \
      rm -rf /tmp/cli-stage/*; \
      GOOS="${os}" GOARCH="${arch}" go build -trimpath \
        -ldflags="-s -w -X main.version=${VERSION}" \
        -o "/tmp/cli-stage/memoh${ext}" ./cli/memoh; \
      tar -C /tmp/cli-stage -czf "/out/cli-assets/memoh-${target}.tar.gz" "memoh${ext}"; \
    done; \
    rm -rf /tmp/cli-stage

WORKDIR /out/cli-assets
RUN sha256sum memoh-*.tar.gz > SHA256SUMS.txt && chmod 0644 /out/cli-assets/*

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5 AS runtime

ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_TIME=unknown

LABEL org.opencontainers.image.title="memoh-oss" \
      org.opencontainers.image.description="Memoh open-source all-in-one server and background worker" \
      org.opencontainers.image.source="https://github.com/felinics/memoh" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${COMMIT}" \
      org.opencontainers.image.created="${BUILD_TIME}"

COPY --from=builder /out/memoh-oss /usr/local/bin/memoh-oss
COPY --from=builder --chown=65532:65532 /out/var/lib/memoh /var/lib/memoh
COPY --from=cli-builder /out/cli-assets /usr/share/memoh/cli-assets

EXPOSE 18080 19090

USER 65532:65532

HEALTHCHECK --interval=30s --timeout=3s --start-period=15s --retries=3 CMD ["/usr/local/bin/memoh-oss", "-healthcheck"]

ENTRYPOINT ["/usr/local/bin/memoh-oss"]
