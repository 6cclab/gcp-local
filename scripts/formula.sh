#!/bin/sh
# Prints the Homebrew formula for a release, from its checksums.txt. The
# release workflow writes it to the 6cclab/homebrew-tap repository, for
# `brew install 6cclab/tap/stackyard`.
#
#   scripts/formula.sh v0.2.0 dist/checksums.txt > Formula/stackyard.rb
set -eu

version=${1:?usage: scripts/formula.sh VERSION CHECKSUMS}
sums=${2:?usage: scripts/formula.sh VERSION CHECKSUMS}
base="https://github.com/6cclab/stackyard/releases/download/$version"

sha() {
  s=$(awk -v f="stackyard_$1.tar.gz" '$2 == f { print $1 }' "$sums")
  [ -n "$s" ] || { echo "no checksum for stackyard_$1.tar.gz in $sums" >&2; exit 1; }
  printf '%s' "$s"
}

cat <<RUBY
# Written by the release workflow of 6cclab/stackyard; edits here are overwritten.
class Stackyard < Formula
  desc "Google Cloud, AWS and GitHub Actions on your machine, for development and tests"
  homepage "https://github.com/6cclab/stackyard"
  version "${version#v}"

  on_macos do
    on_arm do
      url "$base/stackyard_darwin_arm64.tar.gz"
      sha256 "$(sha darwin_arm64)"
    end
    on_intel do
      url "$base/stackyard_darwin_amd64.tar.gz"
      sha256 "$(sha darwin_amd64)"
    end
  end

  on_linux do
    on_arm do
      url "$base/stackyard_linux_arm64.tar.gz"
      sha256 "$(sha linux_arm64)"
    end
    on_intel do
      url "$base/stackyard_linux_amd64.tar.gz"
      sha256 "$(sha linux_amd64)"
    end
  end

  def install
    bin.install "stackyard"
  end

  test do
    assert_match version.to_s, shell_output("#{bin}/stackyard --version")
  end
end
RUBY
