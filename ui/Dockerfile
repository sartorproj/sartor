# Build stage, on the platform of the builder: dist is the same for all platforms.
FROM --platform=$BUILDPLATFORM oven/bun:1.5.0-alpine@sha256:7e147893b5d516a55e86dddb9e2613c9ff255533f43d88ae870f5fc86e897645 AS builder

WORKDIR /app

COPY package.json bun.lock ./
RUN bun install --frozen-lockfile

COPY . .
RUN bun run build

# Production stage: unprivileged nginx (UID 101), works with readOnlyRootFilesystem
# as long as /tmp is writable (e.g. an emptyDir).
FROM ghcr.io/nginx/nginx-unprivileged:1.31.11-alpine@sha256:91ef99031c8597c197829080207d8c44cf057ec0f9bbd3b1bfe5824281b4900c

# Runtime configuration, read at container start (see README):
#   SARTOR_API_URL  upstream for /api/ (scheme://fqdn[:port], no path); unset means /api/ returns 502.
#   SARTOR_API_KEY  optional key sent to the server as X-API-Key; mount it from a Secret.
#   SARTOR_MAX_ROLE viewer (default), operator or admin: the most that visitors may do with that key.
#   SARTOR_SIGN_IN  true when people sign in to the server; then neither the key nor the role is sent.
# 18-sartor-api.envsh validates them, then the entrypoint renders the template into /tmp.
ENV NGINX_ENVSUBST_OUTPUT_DIR=/tmp \
    NGINX_ENVSUBST_FILTER=^SARTOR_

# No RUN in this stage, so that arm64 builds without emulation. nginx.conf doesn't
# include the default.conf of the base image.
COPY nginx/nginx.conf /etc/nginx/nginx.conf
COPY nginx/default.conf.template /etc/nginx/templates/default.conf.template
COPY --chmod=0755 nginx/18-sartor-api.envsh /docker-entrypoint.d/18-sartor-api.envsh
COPY --from=builder /app/dist /usr/share/nginx/html

USER 101:101

EXPOSE 5173

CMD ["nginx", "-g", "daemon off;"]
