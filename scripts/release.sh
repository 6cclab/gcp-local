#!/bin/sh
# Builds the release archives: gcp-local, aws-local and github-local for
# macOS and Linux on arm64 and amd64, one tar.gz each, and checksums.txt.
# The names carry no version, so the latest release's assets have stable
# URLs (releases/latest/download/gcp-local_darwin_arm64.tar.gz) for
# install.sh.
#
#   scripts/release.sh v0.1.0 dist
set -eu

version=${1:?usage: scripts/release.sh VERSION OUTDIR}
out=${2:?usage: scripts/release.sh VERSION OUTDIR}
mkdir -p "$out"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

for cmd in gcp-local aws-local github-local; do
  for os in darwin linux; do
    for arch in arm64 amd64; do
      name=${cmd}_${os}_${arch}
      mkdir -p "$work/$name"
      CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath \
        -ldflags "-s -w -X gcp-local/pkg/local.Version=$version" \
        -o "$work/$name/$cmd" "./cmd/$cmd"
      tar -czf "$out/$name.tar.gz" -C "$work/$name" .
      echo "built $name"
    done
  done
done

if command -v sha256sum >/dev/null; then sum=sha256sum; else sum="shasum -a 256"; fi
(cd "$out" && $sum -- *.tar.gz > checksums.txt)
