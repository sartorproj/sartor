#!/usr/bin/env bash
# Runs the browser tests in the container that CI uses, because fonts look different elsewhere.
#
# Usage: scripts/e2e.sh [arguments of playwright test]
#   scripts/e2e.sh --update-snapshots    takes the pictures again
set -euo pipefail
cd "$(dirname "$0")/.."

version=$(node -p 'require("@playwright/test/package.json").version' 2>/dev/null || bun -p 'require("@playwright/test/package.json").version')
bun run build:mock  # preview serves dist-mock; rebuild so e2e matches the working tree
exec ${DOCKER:-docker} run --rm --init --ipc=host --user "$(id -u):$(id -g)" -e HOME=/tmp -e COMPARE_PICTURES=1 \
  -v "$PWD:/work" -w /work "mcr.microsoft.com/playwright:v${version}-noble" node node_modules/@playwright/test/cli.js test "$@"
