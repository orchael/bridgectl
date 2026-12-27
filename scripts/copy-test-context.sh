#!/usr/bin/env bash
set -euo pipefail

root="$1"
context="$2"
# Include modified tracked files, but skip unstaged deletions. NUL delimiters
# preserve names containing spaces and newlines; broken symlinks still count.
git -C "$root" ls-files -z | while IFS= read -r -d '' path; do
  if [[ -e "$root/$path" || -L "$root/$path" ]]; then
    printf '%s\0' "$path"
  fi
done | tar -C "$root" --null -T - -cf - | tar -C "$context" -xf -
