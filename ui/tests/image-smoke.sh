#!/usr/bin/env bash
# Smoke-tests a built sartor-ui image: hardened startup, the /api/ proxy and its
# failure modes, API key and role handling, and the rendered nginx configuration.
#
# Usage: tests/image-smoke.sh [image]   (default: sartor-ui:test)
# SMOKE_NETWORK=bridge (default) runs a stub API on a user-defined Docker network and
# reaches it by container name through Docker's DNS. SMOKE_NETWORK=host runs everything
# on the host network and reaches the stub as "localhost" through the host's DNS server.
set -euo pipefail

IMAGE="${1:-sartor-ui:test}"
MODE="${SMOKE_NETWORK:-bridge}"
PREFIX="sartor-ui-smoke-$$"
STUB_PORT=18090
HARDEN=(--read-only --tmpfs "/tmp:rw,size=16m" --cap-drop ALL --security-opt no-new-privileges)

failures=0
pass() { echo "PASS: $*"; }
fail() { echo "FAIL: $*"; failures=$((failures + 1)); }

cleanup() {
    docker ps -aq --filter "name=^${PREFIX}" | xargs -r docker rm -f >/dev/null 2>&1 || true
    if [ "$MODE" = bridge ]; then
        docker network rm "$PREFIX" >/dev/null 2>&1 || true
    fi
}
trap cleanup EXIT

if [ "$MODE" = bridge ]; then
    docker network create "$PREFIX" >/dev/null
    NET=(--network "$PREFIX")
    STUB_URL="http://${PREFIX}-stub:${STUB_PORT}"
else
    NET=(--network host)
    STUB_URL="http://localhost:${STUB_PORT}"
fi

