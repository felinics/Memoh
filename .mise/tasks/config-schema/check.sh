#!/usr/bin/env bash
#MISE description="Verify exported config JSON schemas have zero drift"
set -euo pipefail

tmpdir="$(mktemp -d)"
trap 'rm -rf "${tmpdir}"' EXIT
go run ./server/tools/configschema -out "${tmpdir}"
diff -ru deploy/configs/schemas "${tmpdir}/schemas"
