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
COPY cli/clientdist ./cli/clientdist
COPY cli/connectcommand ./cli/connectcommand
COPY cli/portalenrollment ./cli/portalenrollment
COPY cli/toolcli ./cli/toolcli
COPY server ./server

RUN --mount=type=cache,id=oss-gobuild,target=/root/.cache/go-build \
    go build -trimpath \
    -ldflags="-s -w -X github.com/felinics/memoh/v2/server/kernel/buildinfo.Version=${VERSION} -X github.com/felinics/memoh/v2/server/kernel/buildinfo.Commit=${COMMIT} -X github.com/felinics/memoh/v2/server/kernel/buildinfo.BuildTime=${BUILD_TIME}" \
    -o /out/memoh-oss ./server/cmd/memoh-oss && \
    mkdir -p /out/var/lib/memoh/avatars && \
    chmod 0750 /out/var/lib/memoh /out/var/lib/memoh/avatars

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

EXPOSE 18080 19090

USER 65532:65532

HEALTHCHECK --interval=30s --timeout=3s --start-period=15s --retries=3 CMD ["/usr/local/bin/memoh-oss", "-healthcheck"]

ENTRYPOINT ["/usr/local/bin/memoh-oss"]
