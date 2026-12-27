#!/usr/bin/env bash
set -euo pipefail

# Exit zero when another account's live state is present or cannot be checked.
# A prefix is accepted only for the disposable shell regression fixture.
prefix="${1:-}"
for home in "$prefix"/home/* "$prefix"/root; do
  [[ -d "$home" ]] || continue
  if [[ ! -r "$home" || ! -x "$home" ]]; then
    if [[ -z "$prefix" && "$home" == /root &&
          "${GITHUB_ACTIONS:-}" == true &&
          "${RUNNER_ENVIRONMENT:-}" == github-hosted &&
          "${RUNNER_OS:-}" == Linux ]]; then
      # A disposable hosted runner does not expose root's private home.
      continue
    fi
    exit 0
  fi
  config="$home/.config"
  if [[ -d "$config" && ( ! -r "$config" || ! -x "$config" ) ]]; then
    exit 0
  fi
  if [[ -f "$config/bridgectl/server.pid" ]]; then
    exit 0
  fi
done
exit 1
