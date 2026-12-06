# syntax=docker/dockerfile:1

# goi image: a static Go binary on distroless, running as the non-root
# user 65532 with its data (goi.db) in the /data volume. Configure it with
# environment variables (TCP_PORT, QUIC_PORT, MCP_PORT, MCP_ADMIN,
# TLS_CERT/TLS_KEY, LOG_FORMAT, ...); "goi docs config" lists them all.
# HOST=0.0.0.0 makes every listener reachable from outside the container.
# goi has no authentication yet, so publish the ports only on a trusted
# network.
#
# Build:   docker build --build-arg VERSION=v0.1.0 -t goi .
# Run:     docker run -d -p 4554:4554/tcp -p 4554:4554/udp -p 4555:4555 -v goi-data:/data goi
# Release: .github/workflows/docker.yml builds and smoke-tests the image,
#          and on v* tags publishes hovhannespalyan/goi to Docker Hub
#          (linux/amd64, linux/arm64); DOCKERHUB.md is the Hub overview.

# The build stage runs on the builder's own platform and cross-compiles
# for TARGETOS/TARGETARCH (CGO_ENABLED=0; the SQLite driver is pure Go), so
# multi-arch builds need no emulation. Base images are pinned by digest;
# the comments name the tags.

# golang:1.27 (Go 1.27.4), multi-arch index digest. go.mod sets the minimum, Go 1.27.0.
FROM --platform=$BUILDPLATFORM golang:1.27@sha256:6c84d962396dfb090cedb41e7ec9e9f979888641bb159a317a2bcb11c4f99bd5 AS build
ARG TARGETOS
ARG TARGETARCH
# Without --build-arg VERSION the binary reports the R-37 fallback.
ARG VERSION=v0.0.0-dev
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X github.com/hop-/goi/internal/cmd.Version=${VERSION}" -o /out/goi . \
 && mkdir -p /out/data

# gcr.io/distroless/static-debian12:nonroot, multi-arch index digest
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /out/goi /usr/local/bin/goi
COPY --from=build --chown=65532:65532 /out/data /data
# No flags in CMD: flags override environment variables, so the image is
# configured through the environment. Arguments after the image name are
# passed to goi (e.g. "version --json"); with none, goi runs the server.
ENV HOST=0.0.0.0 ROOT_DIR=/data
# 4554/tcp: TCP and TLS clients; 4554/udp: QUIC; 4555/tcp: MCP HTTP and /healthz.
EXPOSE 4554/tcp 4554/udp 4555/tcp
VOLUME ["/data"]
USER 65532:65532
# Probes http://127.0.0.1:$MCP_PORT/healthz (https with TLS_CERT and
# TLS_KEY); exits 0 without probing when MCP_HTTP=false.
HEALTHCHECK --interval=10s --timeout=5s --start-period=10s --retries=3 \
  CMD ["/usr/local/bin/goi", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/goi"]
