#!/usr/bin/env bash
#MISE description="Verify Go sources (gofumpt/gci) and Protobuf schemas have zero formatting drift"
set -euo pipefail

diff_out="$(golangci-lint fmt -d ./... ./server/domains/_template/...)"
if [ -n "${diff_out}" ]; then
  printf '%s\n' "${diff_out}" >&2
  echo "fmt:check: Go formatting drift detected; run 'mise run fmt'" >&2
  exit 1
fi
buf format -d --exit-code
