#!/usr/bin/env bash
# Gives an image that is already pushed the tags that move: main, latest, 1 and 1.2. A
# late run of an older commit or release must not take them back.
#
#   move-tags.sh IMAGE@DIGEST < tags       all tags of docker/metadata-action
#   move-tags.sh --fixed < tags            only prints those that never move
#
# Needs GITHUB_REPOSITORY, GITHUB_REF and GITHUB_SHA, GH_TOKEN, and a clone with a remote.
set -euo pipefail

moves() { # tag
  [[ $1 == main || $1 == latest || $1 =~ ^[0-9]+(\.[0-9]+)?$ ]] && [[ $1 == main || $GITHUB_REF == refs/tags/* ]]
}

if [ "$1" = --fixed ]; then
  while IFS= read -r ref; do
    [ -z "$ref" ] || moves "${ref##*:}" || echo "$ref"
  done
  exit 0
fi

source=$1
image=${source%@*}

# The commit that an image was built from, of the first platform it has.
revision() { # tag
  docker buildx imagetools inspect "$image:$1" --format '{{json .Image}}' 2>/dev/null |
    jq -r '[.. | objects | .["org.opencontainers.image.revision"]? // empty][0] // empty' || true
}

# main moves forward only. Two runs can do this at the same time, so it looks again.
move_main() {
  local current status
  for _ in 1 2 3 4 5; do
    current=$(revision main)
    if [ "$current" = "$GITHUB_SHA" ]; then
      echo "$image:main is this commit"
      return
    fi
    if [ -n "$current" ]; then
      # The image can come from a commit of another repository, which can't be newer.
      if ! status=$(gh api "repos/$GITHUB_REPOSITORY/compare/$current...$GITHUB_SHA" --jq .status 2>&1); then
        [[ $status == *"HTTP 404"* ]] || { echo "$status" >&2; return 1; }
      fi
      if [ "$status" = behind ]; then
        echo "$image:main stays at the newer $current"
        return
      fi
    fi
    docker buildx imagetools create --tag "$image:main" "$source"
    sleep 5
  done
  echo "$image:main doesn't stay at this commit" >&2
  return 1
}

# The newest stable release whose version starts with $1.
newest() { # prefix
  git ls-remote --tags --refs origin 'refs/tags/v*' | sed 's#.*refs/tags/v##' |
    grep -E '^[0-9]+\.[0-9]+\.[0-9]+$' | { grep -E "^${1//./\\.}" || true; } | sort -V | tail -n 1
}

while IFS= read -r ref; do
  tag=${ref##*:}
  if [ -z "$tag" ] || ! moves "$tag"; then continue; fi
  if [ "$tag" = main ]; then
    move_main
    continue
  fi
  prefix=$tag.
  [ "$tag" != latest ] || prefix=
  newest=$(newest "$prefix")
  if [ "${GITHUB_REF#refs/tags/v}" = "$newest" ]; then
    docker buildx imagetools create --tag "$image:$tag" "$source"
  else
    echo "$image:$tag stays at the newer $newest"
  fi
done
