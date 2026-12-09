#!/bin/sh
# Installs gcp-local, and aws-local or github-local on request, from the
# latest GitHub release into a directory already on PATH, so the command
# works as soon as this finishes.
#
#   curl -fsSL https://raw.githubusercontent.com/6cclab/gcp-local/main/install.sh | sh
#   curl -fsSL https://raw.githubusercontent.com/6cclab/gcp-local/main/install.sh | sh -s -- --with aws,github
#
# Options:
#   --with aws,github   also install aws-local and github-local
#   --only aws          install only these (gcp, aws, github)
#   --version v0.1.0    a release other than the latest
#   --dir DIR           install into DIR instead of picking one on PATH
#
# GCP_LOCAL_DOWNLOAD_URL replaces the release URL (a mirror, or a local
# directory as file:///path for testing this script).
set -eu

repo=https://github.com/6cclab/gcp-local

say() { printf '%s\n' "$*"; }
fail() { printf 'install.sh: %s\n' "$*" >&2; exit 1; }

# command_for maps a --with name to its command: aws, aws-local -> aws-local.
command_for() {
  case $1 in
    gcp | gcp-local) echo gcp-local ;;
    aws | aws-local) echo aws-local ;;
    github | github-local) echo github-local ;;
    *) fail "unknown name \"$1\" (use gcp, aws or github)" ;;
  esac
}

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

# pick_dir chooses where to install: where the command already is (so an
# upgrade replaces it), else the first of the usual places that's on PATH
# and writable, else /usr/local/bin with sudo.
pick_dir() {
  existing=$(command -v "$1" 2>/dev/null || true)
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
  commands=gcp-local
  version=latest
  dir=
  while [ $# -gt 0 ]; do
    case $1 in
      --with) [ $# -ge 2 ] || fail "--with needs a list, like --with aws,github"
        for n in $(echo "$2" | tr ',' ' '); do commands="$commands $(command_for "$n")"; done
        shift 2 ;;
      --only) [ $# -ge 2 ] || fail "--only needs a list, like --only aws"
        commands=
        for n in $(echo "$2" | tr ',' ' '); do commands="$commands $(command_for "$n")"; done
        shift 2 ;;
      --version) [ $# -ge 2 ] || fail "--version needs a release, like --version v0.1.0"
        version=$2; shift 2 ;;
      --dir) [ $# -ge 2 ] || fail "--dir needs a directory"
        dir=$2; shift 2 ;;
      -h | --help) say "Options: --with aws,github  --only aws  --version v0.1.0  --dir DIR (see $repo#install)"; exit 0 ;;
      *) fail "unknown option $1 (see $repo#install)" ;;
    esac
  done
  # Each command once, in the order given.
  # shellcheck disable=SC2086 # split the list into lines
  commands=$(printf '%s\n' $commands | awk 'NF && !seen[$0]++' | tr '\n' ' ')
  [ -n "$commands" ] || fail "nothing to install"
  first=$(echo "$commands" | cut -d' ' -f1)

  platform
  if [ "$version" = latest ]; then
    base=${GCP_LOCAL_DOWNLOAD_URL:-$repo/releases/latest/download}
  else
    base=${GCP_LOCAL_DOWNLOAD_URL:-$repo/releases/download/$version}
  fi
  [ -n "$dir" ] || dir=$(pick_dir "$first")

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
  curl -fsSL "$base/checksums.txt" -o "$tmp/checksums.txt" ||
    fail "couldn't download $base/checksums.txt"

  # Download and check every archive before installing any, so a bad one
  # leaves nothing half done.
  for cmd in $commands; do
    file=${cmd}_${os}_${arch}.tar.gz
    curl -fSL --progress-bar "$base/$file" -o "$tmp/$file" || fail "couldn't download $base/$file"
    want=$(awk -v f="$file" '$2 == f { print $1 }' "$tmp/checksums.txt")
    [ -n "$want" ] || fail "$file isn't in the release's checksums.txt"
    [ "$(sha256 "$tmp/$file")" = "$want" ] || fail "$file doesn't match its checksum; nothing was installed"
    mkdir "$tmp/$cmd"
    tar -xzf "$tmp/$file" -C "$tmp/$cmd"
  done
  if [ -n "$sudo" ] && [ ! -d "$dir" ]; then sudo mkdir -p "$dir"; fi
  for cmd in $commands; do
    $sudo install -m 755 "$tmp/$cmd/$cmd" "$dir/$cmd"
    say "Installed $("$dir/$cmd" --version) in $dir"
  done

  # Check the shell finds what was installed, not an older copy elsewhere.
  for cmd in $commands; do
    found=$(command -v "$cmd" 2>/dev/null || true)
    if [ -z "$found" ]; then
      say ""
      say "$dir isn't on your PATH, so the shell won't find $cmd. Add it:"
      say "  echo 'export PATH=\"$dir:\$PATH\"' >> ~/.$(basename "${SHELL:-sh}")rc"
      break
    elif [ "$found" != "$dir/$cmd" ]; then
      say ""
      say "Your shell runs $found, not the $cmd just installed in $dir."
      say "Remove $found, or put $dir earlier on your PATH."
    fi
  done

  say ""
  say "Start it with: $first start"
  if ! command -v docker >/dev/null 2>&1; then
    case " $commands " in
      *" github-local "*) say "Docker isn't installed. github-local needs it to run jobs, and some gcp-local and aws-local services need it too." ;;
      *) say "Docker isn't installed. Most services work without it; the ones that run in containers need it." ;;
    esac
  fi
}

main "$@"
