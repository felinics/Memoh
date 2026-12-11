#!/usr/bin/env bash
#MISE description="Run bounded continuous devsim load against dedicated local sim-load tenant (RPS=2, DURATION=5m)"
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../../lib/common.sh
source "${SCRIPT_DIR}/../../lib/common.sh"

run_oss_devsim \
  -continuous \
  -rps="${RPS:-2}" \
  -duration="${DURATION:-5m}"
