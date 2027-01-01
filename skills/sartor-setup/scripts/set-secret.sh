#!/usr/bin/env bash
# Puts values into a Secret. For people, in a terminal of their own: it asks for each value
# without showing it. Values go to kubectl over standard input, so they are in no history,
# file, list of processes or output.
set -euo pipefail

usage() {
  cat >&2 <<'U'
Usage: set-secret.sh --context CONTEXT -n NAMESPACE [--random] [--copy-to NAMESPACE/SECRET:KEY] SECRET KEY [KEY...]

  --random    Make a random value of 64 characters instead of asking. Only with one KEY.
  --copy-to   Put the same value into another Secret too. Only with one KEY.

Other keys of the Secret stay as they are.
U
  exit 2
}

fail() { echo "$*" >&2; exit 1; }

context="" ns="" random="" copy=""
while [ $# -gt 0 ]; do
  case $1 in
    --context) context=${2:-}; [ $# -ge 2 ] || usage; shift 2 ;;
    -n) ns=${2:-}; [ $# -ge 2 ] || usage; shift 2 ;;
    --copy-to) copy=${2:-}; [ $# -ge 2 ] || usage; shift 2 ;;
    --random) random=1; shift ;;
    -*) usage ;;
    *) break ;;
  esac
done
[ -n "$context" ] && [ -n "$ns" ] && [ $# -ge 2 ] || usage
secret=$1; shift
[ $# -eq 1 ] || [ -z "$random$copy" ] || usage
for key in "$@"; do
  # Not repeated in the message: somebody may have put a value here by mistake.
  [[ $key =~ ^[A-Za-z][A-Za-z0-9._-]{0,62}$ ]] || fail "One of the names isn't the name of a key. Give only names here, never values."
done
[ -z "$copy" ] || [[ $copy =~ ^[a-z0-9-]+/[a-z0-9.-]+:[A-Za-z0-9._-]+$ ]] || usage
[ -t 0 ] || fail "Run this yourself in a terminal. It doesn't take values from a program."
command -v kubectl >/dev/null || fail "Missing: kubectl"

k() { kubectl --context "$context" "$@"; }

server=$(kubectl --context "$context" config view --minify -o jsonpath='{.clusters[0].cluster.server}')
echo "Cluster: $context ($server)"
echo "Secret:  $ns/$secret, keys: $*"
[ -z "$copy" ] || echo "Copy:    ${copy%%:*}, key: ${copy##*:}"
read -r -p "Is this right? Type yes: " answer
[ "$answer" = yes ] || fail "Nothing was changed."

# put NAMESPACE SECRET, with "KEY BASE64" lines on standard input
put() {
  k get namespace "$1" >/dev/null 2>&1 || k create namespace "$1"
  k get secret "$2" -n "$1" -o name >/dev/null 2>&1 || k create secret generic "$2" -n "$1"
  {
    echo "data:"
    while read -r name value; do echo "  $name: $value"; done
  } | k patch secret "$2" -n "$1" --type merge --patch-file /dev/stdin
}

encode() { printf %s "$1" | base64 | tr -d '\n'; }

trap 'stty echo 2>/dev/null || true' EXIT
lines=""
for key in "$@"; do
  if [ -n "$random" ]; then
    value=$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')
  else
    read -r -s -p "$key (not shown): " value
    echo
    # What is copied from a browser often has a space or a line end around it.
    value=${value//$'\r'/}
    value="${value#"${value%%[![:space:]]*}"}"
    value="${value%"${value##*[![:space:]]}"}"
    [ -n "$value" ] || fail "Empty. Nothing was changed."
  fi
  lines+="$key $(encode "$value")"$'\n'
done
unset value

printf %s "$lines" | put "$ns" "$secret"
if [ -n "$copy" ]; then
  target=${copy%%:*}
  printf '%s %s' "${copy##*:}" "${lines#* }" | put "${target%%/*}" "${target##*/}"
fi
echo "Done. Tell your agent that the Secret is there, and not what is in it."
