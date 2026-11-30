# syntax=docker/dockerfile:1.7

# ghcr.io/craterium/agent: the Craterium agent for nodes that run Docker servers only.
# The image has no Java, so it cannot run native servers; it starts every server
# as a container through the host's Docker socket. Run it like this (README, "Install"):
#
#   docker run -d --name craterium-agent --restart unless-stopped --network host \
#     -v /var/run/docker.sock:/var/run/docker.sock \
#     -v /var/lib/craterium-agent:/var/lib/craterium-agent \
#     -e CRATERIUM_AGENT_PANEL_URL=https://panel.example.com -e CRATERIUM_AGENT_TOKEN=crtn_... \
#     ghcr.io/craterium/agent:latest

ARG GO_VERSION=1.26

# ---- agent binary (cross-compiled on the build host, no qemu) ----
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine AS build
ARG VERSION=dev
ARG TARGETOS
ARG TARGETARCH
ARG TARGETVARIANT
ENV CGO_ENABLED=0 GOTOOLCHAIN=local GOFLAGS=-mod=readonly
WORKDIR /src
COPY go.mod go.sum ./
# git: when proxy.golang.org cannot serve a fresh panel commit yet, go falls
# back to fetching it from GitHub; go.sum pins its hash either way
RUN apk add --no-cache git
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    GOOS=${TARGETOS} GOARCH=${TARGETARCH} GOARM=${TARGETVARIANT#v} \
    go build -trimpath -buildvcs=false -ldflags="-s -w -buildid= -X main.version=${VERSION}" -o /out/craterium-agent ./cmd/craterium-agent

FROM gcr.io/distroless/static-debian12
LABEL org.opencontainers.image.title="craterium-agent" \
      org.opencontainers.image.description="Craterium agent for Docker servers only: no Java in the image, native servers need the binary install" \
      org.opencontainers.image.source="https://github.com/Craterium/Agent" \
      org.opencontainers.image.licenses="AGPL-3.0-only"
COPY --from=build /out/craterium-agent /craterium-agent
# license texts for this program and everything compiled into it
COPY LICENSE /licenses/LICENSE
COPY THIRD_PARTY_NOTICES.txt /licenses/THIRD_PARTY_NOTICES.txt
# Runs as root on purpose: it needs the Docker socket (which is root on the host
# anyway) and creates server folders that the server containers then own.
USER 0:0
# The data folder must be mounted at the same path as on the host: server
# containers mount their folders by host path. There is no config file in the
# image; the CRATERIUM_AGENT_* variables configure it (a missing config file is fine).
VOLUME ["/var/lib/craterium-agent"]
ENTRYPOINT ["/craterium-agent"]
