#!/usr/bin/env bash
# Downloads kind, kubectl and helm for Linux to the directory $1. The test
# environment uses only these, whatever else is installed.
set -euo pipefail

dir=$1
# shellcheck source=test/integration-env/versions.env
source "$(dirname "$0")/versions.env"

# The checksums of the pinned versions. newest.sh doesn't change kind, kubectl or helm.
case "$(uname -m)" in
  x86_64)
    arch=amd64
    kind=aee6151561422756b764a4ae28e7f44cda5af5a9eead3cc9985112b1de8d8e0d
    kubectl=6129359f4e1f3848a5572ccb0b26cf28b8ca08cef38c95a765b2f64a2c961a2f
    helm=ceb5ab7ba9f8e973a79c23fe68b5932dbf4f943cb2de0679aaf54e68794a9ffd ;;
  aarch64 | arm64)
    arch=arm64
    kind=20022bee6cfcd5086cb7234d218e3454e6090022f2a8f55d1fa7fcf42c3867a2
    kubectl=922df28df248cc00a9e025f947704f1d1482de64ece54cfe57e61f19eaf1eef3
    helm=1206981b10ab2ec836a94c9b9041712baf465d58bf89841d57366d4e04c80e7d ;;
  *)
    echo "No tools for $(uname -m)" >&2
    exit 1 ;;
esac

fetch() { # url checksum file
  curl -fsSL --retry 3 -o "$3" "$1"
  echo "$2  $3" | sha256sum -c - >/dev/null
}

mkdir -p "$dir"
stamp="$dir/versions"
wanted="$KIND_VERSION $KUBERNETES_VERSION $HELM_VERSION"
[ "$(cat "$stamp" 2>/dev/null)" != "$wanted" ] || exit 0

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
echo "Downloading kind $KIND_VERSION, kubectl $KUBERNETES_VERSION and helm $HELM_VERSION"
fetch "https://github.com/kubernetes-sigs/kind/releases/download/$KIND_VERSION/kind-linux-$arch" "$kind" "$tmp/kind"
fetch "https://dl.k8s.io/release/$KUBERNETES_VERSION/bin/linux/$arch/kubectl" "$kubectl" "$tmp/kubectl"
fetch "https://get.helm.sh/helm-$HELM_VERSION-linux-$arch.tar.gz" "$helm" "$tmp/helm.tar.gz"
tar -xzf "$tmp/helm.tar.gz" -C "$tmp" --strip-components=1 "linux-$arch/helm"
chmod +x "$tmp/kind" "$tmp/kubectl"
mv "$tmp/kind" "$tmp/kubectl" "$tmp/helm" "$dir/"
echo "$wanted" >"$stamp"
