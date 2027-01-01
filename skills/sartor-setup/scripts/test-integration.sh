#!/usr/bin/env bash
# Tests an integration of Sartor with an API key for 10 minutes, which it never prints and
# revokes at the end. With --message, it sends one test message to a channel of Slack.
set -euo pipefail

usage() {
  echo "Usage: test-integration.sh --context CONTEXT [-n NAMESPACE] INTEGRATION [--message CHANNEL]" >&2
  exit 2
}

fail() { echo "$*" >&2; exit 1; }

context="" ns=sartor-system id="" channel=""
while [ $# -gt 0 ]; do
  case $1 in
    --context) context=${2:-}; [ $# -ge 2 ] || usage; shift 2 ;;
    -n) ns=${2:-}; [ $# -ge 2 ] || usage; shift 2 ;;
    --message) channel=${2:-}; [ $# -ge 2 ] || usage; shift 2 ;;
    -*) usage ;;
    *) [ -z "$id" ] || usage; id=$1; shift ;;
  esac
done
[ -n "$context" ] && [[ $id =~ ^[a-z]+$ ]] || usage
[ -z "$channel" ] || [[ $id = slack && $channel =~ ^[A-Z0-9]+$ ]] || fail "--message needs the integration slack and the id of a channel, such as C0123456789."
for tool in kubectl curl; do
  command -v "$tool" >/dev/null || fail "Missing: $tool"
done

k() { kubectl --context "$context" -n "$ns" "$@"; }

work=$(mktemp -d) key="" forward="" route=""
cleanup() {
  status=$?
  trap - EXIT
  [ -z "$route" ] || call DELETE "/alert-routes/$route" >/dev/null || echo "Delete the alert route $route yourself." >&2
  if [ -n "$key" ]; then
    name=${key#sartor_}; name=${name%%_*}
    # The key is the last one with the role admin on most servers, and nobody needs it any more.
    k exec deploy/sartor-server -- /server keys revoke --allow-no-admin "$name" >/dev/null 2>&1 ||
      echo "Couldn't revoke the API key $name. It expires in 10 minutes." >&2
  fi
  [ -z "$forward" ] || kill "$forward" 2>/dev/null || true
  rm -rf "$work"
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

# call METHOD PATH, with the body in $body. The key goes over standard input.
call() {
  local args=()
  [ -z "${body:-}" ] || args=(-H "Content-Type: application/json" --data "$body")
  printf 'Authorization: Bearer %s\n' "$key" |
    curl -sS --max-time 60 --fail-with-body -X "$1" -H @- ${args[@]+"${args[@]}"} "http://127.0.0.1:$port/api/v2$2"
}

k port-forward svc/sartor-server :8080 >"$work/forward" 2>&1 &
forward=$!
port=""
for _ in $(seq 50); do
  port=$(sed -n 's/^Forwarding from 127\.0\.0\.1:\([0-9]*\) .*/\1/p' "$work/forward")
  [ -z "$port" ] || break
  kill -0 "$forward" 2>/dev/null || break
  sleep 0.2
done
[ -n "$port" ] || fail "Can't reach the server: $(tail -n1 "$work/forward")"

key=$(k exec deploy/sartor-server -- /server keys create --name setup-test --role admin --expires-in 10m 2>"$work/create") ||
  fail "Can't create an API key: $(tail -n1 "$work/create")"

if [ -z "$channel" ]; then
  call POST "/integrations/$id/test" || { echo; fail "The test failed."; }
  echo
  exit 0
fi

name=setup-test-$RANDOM$RANDOM
body='{"description":"Test of the setup. Can be deleted.","position":'$((900000 + RANDOM))',"match":{"labels":{"sartor_setup_test":"'$name'"}},"destinations":[{"integration":"slack","channel":"'$channel'"}]}'
call PUT "/alert-routes/$name" >"$work/route" || {
  ! grep -q '"status":501' "$work/route" || fail "This build of the server can't send messages about alerts yet. references/settings.md says how to get one that can."
  fail "Can't create the route: $(cat "$work/route")"
}
route=$name
body=""
call POST "/alert-routes/$name/test" >"$work/sent" || fail "The test failed: $(cat "$work/sent")"
message=$(tr -d '\n' <"$work/sent" | grep -oE '"id":"[^"]*"' | head -n1 | cut -d'"' -f4)
[ -n "$message" ] || fail "The answer has no message: $(cat "$work/sent")"

# Sartor sends it a moment later. A route that is deleted before that takes its message along.
for _ in $(seq 30); do
  call GET "/messages?integration=slack" | awk '{ gsub(/},\{/, "}\n{"); print }' | grep -F "\"id\":\"$message\"" >"$work/message" || true
  if grep -q '"state":"sent"' "$work/message"; then
    echo "Sent. Ask the user whether it is in the channel."
    exit 0
  fi
  if grep -q '"state":"failed"' "$work/message"; then
    cat "$work/message"; echo
    fail "It couldn't be sent."
  fi
  sleep 1
done
cat "$work/message"; echo
fail "It wasn't sent within 30 seconds."
