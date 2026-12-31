#!/usr/bin/env bash
# Creates the kind cluster $1 with KEDA $2 and a metrics server, and writes its
# kubeconfig to $3. All images are pulled on this machine and loaded into the
# cluster, so that its nodes don't need the internet.
set -euo pipefail

name=${1:?up.sh CLUSTER KEDA_VERSION KUBECONFIG}
keda=${2:?up.sh CLUSTER KEDA_VERSION KUBECONFIG}
export KUBECONFIG=${3:?up.sh CLUSTER KEDA_VERSION KUBECONFIG}
# shellcheck source=test/integration-env/versions.env
source "$(dirname "$0")/../integration-env/versions.env"

metrics_server=v0.8.0
metrics_server_sha256=ff64d1a13b9ac3b0635f0dd985815fb44c23eed4706c04e5db1daadf6bc0a83b

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# load pulls the images of a manifest and puts them into the cluster. "kind load" fails
# with those for several platforms when Docker keeps its images in containerd, because it
# also imports the platforms that weren't pulled.
load() { # manifest
  local image
  sed -n 's/^ *\(- \)\{0,1\}image: *"\{0,1\}\([^" ]\{1,\}\)"\{0,1\} *$/\2/p' "$1" | sort -u | while read -r image; do
    docker image inspect "$image" >/dev/null 2>&1 || docker pull -q "$image"
    docker save "$image" |
      docker exec -i "$name-control-plane" ctr --namespace=k8s.io images import --digests --snapshotter=overlayfs - >/dev/null
  done
}

# The components of two clusters watch more files than most machines allow.
if [ "$(cat /proc/sys/fs/inotify/max_user_instances)" -lt 512 ]; then
  sudo -n sysctl -q -w fs.inotify.max_user_instances=512 fs.inotify.max_user_watches=524288 ||
    echo "Set fs.inotify.max_user_instances to 512, or a second cluster doesn't start" >&2
fi

# kube-proxy uses nftables, because some machines don't have the kernel modules that
# services with several pods need with iptables.
kind get clusters 2>/dev/null | grep -qx "$name" ||
  kind create cluster --name "$name" --image "$NODE_IMAGE" --kubeconfig "$KUBECONFIG" --wait 3m --config - <<EOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
networking: {kubeProxyMode: nftables}
EOF
kind export kubeconfig --name "$name" --kubeconfig "$KUBECONFIG"

# Pods also search the domains of this machine for each name, which can take longer
# than KEDA waits when its DNS server isn't reachable from a container.
docker exec "$name-control-plane" sh -c \
  'grep -v "^search " /etc/resolv.conf >/tmp/resolv.conf; cat /tmp/resolv.conf >/etc/resolv.conf'

curl -fsSL --retry 3 -o "$tmp/metrics-server.yaml" \
  "https://github.com/kubernetes-sigs/metrics-server/releases/download/$metrics_server/components.yaml"
echo "$metrics_server_sha256  $tmp/metrics-server.yaml" | sha256sum -c - >/dev/null
# The kubelets of kind have certificates that nobody signed.
sed -i 's/^\( *\)- --metric-resolution=15s$/&\n\1- --kubelet-insecure-tls/' "$tmp/metrics-server.yaml"
load "$tmp/metrics-server.yaml"
kubectl apply -f "$tmp/metrics-server.yaml" >/dev/null

curl -fsSL --retry 3 -o "$tmp/keda.tgz" "https://kedacore.github.io/charts/keda-$keda.tgz"
helm template keda "$tmp/keda.tgz" --namespace keda >"$tmp/keda.yaml"
load "$tmp/keda.yaml"
helm upgrade --install keda "$tmp/keda.tgz" --namespace keda --create-namespace \
  --set image.pullPolicy=IfNotPresent --wait --timeout 10m >/dev/null

kubectl -n kube-system rollout status deployment/metrics-server --timeout=5m
echo "KEDA $keda is ready in $name"
