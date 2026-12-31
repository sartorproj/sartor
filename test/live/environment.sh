#!/usr/bin/env bash
# Decides whether the job with the secrets may start. GitHub creates an
# environment that a job names and that doesn't exist, without any protection.
# So the job starts only if the environment exists and only main may use it.
#
#   environment.sh owner/repository environment
#
# It needs gh with a token that may read actions.
set -euo pipefail

repository=$1
environment=$2
summary=${GITHUB_STEP_SUMMARY:?}
output=${GITHUB_OUTPUT:?}

refuse() {
  echo "::error::$1"
  echo "**The environment \`$environment\` is refused:** $1" >>"$summary"
  exit 1
}

names=$(gh api --paginate "repos/$repository/environments" --jq '.environments[].name')
if ! grep -qxF "$environment" <<<"$names"; then
  message="No account was tested: the environment \`$environment\` doesn't exist. TESTING.md says how to create it."
  echo "::notice::$message"
  echo "$message" >>"$summary"
  echo "ready=false" >>"$output"
  exit 0
fi

policy=$(gh api "repos/$repository/environments/$environment" --jq '.deployment_branch_policy.custom_branch_policies // false')
[ "$policy" = true ] || refuse "limit it to selected branches, and add only main."
branches=$(gh api --paginate "repos/$repository/environments/$environment/deployment-branch-policies" \
  --jq '.branch_policies[] | "\(.type // "branch") \(.name)"')
[ "$branches" = "branch main" ] || refuse "only the branch main may use it."
echo "ready=true" >>"$output"
