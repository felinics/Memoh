#!/usr/bin/env bash
# Resolve packages/ui from this workspace, even when nested in another checkout.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.."

entry="$(git ls-files --stage -- packages/ui)"
entry_pattern='^160000 ([0-9a-f]{40}) 0[[:blank:]]packages/ui$'
if [[ ! "${entry}" =~ ${entry_pattern} ]]; then
  echo 'Expected a pinned UI submodule. Use a Git checkout, not a source archive.' >&2
  exit 1
fi
pin="${BASH_REMATCH[1]}"
root="$(git rev-parse --show-toplevel)"
prefix="$(git rev-parse --show-prefix)"
if [ "$(git config -f "${root}/.gitmodules" --get-all submodule.ui.path)" != "${prefix}packages/ui" ] ||
   [ "$(git config -f "${root}/.gitmodules" --get-all submodule.ui.url)" != 'https://github.com/felinics/ui.git' ]; then
  echo 'Invalid UI submodule mapping.' >&2
  exit 1
fi

git submodule update --init --checkout -- packages/ui
if [ ! -f packages/ui/package.json ] || [ "$(git -C packages/ui rev-parse HEAD)" != "${pin}" ]; then
  echo 'UI checkout does not match the pinned commit.' >&2
  exit 1
fi
