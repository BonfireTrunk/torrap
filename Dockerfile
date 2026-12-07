# syntax=docker/dockerfile:1
# The build stage runs natively on the build host and cross-compiles, so
# multi-arch builds (docker buildx --platform ...) need no QEMU emulation.
FROM --platform=$BUILDPLATFORM golang:1.27 AS build
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
ARG VERSION=dev
ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/torrap ./cmd/torrap

FROM scratch
COPY --from=build /out/torrap /torrap
EXPOSE 8080
USER 65532:65532
ENTRYPOINT ["/torrap"]
CMD ["-addr", ":8080"]
