#!/usr/bin/env bash
# Changes versions.env to the newest release of each tool, without checksums.
# Only for the weekly run, never commit the result.
set -euo pipefail

file="$(dirname "$0")/versions.env"

newest() { # repository
  local url
  url=$(curl -fsSL --retry 3 -o /dev/null -w '%{url_effective}' "https://github.com/$1/releases/latest")
  [[ $url == */releases/tag/v* ]] || { echo "$1 has no newest release: $url" >&2; return 1; }
  echo "${url##*/}"
}

pin() { # name value
  sed -i "s|^$1=.*|$1=$2|" "$file"
}

version=$(newest prometheus/prometheus)
pin PROMETHEUS_IMAGE "prom/prometheus:$version"
version=$(newest prometheus/alertmanager)
pin ALERTMANAGER_IMAGE "prom/alertmanager:$version"
version=$(newest kubernetes/kube-state-metrics)
pin KUBE_STATE_METRICS_IMAGE "registry.k8s.io/kube-state-metrics/kube-state-metrics:$version"
version=$(newest open-telemetry/opentelemetry-collector-releases)
pin OTEL_COLLECTOR_IMAGE "otel/opentelemetry-collector-contrib:${version#v}"
pin CLICKHOUSE_IMAGE clickhouse/clickhouse-server:latest
version=$(newest grafana/loki)
pin LOKI_IMAGE "grafana/loki:${version#v}"

version=$(newest cert-manager/cert-manager)
pin CERT_MANAGER_VERSION "$version"
pin CERT_MANAGER_SHA256 ""
version=$(newest argoproj/argo-cd)
pin ARGOCD_VERSION "$version"
pin ARGOCD_SHA256 ""
version=$(newest akuity/kargo)
pin KARGO_VERSION "$version"
pin KARGO_IMAGE_DIGEST ""
