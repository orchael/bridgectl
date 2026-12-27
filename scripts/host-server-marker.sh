#!/usr/bin/env bash
set -euo pipefail

# Exit zero when another account's live state is present or cannot be checked.
# A prefix is accepted only for the disposable shell regression fixture.
prefix="${1:-}"
hosted=false
if [[ -z "$prefix" && "${GITHUB_ACTIONS:-}" == true &&
      "${RUNNER_ENVIRONMENT:-}" == github-hosted &&
      "${RUNNER_OS:-}" == Linux ]]; then
  hosted=true
fi
for home in "$prefix"/home/* "$prefix"/root; do
  [[ -d "$home" ]] || continue
  if [[ ! -r "$home" || ! -x "$home" ]]; then
    if [[ "$hosted" == true ]]; then
      # A disposable hosted runner may contain unreadable system homes.
      continue
    fi
    exit 0
  fi
  config="$home/.config"
  if [[ -d "$config" && ( ! -r "$config" || ! -x "$config" ) ]]; then
    if [[ "$hosted" == true ]]; then continue; fi
    exit 0
  fi
  state="$config/bridgectl"
  if [[ -d "$state" && ( ! -r "$state" || ! -x "$state" ) ]]; then
    if [[ "$hosted" == true ]]; then continue; fi
    exit 0
  fi
  if [[ -f "$state/server.pid" ]]; then
    exit 0
  fi
done
exit 1
