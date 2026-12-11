#!/usr/bin/env bash
#MISE description="Run incremental golangci-lint v2 against changed lines (BASE_REV=HEAD~1)"
set -euo pipefail

rev="${BASE_REV:-HEAD~1}"
if ! git rev-parse --verify "${rev}" >/dev/null 2>&1; then
  rev="HEAD"
fi
golangci-lint run --new-from-rev="${rev}" ./...
