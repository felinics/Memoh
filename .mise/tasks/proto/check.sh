#!/usr/bin/env bash
#MISE description="Verify buf format, buf lint, and zero drift in Go/Web generated Protobuf stubs"
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../../lib/common.sh
source "${SCRIPT_DIR}/../../lib/common.sh"

buf format -d --exit-code
buf lint
ensure_oss_web_deps
tmpdir="$(mktemp -d)"
trap 'rm -rf "${tmpdir}"' EXIT
cp -R api/gen/go "${tmpdir}/before-go"
cp -R web/packages/api-sdk/src/gen "${tmpdir}/before-web"
buf generate
pnpm --dir web run generate
diff -ru "${tmpdir}/before-go" api/gen/go
diff -ru "${tmpdir}/before-web" web/packages/api-sdk/src/gen
