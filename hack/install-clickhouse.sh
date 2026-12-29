#!/usr/bin/env bash
# Downloads the ClickHouse binary the tests in internal/metrics/clickhouse run
# against to $1, which gets the version as a suffix and a symlink without it.
set -euo pipefail

target=$1
version=26.8.79.8
tag="v${version}-lts"

case "$(uname -s)-$(uname -m)" in
  Linux-x86_64)
    asset="clickhouse-common-static-${version}-amd64.tgz"
    sha=5b6d65dfbf5d26213d662f205569ec4523cf7fff8ddf30d36d6c99913960bc1c ;;
  Linux-aarch64 | Linux-arm64)
    asset="clickhouse-common-static-${version}-arm64.tgz"
    sha=7c96859c820f697ee5980cfc860d65fd000e72443b5073416a18ddd505124071 ;;
  Darwin-x86_64)
    asset=clickhouse-macos
    sha=e6ab9c5fe40f0f491bfaf857e5ea147807bb3a87a90941ace071751364b7c474 ;;
  Darwin-arm64)
    asset=clickhouse-macos-aarch64
    sha=e8ce08597ec8c31c1e28345ca63705380a2c3929ac459b8af987e2d0673c9307 ;;
  *)
    echo "No ClickHouse binary for $(uname -s) $(uname -m)" >&2
    exit 1 ;;
esac

if [ ! -x "${target}-${version}" ]; then
  tmp=$(mktemp -d)
  trap 'rm -rf "$tmp"' EXIT
  echo "Downloading ClickHouse ${version} (${asset})"
  curl -fsSL --retry 3 -o "$tmp/$asset" "https://github.com/ClickHouse/ClickHouse/releases/download/${tag}/${asset}"
  if command -v sha256sum >/dev/null; then
    echo "${sha}  $tmp/$asset" | sha256sum -c - >/dev/null
  else
    echo "${sha}  $tmp/$asset" | shasum -a 256 -c - >/dev/null
  fi
  if [[ $asset == *.tgz ]]; then
    tar -xzf "$tmp/$asset" -C "$tmp" --strip-components=3 "clickhouse-common-static-${version}/usr/bin/clickhouse"
  else
    mv "$tmp/$asset" "$tmp/clickhouse"
  fi
  chmod +x "$tmp/clickhouse"
  mv "$tmp/clickhouse" "${target}-${version}"
fi
ln -sf "$(basename "$target")-${version}" "$target"
