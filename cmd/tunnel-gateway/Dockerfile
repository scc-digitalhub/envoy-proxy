# Tunnel gateway image. Build from the repository root:
#
#   docker build -f cmd/tunnel-gateway/Dockerfile -t ghcr.io/scc-digitalhub/tunnel-gateway:latest .
#
# (`make image` does this.) A static binary on distroless, running as a
# non-root user. Base images are pinned by digest, like the Envoy image; the
# build stage runs on the build machine's platform and cross-compiles, so one
# build produces linux/amd64 and linux/arm64 with buildx.

FROM --platform=$BUILDPLATFORM golang:1.26.8-alpine@sha256:8ac98ca534ac3f51e1f420a1dd2c15e74c75cfa0f23f3ad27eb5d7236c349a0c AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY internal/ internal/
COPY cmd/tunnel-gateway/ cmd/tunnel-gateway/
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/tunnel-gateway ./cmd/tunnel-gateway

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /out/tunnel-gateway /tunnel-gateway
USER 65532:65532
ENTRYPOINT ["/tunnel-gateway"]
