#!/usr/bin/env bash
# Installs the real tools of one part of the test environment and waits until
# they are ready:
#
#   up.sh metrics    Prometheus, Alertmanager, ClickHouse, Loki and example workloads
#   up.sh kargo      Kargo with cert-manager and Argo CD
#   up.sh sartor     Sartor's server and agent, with PostgreSQL. The nodes must have
#                    the images sartor-server:integration and sartor-agent:integration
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
  local script="" name value
  for name in HOST_IP PROMETHEUS_IMAGE ALERTMANAGER_IMAGE KUBE_STATE_METRICS_IMAGE OTEL_COLLECTOR_IMAGE CLICKHOUSE_IMAGE LOKI_IMAGE BUSYBOX_IMAGE \
    POSTGRES_IMAGE ALLOWED_NETWORKS; do
    value=${!name:-}
    [ -n "$value" ] || ! grep -qF "\${$name}" "$1" || { echo "$name is needed for $1" >&2; return 1; }
    script+="s|\${$name}|$value|g;"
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

# certificates creates a CA and a certificate of the fakes of Slack and Teams.
certificates() {
  local dir
  dir=$(mktemp -d)
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 365 -subj "/CN=Integration tests" \
    -keyout "$dir/ca.key" -out "$dir/ca.crt" 2>/dev/null
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 365 -subj "/CN=Fake chat" \
    -CA "$dir/ca.crt" -CAkey "$dir/ca.key" -addext "basicConstraints=critical,CA:FALSE" \
    -addext "subjectAltName=DNS:slack.com,DNS:$teams_host" -keyout "$dir/tls.key" -out "$dir/tls.crt" 2>/dev/null
  kubectl -n integration-env create secret generic chat-tls \
    --from-file=ca.crt="$dir/ca.crt" --from-file=tls.crt="$dir/tls.crt" --from-file=tls.key="$dir/tls.key"
  rm -rf "$dir"
}

# redirect lets the DNS of the cluster answer with the Service chat for a name.
redirect() { # name...
  local corefile name rules=""
  corefile=$(kubectl -n kube-system get configmap coredns -o jsonpath='{.data.Corefile}')
  for name in "$@"; do
    grep -qF "rewrite name exact $name " <<<"$corefile" ||
      rules+="    rewrite name exact $name chat.integration-env.svc.cluster.local"$'\n'
  done
  [ -n "$rules" ] || return 0
  corefile=${corefile/".:53 {"$'\n'/".:53 {"$'\n'"$rules"}
  kubectl -n kube-system create configmap coredns --from-literal=Corefile="$corefile" --dry-run=client -o json |
    kubectl -n kube-system patch configmap coredns --type merge --patch-file /dev/stdin
  kubectl -n kube-system rollout restart deployment/coredns
  kubectl -n kube-system rollout status deployment/coredns --timeout=2m
}

install namespace.yaml
# Alertmanager and Sartor share a token, whichever of them comes first.
kubectl -n integration-env get secret credentials >/dev/null 2>&1 ||
  kubectl -n integration-env create secret generic credentials \
    --from-literal=alertmanager-token="$(random)" --from-literal=clickhouse-password="$(random)"

case "$part" in
  metrics)
    # First, because usage needs a few minutes of samples.
    install metrics/workloads.yaml
    install metrics/prometheus.yaml
    install metrics/alertmanager.yaml
    install metrics/loki.yaml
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
  sartor)
    teams_host=workflows.example.com
    kubectl -n integration-env get secret sartor >/dev/null 2>&1 ||
      kubectl -n integration-env create secret generic sartor \
        --from-literal=database-password="$(random)" --from-literal=slack-token="xoxb-$(random)" \
        --from-literal=encryption-key="$(head -c 32 /dev/urandom | base64)" \
        --from-literal=teams-url="https://$teams_host/workflows/example/triggers/manual/paths/invoke?api-version=1&sig=$(random)"
    kubectl -n integration-env get secret sartor-api-keys >/dev/null 2>&1 ||
      kubectl -n integration-env create secret generic sartor-api-keys --from-literal=api-key="$(random)"
    kubectl -n integration-env get secret chat-tls >/dev/null 2>&1 || certificates
    kubectl apply --server-side --force-conflicts -f ../../config/crd/bases -f ../../config/agent/namespace.yaml >/dev/null
    install sartor/agent-ca.yaml
    kubectl -n integration-env wait job/agent-ca --for=condition=Complete --timeout=2m
    install sartor/chat.yaml
    redirect slack.com "$teams_host"
    # Loki and ClickHouse are only there with the part metrics.
    # shellcheck disable=SC2034 # render uses it.
    ALLOWED_NETWORKS=$(for name in chat loki clickhouse; do
      kubectl -n integration-env get service "$name" --ignore-not-found -o jsonpath='{.spec.clusterIP}{"\n"}'
    done | paste -sd,)
    install sartor/postgresql.yaml
    install sartor/server.yaml
    ready integration-env
    # When it was there before, the old pod may still run.
    kubectl -n integration-env rollout status deployment/sartor-server --timeout=5m
    kubectl -n integration-env exec deployment/sartor-server -c server -- /server clusters setup test-cluster \
      --ca-dir /etc/sartor/agent-ca --token-secret sartor-agent/sartor-agent-token
    agent=$(kubectl kustomize sartor/agent)
    # An agent that can't do one of these yet doesn't come with its role either.
    # The tests need a namespace whose logs the agent doesn't read.
    for option in kargo:--collect-kargo recorder:--record-changes logs:--allow-pod-logs logs:--pod-log-namespaces=example-story,example-logs; do
      role=../../config/agent/${option%%:*}_role.yaml
      [ -e "$role" ] || continue
      kubectl apply --server-side --force-conflicts -f "$role" >/dev/null
      agent=$(sed -E "s|^( *)- --server=.*|&\n\1- ${option#*:}|" <<<"$agent")
    done
    kubectl apply --server-side --force-conflicts -f - <<<"$agent" >/dev/null
    ready sartor-agent ;;
  *)
    echo "usage: $0 metrics|kargo|sartor" >&2
    exit 2 ;;
esac
