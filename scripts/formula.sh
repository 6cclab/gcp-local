#!/bin/sh
# Prints the Homebrew formula for one command of a release, from that
# release's checksums.txt. The release workflow writes one per command into
# the 6cclab/homebrew-tap repository, for `brew install 6cclab/tap/gcp-local`.
#
#   scripts/formula.sh gcp-local v0.1.0 dist/checksums.txt > Formula/gcp-local.rb
set -eu

cmd=${1:?usage: scripts/formula.sh COMMAND VERSION CHECKSUMS}
version=${2:?usage: scripts/formula.sh COMMAND VERSION CHECKSUMS}
sums=${3:?usage: scripts/formula.sh COMMAND VERSION CHECKSUMS}

case $cmd in
  gcp-local) desc="Google Cloud services on your machine, for development and tests" ;;
  aws-local) desc="AWS services on your machine, for development and tests" ;;
  github-local) desc="Run a repository's GitHub Actions workflows on your machine" ;;
  *) echo "unknown command: $cmd" >&2; exit 1 ;;
esac

# Homebrew class name: gcp-local -> GcpLocal.
class=$(printf '%s' "$cmd" | awk -F- '{ for (i = 1; i <= NF; i++) printf "%s%s", toupper(substr($i, 1, 1)), substr($i, 2) }')
base="https://github.com/6cclab/gcp-local/releases/download/$version"

sha() {
  s=$(awk -v f="${cmd}_$1.tar.gz" '$2 == f { print $1 }' "$sums")
  [ -n "$s" ] || { echo "no checksum for ${cmd}_$1.tar.gz in $sums" >&2; exit 1; }
  printf '%s' "$s"
}

cat <<RUBY
# Written by the release workflow of 6cclab/gcp-local; edits here are overwritten.
class $class < Formula
  desc "$desc"
  homepage "https://github.com/6cclab/gcp-local"
  version "${version#v}"

  on_macos do
    on_arm do
      url "$base/${cmd}_darwin_arm64.tar.gz"
      sha256 "$(sha darwin_arm64)"
    end
    on_intel do
      url "$base/${cmd}_darwin_amd64.tar.gz"
      sha256 "$(sha darwin_amd64)"
    end
  end

  on_linux do
    on_arm do
      url "$base/${cmd}_linux_arm64.tar.gz"
      sha256 "$(sha linux_arm64)"
    end
    on_intel do
      url "$base/${cmd}_linux_amd64.tar.gz"
      sha256 "$(sha linux_amd64)"
    end
  end

  def install
    bin.install "$cmd"
  end

  test do
    assert_match version.to_s, shell_output("#{bin}/$cmd --version")
  end
end
RUBY
