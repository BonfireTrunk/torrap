# syntax=docker/dockerfile:1

# The torrap binary comes from one of two stages, chosen with BINARY:
#   source    (default) builds it from this checkout.
#   released  copies it from an unpacked release archive at
#             linux_<arch>/torrap in the build context. The release workflow
#             uses this, so the image runs the bytes that were released.
ARG BINARY=source

# The source stage runs natively on the build host and cross-compiles, so
# multi-arch builds (docker buildx --platform ...) need no QEMU emulation.
FROM --platform=$BUILDPLATFORM golang:1.27 AS source
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
ARG VERSION=dev
ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/torrap ./cmd/torrap

FROM scratch AS released
ARG TARGETARCH
COPY linux_${TARGETARCH}/torrap /out/torrap

FROM ${BINARY} AS binary

FROM scratch
LABEL org.opencontainers.image.source="https://github.com/BonfireTrunk/torrap" \
      org.opencontainers.image.licenses="AGPL-3.0-or-later"
COPY --from=binary /out/torrap /torrap
EXPOSE 8080
USER 65532:65532
ENTRYPOINT ["/torrap"]
CMD ["-addr", ":8080"]
