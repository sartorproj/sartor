#!/usr/bin/env bash
# Copies the server's OpenAPI document, api/openapi/v2.yaml, to ui/api/v2.yaml and generates the types.
set -euo pipefail
cd "$(dirname "$0")/.."

cp ../api/openapi/v2.yaml api/v2.yaml
bun run api:generate