# The stub is nginx from the image under test; it echoes the request URI, API key and highest role.
STUB_CONF="pid /tmp/stub.pid; error_log /dev/stderr; events {}
http {
  access_log off; client_max_body_size 0;
  client_body_temp_path /tmp/cb; proxy_temp_path /tmp/pt; fastcgi_temp_path /tmp/ft;
  uwsgi_temp_path /tmp/ut; scgi_temp_path /tmp/st;
  server {
    listen ${STUB_PORT};
    location ~ ^/(scim|mcp|\\.well-known)(/|\$) { default_type text/plain; return 200 \"stub uri=\$request_uri key=\$http_x_api_key authorization=\$http_authorization\"; }
    location / { default_type text/plain; return 200 \"stub uri=\$request_uri key=\$http_x_api_key role=\$http_x_sartor_max_role\"; }
  }
}"
docker run -d --name "${PREFIX}-stub" "${NET[@]}" "${HARDEN[@]}" --entrypoint sh "$IMAGE" \
    -c 'printf "%s" "$0" > /tmp/stub.conf && exec nginx -c /tmp/stub.conf -g "daemon off;"' "$STUB_CONF" >/dev/null
sleep 2
if [ "$(docker inspect -f '{{.State.Running}}' "${PREFIX}-stub")" != true ]; then
    echo "FAIL: stub API did not start"
    docker logs "${PREFIX}-stub" 2>&1 | tail -n 20
    exit 1
fi

# start_ui NAME [docker run args...]: starts the UI and sets UI_URL once / answers.
start_ui() {
    local name="${PREFIX}-$1"
    shift
    if [ "$MODE" = bridge ]; then
        docker run -d --name "$name" "${NET[@]}" "${HARDEN[@]}" -p 127.0.0.1::5173 "$@" "$IMAGE" >/dev/null
        UI_URL="http://$(docker port "$name" 5173/tcp | head -n1)"
    else
        docker run -d --name "$name" "${NET[@]}" "${HARDEN[@]}" "$@" "$IMAGE" >/dev/null
        UI_URL="http://127.0.0.1:5173"
    fi
    for _ in $(seq 1 30); do
        if curl -fsS -o /dev/null -m 2 "$UI_URL/" 2>/dev/null; then
            return 0
        fi
        if [ "$(docker inspect -f '{{.State.Running}}' "$name")" != true ]; then
            break
        fi
        sleep 1
    done
    fail "$name did not start serving"
    docker logs "$name" 2>&1 | tail -n 20
    return 1
}

stop_ui() { docker rm -f "${PREFIX}-$1" >/dev/null; }

# expect PATH STATUS [BODY] [curl args...]
expect() {
    local path="$1" want_status="$2" want_body="${3:-}"
    shift 3 || shift $#
    local out status body
    out=$(curl -sS -m 15 -w '\n%{http_code}' "$@" "$UI_URL$path" || true)
    status="${out##*$'\n'}"
    body="${out%$'\n'*}"
    if [ "$status" != "$want_status" ]; then
        fail "$CASE: GET $path returned $status, want $want_status"
    elif [ -n "$want_body" ] && [ "$body" != "$want_body" ]; then
        fail "$CASE: GET $path body '$body', want '$want_body'"
    else
        pass "$CASE: GET $path -> $status${want_body:+ \"$want_body\"}"
    fi
}

CASE="rendered config"
config=$(docker run --rm "${HARDEN[@]}" -e SARTOR_API_URL="$STUB_URL" "$IMAGE" nginx -T 2>/dev/null \
    | sed -e 's/#.*//' | grep -v '^[[:space:]]*$')
if grep -Eq '(^|[;{[:space:]])(ssi|mirror|auth_request|sub_filter|add_before_body|add_after_body|slice|perl[a-z_]*|js_[a-z_]+|load_module|proxy_store)[[:space:]]' <<<"$config"; then
    fail "$CASE: subrequest-capable or dynamic-module directive present"
else
    pass "$CASE: no ssi/mirror/auth_request/addition/sub_filter/slice/perl/njs/load_module directives"
fi
if grep -Eq '^[[:space:]]*http2 off;' <<<"$config" && grep -Eq '^[[:space:]]*http3 off;' <<<"$config" \
    && ! grep -Eq 'http2 on|http3 on|quic_[a-z_]+|listen[^;]*(http2|quic)' <<<"$config"; then
    pass "$CASE: http2 and http3 are off"
else
    fail "$CASE: http2/http3 not explicitly disabled"
fi

CASE="unset SARTOR_API_URL"
start_ui unset
expect / 200
expect /api/v2/workloads 502
if [ "$(docker exec "${PREFIX}-unset" id -u)" = 101 ]; then pass "$CASE: runs as UID 101"; else fail "$CASE: not UID 101"; fi
stop_ui unset

CASE="unresolvable SARTOR_API_URL"
start_ui unresolvable -e SARTOR_API_URL=http://sartor-server.invalid:8080
expect / 200
expect /api/v2/workloads 502
stop_ui unresolvable

CASE="SARTOR_API_URL with a path"
start_ui withpath -e SARTOR_API_URL="$STUB_URL/api"
expect /api/v2/workloads 502
stop_ui withpath

CASE="resolvable upstream, no key"
start_ui nokey -e SARTOR_API_URL="$STUB_URL"
expect "/api/v2/workloads?namespace=apps" 200 "stub uri=/api/v2/workloads?namespace=apps key= role=viewer"
expect /api/v2/settings 200 "stub uri=/api/v2/settings key= role=viewer" -H 'X-API-Key: from-browser'
stop_ui nokey

CASE="resolvable upstream, SARTOR_API_KEY set"
start_ui key -e SARTOR_API_URL="$STUB_URL/" -e SARTOR_API_KEY=test-key
expect /api/v2/settings 200 "stub uri=/api/v2/settings key=test-key role=viewer"
expect /api/v2/settings 200 "stub uri=/api/v2/settings key=test-key role=viewer" -H 'X-API-Key: from-browser'
expect /api/v2/settings 200 "stub uri=/api/v2/settings key=test-key role=viewer" -H 'X-Sartor-Max-Role: admin'
expect / 200
expect /scim/v2/example/Users 404
expect /mcp 404
expect /.well-known/oauth-protected-resource/mcp 404
stop_ui key

CASE="SARTOR_MAX_ROLE set"
start_ui role -e SARTOR_API_URL="$STUB_URL" -e SARTOR_MAX_ROLE=operator
expect /api/v2/settings 200 "stub uri=/api/v2/settings key= role=operator" -H 'X-Sartor-Max-Role: admin'
stop_ui role

CASE="SARTOR_SIGN_IN=true"
start_ui signin -e SARTOR_API_URL="$STUB_URL" -e SARTOR_SIGN_IN=true -e SARTOR_API_KEY=test-key -e SARTOR_MAX_ROLE=admin
expect /api/v2/server-info 200 "stub uri=/api/v2/server-info key= role="
expect /api/v2/server-info 200 "stub uri=/api/v2/server-info key= role=" -H 'X-API-Key: from-browser' -H 'X-Sartor-Max-Role: admin' -H 'Cookie: __Host-sartor-session=x'
expect "/api/v2/auth/callback/example?code=smoke-code" 200 "stub uri=/api/v2/auth/callback/example?code=smoke-code key= role=" -H 'X-API-Key: from-browser'
expect "/api/v2//auth/callback/example?code=smoke-code" 200
expect "/scim/v2/example/Users?filter=userName%20eq%20%22smoke-person%22" 200 "stub uri=/scim/v2/example/Users?filter=userName%20eq%20%22smoke-person%22 key= authorization=Bearer scim-token" -H 'Authorization: Bearer scim-token'
logs=$(docker logs "${PREFIX}-signin" 2>&1)
if grep -q smoke-person <<<"$logs"; then fail "$CASE: a user name of SCIM is in the log"; else pass "$CASE: no user name of SCIM in the log"; fi
expect /mcp 200 "stub uri=/mcp key= authorization=Bearer mcp-token" -H 'Authorization: Bearer mcp-token'
expect /.well-known/oauth-protected-resource 200 "stub uri=/.well-known/oauth-protected-resource key= authorization="
expect /.well-known/oauth-protected-resource/mcp 200 "stub uri=/.well-known/oauth-protected-resource/mcp key= authorization="
expect /mcpx 200
answer=$(mktemp)
head -c 1500000 /dev/zero | tr '\0' a > "$answer"
expect /api/v2/saml/example/acs 200 "stub uri=/api/v2/saml/example/acs key= role=" -H 'X-API-Key: from-browser' --data-binary "@$answer"
expect /api/v2/saml/example/metadata 413 "" --data-binary "@$answer"
expect /api/v2/saml/example/acs/x 413 "" --data-binary "@$answer"
expect /api/v2/access-rules 413 "" --data-binary "@$answer"
truncate -s 1048576 "$answer"
expect /api/v2/saml/example/acs 200 "" --data-binary "@$answer"
truncate -s 8388609 "$answer"
expect /scim/v2/example/Groups 200 "stub uri=/scim/v2/example/Groups key= authorization=" --data-binary "@$answer"
expect /mcp 200 "" --data-binary "@$answer"
truncate -s 9437185 "$answer"
expect /scim/v2/example/Groups 413 "" --data-binary "@$answer"
rm -f "$answer"
logs=$(docker logs "${PREFIX}-signin" 2>&1)
if grep -q smoke-code <<<"$logs"; then fail "$CASE: a sign-in code is in the log"; else pass "$CASE: no sign-in code in the log"; fi
if grep -q 'not sending SARTOR_API_KEY' <<<"$logs"; then pass "$CASE: warns about the unused key"; else fail "$CASE: no warning about the unused key"; fi
stop_ui signin

CASE="SARTOR_SIGN_IN=true, unresolvable upstream"
start_ui signindown -e SARTOR_API_URL=http://sartor-server.invalid:8080 -e SARTOR_SIGN_IN=true
expect "/api/v2/auth/callback/example?code=smoke-code" 502
logs=$(docker logs "${PREFIX}-signindown" 2>&1)
if grep -q smoke-code <<<"$logs"; then fail "$CASE: a sign-in code is in the log"; else pass "$CASE: no sign-in code in the log"; fi
stop_ui signindown

CASE="session cookie without SARTOR_SIGN_IN"
start_ui cookie -e SARTOR_API_URL="$STUB_URL" -e SARTOR_API_KEY=test-key -e SARTOR_SIGN_IN=yes
expect /api/v2/server-info 200 "stub uri=/api/v2/server-info key=test-key role=viewer" -H 'Cookie: __Host-sartor-session=x' -H 'X-Sartor-Max-Role: admin'
stop_ui cookie

CASE="invalid SARTOR_MAX_ROLE"
start_ui badrole -e SARTOR_API_URL="$STUB_URL" -e SARTOR_MAX_ROLE='owner"'
expect /api/v2/settings 200 "stub uri=/api/v2/settings key= role=viewer"
stop_ui badrole

CASE="SARTOR_API_KEY with trailing LF"
start_ui keylf -e SARTOR_API_URL="$STUB_URL" -e SARTOR_API_KEY=$'test-key\n' -e SARTOR_MAX_ROLE=operator
expect /api/v2/settings 200 "stub uri=/api/v2/settings key=test-key role=operator" -H 'X-API-Key: from-browser' -H 'X-Sartor-Max-Role: admin'
stop_ui keylf

CASE="SARTOR_API_KEY with trailing CRLF"
start_ui keycrlf -e SARTOR_API_URL="$STUB_URL" -e SARTOR_API_KEY=$'test-key\r\n'
expect /api/v2/settings 200 "stub uri=/api/v2/settings key=test-key role=viewer"
stop_ui keycrlf

CASE="SARTOR_API_KEY with line break in the middle"
start_ui keymid -e SARTOR_API_URL="$STUB_URL" -e SARTOR_API_KEY=$'test\nkey'
expect /api/v2/settings 200 "stub uri=/api/v2/settings key= role=viewer"
stop_ui keymid

CASE="SARTOR_API_URL with line break"
start_ui urlnl -e SARTOR_API_URL="${STUB_URL}"$'\n'bad
expect /api/v2/settings 502
stop_ui urlnl

CASE="SARTOR_MAX_ROLE with line break"
start_ui rolenl -e SARTOR_API_URL="$STUB_URL" -e SARTOR_MAX_ROLE=$'operator\n'
expect /api/v2/settings 200 "stub uri=/api/v2/settings key= role=viewer"
stop_ui rolenl

if [ "$failures" -ne 0 ]; then
    echo "$failures check(s) failed"
    exit 1
fi
echo "All checks passed"
