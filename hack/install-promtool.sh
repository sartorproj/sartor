#!/usr/bin/env bash
# Downloads promtool to $1, which gets the version as a suffix and a symlink
# without it. Some tests evaluate PromQL with it.
set -euo pipefail

target=$1
version=3.17.0

case "$(uname -s)-$(uname -m)" in
  Linux-x86_64)
    platform=linux-amd64
    sha=9a73a05033c76ccec9dba2285eabdd897d347186908fa79417356f915fdb9427 ;;
  Linux-aarch64 | Linux-arm64)
    platform=linux-arm64
    sha=149efa3659ecb9b656f49ed1c3f6527e5d069730a0f7f54e072afa8f2377ae04 ;;
  Darwin-x86_64)
    platform=darwin-amd64
    sha=4828ff9547ed628178fb21aa53f7325669cb131eeca77fda502e38b806578948 ;;
  Darwin-arm64)
    platform=darwin-arm64
    sha=9b104a44c145964e774e03a846a81a7021afc2647410a8d486119ca72e8523df ;;
  *)
    echo "No promtool for $(uname -s) $(uname -m)" >&2
    exit 1 ;;
esac

if [ ! -x "${target}-${version}" ]; then
  tmp=$(mktemp -d)
  trap 'rm -rf "$tmp"' EXIT
  name="prometheus-${version}.${platform}"
  echo "Downloading promtool ${version} (${platform})"
  curl -fsSL --retry 3 -o "$tmp/$name.tar.gz" "https://github.com/prometheus/prometheus/releases/download/v${version}/${name}.tar.gz"
  if command -v sha256sum >/dev/null; then
    echo "${sha}  $tmp/$name.tar.gz" | sha256sum -c - >/dev/null
  else
    echo "${sha}  $tmp/$name.tar.gz" | shasum -a 256 -c - >/dev/null
  fi
  tar -xzf "$tmp/$name.tar.gz" -C "$tmp" --strip-components=1 "$name/promtool"
  mv "$tmp/promtool" "${target}-${version}"
fi
ln -sf "$(basename "$target")-${version}" "$target"
