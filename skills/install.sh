#!/bin/sh
# Installs or updates the skill sartor-setup for coding agents. It needs curl and tar,
# and neither Node.js nor Git.
#
#   install.sh [--ref REF] [DIRECTORY]
#
# DIRECTORY is where your agent looks for skills, by default ~/.agents/skills.
# REF is a branch, a tag or a commit, by default main.
#
# The new version is complete before it replaces the old one, which is removed with all its
# files. When something fails, what was there stays as it is.
set -eu

fail() {
  echo "$*" >&2
  exit 1
}

usage() {
  echo "Usage: install.sh [--ref REF] [DIRECTORY]" >&2
  exit 2
}

# Everything is in a function that the last line calls, so that a part of this file, from a
# download that broke off, does nothing.
main() {
  skill=sartor-setup ref=main dir=
  while [ $# -gt 0 ]; do
    case $1 in
      --ref) [ $# -ge 2 ] || usage; ref=$2; shift 2 ;;
      -*) usage ;;
      *) [ -z "$dir" ] && [ -n "$1" ] || usage; dir=$1; shift ;;
    esac
  done
  case $ref in
    '' | *[!A-Za-z0-9._/-]* | *..*) fail "This isn't a branch, a tag or a commit: $ref" ;;
  esac
  [ -n "$dir" ] || dir=${HOME:?}/.agents/skills
  for tool in curl tar; do
    command -v "$tool" >/dev/null || fail "Missing: $tool"
  done

  mkdir -p -- "$dir"
  dir=$(CDPATH='' cd -- "$dir" && pwd)
  target=$dir/$skill
  if [ -L "$target" ]; then
    fail "$target is a link to $(readlink "$target"). Nothing was changed. Update the skill there with the tool that made the link, or remove the link first."
  elif [ -e "$target" ] && [ ! -f "$target/SKILL.md" ]; then
    fail "$target is there, but isn't a skill. Nothing was changed. Move it away first."
  fi

  # In the same directory, so that the last step is only a rename.
  work=$(mktemp -d "$dir/.$skill.XXXXXX")
  trap 'rm -rf "$work"' EXIT
  trap 'exit 130' HUP INT TERM

  curl -fsSL --proto '=https' --connect-timeout 20 --speed-limit 1 --speed-time 30 \
    -o "$work/archive" "https://codeload.github.com/sartorproj/sartor/tar.gz/$ref" ||
    fail "Can't download $ref. Nothing was changed."
  # The name of the directory in the archive depends on the kind of REF.
  tar -tzf "$work/archive" >"$work/list" || fail "The download is damaged. Nothing was changed."
  top=$(sed -n '1s,/.*,,p' "$work/list")
  grep -qxF "$top/skills/$skill/SKILL.md" "$work/list" || fail "$ref doesn't have the skill. Nothing was changed."
  tar -xzf "$work/archive" -C "$work" "$top/skills/$skill" || fail "Can't unpack the skill. Nothing was changed."
  chmod -R go-w "$work/$top/skills/$skill"

  # From here on, an interruption would leave no skill at all.
  trap '' HUP INT TERM
  done="Installed"
  if [ -e "$target" ]; then
    done="Updated"
    mv "$target" "$work/old" || fail "Can't replace $target. Nothing was changed."
  fi
  if ! mv "$work/$top/skills/$skill" "$target"; then
    [ ! -e "$work/old" ] || mv "$work/old" "$target"
    fail "Can't write $target."
  fi
  echo "$done $target from $ref"
}

main "$@"
