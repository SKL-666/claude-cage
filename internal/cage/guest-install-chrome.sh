#!/usr/bin/env bash
# On-demand installer for official Linux Google Chrome (ARM64 / AMD64) inside
# the guest VM for `claude --chrome` / `/chrome` browser automation.
set -euo pipefail

arch="$(dpkg --print-architecture)"
case "$arch" in
  arm64) url="https://dl.google.com/linux/direct/google-chrome-stable_current_arm64.deb" ;;
  amd64) url="https://dl.google.com/linux/direct/google-chrome-stable_current_amd64.deb" ;;
  *)
    echo "Unsupported architecture for google-chrome-stable: $arch" >&2
    exit 1
    ;;
esac

if [ "${1:-}" = "--print-url" ]; then
  printf '%s\n' "$url"
  exit 0
fi

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
deb="$tmp/google-chrome-stable_${arch}.deb"
echo "Downloading official google-chrome-stable (${arch})..."
curl --proto '=https' --proto-redir '=https' --tlsv1.2 -fsSL --connect-timeout 20 "$url" -o "$deb"
sudo env DEBIAN_FRONTEND=noninteractive apt-get update
sudo env DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends "$deb"
google-chrome-stable --version
