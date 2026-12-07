#!/usr/bin/env bash
# Builds the release files: one archive per OS and architecture, and
# checksums.txt. The shared release workflow runs this as its assets-command
# and sets the three variables below.
set -euo pipefail

: "${RELEASE_VERSION:?the version being released, for example 1.2.0}"
: "${RELEASE_TAG:?the tag of that version, for example v1.2.0}"
: "${RELEASE_ASSETS_DIR:?an empty directory to leave the release files in}"

assets_dir=$(cd "$RELEASE_ASSETS_DIR" && pwd)
cd "$(dirname "$0")/.."
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

archives=()
for target in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64; do
  os=${target%/*} arch=${target#*/}
  name="torrap_${RELEASE_VERSION}_${os}_${arch}"
  exe=torrap
  [ "$os" = windows ] && exe=torrap.exe
  mkdir "$work/$name"
  CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath \
    -ldflags "-s -w -X main.version=$RELEASE_VERSION" -o "$work/$name/$exe" ./cmd/torrap
  cp LICENSE README.md "$work/$name/"
  if [ "$os" = windows ]; then
    (cd "$work/$name" && zip -q -X "$assets_dir/$name.zip" "$exe" LICENSE README.md)
    archives+=("$name.zip")
  else
    tar -C "$work/$name" --owner=0 --group=0 --numeric-owner -czf "$assets_dir/$name.tar.gz" "$exe" LICENSE README.md
    archives+=("$name.tar.gz")
  fi
done

(cd "$assets_dir" && sha256sum "${archives[@]}" > checksums.txt)
scripts/check-checksums.sh --exact "$assets_dir" "${archives[@]}"
