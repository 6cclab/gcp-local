#!/bin/sh
# Builds the release archives: stackyard for macOS and Linux on arm64 and
# amd64, one tar.gz each, and checksums.txt. The names carry no version, so
# the latest release's assets have stable URLs
# (releases/latest/download/stackyard_darwin_arm64.tar.gz) for install.sh.
#
#   scripts/release.sh v0.2.0 dist
set -eu

version=${1:?usage: scripts/release.sh VERSION OUTDIR}
out=${2:?usage: scripts/release.sh VERSION OUTDIR}
mkdir -p "$out"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

for os in darwin linux; do
  for arch in arm64 amd64; do
    name=stackyard_${os}_${arch}
    mkdir -p "$work/$name"
    CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath \
      -ldflags "-s -w -X github.com/6cclab/stackyard/pkg/local.stamped=$version" \
      -o "$work/$name/stackyard" ./cmd/stackyard
    tar -czf "$out/$name.tar.gz" -C "$work/$name" .
    echo "built $name"
  done
done

if command -v sha256sum >/dev/null; then sum=sha256sum; else sum="shasum -a 256"; fi
(cd "$out" && $sum -- *.tar.gz > checksums.txt)
