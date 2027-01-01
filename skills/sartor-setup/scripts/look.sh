#!/usr/bin/env bash
# Shows what is in a cluster before Sartor is installed or changed. It only reads,
# and prints the names of keys in Secrets and in values of Helm, never what is in them.
set -uo pipefail

usage() {
  echo "Usage: look.sh [--context CONTEXT] [-n NAMESPACE]" >&2
  exit 2
}

context="" ns=sartor-system
while [ $# -gt 0 ]; do
  case $1 in
    --context) context=${2:-}; [ -n "$context" ] || usage; shift 2 ;;
    -n) ns=${2:-}; [ -n "$ns" ] || usage; shift 2 ;;
    *) usage ;;
  esac
done

for tool in kubectl helm; do
  command -v "$tool" >/dev/null || { echo "Missing: $tool" >&2; exit 1; }
done

if [ -z "$context" ]; then
  echo "Contexts. The one with * is the current one, which doesn't have to be the right one:"
  current=$(kubectl config current-context 2>/dev/null)
  kubectl config get-contexts -o name | while read -r name; do
    mark=" "
    [ "$name" = "$current" ] && mark="*"
    server=$(kubectl config view --context "$name" --minify -o jsonpath='{.clusters[0].cluster.server}')
    echo "$mark $name  $server"
  done
  echo "Two contexts can be the same cluster, for example through two tunnels to a local one."
  echo "Say which one to use, then run this again with --context."
  exit 0
fi

# Prints the paths of the keys in the YAML of Helm. What is below a key with a value of
# its own, such as the next lines of a long text, belongs to the value and is left out.
value_names() {
  awk '
    { match($0, /^ */); indent = RLENGTH; line = substr($0, indent + 1) }
    skipping && (indent > skip || (indent == skip && line ~ /^-/)) { next }
    { skipping = 0 }
    line ~ /^-/ {
      if (pending != "") { print "    " pending; pending = "" }
      skipping = 1; skip = indent; next
    }
    line !~ /^[A-Za-z0-9_.\/-]+:( |$)/ { next }
    {
      pending = ""
      key = line; sub(/:.*/, "", key)
      value = line; sub(/^[^:]*:[ ]*/, "", value)
      depth = int(indent / 2); path[depth] = key
      if (value != "") { skipping = 1; skip = indent }
      name = path[0]; for (i = 1; i <= depth; i++) name = name "." path[i]
      if (name == "mode" || name == "cluster.name") print "    " name " = " value
      else if (value != "") print "    " name
      else pending = name
    }'
}

k() { kubectl --context "$context" --request-timeout=15s "$@"; }

echo "## Cluster"
echo "context: $context"
echo "server:  $(kubectl --context "$context" config view --minify -o jsonpath='{.clusters[0].cluster.server}')"
if ! nodes=$(k version 2>&1); then
  echo "Can't reach the cluster: $(tail -n1 <<<"$nodes")" >&2
  exit 1
fi
grep '^Server Version' <<<"$nodes"
who=$(k auth whoami -o jsonpath='{.status.userInfo.username}' 2>/dev/null)
echo "signed in as $who"
if node_names=$(k get nodes -o name 2>/dev/null); then
  echo "nodes:   $(wc -l <<<"$node_names" | tr -d ' ')"
else
  echo "nodes:   no right to list them"
fi
cluster_uid=$(k get namespace kube-system -o jsonpath='{.metadata.uid}' 2>/dev/null)
[ -z "$cluster_uid" ] || echo "kube-system UID: $cluster_uid  (the same UID means the same cluster)"
if storage=$(k get storageclass -o jsonpath='{range .items[?(@.metadata.annotations.storageclass\.kubernetes\.io/is-default-class=="true")]}{.metadata.name}{"\n"}{end}' 2>/dev/null); then
  if [ -n "$storage" ]; then echo "default StorageClass: $storage"; else echo "default StorageClass: none. The database needs one."; fi
else
  echo "default StorageClass: unknown, no right to list them."
fi

echo
echo "## Permissions needed to install into $ns"
missing=0
can() {
  local answer
  answer=$(k auth can-i "$@" 2>/dev/null | tail -n1)
  [ "$answer" = yes ] || { answer=no; missing=1; }
  printf '%-4s %s\n' "$answer" "$*"
}
k get namespace "$ns" >/dev/null 2>&1 || can create namespaces
for resource in customresourcedefinitions.apiextensions.k8s.io clusterroles.rbac.authorization.k8s.io clusterrolebindings.rbac.authorization.k8s.io; do
  can create "$resource"
