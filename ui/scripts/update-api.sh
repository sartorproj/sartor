#!/usr/bin/env bash
# Copies the OpenAPI document of the Sartor server to api/v2.yaml and generates the types.
#
# Usage: scripts/update-api.sh [ref]   (a commit, branch or tag of sartorproj/sartor, default: main)
set -euo pipefail
cd "$(dirname "$0")/.."

repo=https://github.com/sartorproj/sartor
commit=$(git ls-remote "$repo" "${1:-main}" | head -n1 | cut -f1)
commit=${commit:-$1}
curl -fsSL "https://raw.githubusercontent.com/sartorproj/sartor/$commit/api/openapi/v2.yaml" -o api/v2.yaml
echo "$commit" > api/v2.commit
bun run api:generate
