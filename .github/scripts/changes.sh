#!/usr/bin/env bash
# Decides what a change has to be checked with. Reads the changed files from stdin, one
# per line, and prints a line for each output of the jobs "changes". A file that no rule
# knows counts as code, so that everything runs. test/workflows tests the rules.
#
#   docs          the tests that read the documentation
#   go            generated files, lint, unit tests, builds
#   product       what is in the binaries: images, real tools, security scans
#   real_cluster  the tests of the changes of running pods
#   ui            the web UI
set -euo pipefail

docs=false go=false product=false real_cluster=false ui=false

while IFS= read -r file; do
  case "$file" in
    "") ;;
    # The workflows decide how everything runs.
    .github/workflows/* | .github/actions/* | .github/scripts/* | .github/actionlint.yaml)
      docs=true go=true product=true real_cluster=true ui=true ;;
    .github/* | .gitignore | .devcontainer/* | .pre-commit-config.yaml | LICENSE | PROJECT | codecov.yml)
      docs=true ;;
    ui/*)
      ui=true ;;
    # What tests read decides, whatever it's called.
    internal/agent/apply/*_test.go | internal/agent/apply/testdata/*)
      go=true real_cluster=true ;;
    test/integration-env/*)
      go=true product=true ;;
    *_test.go | */testdata/* | test/*)
      go=true ;;
    docs/* | *.md)
      docs=true ;;
    skills/*)
      docs=true ;;
    # What internal/agent/apply doesn't import. TestRealCluster compares this with "go list".
    internal/fleet/* | internal/server/* | internal/messages/* | internal/integration/* | \
      internal/notification/* | internal/signin/* | internal/webhook/* | internal/gitops/* | \
      internal/forecast/* | internal/controller/* | internal/clusters/* | internal/targetkind/* | \
      internal/metrics/clickhouse/* | internal/metrics/datadog/* | internal/scan/* | internal/engine/* | \
      internal/agent/forecast/* | api/openapi/* | cmd/* | Dockerfile* | .dockerignore)
      go=true product=true ;;
    *)
      go=true product=true real_cluster=true ;;
  esac
done

# The tests of the documentation are among the unit tests.
if [ "$go" = true ]; then docs=false; fi

echo "docs=$docs"
echo "go=$go"
echo "product=$product"
echo "real_cluster=$real_cluster"
echo "ui=$ui"
