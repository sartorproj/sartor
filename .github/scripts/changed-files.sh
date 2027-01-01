#!/usr/bin/env bash
# Prints the files that the run has to check, for changes.sh. Without a base to compare
# with it prints a file that stands for everything.
#
# On main it compares with the last commit whose run of this workflow succeeded, not with
# the commit before: the runs in between may have been replaced by newer ones or failed.
set -euo pipefail

everything() {
  echo "Everything is checked: $1" >&2
  echo .github/workflows/
  exit 0
}

case "$GITHUB_EVENT_NAME" in
  pull_request)
    # The checkout is the merge commit with its parents.
    base=HEAD^1 ;;
  push)
    [ "$GITHUB_REF" = refs/heads/main ] || everything "$GITHUB_REF"
    workflow=${GITHUB_WORKFLOW_REF%@*}
    base=$(gh api "repos/$GITHUB_REPOSITORY/actions/workflows/${workflow##*/}/runs?branch=main&event=push&status=success&per_page=1" \
      --jq '.workflow_runs[0].head_sha // empty') || everything "the last runs can't be read"
    [ -n "$base" ] || everything "no run has succeeded yet"
    git fetch --quiet --no-tags --depth=1 origin "$base" || everything "$base can't be read" ;;
  *)
    everything "$GITHUB_EVENT_NAME" ;;
esac

echo "Comparing with $(git rev-parse "$base")" >&2
git -c core.quotePath=false diff --name-only --no-renames "$base" HEAD
