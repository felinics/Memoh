#!/usr/bin/env bash
#MISE description="Run incremental golangci-lint v2 on all changed Go packages (BASE_REV=HEAD~1, STAGED_ONLY=0|1)"
set -euo pipefail

staged_only="${STAGED_ONLY:-0}"
full=0
raw_pkgs=()

collect_file() {
  local file="$1"
  [ -z "${file}" ] && return 0

  case "${file}" in
    .golangci.yml|go.mod|go.sum)
      full=1
      return 0
      ;;
    *.go)
      case "${file}" in
        testdata/*|*/testdata/*)
          return 0
          ;;
      esac
      local dir
      dir="$(dirname "${file}")"
      if [ -d "${dir}" ] && [ -n "$(find "${dir}" -maxdepth 1 -name '*.go' -print -quit 2>/dev/null)" ]; then
        if [ "${dir}" = "." ]; then
          raw_pkgs+=(".")
        else
          raw_pkgs+=("./${dir}")
        fi
      else
        # A Go package directory was deleted or emptied; run a full lint pass to catch broken callers.
        full=1
      fi
      ;;
  esac
}

if [ "${staged_only}" = "1" ]; then
  while IFS= read -r -d '' file; do
    collect_file "${file}"
  done < <(git diff --relative --no-renames --cached --name-only -z -- .)
else
  rev="${BASE_REV:-HEAD~1}"
  if ! git rev-parse --verify "${rev}" >/dev/null 2>&1; then
    if git rev-parse --verify HEAD >/dev/null 2>&1; then
      rev="HEAD"
    else
      full=1
    fi
  fi

  if [ "${full}" -eq 0 ]; then
    while IFS= read -r -d '' file; do
      collect_file "${file}"
    done < <(git diff --relative --no-renames --name-only -z "${rev}" -- .)

    while IFS= read -r -d '' file; do
      collect_file "${file}"
    done < <(git ls-files --others --exclude-standard -z -- '*.go' '.golangci.yml' 'go.mod' 'go.sum')
  fi
fi

if [ "${full}" -eq 1 ]; then
  golangci-lint run ./... ./server/domains/_template/...
  exit 0
fi

if [ "${#raw_pkgs[@]}" -eq 0 ]; then
  echo "lint:diff: no changed Go packages detected"
  exit 0
fi

pkgs=()
while IFS= read -r pkg; do
  [ -n "${pkg}" ] && pkgs+=("${pkg}")
done < <(printf '%s\n' "${raw_pkgs[@]}" | sort -u)

golangci-lint run "${pkgs[@]}"
