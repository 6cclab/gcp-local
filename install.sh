#!/bin/sh
# Installs stackyard from the latest GitHub release into a directory already
# on PATH, so the command works as soon as this finishes.
#
#   curl -fsSL https://raw.githubusercontent.com/6cclab/stackyard/main/install.sh | sh
#
# Options:
#   --version v0.2.0    a release other than the latest
#   --dir DIR           install into DIR instead of picking one on PATH
#
# STACKYARD_DOWNLOAD_URL replaces the release URL (a mirror, or a local
# directory as file:///path for testing this script).
set -eu

repo=https://github.com/6cclab/stackyard

say() { printf '%s\n' "$*"; }
fail() { printf 'install.sh: %s\n' "$*" >&2; exit 1; }

platform() {
  case $(uname -s) in
    Darwin) os=darwin ;;
    Linux) os=linux ;;
    *) fail "no build for $(uname -s); build from source: $repo#install" ;;
  esac
  case $(uname -m) in
    arm64 | aarch64) arch=arm64 ;;
    x86_64 | amd64) arch=amd64 ;;
    *) fail "no build for $(uname -m); build from source: $repo#install" ;;
  esac
  # A shell under Rosetta reports x86_64 on an Apple silicon Mac.
  if [ "$os" = darwin ] && [ "$arch" = amd64 ] && [ "$(sysctl -n hw.optional.arm64 2>/dev/null)" = 1 ]; then
    arch=arm64
  fi
}

on_path() {
  case ":$PATH:" in *":$1:"*) return 0 ;; esac
  return 1
}

# pick_dir chooses where to install: where stackyard already is (so an
# upgrade replaces it), else the first of the usual places that's on PATH
# and writable, else /usr/local/bin with sudo.
pick_dir() {
  existing=$(command -v stackyard 2>/dev/null || true)
  # A symlink is a package manager's (Homebrew's); leave it to that.
  if [ -n "$existing" ] && [ ! -L "$existing" ] && [ -w "$(dirname "$existing")" ]; then
    dirname "$existing"
    return
  fi
  for d in "$HOME/.local/bin" /opt/homebrew/bin /usr/local/bin "$HOME/bin"; do
    if on_path "$d" && [ -d "$d" ] && [ -w "$d" ]; then
      echo "$d"
      return
    fi
  done
  echo /usr/local/bin
}

sha256() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | cut -d' ' -f1
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | cut -d' ' -f1
  else
    fail "can't check the download: neither sha256sum nor shasum is installed"
  fi
}

main() {
  version=latest
  dir=
  while [ $# -gt 0 ]; do
    case $1 in
      --version) [ $# -ge 2 ] || fail "--version needs a release, like --version v0.2.0"
        version=$2; shift 2 ;;
      --dir) [ $# -ge 2 ] || fail "--dir needs a directory"
        dir=$2; shift 2 ;;
      --with | --only) fail "$1 is gone: stackyard includes AWS and GitHub Actions. After installing, turn them on with: stackyard config clouds gcp,aws,github" ;;
      -h | --help) say "Options: --version v0.2.0  --dir DIR (see $repo#install)"; exit 0 ;;
      *) fail "unknown option $1 (see $repo#install)" ;;
    esac
  done

  platform
  if [ "$version" = latest ]; then
    base=${STACKYARD_DOWNLOAD_URL:-$repo/releases/latest/download}
  else
    base=${STACKYARD_DOWNLOAD_URL:-$repo/releases/download/$version}
  fi
  [ -n "$dir" ] || dir=$(pick_dir)

  sudo=
  if [ ! -d "$dir" ]; then
    mkdir -p "$dir" 2>/dev/null || sudo=sudo
  fi
  if [ -z "$sudo" ] && [ ! -w "$dir" ]; then sudo=sudo; fi
  if [ -n "$sudo" ]; then
    command -v sudo >/dev/null 2>&1 || fail "$dir isn't writable; rerun with --dir and a directory you own"
    say "Installing into $dir needs sudo."
  fi

  tmp=$(mktemp -d)
  trap 'rm -rf "$tmp"' EXIT
  file=stackyard_${os}_${arch}.tar.gz
  curl -fsSL "$base/checksums.txt" -o "$tmp/checksums.txt" ||
    fail "couldn't download $base/checksums.txt"
  curl -fSL --progress-bar "$base/$file" -o "$tmp/$file" || fail "couldn't download $base/$file"
  want=$(awk -v f="$file" '$2 == f { print $1 }' "$tmp/checksums.txt")
  [ -n "$want" ] || fail "$file isn't in the release's checksums.txt"
  [ "$(sha256 "$tmp/$file")" = "$want" ] || fail "$file doesn't match its checksum; nothing was installed"
  tar -xzf "$tmp/$file" -C "$tmp"

  if [ -n "$sudo" ] && [ ! -d "$dir" ]; then sudo mkdir -p "$dir"; fi
  $sudo install -m 755 "$tmp/stackyard" "$dir/stackyard"
  say "Installed $("$dir/stackyard" --version) in $dir"

  # Check the shell finds what was installed, not an older copy elsewhere.
  found=$(command -v stackyard 2>/dev/null || true)
  if [ -z "$found" ]; then
    say ""
    say "$dir isn't on your PATH, so the shell won't find stackyard. Add it:"
    say "  echo 'export PATH=\"$dir:\$PATH\"' >> ~/.$(basename "${SHELL:-sh}")rc"
  elif [ "$found" != "$dir/stackyard" ]; then
    say ""
    say "Your shell runs $found, not the stackyard just installed in $dir."
    say "Remove $found, or put $dir earlier on your PATH."
  fi

  # v0.1.0 installed three commands; stackyard replaces them.
  old=
  for cmd in gcp-local aws-local github-local; do
    p=$(command -v "$cmd" 2>/dev/null || true)
    [ -n "$p" ] && old="$old $p"
  done
  if [ -n "$old" ]; then
    say ""
    say "stackyard replaces gcp-local, aws-local and github-local (stackyard gcp start, and so on)."
    say "You can remove the old ones:$old"
  fi

  say ""
  say "Start it with: stackyard start"
  say "That starts Google Cloud's services. For AWS or GitHub Actions too: stackyard config clouds gcp,aws,github"
  if ! command -v docker >/dev/null 2>&1; then
    say "Docker isn't installed. Most services work without it; the ones that run in containers, and GitHub Actions jobs, need it."
  fi
}

main "$@"
