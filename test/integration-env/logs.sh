#!/usr/bin/env bash
# Prints what helps to find out why a test failed.
set -uo pipefail

export KUBECONFIG=${SARTOR_INTEGRATION_KUBECONFIG:?is not set; see TESTING.md}
PATH="$(cd "$(dirname "$0")/../.." && pwd)/bin/integration:$PATH"

kubectl get pods -A -o wide
kubectl get events -A --sort-by=.lastTimestamp
kubectl get applications.argoproj.io,warehouses,stages,promotions -A -o yaml 2>/dev/null
for namespace in integration-env sartor-agent kargo argocd; do
  for pod in $(kubectl -n "$namespace" get pods -o name 2>/dev/null); do
    echo "::group::$namespace $pod"
    kubectl -n "$namespace" logs --all-containers --tail=200 "$pod"
    echo "::endgroup::"
  done
done
