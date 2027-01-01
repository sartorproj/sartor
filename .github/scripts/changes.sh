#!/usr/bin/env bash
# Decides what a change has to be checked with. Reads the changed files from stdin, one
# per line, and prints a line for each output of the jobs "changes". A file that no rule
# knows counts as code, so that everything runs. test/workflows tests the rules.
#
#   docs          the tests that read the documentation
#   go            generated files, lint, unit tests, builds
#   product       what is in the binaries: images, real tools, security scans
#   real_cluster  the tests of the changes of running pods
#   real_drain    the tests that empty nodes
#   ui            the web UI
set -euo pipefail

docs=false go=false product=false real_cluster=false real_drain=false ui=false

while IFS= read -r file; do
  case "$file" in
    "") ;;
    # The unit tests and the linter read all workflows. ci.yml and what they share decide
    # how everything runs; the others don't run here, or for one thing only.
    .github/workflows/ui.yml | .github/workflows/ui-checks.yml)
      go=true ui=true ;;
    .github/workflows/integrations.yml | .github/workflows/security.yml | .github/workflows/images.yml)
      go=true product=true ;;
    .github/workflows/keda.yml | .github/workflows/live.yml | .github/workflows/pr-check.yml | \
      .github/workflows/release.yml | .github/workflows/skills.yml | .github/workflows/upstream-crds.yml)
      go=true ;;
    # What builds the images of the product. TestUsers finds out which workflows use it.
    .github/actions/image/* | .github/scripts/move-tags.sh)
      go=true product=true ;;
    # Only the linter reads it.
    .github/actionlint.yaml)
      go=true ;;
    .github/workflows/* | .github/actions/* | .github/scripts/*)
      docs=true go=true product=true real_cluster=true real_drain=true ui=true ;;
    .github/* | .gitignore | .devcontainer/* | .pre-commit-config.yaml | LICENSE | PROJECT | codecov.yml)
      docs=true ;;
    ui/*)
      ui=true ;;
    # What tests read decides, whatever it's called.
    internal/agent/apply/*_test.go | internal/agent/apply/testdata/*)
      go=true real_cluster=true ;;
    cmd/server/real*_test.go | test/drain/*)
      go=true real_drain=true ;;
    test/integration-env/*)
      go=true product=true ;;
    *_test.go | */testdata/* | test/*)
      go=true ;;
    docs/* | *.md)
      docs=true ;;
    skills/*)
      docs=true ;;
    internal/agent/drain/* | internal/consolidation/* | internal/drains/* | internal/nodes/* | config/agent/drain_role.yaml)
      go=true product=true real_drain=true ;;
    go.mod | go.sum)
      go=true product=true real_cluster=true real_drain=true ;;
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
echo "real_drain=$real_drain"
echo "ui=$ui"