done
for resource in deployments.apps statefulsets.apps jobs.batch cronjobs.batch services secrets serviceaccounts persistentvolumeclaims roles.rbac.authorization.k8s.io; do
  can create "$resource" -n "$ns"
done
can create pods/exec -n "$ns"
[ $missing = 0 ] || echo "Something is missing. Don't install."

echo
echo "## Sartor"
found=0 blind=0
if releases=$(helm --kube-context "$context" list -A 2>&1); then
  while read -r name namespace revision _; do
    [ -n "$name" ] || continue
    found=1
    echo "Helm release $name in $namespace, revision $revision: $(helm --kube-context "$context" status "$name" -n "$namespace" 2>/dev/null | grep '^STATUS')"
    grep -E "^${name}[[:space:]]+${namespace}[[:space:]]" <<<"$releases" | grep -oE 'sartor-[0-9][^[:space:]]*' | sed 's/^/  chart: /'
    echo "  values that are set (only the names of most):"
    helm --kube-context "$context" get values "$name" -n "$namespace" -o yaml 2>/dev/null | value_names
  done < <(grep -E '[[:space:]]sartor-[0-9]' <<<"$releases")
else
  blind=1
  echo "Can't list the Helm releases, so there can be one: $(tail -n1 <<<"$releases")"
fi

# A controller, server or agent that wasn't installed with Helm counts too.
while read -r line; do
  [ -n "$line" ] || continue
  found=1
  echo "Deployment $line"
done < <(k get deployments -A -o jsonpath='{range .items[*]}{.metadata.namespace}/{.metadata.name}{" "}{range .spec.template.spec.containers[*]}{.image}{" "}{end}{"\n"}{end}' 2>/dev/null | grep -E '/sartor(-server|-agent|-ui)?[:@ ]')
while read -r atelier; do
  [ -n "$atelier" ] || continue
  found=1
  echo "$atelier"
done < <(k get ateliers.autoscaling.sartorproj.io -o name 2>/dev/null)
if [ $found = 0 ]; then
  if [ $blind = 0 ]; then echo "Nothing found."; else echo "Nothing else found, with rights that don't show everything."; fi
fi

echo
echo "## Secrets in $ns (only their keys)"
if secrets=$(k get secrets -n "$ns" -o go-template='{{range .items}}{{if ne .type "helm.sh/release.v1"}}{{.metadata.name}}:{{range $key, $value := .data}} {{$key}}{{end}}{{"\n"}}{{end}}{{end}}' 2>/dev/null); then
  echo "${secrets:-None.}"
else
  echo "No right to list them."
fi

echo
echo "## Possible sources of metrics and alerts"
k get services -A -o go-template='{{range .items}}{{$n := .metadata}}{{range .spec.ports}}{{$n.name}} http://{{$n.name}}.{{$n.namespace}}.svc:{{.port}}{{"\n"}}{{end}}{{end}}' 2>/dev/null |
  awk '
    $1 ~ /(node-exporter|operator|kube-state|pushgateway|headless|operated)/ { next }
    $1 ~ /alertmanager/ && $2 ~ /:(9093|80)$/ { print "alerts:  " $2; next }
    $1 ~ /(prometheus|victoria|vmsingle|vmselect|thanos-query|mimir|clickhouse)/ && $2 ~ /:(9090|9009|8428|8481|8123|8080|80)$/ { print "metrics: " $2 }
    END { if (NR == 0) print "No services, or no right to list them." }'

echo
echo "## Tools that install from Git"
if definitions=$(k get customresourcedefinitions -o name 2>/dev/null); then
  tools=$(grep -E '/(applications\.argoproj\.io|helmreleases\.helm\.toolkit\.fluxcd\.io|kustomizations\.kustomize\.toolkit\.fluxcd\.io|stages\.kargo\.akuity\.io)$' <<<"$definitions" | sed -e 's/.*applications\.argoproj.*/Argo CD/' -e 's/.*fluxcd.*/Flux/' -e 's/.*kargo.*/Kargo/' | sort -u)
  echo "${tools:-None found.}"
else
  echo "Unknown: no right to list the kinds of resources, so Argo CD or Flux could be there."
fi
