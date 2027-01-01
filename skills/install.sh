#!/bin/sh
# Installs or updates the skill sartor-setup for coding agents. It needs curl and tar,
# and neither Node.js nor Git.
#
#   install.sh [--ref REF] [DIRECTORY]
#
# DIRECTORY is where your agent looks for skills, by default ~/.agents/skills.
# REF is a branch, a tag or a commit, by default main.
#
# The new version is complete before it replaces the old one. An old folder that was
# changed, or that has files of your own, is kept beside DIRECTORY and its path is printed.
# When something fails, what was there stays as it is.
set -eu

fail() {
  echo "$*" >&2
  exit 1
}

usage() {
  echo "Usage: install.sh [--ref REF] [DIRECTORY]" >&2
  exit 2
}

# Removes the working folder, unless the old skill is only reachable there.
cleanup() {
  status=$?
  trap - EXIT
  if [ -n "${keep_work:-}" ]; then
    echo "Your old skill is kept at $keep_work" >&2
  else
    rm -rf "${work:-}"
  fi
  exit "$status"
}

# Everything is in a function that the last line calls, so that a part of this file, from a
# download that broke off, does nothing.
main() {
  skill=sartor-setup ref=main dir='' work='' keep_work='' backup='' old_in_work='' saved=''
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
  if command -v sha256sum >/dev/null; then
    hash=sha256sum
  elif command -v shasum >/dev/null; then
    hash=shasum
  else
    hash=
  fi

  mkdir -p -- "$dir"
  dir=$(CDPATH='' cd -- "$dir" && pwd)
  target=$dir/$skill
  # What the last install put there, so that the next one sees changes and files of your own.
  manifest=$dir/.sartor-setup.manifest
  if [ -L "$target" ]; then
    fail "$target is a link to $(readlink "$target"). Nothing was changed. Update the skill there with the tool that made the link, or remove the link first."
  elif [ -e "$target" ] && [ ! -f "$target/SKILL.md" ]; then
    fail "$target is there, but isn't a skill. Nothing was changed. Move it away first."
  fi

  # In the same directory, so that the last step is only a rename.
  work=$(mktemp -d "$dir/.$skill.XXXXXX")
  trap cleanup EXIT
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
  newtree=$work/$top/skills/$skill

  # From here on, an interruption would leave no skill at all.
  trap '' HUP INT TERM
  done="Installed"
  if [ -e "$target" ]; then
    done="Updated"
    if unchanged "$target" "$newtree"; then
      mv "$target" "$work/old" || fail "Can't replace $target. Nothing was changed."
      old_in_work=1
    else
      # Beside DIRECTORY, not in it, so that no agent finds it as a second skill.
      backup=$(mktemp -d "$(dirname "$dir")/.sartor-setup-backup.XXXXXX") ||
        fail "Can't keep a backup of $target beside it. Nothing was changed."
      if ! mv "$target" "$backup/$skill"; then
        if [ ! -e "$target" ] && [ -e "$backup/$skill" ]; then
          mv "$backup/$skill" "$target" 2>/dev/null ||
            fail "Can't keep a backup of $target. Your old skill is at $backup/$skill"
        fi
        rmdir "$backup" 2>/dev/null || true
        fail "Can't keep a backup of $target. Nothing was changed."
      fi
    fi
  fi

  if ! mv "$newtree" "$target"; then
    if [ -n "$old_in_work" ]; then
      if mv "$work/old" "$target"; then
        fail "Can't write $target. Your old skill is unchanged."
      fi
      # The old skill is only in the working folder now. Keep it beside DIRECTORY when
      # that works, so that its path stays valid after this run.
      if backup=$(mktemp -d "$(dirname "$dir")/.sartor-setup-backup.XXXXXX" 2>/dev/null); then
        if mv "$work/old" "$backup/$skill" 2>/dev/null; then
          saved=$backup/$skill
        fi
      fi
      if [ -n "$saved" ]; then
        fail "Can't write $target, and can't put your old skill back. It is kept at $saved"
      fi
      keep_work=$work/old
      fail "Can't write $target, and can't put your old skill back. It is kept at $work/old"
    elif [ -n "$backup" ]; then
      if mv "$backup/$skill" "$target"; then
        rmdir "$backup" 2>/dev/null || true
        fail "Can't write $target. Your old skill is unchanged."
      fi
      fail "Can't write $target, and can't put your old skill back. It is kept at $backup/$skill"
    else
      fail "Can't write $target."
    fi
  fi

  write_manifest "$target" ||
    echo "Note: couldn't note which files this install put there. The next update keeps a backup of the old folder." >&2
  if [ -n "$backup" ]; then
    echo "$done $target from $ref. The folder that was there may have changes of yours, so it is kept at $backup/$skill"
  else
    echo "$done $target from $ref"
  fi
}

# Lines that say what is in a folder: its directories, what isn't a file, and the hash of
# every file. Two folders with the same lines have the same content.
tree_lines() {
  (
    CDPATH='' cd -- "$1" && {
      find . -type d | sed 's/^/D /'
      if [ "$hash" = shasum ]; then
        find . -type f -exec shasum -a 256 {} +
      else
        find . -type f -exec sha256sum {} +
      fi
      find . ! -type d ! -type f | sed 's/^/X /'
    }
  ) | LC_ALL=C sort
}

write_manifest() {
  [ -n "$hash" ] || return 1
  tree_lines "$1" >"$work/manifest" || return 1
  mv "$work/manifest" "$manifest"
}

# Is the old folder exactly what an install put there?
unchanged() {
  if [ -n "$hash" ] && [ -f "$manifest" ]; then
    tree_lines "$1" >"$work/current" || return 1
    cmp -s "$manifest" "$work/current"
    return $?
  fi
  diff -rq "$1" "$2" >/dev/null 2>&1
}

{ main "$@"; }
