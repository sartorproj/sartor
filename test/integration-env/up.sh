#!/usr/bin/env bash
# Installs the real tools of one part of the test environment and waits until
# they are ready:
#
#   up.sh metrics    Prometheus, Alertmanager, ClickHouse and example workloads
#   up.sh kargo      Kargo with cert-manager and Argo CD
#
# SARTOR_INTEGRATION_KUBECONFIG is the cluster to install into. There is no
# default, so that it never is the cluster you happen to be connected to.
set -euo pipefail

part=${1:-}
export KUBECONFIG=${SARTOR_INTEGRATION_KUBECONFIG:?is not set; see TESTING.md}
cd "$(dirname "$0")"
# shellcheck source=test/integration-env/versions.env
source versions.env

# The address under which pods reach the machine that runs the tests: with kind
# the gateway of its Docker network, otherwise that of the node itself.
if [ -z "${HOST_IP:-}" ]; then
  if [[ $(kubectl config current-context) == kind-* ]]; then
    HOST_IP=$(docker network inspect kind --format '{{range .IPAM.Config}}{{.Gateway}} {{end}}' | tr ' ' '\n' | grep -m1 -F .)
  else
    HOST_IP=$(kubectl get nodes -o jsonpath='{.items[0].status.addresses[?(@.type=="InternalIP")].address}')
  fi
fi

# render replaces only the names listed here, because the configuration of the
# tools has variables of its own.
render() {
  local script="" name
  for name in HOST_IP PROMETHEUS_IMAGE ALERTMANAGER_IMAGE KUBE_STATE_METRICS_IMAGE OTEL_COLLECTOR_IMAGE CLICKHOUSE_IMAGE BUSYBOX_IMAGE; do
    script+="s|\${$name}|${!name}|g;"
  done
  sed "$script" "$1"
}

install() { render "$1" | kubectl apply -f - >/dev/null; }

random() { od -An -N32 -tx1 /dev/urandom | tr -d ' \n'; }

ready() { # namespace
  kubectl -n "$1" wait deployment --all --for=condition=Available --timeout=5m
}

# manifest downloads and checks one; without a checksum any content is accepted.
manifest() { # url checksum
  local file
  file=$(mktemp)
  curl -fsSL --retry 3 -o "$file" "$1"
  [ -z "$2" ] || echo "$2  $file" | sha256sum -c - >/dev/null
  echo "$file"
}

install namespace.yaml

case "$part" in
  metrics)
    kubectl -n integration-env get secret credentials >/dev/null 2>&1 ||
      kubectl -n integration-env create secret generic credentials \
        --from-literal=alertmanager-token="$(random)" --from-literal=clickhouse-password="$(random)"
    # First, because usage needs a few minutes of samples.
    install metrics/workloads.yaml
    install metrics/prometheus.yaml
    install metrics/alertmanager.yaml
    install metrics/clickhouse.yaml
    ready integration-env
    ready example-apps ;;
  kargo)
    cert_manager=$(manifest "https://github.com/cert-manager/cert-manager/releases/download/$CERT_MANAGER_VERSION/cert-manager.yaml" "$CERT_MANAGER_SHA256")
    argocd=$(manifest "https://raw.githubusercontent.com/argoproj/argo-cd/$ARGOCD_VERSION/manifests/core-install.yaml" "$ARGOCD_SHA256")
    # The same image from Docker Hub: this mirror refuses runners that share an
    # address with too many others.
    sed -i 's|public.ecr.aws/docker/library/|docker.io/library/|' "$argocd"
    kubectl apply -f "$cert_manager" >/dev/null
    kubectl create namespace argocd --dry-run=client -o yaml | kubectl apply -f - >/dev/null
    # The CRDs are too large for client-side apply.
    kubectl -n argocd apply --server-side --force-conflicts -f "$argocd" >/dev/null
    rm -f "$cert_manager" "$argocd"
    ready cert-manager
    # The API server and the UI aren't needed: the tests read the resources.
    helm upgrade --install kargo oci://ghcr.io/akuity/kargo-charts/kargo --version "${KARGO_VERSION#v}" \
      --namespace kargo --create-namespace --wait --timeout 5m \
      --set image.tag="$KARGO_VERSION${KARGO_IMAGE_DIGEST:+@$KARGO_IMAGE_DIGEST}" \
      --set api.enabled=false --set externalWebhooksServer.enabled=false --set garbageCollector.enabled=false \
      --set controller.rollouts.integrationEnabled=false >/dev/null
    ready argocd
    kubectl -n argocd rollout status statefulset/argocd-application-controller --timeout=5m
    ready kargo ;;
  *)
    echo "usage: $0 metrics|kargo" >&2
    exit 2 ;;
esac
